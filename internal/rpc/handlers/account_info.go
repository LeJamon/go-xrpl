package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/amendment"
	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	ledgerselector "github.com/LeJamon/go-xrpl/internal/ledger/selector"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	xrpllog "github.com/LeJamon/go-xrpl/log"
)

// AccountRoot flag constants.
const (
	lsfPasswordSpent            = entry.LsfPasswordSpent
	lsfRequireDestTag           = entry.LsfRequireDestTag
	lsfRequireAuth              = entry.LsfRequireAuth
	lsfDisallowXRP              = entry.LsfDisallowXRP
	lsfDisableMaster            = entry.LsfDisableMaster
	lsfNoFreeze                 = entry.LsfNoFreeze
	lsfGlobalFreeze             = entry.LsfGlobalFreeze
	lsfDefaultRipple            = entry.LsfDefaultRipple
	lsfDepositAuth              = entry.LsfDepositAuth
	lsfDisallowIncomingNFTOffer = entry.LsfDisallowIncomingNFTokenOffer
	lsfDisallowIncomingCheck    = entry.LsfDisallowIncomingCheck
	lsfDisallowIncomingPayChan  = entry.LsfDisallowIncomingPayChan
	lsfDisallowIncomingTrustln  = entry.LsfDisallowIncomingTrustline
	lsfAllowTrustLineLocking    = entry.LsfAllowTrustLineLocking
	lsfAllowTrustLineClawback   = entry.LsfAllowTrustLineClawback
)

// AccountInfoMethod handles the account_info RPC method.
type AccountInfoMethod struct{ baseHandler }

func (m *AccountInfoMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	rawFields, fieldsErr := rawJSONFields(params)
	if fieldsErr != nil {
		return nil, fieldsErr
	}
	selection, selErr := parseLedgerSelectorParams(params, ledgerselector.Current())
	if selErr != nil {
		return nil, selErr
	}

	account := ""
	if accountRaw, ok := rawFields["account"]; ok {
		var valid bool
		account, valid = rawJSONString(accountRaw)
		if !valid {
			return nil, rpcerrors.RpcErrorInvalidField("account")
		}
	} else if identRaw, ok := rawFields["ident"]; ok {
		var valid bool
		account, valid = rawJSONString(identRaw)
		if !valid {
			return nil, rpcerrors.RpcErrorInvalidField("ident")
		}
	} else {
		return nil, rpcerrors.RpcErrorMissingField("account")
	}

	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}

	resolved, lookupErr := resolveLedgerSelection(ctx, selection)
	if lookupErr != nil {
		return nil, lookupErr
	}
	ledger, lookupValidated := resolved.Value, resolved.Validated
	queryCtx := ledgerQueryContext(ctx.Context, ledger, resolved.Validated)
	ledgerIndex := resolvedLedgerSelector(ledger)
	lookupFields := ledgerEntryResponseFields(ledger, lookupValidated)
	_, accountID, decodeErr := addresscodec.DecodeClassicAddressToAccountID(account)
	if decodeErr != nil {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.").WithExtra(lookupFields)
	}
	canonicalAccount, encodeErr := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if encodeErr != nil {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.").WithExtra(lookupFields)
	}

	info, err := ctx.Services.Ledger().GetAccountInfo(queryCtx, canonicalAccount, ledgerIndex)
	if err != nil {
		if errors.Is(err, svcerr.ErrAccountNotFound) {
			lookupFields["account"] = canonicalAccount
			return nil, rpcerrors.RpcErrorActNotFound("Account not found.").WithExtra(lookupFields)
		}
		if errors.Is(err, svcerr.ErrLedgerNotFound) {
			return nil, rpcerrors.RpcErrorLgrNotFound("Ledger not found.")
		}
		return nil, rpcInternalError("account_info: ledger query failed", err)
	}

	queue := false
	if queueRaw, ok := rawFields["queue"]; ok {
		queue = jsonCppBoolRaw(queueRaw)
	}
	if queue && ledger.IsClosed() {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.").WithExtra(lookupFields)
	}

	signerLists := false
	if signerListsRaw, ok := rawFields["signer_lists"]; ok {
		signerLists = jsonCppBoolRaw(signerListsRaw)
	}

	accountData, accountRoot := m.buildAccountData(info)

	// Build account_flags from Flags bitmask
	flags := info.Flags
	accountFlags := map[string]bool{
		"defaultRipple":         flags&lsfDefaultRipple != 0,
		"depositAuth":           flags&lsfDepositAuth != 0,
		"disableMasterKey":      flags&lsfDisableMaster != 0,
		"disallowIncomingXRP":   flags&lsfDisallowXRP != 0,
		"globalFreeze":          flags&lsfGlobalFreeze != 0,
		"noFreeze":              flags&lsfNoFreeze != 0,
		"passwordSpent":         flags&lsfPasswordSpent != 0,
		"requireAuthorization":  flags&lsfRequireAuth != 0,
		"requireDestinationTag": flags&lsfRequireDestTag != 0,
	}
	accountFlags["disallowIncomingNFTokenOffer"] = flags&lsfDisallowIncomingNFTOffer != 0
	accountFlags["disallowIncomingCheck"] = flags&lsfDisallowIncomingCheck != 0
	accountFlags["disallowIncomingPayChan"] = flags&lsfDisallowIncomingPayChan != 0
	accountFlags["disallowIncomingTrustline"] = flags&lsfDisallowIncomingTrustln != 0

	rules, rulesErr := ledgerAmendmentRules(ledger)
	if rulesErr != nil {
		return nil, rpcInternalError("account_info: amendment rules lookup failed", rulesErr)
	}
	accountFlags["allowTrustLineClawback"] = flags&lsfAllowTrustLineClawback != 0
	if rules.Enabled(amendment.FeatureTokenEscrow) {
		accountFlags["allowTrustLineLocking"] = flags&lsfAllowTrustLineLocking != 0
	}
	if info.Index != "" {
		accountData["index"] = strings.ToUpper(info.Index)
	}

	response := map[string]any{
		"account_data":  accountData,
		"account_flags": accountFlags,
	}
	addPseudoAccount(response, accountRoot)
	for key, value := range lookupFields {
		response[key] = value
	}

	if signerListsRaw, ok := rawFields["signer_lists"]; ctx.ApiVersion > 1 && ok {
		if _, valid := rawJSONBool(signerListsRaw); !valid {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.").WithExtra(response)
		}
	}

	if queue {
		response["queue_data"] = buildAccountQueueData(ctx.Services, canonicalAccount)
	}

	// Load signer lists if requested
	if signerLists {
		signerListEntries, signerListErr := m.loadSignerLists(queryCtx, ctx.Services, canonicalAccount, ledgerIndex)
		if signerListErr != nil {
			if errors.Is(signerListErr, svcerr.ErrLedgerNotFound) {
				return nil, rpcerrors.RpcErrorLgrNotFound("Ledger not found.")
			}
			return nil, rpcInternalError("account_info: signer list lookup failed", signerListErr)
		}
		if ctx.ApiVersion > 1 {
			// API v2: signer_lists at top level
			response["signer_lists"] = signerListEntries
		} else {
			// API v1: nested under account_data
			accountData["signer_lists"] = signerListEntries
		}
	}

	return response, nil
}

func addPseudoAccount(response map[string]any, account *entry.AccountRoot) {
	if account == nil {
		return
	}
	var kind string
	switch {
	case account.HasAMMID():
		kind = "AMM"
	case account.HasVaultID():
		kind = "Vault"
	case account.HasLoanBrokerID():
		kind = "LoanBroker"
	default:
		return
	}
	response["pseudo_account"] = map[string]any{"type": kind}
}

// buildAccountData constructs account_data from the full SLE binary.
// Falls back to AccountInfo fields if RawData cannot be decoded.
func (m *AccountInfoMethod) buildAccountData(info *types.AccountInfo) (map[string]any, *entry.AccountRoot) {
	// Try full SLE decode from raw binary data
	if len(info.RawData) > 0 {
		var decoded entry.AccountRoot
		err := decoded.Decode(info.RawData)
		if err == nil {
			fields := decoded.ToMap()
			if decoded.HasEmailHash() {
				fields["urlgravatar"] = "https://www.gravatar.com/avatar/" + strings.ToLower(decoded.EmailHash)
			}
			return fields, &decoded
		}
		// Fall through to manual construction on decode error, but log
		// at debug — a silent fallback hid genuine codec bugs in the past.
		xrpllog.Named(xrpllog.PartitionRPC).Debug("account_info: SLE decode failed, falling back to struct",
			"account", info.Account, "err", err)
	}

	// Fallback: manually construct from AccountInfo struct fields
	accountData := map[string]any{
		"Account":         info.Account,
		"Balance":         info.Balance,
		"Flags":           info.Flags,
		"LedgerEntryType": "AccountRoot",
		"OwnerCount":      info.OwnerCount,
		"Sequence":        info.Sequence,
	}

	if info.RegularKey != "" {
		accountData["RegularKey"] = info.RegularKey
	}
	if info.Domain != "" {
		accountData["Domain"] = info.Domain
	}
	if info.EmailHash != "" {
		accountData["EmailHash"] = info.EmailHash
		accountData["urlgravatar"] = "https://www.gravatar.com/avatar/" + strings.ToLower(info.EmailHash)
	}
	if info.TransferRate > 0 {
		accountData["TransferRate"] = info.TransferRate
	}
	if info.TickSize > 0 {
		accountData["TickSize"] = info.TickSize
	}
	if info.PreviousTxnID != "" {
		accountData["PreviousTxnID"] = info.PreviousTxnID
	}
	// Always include PreviousTxnLgrSeq when present (don't skip on 0)
	if info.PreviousTxnID != "" {
		accountData["PreviousTxnLgrSeq"] = info.PreviousTxnLgrSeq
	}

	return accountData, nil
}

// buildAccountQueueData assembles the queue_data block for account_info from
// the live TxQ, mirroring rippled doAccountInfo (AccountInfo.cpp:193-283):
// per-tx seq/ticket, fee_level, optional LastLedgerSequence, fee,
// max_spend_drops and auth_change, plus the aggregate counts, sequence/ticket
// bounds, auth_change_queued and max_spend_drops_total. An empty (or unwired)
// queue yields {txn_count: 0}.
func buildAccountQueueData(services *types.ServiceGraph, account string) map[string]any {
	if services == nil || services.QueueAccountTxs() == nil {
		return map[string]any{"txn_count": 0}
	}

	_, idBytes, err := addresscodec.DecodeClassicAddressToAccountID(account)
	if err != nil || len(idBytes) != 20 {
		return map[string]any{"txn_count": 0}
	}
	var accountID [20]byte
	copy(accountID[:], idBytes)

	txs := services.QueueAccountTxs()(accountID)
	if len(txs) == 0 {
		return map[string]any{"txn_count": 0}
	}

	transactions := make([]any, 0, len(txs))
	var seqCount, ticketCount uint32
	var lowestSeq, highestSeq, lowestTicket, highestTicket *uint32
	anyAuthChanged := false
	var totalSpend uint64

	for _, tx := range txs {
		jvTx := map[string]any{}
		seqVal := tx.SeqValue
		if tx.IsTicket {
			jvTx["ticket"] = seqVal
			ticketCount++
			if lowestTicket == nil {
				v := seqVal
				lowestTicket = &v
			}
			h := seqVal
			highestTicket = &h
		} else {
			jvTx["seq"] = seqVal
			seqCount++
			if lowestSeq == nil {
				v := seqVal
				lowestSeq = &v
			}
			h := seqVal
			highestSeq = &h
		}

		jvTx["fee_level"] = strconv.FormatUint(tx.FeeLevel, 10)
		if tx.LastValid != 0 {
			jvTx["LastLedgerSequence"] = tx.LastValid
		}
		jvTx["fee"] = strconv.FormatUint(tx.Fee, 10)
		spend := min(tx.MaxSpendDrops, uint64(drops.MaxDrops))
		jvTx["max_spend_drops"] = strconv.FormatUint(spend, 10)
		totalSpend = min(totalSpend+spend, uint64(drops.MaxDrops))
		if tx.AuthChange {
			anyAuthChanged = true
		}
		jvTx["auth_change"] = tx.AuthChange

		transactions = append(transactions, jvTx)
	}

	queueData := map[string]any{
		"txn_count":             len(txs),
		"transactions":          transactions,
		"auth_change_queued":    anyAuthChanged,
		"max_spend_drops_total": strconv.FormatUint(totalSpend, 10),
	}
	if seqCount > 0 {
		queueData["sequence_count"] = seqCount
	}
	if ticketCount > 0 {
		queueData["ticket_count"] = ticketCount
	}
	if lowestSeq != nil {
		queueData["lowest_sequence"] = *lowestSeq
	}
	if highestSeq != nil {
		queueData["highest_sequence"] = *highestSeq
	}
	if lowestTicket != nil {
		queueData["lowest_ticket"] = *lowestTicket
	}
	if highestTicket != nil {
		queueData["highest_ticket"] = *highestTicket
	}
	return queueData
}

// loadSignerLists retrieves signer list objects for an account
func (m *AccountInfoMethod) loadSignerLists(ctx context.Context, services *types.ServiceGraph, account string, ledgerIndex string) ([]any, error) {
	signerLists := make([]any, 0, 1)
	marker := ""
	seenMarkers := make(map[string]struct{})
	for {
		result, err := services.Ledger().GetAccountObjects(ctx, account, ledgerIndex, []entry.Type{entry.TypeSignerList}, 10, marker)
		if err != nil {
			return nil, err
		}
		if result == nil {
			return nil, errors.New("account_info: signer list query returned nil result")
		}
		for _, obj := range result.AccountObjects {
			hexData := hex.EncodeToString(obj.Data)
			decoded, err := binarycodec.Decode(hexData)
			if err != nil {
				return nil, err
			}
			if decoded == nil {
				return nil, errors.New("account_info: signer list query returned nil decoded object")
			}
			decoded["index"] = strings.ToUpper(obj.Index)
			signerLists = append(signerLists, decoded)
		}
		if result.Marker == "" {
			return signerLists, nil
		}
		if _, repeated := seenMarkers[result.Marker]; repeated {
			return nil, errors.New("account_info: signer list query returned repeated marker")
		}
		seenMarkers[result.Marker] = struct{}{}
		marker = result.Marker
	}
}
