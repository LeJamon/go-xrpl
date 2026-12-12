package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
)

func extractBookPairsFromMetadata(metaJSON []byte) []types.OrderBookSpec {
	var metadata map[string]any
	if err := json.Unmarshal(metaJSON, &metadata); err != nil {
		return nil
	}
	return extractBookPairsFromMetadataMap(metadata)
}

func extractBookPairsFromMetadataMap(metadata map[string]any) []types.OrderBookSpec {
	seen := make(map[string]struct{})
	var out []types.OrderBookSpec
	nodes, _ := metadata["AffectedNodes"].([]any)
	for _, rawNode := range nodes {
		node, _ := rawNode.(map[string]any)
		var raw map[string]any
		var fieldName string
		switch {
		case node["ModifiedNode"] != nil:
			raw, _ = node["ModifiedNode"].(map[string]any)
			fieldName = "PreviousFields"
		case node["CreatedNode"] != nil:
			raw, _ = node["CreatedNode"].(map[string]any)
			fieldName = "NewFields"
		case node["DeletedNode"] != nil:
			raw, _ = node["DeletedNode"].(map[string]any)
			fieldName = "FinalFields"
		default:
			continue
		}
		if raw == nil || raw["LedgerEntryType"] != "Offer" {
			continue
		}
		fields, _ := raw[fieldName].(map[string]any)
		if fields == nil {
			continue
		}
		gets := currencySpecFromAmount(fields["TakerGets"])
		pays := currencySpecFromAmount(fields["TakerPays"])
		if !validBookCurrencySpec(gets) || !validBookCurrencySpec(pays) {
			continue
		}
		domain, _ := fields["DomainID"].(string)
		book := types.OrderBookSpec{TakerPays: gets, TakerGets: pays, Domain: domain}
		key := gets.Currency + "\x00" + gets.Issuer + "\x00" + strings.ToUpper(gets.MPTIssuanceID) + "\x00" +
			pays.Currency + "\x00" + pays.Issuer + "\x00" + strings.ToUpper(pays.MPTIssuanceID) + "\x00" + strings.ToUpper(domain)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, book)
	}
	return out
}

func currencySpecFromAmount(raw any) types.CurrencySpec {
	switch v := raw.(type) {
	case string:
		return types.CurrencySpec{Currency: "XRP"}
	case map[string]any:
		currency, _ := v["currency"].(string)
		issuer, _ := v["issuer"].(string)
		mptIssuanceID, _ := v["mpt_issuance_id"].(string)
		return types.CurrencySpec{Currency: currency, Issuer: issuer, MPTIssuanceID: mptIssuanceID}
	default:
		return types.CurrencySpec{}
	}
}

func validBookCurrencySpec(spec types.CurrencySpec) bool {
	return spec.Currency != "" || spec.MPTIssuanceID != ""
}

func buildProposedTxEvent(ev service.SubmittedTxEvent) *rpc.ProposedTransactionEvent {
	txJSON := json.RawMessage("{}")
	if len(ev.RawBlob) > 0 {
		if decoded, err := binarycodec.DecodeBytesAllowOverCap(ev.RawBlob); err == nil {
			if ev.OwnerFunds != "" {
				decoded["owner_funds"] = ev.OwnerFunds
			}
			if encoded, err := json.Marshal(decoded); err == nil {
				txJSON = encoded
			}
		}
	}
	return rpc.NewProposedTransactionEvent(
		txJSON,
		ev.Result.Name,
		ev.Result.Code,
		ev.Result.Message,
		ev.CurrentLedger,
		protocol.UpperHex(ev.TxHash[:]),
	)
}

type acceptedTransactionProjection struct {
	transaction      map[string]any
	metadata         map[string]any
	result           ter.Result
	transactionIndex uint32
	affectedAccounts []string
}

type acceptedPublication struct {
	projection   *acceptedTransactionProjection
	event        *rpc.TransactionEvent
	engineResult ter.Result
}

func projectAcceptedTransaction(
	accepted *service.AcceptedTransaction,
	ctx handlers.SyntheticMetadataContext,
) (*acceptedTransactionProjection, error) {
	snapshot, err := accepted.Projection()
	if err != nil {
		return nil, err
	}
	transaction := snapshot.Transaction
	metadata := snapshot.Metadata
	if transaction == nil || metadata == nil {
		return nil, errors.New("accepted transaction projection is incomplete")
	}
	handlers.InjectSyntheticFields(transaction, metadata, ctx)
	return &acceptedTransactionProjection{
		transaction:      transaction,
		metadata:         metadata,
		result:           snapshot.Result,
		transactionIndex: snapshot.TransactionIndex,
		affectedAccounts: snapshot.AffectedAccounts,
	}, nil
}

func projectTransactionResult(
	txResult service.TransactionResultEvent,
	ctx handlers.SyntheticMetadataContext,
) (*acceptedTransactionProjection, error) {
	accepted := txResult.Accepted
	if accepted == nil {
		accepted = service.ParseAcceptedTransaction(txResult.TxData)
	}
	return projectAcceptedTransaction(accepted, ctx)
}

func prepareAcceptedPublications(
	event *service.LedgerAcceptedEvent,
	defaultNetworkID uint32,
) ([]acceptedPublication, []handlers.BookChangesTransaction, error) {
	if event == nil || event.LedgerInfo == nil {
		return nil, nil, nil
	}
	publications := make([]acceptedPublication, 0, len(event.TransactionResults))
	bookTransactions := make([]handlers.BookChangesTransaction, 0, len(event.TransactionResults))
	for _, txResult := range event.TransactionResults {
		projection, err := projectTransactionResult(txResult, handlers.SyntheticMetadataContext{
			LedgerSequence: txResult.LedgerIndex,
			CloseTime:      rippleEpochSeconds(event.LedgerInfo.CloseTime),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("project accepted transaction %s: %w", protocol.UpperHex(txResult.TxHash[:]), err)
		}
		txEvent, engineResult, err := buildProjectedValidatedTransactionEvent(txResult, projection, event, defaultNetworkID)
		if err != nil {
			return nil, nil, fmt.Errorf("build accepted transaction %s: %w", protocol.UpperHex(txResult.TxHash[:]), err)
		}
		bookTransactions = append(bookTransactions, handlers.BookChangesTransaction{
			TxHash:      txResult.TxHash,
			Transaction: projection.transaction,
			Metadata:    projection.metadata,
		})
		publications = append(publications, acceptedPublication{
			projection:   projection,
			event:        txEvent,
			engineResult: engineResult,
		})
	}
	// Book changes follow the ledger's transaction tree order. Transaction notifications follow execution order.
	slices.SortFunc(bookTransactions, func(a, b handlers.BookChangesTransaction) int {
		return bytes.Compare(a.TxHash[:], b.TxHash[:])
	})
	return publications, bookTransactions, nil
}

func acceptedOrderBookPairs(publication acceptedPublication) []types.OrderBookSpec {
	if publication.engineResult != ter.TesSUCCESS || publication.projection == nil {
		return nil
	}
	return extractBookPairsFromMetadataMap(publication.projection.metadata)
}

func buildValidatedTransactionEvent(
	txResult service.TransactionResultEvent,
	event *service.LedgerAcceptedEvent,
	defaultNetworkID uint32,
) (*rpc.TransactionEvent, ter.Result, error) {
	projection, err := projectTransactionResult(txResult, handlers.SyntheticMetadataContext{
		LedgerSequence: txResult.LedgerIndex,
		CloseTime:      rippleEpochSeconds(event.LedgerInfo.CloseTime),
	})
	if err != nil {
		return nil, ter.TemMALFORMED, err
	}
	return buildProjectedValidatedTransactionEvent(txResult, projection, event, defaultNetworkID)
}

func buildProjectedValidatedTransactionEvent(
	txResult service.TransactionResultEvent,
	projection *acceptedTransactionProjection,
	event *service.LedgerAcceptedEvent,
	defaultNetworkID uint32,
) (*rpc.TransactionEvent, ter.Result, error) {
	info := event.LedgerInfo
	closeTime := rippleEpochSeconds(info.CloseTime)
	engineResult := projection.result
	metaJSON, err := json.Marshal(projection.metadata)
	if err != nil {
		return nil, ter.TemMALFORMED, fmt.Errorf("marshal accepted metadata: %w", err)
	}
	txFields := maps.Clone(projection.transaction)

	streamEvent := &rpc.TransactionEvent{
		Type:                "transaction",
		EngineResult:        engineResult.String(),
		EngineResultCode:    int(engineResult),
		EngineResultMessage: engineResult.Message(),
		LedgerIndex:         txResult.LedgerIndex,
		LedgerHash:          protocol.UpperHex(info.Hash[:]),
		Meta:                metaJSON,
		Hash:                protocol.UpperHex(txResult.TxHash[:]),
		Validated:           txResult.Validated,
		Status:              "closed",
	}
	if !txResult.Validated {
		txJSON, err := json.Marshal(txFields)
		if err != nil {
			return nil, ter.TemMALFORMED, fmt.Errorf("marshal accepted transaction: %w", err)
		}
		streamEvent.Transaction = txJSON
		return streamEvent, engineResult, nil
	}

	if !info.CloseTime.IsZero() {
		streamEvent.CloseTimeISO = info.CloseTime.UTC().Format(time.RFC3339)
	}

	if closeTime >= 0 && closeTime <= int64(^uint32(0)) {
		txFields["date"] = uint32(closeTime)
	}
	if event.Ledger != nil {
		applicable, needsReserves := handlers.TransactionOwnerFundsRequirements(txFields)
		fees := drops.Fees{}
		if applicable && needsReserves {
			fees, err = service.FeesFromLedgerStrict(context.Background(), event.Ledger)
			if err != nil {
				return nil, ter.TemMALFORMED, fmt.Errorf("read accepted ledger fees: %w", err)
			}
		}
		if applicable {
			funds, ok, fundsErr := handlers.TransactionOwnerFunds(txFields, event.Ledger, fees.Reserve, fees.Increment)
			if fundsErr != nil {
				return nil, ter.TemMALFORMED, fmt.Errorf("compute accepted transaction owner funds: %w", fundsErr)
			}
			if ok {
				txFields["owner_funds"] = funds
			}
		}
	}
	encoded, err := json.Marshal(txFields)
	if err != nil {
		return nil, ter.TemMALFORMED, fmt.Errorf("marshal projected transaction: %w", err)
	}
	streamEvent.Transaction = encoded

	networkID := defaultNetworkID
	if raw, exists := txFields["NetworkID"]; exists {
		if override, valid := uint32JSONValue(raw); valid {
			networkID = override
		}
	}
	if ctid, ok := handlers.EncodeCTID(txResult.LedgerIndex, projection.transactionIndex, networkID); ok {
		streamEvent.CTID = ctid
	}
	return streamEvent, engineResult, nil
}

func rippleEpochSeconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	seconds := t.Unix() - protocol.RippleEpochUnix
	if seconds < 0 {
		return 0
	}
	return seconds
}

func uint32JSONValue(value any) (uint32, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return 0, false
	}
	var parsed uint32
	if err := json.Unmarshal(encoded, &parsed); err != nil {
		return 0, false
	}
	return parsed, true
}
