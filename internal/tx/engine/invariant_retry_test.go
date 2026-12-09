package engine

import (
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/applystate"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

type deliveringTx struct {
	*txcore.BaseTx
}

func (deliveringTx) Apply(ctx *txcore.ApplyContext) ter.Result {
	delivered := txcore.NewXRPAmount(500)
	ctx.Metadata.DeliveredAmount = &delivered
	return ter.TesSUCCESS
}

func failFirstInvariantPass(e *Engine) {
	firstPass := true
	e.SetInvariantViolationHookForTest(func(ter.Result, *applystate.ApplyStateTable) *InvariantViolationValue {
		if firstPass {
			firstPass = false
			return NewInvariantViolation("forced", "forced violation for test")
		}
		return nil
	})
}

// An invariant reset after a committed outcome is applied even on a retry pass:
// the fee-only state is committed and the tx keeps its place in the ledger.
func TestApply_Retry_InvariantFailedApplied(t *testing.T) {
	cases := []struct {
		name string
		tx   txcore.Transaction
	}{
		{"tesSUCCESS", successfulRecoveryTx{recoveryTx(10, 1)}},
		{"tecKILLED", codeTecTx{BaseTx: recoveryTx(10, 1), code: ter.TecKILLED}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := newRecordingBaseView()
			acctKey := fundRecoveryAccount(t, view, 1_000_000, 1)

			e := recoveryEngine(view, txcore.TapRETRY)
			failFirstInvariantPass(e)
			res := e.Apply(tc.tx)

			if res.Result != ter.TecINVARIANT_FAILED {
				t.Fatalf("result = %s, want tecINVARIANT_FAILED", res.Result)
			}
			if !res.Applied {
				t.Fatalf("tecINVARIANT_FAILED from the invariant reset must be applied under TapRETRY")
			}
			if res.Metadata == nil || res.Metadata.TransactionResult != ter.TecINVARIANT_FAILED {
				t.Fatalf("metadata = %+v, want tecINVARIANT_FAILED metadata", res.Metadata)
			}
			if view.destroyed != drops.XRPAmount(10) {
				t.Fatalf("destroyed drops = %d, want 10", view.destroyed)
			}
			acct := readRecoveryAccount(t, view, acctKey)
			if acct.Balance != 999_990 || acct.Sequence != 2 {
				t.Fatalf("payer balance/seq = %d/%d, want 999990/2", acct.Balance, acct.Sequence)
			}
		})
	}
}

// A transactor that itself returns tecINVARIANT_FAILED is a generic tec: on a
// retry pass it is neither applied nor charged.
func TestApply_Retry_TransactorInvariantFailedNotApplied(t *testing.T) {
	view := newRecordingBaseView()
	acctKey := fundRecoveryAccount(t, view, 1_000_000, 1)

	res := recoveryEngine(view, txcore.TapRETRY).Apply(codeTecTx{BaseTx: recoveryTx(10, 1), code: ter.TecINVARIANT_FAILED})

	if res.Result != ter.TecINVARIANT_FAILED {
		t.Fatalf("result = %s, want tecINVARIANT_FAILED", res.Result)
	}
	if res.Applied || res.Metadata != nil {
		t.Fatalf("applied/metadata = %v/%v, want false/nil", res.Applied, res.Metadata)
	}
	if view.destroyed != 0 {
		t.Fatalf("destroyed drops = %d, want 0", view.destroyed)
	}
	acct := readRecoveryAccount(t, view, acctKey)
	if acct.Balance != 1_000_000 || acct.Sequence != 1 {
		t.Fatalf("payer balance/seq = %d/%d, want 1000000/1", acct.Balance, acct.Sequence)
	}
}

func TestApply_InvariantReset_ClearsDeliveredAmount(t *testing.T) {
	view := newRecordingBaseView()
	fundRecoveryAccount(t, view, 1_000_000, 1)

	e := recoveryEngine(view, txcore.TapNONE)
	failFirstInvariantPass(e)
	res := e.Apply(deliveringTx{recoveryTx(10, 1)})

	if res.Result != ter.TecINVARIANT_FAILED || !res.Applied {
		t.Fatalf("result/applied = %s/%v, want tecINVARIANT_FAILED/true", res.Result, res.Applied)
	}
	if res.Metadata.DeliveredAmount != nil {
		t.Fatalf("DeliveredAmount = %+v, want nil after invariant reset", res.Metadata.DeliveredAmount)
	}
}

func TestOversizeFeeClaimDiscardsState(t *testing.T) {
	t.Run("oversized fee claim", func(t *testing.T) { checkOversizeFeeClaim(t, false) })
	t.Run("dry run on the open ledger", func(t *testing.T) { checkOversizeFeeClaim(t, true) })
}

func checkOversizeFeeClaim(t *testing.T, dryRun bool) {
	t.Helper()
	view := newRecordingBaseView()
	key := fundRecoveryAccount(t, view, 1_000_000, 1)
	e := recoveryEngine(view, txcore.TapNONE)
	if dryRun {
		e.config.OpenLedger = true
		e.config.ApplyFlags = txcore.TapDRY_RUN
	}
	var observed []ter.Result
	e.SetInvariantViolationHookForTest(func(result ter.Result, table *applystate.ApplyStateTable) *InvariantViolationValue {
		observed = append(observed, result)
		if dryRun && result == ter.TecOVERSIZE {
			return nil
		}
		account := readRecoveryAccount(t, table, key)
		account.Domain = strings.Repeat("x", txcore.MaxVLLength)
		data, err := state.SerializeAccountRoot(account)
		if err != nil {
			t.Fatal(err)
		}
		if err := table.Update(key, data); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	res := e.Apply(deliveringTx{recoveryTx(10, 1)})
	if len(observed) != 2 || observed[0] != ter.TesSUCCESS || observed[1] != ter.TecOVERSIZE {
		t.Fatalf("invariant passes = %v", observed)
	}
	if dryRun {
		if res.Result != ter.TecOVERSIZE || res.Metadata == nil || res.Metadata.TransactionResult != ter.TecOVERSIZE ||
			res.Metadata.DeliveredAmount != nil || res.Fee != 10 || res.Applied || view.destroyed != 0 {
			t.Fatalf("unexpected dry-run fee claim: %+v, drops destroyed = %d", res, view.destroyed)
		}
	} else if res.Result != ter.TefTOO_BIG || res.Applied || res.Fee != 0 || res.Metadata != nil || view.destroyed != 0 {
		t.Fatalf("result = %s, applied = %t, fee = %d, metadata present = %t, drops destroyed = %d", res.Result, res.Applied, res.Fee, res.Metadata != nil, view.destroyed)
	}
	account := readRecoveryAccount(t, view, key)
	if account.Domain != "" || account.Sequence != 1 || account.Balance != 1_000_000 {
		t.Fatal("oversize fee claim modified the source account")
	}
}
