// Package feevote decides whether to inject a SetFee pseudo-tx into the
// consensus tx set at a flag-ledger boundary, tallying trusted validators'
// fee votes from the prior voting ledger.
package feevote

import (
	"fmt"
	"math"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus/common"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
)

// referenceFeeUnitsDeprecated is the legacy sfReferenceFeeUnits stamped on
// every pre-XRPFees SetFee (== 10).
const referenceFeeUnitsDeprecated uint32 = 10

// Stance is the three vote-able fee parameters (in drops), shared by
// "current" and "target". Pre-XRPFees ReserveBase/ReserveIncrement are
// uint32; values above UINT32_MAX fall back to current at emission.
type Stance struct {
	SmartEscrow      *drops.SmartEscrowFees
	BaseFee          drops.XRPAmount
	ReserveBase      drops.XRPAmount
	ReserveIncrement drops.XRPAmount
}

// Vote is one trusted validator's per-field fee preference. A nil or illegal
// amount is a vote for the current value.
type Vote struct {
	SmartEscrow      drops.SmartEscrowVotes
	BaseFee          *drops.XRPAmount
	ReserveBase      *drops.XRPAmount
	ReserveIncrement *drops.XRPAmount
}

// votableValue is the per-field tallying state.
type votableValue struct {
	current drops.XRPAmount
	target  drops.XRPAmount
	votes   map[drops.XRPAmount]int
}

func newVotableValue(current, target drops.XRPAmount) *votableValue {
	return &votableValue{
		current: current,
		target:  target,
		votes:   map[drops.XRPAmount]int{target: 1},
	}
}

func (v *votableValue) addVote(value drops.XRPAmount) {
	v.votes[value]++
}

func (v *votableValue) noVote() {
	v.addVote(v.current)
}

// getVotes returns the most-voted value within [min,max](current,target)
// (out-of-window votes are ignored; ties pick the lowest value) and whether
// it differs from current.
func (v *votableValue) getVotes() (drops.XRPAmount, bool) {
	lo, hi := min(v.current, v.target), max(v.current, v.target)
	chosen := v.current
	weight := 0
	for value, count := range v.votes {
		if value >= lo && value <= hi && (count > weight || count == weight && value < chosen) {
			chosen, weight = value, count
		}
	}
	return chosen, chosen != v.current
}

// DoVoting tallies trusted validators' fee votes and returns a SetFee
// pseudo-tx blob if any of the three settings would change, else nil.
// Stateless: a pure function of its per-round inputs. upcomingSeq is the
// tx sequence (parent + 1); the local validator's stance is implicit in
// target (getVotes seeds +1 for it). xrpFeesEnabled selects the wire
// format (same algorithm, different SetFee fields).
func DoVoting(
	upcomingSeq uint32,
	current, target Stance,
	votes []Vote,
	xrpFeesEnabled bool,
) ([]byte, error) {
	baseFee := newVotableValue(current.BaseFee, target.BaseFee)
	reserveBase := newVotableValue(current.ReserveBase, target.ReserveBase)
	reserveIncrement := newVotableValue(current.ReserveIncrement, target.ReserveIncrement)

	for _, v := range votes {
		applyVote(baseFee, v.BaseFee)
		applyVote(reserveBase, v.ReserveBase)
		applyVote(reserveIncrement, v.ReserveIncrement)
	}

	chosenBase, baseChanged := baseFee.getVotes()
	chosenReserveBase, reserveBaseChanged := reserveBase.getVotes()
	chosenReserveIncrement, reserveIncrementChanged := reserveIncrement.getVotes()

	var smart *drops.SmartEscrowFees
	smartChanged := false
	if current.SmartEscrow != nil && target.SmartEscrow != nil {
		s := *current.SmartEscrow
		desired := target.SmartEscrow
		s.GasLimit = tallyUint32(s.GasLimit, desired.GasLimit, 0, drops.MaxGasLimit, votes, func(v Vote) *uint32 { return v.SmartEscrow.GasLimit })
		s.BytecodeSizeLimit = tallyUint32(s.BytecodeSizeLimit, desired.BytecodeSizeLimit, 0, drops.MaxBytecodeSizeLimit, votes, func(v Vote) *uint32 { return v.SmartEscrow.BytecodeSizeLimit })
		s.GasPrice = tallyUint32(s.GasPrice, desired.GasPrice, 1, math.MaxUint32, votes, func(v Vote) *uint32 { return v.SmartEscrow.GasPrice })
		smart, smartChanged = &s, s != *current.SmartEscrow
	}
	if !baseChanged && !reserveBaseChanged && !reserveIncrementChanged && !smartChanged {
		return nil, nil
	}

	chosen := Stance{
		SmartEscrow:      smart,
		BaseFee:          chosenBase,
		ReserveBase:      chosenReserveBase,
		ReserveIncrement: chosenReserveIncrement,
	}
	return buildSetFeeTx(upcomingSeq, current, chosen, xrpFeesEnabled)
}

func tallyUint32(current, target, lower, upper uint32, votes []Vote, field func(Vote) *uint32) uint32 {
	if target < lower || target > upper {
		target = current
	}
	tally := newVotableValue(drops.XRPAmount(current), drops.XRPAmount(target))
	for _, v := range votes {
		value := field(v)
		if value == nil || *value < lower || *value > upper {
			tally.noVote()
		} else {
			tally.addVote(drops.XRPAmount(*value))
		}
	}
	chosen, _ := tally.getVotes()
	return uint32(chosen)
}

// applyVote routes a field vote into the tally; missing or overflow values
// count as a vote for current (noVote) so one bad field doesn't poison the rest.
func applyVote(v *votableValue, field *drops.XRPAmount) {
	if field == nil || *field < -drops.MaxDrops || *field > drops.MaxDrops {
		v.noVote()
		return
	}
	v.addVote(*field)
}

// buildSetFeeTx serializes a SetFee pseudo-tx; the field set differs
// between pre- and post-XRPFees wire formats.
func buildSetFeeTx(seq uint32, current, chosen Stance, xrpFeesEnabled bool) ([]byte, error) {
	baseFee := chosen.BaseFee
	var reserveBase, reserveIncrement uint32
	if !xrpFeesEnabled {
		if baseFee < 0 {
			baseFee = current.BaseFee
			if baseFee < 0 {
				return nil, fmt.Errorf("current base fee %d is negative", baseFee)
			}
		}
		var err error
		reserveBase, err = narrowToUint32(chosen.ReserveBase, current.ReserveBase)
		if err != nil {
			return nil, fmt.Errorf("reserve base: %w", err)
		}
		reserveIncrement, err = narrowToUint32(chosen.ReserveIncrement, current.ReserveIncrement)
		if err != nil {
			return nil, fmt.Errorf("reserve increment: %w", err)
		}
	}

	return common.BuildPseudoTx(tx.TypeFee, func(base tx.BaseTx) tx.Transaction {
		stx := &pseudo.SetFee{
			BaseTx:         base,
			LedgerSequence: &seq,
		}

		if s := chosen.SmartEscrow; s != nil {
			stx.GasLimit, stx.BytecodeSizeLimit, stx.GasPrice = &s.GasLimit, &s.BytecodeSizeLimit, &s.GasPrice
		}
		if xrpFeesEnabled {
			stx.BaseFeeDrops = chosen.BaseFee.String()
			stx.ReserveBaseDrops = chosen.ReserveBase.String()
			stx.ReserveIncrementDrops = chosen.ReserveIncrement.String()
		} else {
			stx.BaseFee = fmt.Sprintf("%X", uint64(baseFee))
			stx.ReserveBase = &reserveBase
			stx.ReserveIncrement = &reserveIncrement
			ref := referenceFeeUnitsDeprecated
			stx.ReferenceFeeUnits = &ref
		}

		return stx
	})
}

// narrowToUint32 returns chosen as uint32, or fallback if chosen does not fit.
func narrowToUint32(chosen, fallback drops.XRPAmount) (uint32, error) {
	if chosen >= 0 && chosen <= math.MaxUint32 {
		return uint32(chosen), nil
	}
	if fallback < 0 || fallback > math.MaxUint32 {
		return 0, fmt.Errorf("current value %d exceeds uint32", fallback)
	}
	return uint32(fallback), nil
}
