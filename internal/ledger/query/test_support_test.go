package query

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
)

func newGenesisLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	res, err := genesis.Create(genesis.DefaultConfig())
	if err != nil {
		t.Fatalf("genesis.Create: %v", err)
	}
	fees := genesis.StandardFees()
	genesisLedger, err := ledger.FromGenesis(res.Header, res.StateMap, res.TxMap, drops.Fees{
		Base:      fees.BaseFee,
		Reserve:   fees.ReserveBase,
		Increment: fees.ReserveIncrement,
	})
	if err != nil {
		t.Fatalf("FromGenesis: %v", err)
	}
	return genesisLedger
}

// newTestLedger returns a mutable open ledger built on a closed successor of
// the standard genesis ledger: the state a standalone node serves as "current".
func newTestLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	genesisLedger := newGenesisLedger(t)
	closeTime := genesisLedger.CloseTime().Add(10 * time.Second)
	closed, err := ledger.NewOpen(genesisLedger, closeTime)
	if err != nil {
		t.Fatalf("NewOpen closed: %v", err)
	}
	if err := closed.Close(closeTime, 0); err != nil {
		t.Fatalf("Close: %v", err)
	}
	open, err := ledger.NewOpen(closed, closeTime.Add(10*time.Second))
	if err != nil {
		t.Fatalf("NewOpen: %v", err)
	}
	return open
}
