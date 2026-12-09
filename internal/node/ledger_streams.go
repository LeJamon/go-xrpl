package node

import (
	"encoding/hex"
	"strings"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
)

type ledgerInfoService interface {
	GetValidatedLedger() *ledger.Ledger
	GetServerInfo() query.ServerInfo
}

type ledgerInfoAdapter struct {
	ledgerService ledgerInfoService
}

func (a *ledgerInfoAdapter) GetCurrentLedgerInfo() *types.LedgerSubscribeInfo {
	if a.ledgerService == nil {
		return nil
	}

	serverInfo := a.ledgerService.GetServerInfo()
	validatedLedger := a.ledgerService.GetValidatedLedger()
	validatedLedgers := ""
	validatedLedgersPresent := serverPublishesValidatedRange(serverInfo.ServerState) && !serverInfo.NeedsNetworkLedger
	if validatedLedgersPresent {
		validatedLedgers = serverInfo.CompleteLedgers
	}
	if validatedLedger == nil {
		return &types.LedgerSubscribeInfo{
			ValidatedLedgers:        validatedLedgers,
			ValidatedLedgersPresent: validatedLedgersPresent,
			NetworkID:               serverInfo.NetworkID,
		}
	}

	baseFee, reserveBase, reserveInc := service.FeesFromLedger(validatedLedger)

	ledgerTime := protocol.ToRippleTime(validatedLedger.CloseTime())

	hash := validatedLedger.Hash()
	xrpFeesEnabled := validatedLedger.Rules() != nil && validatedLedger.Rules().XRPFeesEnabled()

	return &types.LedgerSubscribeInfo{
		SmartEscrowFields:       types.LedgerSmartEscrowFields(validatedLedger.SmartEscrowFees()),
		LedgerAvailable:         true,
		LedgerIndex:             validatedLedger.Sequence(),
		LedgerHash:              upperHex(hash[:]),
		LedgerTime:              ledgerTime,
		FeeBase:                 jsonClippedXRPAmount(int64(baseFee)),
		FeeRef:                  deprecatedFeeReferenceUnits,
		ReserveBase:             jsonClippedXRPAmount(int64(reserveBase)),
		ReserveInc:              jsonClippedXRPAmount(int64(reserveInc)),
		ValidatedLedgers:        validatedLedgers,
		ValidatedLedgersPresent: validatedLedgersPresent,
		NetworkID:               serverInfo.NetworkID,
		XRPFeesEnabled:          xrpFeesEnabled,
	}
}

const deprecatedFeeReferenceUnits uint64 = 10

func serverPublishesValidatedRange(state string) bool {
	switch state {
	case "syncing", "tracking", "full", "proposing", "validating":
		return true
	default:
		return false
	}
}

func buildLedgerCloseEvent(event *service.LedgerAcceptedEvent, serverInfo query.ServerInfo) *rpc.LedgerCloseEvent {
	if event == nil || event.LedgerInfo == nil || event.Ledger == nil {
		return nil
	}
	baseFee, reserveBase, reserveInc := service.FeesFromLedger(event.Ledger)
	var feeRef *uint64
	if rules := event.Ledger.Rules(); rules == nil || !rules.XRPFeesEnabled() {
		value := deprecatedFeeReferenceUnits
		feeRef = &value
	}
	validatedLedgers := ""
	validatedLedgersPresent := serverPublishesValidatedRange(serverInfo.ServerState)
	if validatedLedgersPresent {
		validatedLedgers = serverInfo.CompleteLedgers
	}
	return &rpc.LedgerCloseEvent{
		SmartEscrowFields:       types.LedgerSmartEscrowFields(event.Ledger.SmartEscrowFees()),
		Type:                    "ledgerClosed",
		LedgerIndex:             event.LedgerInfo.Sequence,
		LedgerHash:              upperHex(event.LedgerInfo.Hash[:]),
		LedgerTime:              protocol.ToRippleTime(event.LedgerInfo.CloseTime),
		FeeBase:                 jsonClippedXRPAmount(int64(baseFee)),
		FeeRef:                  feeRef,
		NetworkID:               serverInfo.NetworkID,
		ReserveBase:             jsonClippedXRPAmount(int64(reserveBase)),
		ReserveInc:              jsonClippedXRPAmount(int64(reserveInc)),
		TxnCount:                len(event.TransactionResults),
		ValidatedLedgers:        validatedLedgers,
		ValidatedLedgersPresent: validatedLedgersPresent,
	}
}

func upperHex(b []byte) string {
	return strings.ToUpper(hex.EncodeToString(b))
}

func jsonClippedXRPAmount(value int64) int32 {
	return drops.XRPAmount(value).JSONClipped()
}

type acceptedLedgerView struct {
	info service.LedgerInfo
}

func newAcceptedLedgerView(info service.LedgerInfo) *acceptedLedgerView {
	return &acceptedLedgerView{info: info}
}

func (a *acceptedLedgerView) Sequence() uint32 {
	return a.info.Sequence
}

func (a *acceptedLedgerView) Hash() [32]byte {
	return a.info.Hash
}

func (a *acceptedLedgerView) CloseTime() int64 {
	return protocol.RippleSeconds(a.info.CloseTime)
}

func (a *acceptedLedgerView) IsValidated() bool {
	return a.info.Validated
}
