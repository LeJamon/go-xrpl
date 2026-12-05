package proposal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"

	"github.com/LeJamon/go-xrpl/amendment"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerfields "github.com/LeJamon/go-xrpl/ledger/entry"
)

const (
	proposalOwnerCount      uint32 = 5
	batchProposalOwnerCount uint32 = 10
)

var signatureFields = [...]string{
	"TxnSignature",
	"Signers",
	"BatchSigners",
	"CounterpartySignature",
	"SponsorSignature",
}

var payloadNonSigningFields = [...]string{
	"TxnSignature",
	"Signers",
	"BatchSigners",
	"CounterpartySignature",
	"SponsorSignature",
	"Signature",
	"MasterSignature",
}

func proposalOwnerCountFor(fields map[string]any) uint32 {
	if typeName, ok := fields["TransactionType"].(string); ok && typeName == tx.TypeBatch.String() {
		return batchProposalOwnerCount
	}
	return proposalOwnerCount
}

func parseProposed(fields map[string]any) (tx.Transaction, error) {
	raw, err := json.Marshal(fields)
	if err == nil {
		return tx.ParseJSON(raw)
	}
	encoded, encodeErr := binarycodec.EncodeDecodedFields(fields)
	if encodeErr != nil {
		return nil, fmt.Errorf("encode proposed transaction: %w", encodeErr)
	}
	return tx.ParseFromBinary(encoded)
}

func validateProposed(fields map[string]any, rules *amendment.Rules) error {
	if len(fields) == 0 {
		return ter.Errorf(ter.TemMALFORMED, "ProposedTransaction is required")
	}
	typeName, ok := fields["TransactionType"].(string)
	proposedType, knownType := tx.TypeFromName(typeName)
	if !ok || !knownType {
		return ter.Errorf(ter.TemMALFORMED, "invalid proposed transaction type")
	}
	if err := tx.ValidateTemplateFields(proposedType, fields); err != nil {
		return ter.Errorf(ter.TemMALFORMED, "%s", err)
	}
	proposed, err := parseProposed(fields)
	if err != nil {
		return ter.Errorf(ter.TemMALFORMED, "invalid proposed transaction: %v", err)
	}
	for _, feature := range proposed.RequiredAmendments() {
		if rules != nil && !rules.Enabled(feature) {
			return ter.Errorf(ter.TemDISABLED, "proposed transaction amendment is disabled")
		}
	}
	if extra, ok := proposed.(tx.ExtraFeaturesChecker); ok {
		if err := extra.CheckExtraFeatures(rules); err != nil {
			return err
		}
	}
	if masker, ok := proposed.(tx.FlagsMasker); ok && proposed.GetCommon().GetFlags()&masker.GetFlagsMask(rules) != 0 {
		return ter.Errorf(ter.TemINVALID_FLAG, "invalid proposed transaction flags")
	}
	if proposed.GetCommon().GetFlags()&tx.TfInnerBatchTxn != 0 {
		if rules != nil && !rules.Enabled(amendment.FeatureBatchV1_1) {
			return ter.Errorf(ter.TemINVALID_FLAG, "inner batch flag is disabled")
		}
		return ter.Errorf(ter.TemINVALID_INNER_BATCH, "proposed transaction is marked as a batch inner transaction")
	}
	if delegate := proposed.GetCommon().Delegate; delegate != "" {
		if rules != nil && !rules.Enabled(amendment.FeaturePermissionDelegationV1_1) {
			return ter.Errorf(ter.TemDISABLED, "Delegate requires the PermissionDelegation amendment")
		}
		if delegate == proposed.GetCommon().Account {
			return ter.Errorf(ter.TemBAD_SIGNER, "Delegate cannot equal Account")
		}
		if !tx.IsTransactionDelegable(proposed.TxType()) && !tx.HasGranularPermissions(proposed.TxType()) {
			return ter.Errorf(ter.TemINVALID, "transaction type does not support delegation")
		}
	}
	if err := validateProposedTransactionType(proposed, rules); err != nil {
		return err
	}
	if batch, ok := proposed.(tx.BatchInnerPreflightRunner); ok {
		if err := batch.PreflightInnerTransactions(rules, func(inner tx.Transaction) ter.Result {
			if err := validateProposedTransaction(inner, rules); err != nil {
				if result, ok := ter.AsResultError(err); ok {
					return result.Code
				}
				return ter.TemINVALID_INNER_BATCH
			}
			return ter.TesSUCCESS
		}); err != nil {
			return err
		}
	}
	if reason := tx.TransactionLocalChecksFailureReason(proposed); reason != "" {
		return ter.Errorf(ter.TemMALFORMED, "%s", reason)
	}
	return nil
}

func validateProposedTransaction(transaction tx.Transaction, rules *amendment.Rules) error {
	for _, feature := range transaction.RequiredAmendments() {
		if rules != nil && !rules.Enabled(feature) {
			return ter.Errorf(ter.TemDISABLED, "proposed transaction amendment is disabled")
		}
	}
	if extra, ok := transaction.(tx.ExtraFeaturesChecker); ok {
		if err := extra.CheckExtraFeatures(rules); err != nil {
			return err
		}
	}
	if masker, ok := transaction.(tx.FlagsMasker); ok && transaction.GetCommon().GetFlags()&masker.GetFlagsMask(rules) != 0 {
		return ter.Errorf(ter.TemINVALID_FLAG, "invalid proposed transaction flags")
	}
	if transaction.GetCommon().GetFlags()&tx.TfInnerBatchTxn == 0 {
		return ter.Errorf(ter.TemINVALID_INNER_BATCH, "batch inner transaction is missing its flag")
	}
	if err := validateProposedTransactionType(transaction, rules); err != nil {
		return err
	}
	if reason := tx.TransactionLocalChecksFailureReason(transaction); reason != "" {
		return ter.Errorf(ter.TemMALFORMED, "%s", reason)
	}
	return nil
}

const proposedTransactionPreflightFlags = tx.TapDRY_RUN | tx.TapProposal

// validateProposedTransactionType follows the engine's type-preflight
// dispatch, but uses TapProposal so auxiliary signatures can be collected
// after the unsigned payload is stored. Batch owns its outer structural
// checks; its inner callback applies this dispatch recursively.
func validateProposedTransactionType(transaction tx.Transaction, rules *amendment.Rules) error {
	if err := validateProposedSigningKeys(transaction.GetCommon(), rules); err != nil {
		return err
	}

	var err error
	if batch, ok := transaction.(tx.BatchInnerPreflightRunner); ok {
		err = batch.ValidateBatchOuter()
	} else if preflight, ok := transaction.(tx.FlagsAwarePreflighter); ok {
		err = preflight.PreflightWithFlags(rules, proposedTransactionPreflightFlags)
	} else if preflight, ok := transaction.(tx.RulesAwarePreflighter); ok {
		err = preflight.PreflightWithRules(rules)
	} else if err = transaction.Validate(); err == nil {
		if preflight, ok := transaction.(tx.RulesPreflighter); ok {
			err = preflight.PreflightRules(rules)
		}
	}
	if err != nil {
		return err
	}
	return tx.CheckSimulateKeys(
		&transaction.GetCommon().SigningPubKey,
		transaction.GetCommon().TxnSignature,
		transaction.GetCommon().Signers,
		transaction.GetCommon().HasField("Signers"),
	)
}

func validateProposedSigningKeys(common *tx.Common, rules *amendment.Rules) error {
	if err := tx.CheckSigningPubKey(common.SigningPubKey); err != nil {
		return err
	}
	for _, signer := range common.Signers {
		if err := tx.CheckSigningPubKey(signer.Signer.SigningPubKey); err != nil {
			return err
		}
	}
	if common.CounterpartySignature != nil {
		if err := validateNestedSigningKeys(
			common.CounterpartySignature.SigningPubKey,
			common.CounterpartySignature.HasField("SigningPubKey"),
			common.CounterpartySignature.Signers,
			common.CounterpartySignature.HasField("Signers"),
			rules,
		); err != nil {
			return err
		}
	}
	if common.SponsorSignature != nil {
		if err := validateNestedSigningKeys(
			common.SponsorSignature.SigningPubKey,
			common.SponsorSignature.HasField("SigningPubKey"),
			common.SponsorSignature.Signers,
			common.SponsorSignature.HasField("Signers"),
			rules,
		); err != nil {
			return err
		}
	}
	return nil
}

func validateNestedSigningKeys(
	key string,
	keyPresent bool,
	signers []tx.SignerWrapper,
	signersPresent bool,
	rules *amendment.Rules,
) error {
	if rules != nil && rules.Enabled(amendment.FeatureFixCleanup3_5_0) &&
		keyPresent && signersPresent && key == "" {
		return ter.Errorf(ter.TemBAD_SIGNATURE, "inner signature has an empty SigningPubKey")
	}
	if err := tx.CheckSigningPubKey(key); err != nil {
		return err
	}
	for _, signer := range signers {
		if err := tx.CheckSigningPubKey(signer.Signer.SigningPubKey); err != nil {
			return err
		}
	}
	return nil
}

func hasSignatureField(fields map[string]any) bool {
	for _, field := range signatureFields {
		if _, present := fields[field]; present {
			return true
		}
	}
	return false
}

func hasEmptySigningPubKey(fields map[string]any) bool {
	value, present := fields["SigningPubKey"]
	return present && value == ""
}

func isValidProposalType(fields map[string]any) bool {
	typeName, ok := fields["TransactionType"].(string)
	if !ok {
		return false
	}
	txType, ok := tx.TypeFromName(typeName)
	if !ok || txType.IsPseudoTransaction() || txType == tx.TypeTransactionProposalCreate || txType == tx.TypeTransactionProposalCancel {
		return false
	}
	if flags, ok := uint32Value(fields["Flags"]); ok && flags&tx.TfInnerBatchTxn != 0 {
		return false
	}
	if txType != tx.TypeBatch {
		return true
	}
	raw, present := fields["RawTransactions"]
	if !present {
		return false
	}
	for _, item := range sliceValues(raw) {
		wrapper, ok := item.(map[string]any)
		if !ok || len(wrapper) != 1 {
			return false
		}
		for _, value := range wrapper {
			inner, ok := value.(map[string]any)
			if !ok || !isValidProposalInnerType(inner) {
				return false
			}
		}
	}
	return true
}

func isValidProposalInnerType(fields map[string]any) bool {
	typeName, ok := fields["TransactionType"].(string)
	if !ok {
		return false
	}
	txType, ok := tx.TypeFromName(typeName)
	if !ok || txType.IsPseudoTransaction() || txType == tx.TypeBatch || txType == tx.TypeTransactionProposalCreate || txType == tx.TypeTransactionProposalCancel {
		return false
	}
	if flags, ok := uint32Value(fields["Flags"]); ok && flags&tx.TfInnerBatchTxn != 0 {
		return false
	}
	return true
}

func sliceValues(value any) []any {
	if value == nil {
		return nil
	}
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil
	}
	result := make([]any, v.Len())
	for i := range result {
		result[i] = v.Index(i).Interface()
	}
	return result
}

func uint32Value(value any) (uint32, bool) {
	switch v := value.(type) {
	case uint8:
		return uint32(v), true
	case uint16:
		return uint32(v), true
	case uint32:
		return v, true
	case uint64:
		if v <= math.MaxUint32 {
			return uint32(v), true
		}
	case int:
		if v >= 0 && uint64(v) <= math.MaxUint32 {
			return uint32(v), true
		}
	case int64:
		if v >= 0 && uint64(v) <= math.MaxUint32 {
			return uint32(v), true
		}
	case float64:
		if v >= 0 && v <= math.MaxUint32 && math.Trunc(v) == v {
			return uint32(v), true
		}
	case json.Number:
		parsed, err := strconv.ParseUint(string(v), 10, 32)
		return uint32(parsed), err == nil
	case string:
		parsed, err := strconv.ParseUint(v, 10, 32)
		return uint32(parsed), err == nil
	}
	return 0, false
}

func accountValue(fields map[string]any, field string) ([20]byte, error) {
	value, ok := fields[field].(string)
	if !ok || value == "" {
		return [20]byte{}, fmt.Errorf("%s is missing", field)
	}
	return state.DecodeAccountID(value)
}

func ticketValue(fields map[string]any) (uint32, error) {
	value, ok := fields["TicketSequence"]
	if !ok {
		return 0, fmt.Errorf("TicketSequence is missing")
	}
	sequence, ok := uint32Value(value)
	if !ok {
		return 0, fmt.Errorf("TicketSequence is invalid")
	}
	return sequence, nil
}

func sequenceValue(fields map[string]any) (uint32, bool) {
	value, ok := fields["Sequence"]
	if !ok {
		return 0, false
	}
	sequence, ok := uint32Value(value)
	return sequence, ok
}

func proposedLastLedgerSequence(fields map[string]any) (uint32, bool) {
	value, ok := fields["LastLedgerSequence"]
	if !ok {
		return 0, false
	}
	sequence, ok := uint32Value(value)
	return sequence, ok
}

func readProposal(view tx.ReadOnlyLedgerView, key keylet.Keylet) (*ledgerfields.TransactionProposal, error) {
	data, err := view.Read(key)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	proposal := new(ledgerfields.TransactionProposal)
	if err := proposal.Decode(data); err != nil {
		return nil, err
	}
	return proposal, nil
}

// DeleteProposal removes a proposal from its owner's directory, releases its
// owner reserve, and erases the ledger entry.
func DeleteProposal(view tx.LedgerView, key keylet.Keylet) ter.Result {
	proposal, err := readProposal(view, key)
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	if proposal == nil || proposal.Type() != ledgerfields.TypeTransactionProposal {
		return ter.TefBAD_LEDGER
	}
	owner, err := proposal.GetOwner()
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	ownerNode, err := proposal.GetOwnerNode()
	if err != nil {
		return ter.TefBAD_LEDGER
	}
	removed, err := state.DirRemove(view, keylet.OwnerDir(owner), ownerNode, key.Key, true)
	if err != nil || removed == nil || !removed.Success {
		return ter.TefBAD_LEDGER
	}
	sponsor := ""
	if proposal.HasSponsor() {
		sponsorID, sponsorErr := proposal.GetSponsor()
		if sponsorErr != nil {
			return ter.TefBAD_LEDGER
		}
		sponsor, sponsorErr = state.EncodeAccountID(sponsorID)
		if sponsorErr != nil {
			return ter.TefBAD_LEDGER
		}
	}
	if err := tx.DecreaseOwnerCountOnView(view, owner, sponsor, proposalOwnerCountFor(proposal.ProposedTransaction)); err != nil {
		return ter.TefBAD_LEDGER
	}
	if err := view.Erase(key); err != nil {
		return ter.TefBAD_LEDGER
	}
	return ter.TesSUCCESS
}

func targetAuthorized(view tx.ReadOnlyLedgerView, rules *amendment.Rules, target, proposer [20]byte, proposed tx.Transaction, proposedFields map[string]any) (bool, ter.Result) {
	if target == proposer {
		return true, ter.TesSUCCESS
	}
	authorized, err := authorizedBySignerList(view, target, proposer)
	if err != nil {
		return false, ter.TefBAD_LEDGER
	}
	if authorized {
		return true, ter.TesSUCCESS
	}
	delegate, ok := proposedFields["Delegate"].(string)
	if !ok || delegate == "" {
		return false, ter.TecNO_PERMISSION
	}
	delegateID, err := state.DecodeAccountID(delegate)
	if err != nil {
		return false, ter.TecNO_PERMISSION
	}
	delegateData, err := view.Read(keylet.Delegate(target, delegateID))
	if err != nil {
		return false, ter.TefINTERNAL
	}
	if delegateData == nil {
		return false, ter.TecNO_PERMISSION
	}
	grant, err := state.ParseDelegate(delegateData)
	if err != nil || (!grant.HasTxPermission(uint32(proposed.TxType())) && len(tx.GranularPermissionsFor(proposed.TxType(), grant.Permissions)) == 0) {
		return false, ter.TecNO_PERMISSION
	}
	if !grant.HasTxPermission(uint32(proposed.TxType())) {
		held := tx.GranularPermissionsFor(proposed.TxType(), grant.Permissions)
		if !tx.CheckGranularPermissionTemplate(proposed, held) {
			return false, ter.TecNO_PERMISSION
		}
		if checker, ok := proposed.(tx.DelegatePermissionChecker); !ok || checker.CheckDelegatePermission(tx.DelegatePermissionContext{
			View:        view,
			Rules:       rules,
			Permissions: held,
		}) != ter.TesSUCCESS {
			return false, ter.TecNO_PERMISSION
		}
	}
	authorized, err = authorizedBySignerList(view, delegateID, proposer)
	if err != nil {
		return false, ter.TefBAD_LEDGER
	}
	if authorized {
		return true, ter.TesSUCCESS
	}
	return false, ter.TecNO_PERMISSION
}

func authorizedBySignerList(view tx.ReadOnlyLedgerView, account, candidate [20]byte) (bool, error) {
	if account == candidate {
		return true, nil
	}
	data, err := view.Read(keylet.SignerList(account))
	if err != nil {
		return false, err
	}
	if data == nil {
		return false, nil
	}
	list, err := state.ParseSignerList(data)
	if err != nil {
		return false, err
	}
	for _, signer := range list.SignerEntries {
		id, err := state.DecodeAccountID(signer.Account)
		if err == nil && id == candidate {
			return true, nil
		}
	}
	return false, nil
}

// PayloadMatches compares the unsigned signing payload of a proposal with a
// ticketed transaction. Signature containers are not part of that payload;
// SigningPubKey is mutable while a proposal is being completed.
func PayloadMatches(proposed map[string]any, transaction tx.Transaction) bool {
	current, err := transaction.Flatten()
	if err != nil {
		return false
	}
	// Sequence=0 and an empty SigningPubKey are required on the wire for a
	// ticketed transaction even when callers left those zero-valued fields out
	// of the in-memory transaction. Compare the same canonical field set that
	// signing and hashing use.
	tx.PopulateRequiredWireFields(current, transaction.GetCommon())
	left := cloneMap(proposed)
	right := cloneMap(current)
	for _, field := range payloadNonSigningFields {
		delete(left, field)
		delete(right, field)
	}
	left["SigningPubKey"] = ""
	right["SigningPubKey"] = ""
	leftBytes, leftErr := binarycodec.EncodeDecodedFields(left)
	rightBytes, rightErr := binarycodec.EncodeDecodedFields(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftBytes, rightBytes)
}

// CanConsumeTicket reports whether a ticketed transaction is the payload
// reserved by a live proposal, if one exists for the source account/ticket.
func CanConsumeTicket(view tx.ReadOnlyLedgerView, transaction tx.Transaction) bool {
	common := transaction.GetCommon()
	if common.TicketSequence == nil {
		return true
	}
	account, err := state.DecodeAccountID(common.Account)
	if err != nil {
		return false
	}
	proposal, err := readProposal(view, keylet.TransactionProposal(account, *common.TicketSequence))
	if err != nil || proposal == nil {
		return err == nil
	}
	return PayloadMatches(proposal.ProposedTransaction, transaction)
}

func ProposalTicketKey(proposal *ledgerfields.TransactionProposal) (keylet.Keylet, error) {
	target, err := accountValue(proposal.ProposedTransaction, "Account")
	if err != nil {
		return keylet.Keylet{}, err
	}
	ticket, err := ticketValue(proposal.ProposedTransaction)
	if err != nil {
		return keylet.Keylet{}, err
	}
	return keylet.Ticket(target, ticket), nil
}

func cloneMap(fields map[string]any) map[string]any {
	clone, ok := cloneValue(fields).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return clone
}

func cloneValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		clone := make(map[string]any, len(v))
		for key, child := range v {
			clone[key] = cloneValue(child)
		}
		return clone
	case []any:
		clone := make([]any, len(v))
		for i, child := range v {
			clone[i] = cloneValue(child)
		}
		return clone
	case []map[string]any:
		clone := make([]map[string]any, len(v))
		for i, child := range v {
			clone[i] = cloneMap(child)
		}
		return clone
	default:
		return value
	}
}

// signerAccountsCanonical is shared by the invariant checker. It returns the
// signer account IDs in wire order and rejects malformed wrappers or ordering.
func signerAccountsCanonical(value any, wrapperName string, limit int) (bool, [][20]byte) {
	values := sliceValues(value)
	if len(values) > limit {
		return false, nil
	}
	accounts := make([][20]byte, 0, len(values))
	for _, value := range values {
		wrapper, ok := value.(map[string]any)
		if !ok || len(wrapper) != 1 {
			return false, nil
		}
		inner, ok := wrapper[wrapperName].(map[string]any)
		if !ok {
			return false, nil
		}
		account, ok := inner["Account"].(string)
		if !ok {
			return false, nil
		}
		id, err := state.DecodeAccountID(account)
		if err != nil {
			return false, nil
		}
		accounts = append(accounts, id)
	}
	for i := 1; i < len(accounts); i++ {
		if bytes.Compare(accounts[i-1][:], accounts[i][:]) >= 0 {
			return false, nil
		}
	}
	return true, accounts
}

func validSignerArrays(fields map[string]any) bool {
	if signers, ok := fields["Signers"]; ok {
		if valid, _ := signerAccountsCanonical(signers, "Signer", 32); !valid {
			return false
		}
	}
	for _, field := range []string{"CounterpartySignature", "SponsorSignature"} {
		if value, ok := fields[field]; ok {
			object, ok := value.(map[string]any)
			if !ok {
				return false
			}
			if nested, ok := object["Signers"]; ok {
				if valid, _ := signerAccountsCanonical(nested, "Signer", 32); !valid {
					return false
				}
			}
		}
	}
	if batch, ok := fields["BatchSigners"]; ok {
		values := sliceValues(batch)
		if len(values) > tx.MaxBatchSigners {
			return false
		}
		accounts := make([][20]byte, 0, len(values))
		for _, value := range values {
			wrapper, ok := value.(map[string]any)
			if !ok || len(wrapper) != 1 {
				return false
			}
			inner, ok := wrapper["BatchSigner"].(map[string]any)
			if !ok {
				return false
			}
			account, ok := inner["Account"].(string)
			if !ok {
				return false
			}
			id, err := state.DecodeAccountID(account)
			if err != nil {
				return false
			}
			accounts = append(accounts, id)
			if nested, ok := inner["Signers"]; ok {
				if valid, _ := signerAccountsCanonical(nested, "Signer", 32); !valid {
					return false
				}
			}
		}
		for i := 1; i < len(accounts); i++ {
			if bytes.Compare(accounts[i-1][:], accounts[i][:]) >= 0 {
				return false
			}
		}
	}
	return true
}

// ValidSignerArrays checks the canonical ordering and shape of all signer
// arrays carried by a stored proposal payload.
func ValidSignerArrays(fields map[string]any) bool { return validSignerArrays(fields) }
