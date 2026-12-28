package engine

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestSetFeeAmountGates(t *testing.T) {
	legacy := amendment.NewRules(nil)
	modern := amendment.NewRules([][32]byte{amendment.FeatureXRPFees})
	gas := amendment.NewRules([][32]byte{amendment.FeatureXRPFees, amendment.FeatureSmartEscrow})
	closed := &Engine{}
	open := &Engine{config: tx.EngineConfig{ViewOpen: true}}
	fields := map[string]any{
		"TransactionType": "SetFee", "Account": protocol.ZeroAccount, "Sequence": uint32(0),
		"Fee": "0", "SigningPubKey": "", "BaseFee": "A", "ReferenceFeeUnits": uint32(10),
		"ReserveBase": uint32(1), "ReserveIncrement": uint32(2),
	}
	parse := func() tx.Transaction {
		t.Helper()
		blob, err := binarycodec.EncodeBytes(fields)
		require.NoError(t, err)
		transaction, err := tx.ParseFromBinary(blob)
		require.NoError(t, err)
		return transaction
	}
	check := func(rules *amendment.Rules, want ter.Result) {
		t.Helper()
		transaction := parse()
		require.Equal(t, ter.TesSUCCESS, closed.pseudoPreflight(transaction, rules))
		require.Equal(t, ter.TemINVALID, open.pseudoPreclaim(transaction, rules))
		require.Equal(t, want, closed.pseudoPreclaim(transaction, rules))
	}
	check(legacy, ter.TesSUCCESS)
	fields["BaseFeeDrops"] = map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "value": "0"}
	fields["ReserveBaseDrops"] = map[string]any{"mpt_issuance_id": "00000001000000000000000000000000000000000000002A", "value": "0"}
	fields["ReserveIncrementDrops"] = "0"
	check(legacy, ter.TemDISABLED)
	check(modern, ter.TemMALFORMED)
	for _, key := range []string{"BaseFee", "ReferenceFeeUnits", "ReserveBase", "ReserveIncrement"} {
		delete(fields, key)
	}
	check(legacy, ter.TemMALFORMED)
	check(modern, ter.TesSUCCESS)
	check(gas, ter.TemMALFORMED)
	fields["GasLimit"], fields["BytecodeSizeLimit"], fields["GasPrice"] = uint32(100), uint32(200), uint32(0)
	check(modern, ter.TemDISABLED)
	check(gas, ter.TemBAD_FEE)
	fields["GasPrice"] = uint32(1)
	check(gas, ter.TesSUCCESS)
	for _, key := range []string{"BaseFeeDrops", "ReserveBaseDrops"} {
		fields["Fee"] = fields[key]
		require.Equal(t, ter.TemBAD_FEE, closed.pseudoPreflight(parse(), gas))
	}
}
