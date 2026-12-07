package engine

import (
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/applystate"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

type oversizePass struct {
	inflate   bool
	violation bool
}

func oversizeEngine(t *testing.T, view *recordingBaseView, key keylet.Keylet, flags txcore.ApplyFlags, viewOpen bool, passes []oversizePass) (*Engine, *[]ter.Result) {
	t.Helper()
	e := NewEngine(view, txcore.EngineConfig{
		BaseFee:                   10,
		LedgerSequence:            100,
		Rules:                     amendment.AllSupportedRules(),
		SkipSignatureVerification: true,
		ViewOpen:                  viewOpen,
		ApplyFlags:                flags,
	})
	observed := &[]ter.Result{}
	e.SetInvariantViolationHookForTest(func(result ter.Result, table *applystate.ApplyStateTable) *InvariantViolationValue {
		pass := oversizePass{}
		if i := len(*observed); i < len(passes) {
			pass = passes[i]
		}
		*observed = append(*observed, result)
		if pass.inflate {
			account := readRecoveryAccount(t, table, key)
			account.Domain = strings.Repeat("x", txcore.MaxVLLength)
			data, err := state.SerializeAccountRoot(account)
			if err != nil {
				t.Fatal(err)
			}
			if err := table.Update(key, data); err != nil {
				t.Fatal(err)
			}
		}
		if pass.violation {
			return NewInvariantViolation("forced", "forced violation for test")
		}
		return nil
	})
	return e, observed
}

// Oversized metadata on a closed ledger or in a dry run turns the result into
// a tecOVERSIZE fee claim from a plain reset; the fee claim keeps going
// through the invariants. The case where the fee claim itself is too large is
// TestOversizeFeeClaimDiscardsState.
// Reference: rippled Transactor.cpp:1802-1826 and ApplyStateTable.cpp:127.
func TestApplyOversizeMetadata(t *testing.T) {
	cases := []struct {
		name       string
		flags      txcore.ApplyFlags
		viewOpen   bool
		passes     []oversizePass
		wantPasses []ter.Result
		want       ter.Result
		claimed    bool
	}{
		{
			name:       "fee claim",
			passes:     []oversizePass{{inflate: true}},
			wantPasses: []ter.Result{ter.TesSUCCESS, ter.TecOVERSIZE},
			want:       ter.TecOVERSIZE,
			claimed:    true,
		},
		{
			name:       "fee claim breaks an invariant",
			passes:     []oversizePass{{inflate: true}, {violation: true}},
			wantPasses: []ter.Result{ter.TesSUCCESS, ter.TecOVERSIZE},
			want:       ter.TefINVARIANT_FAILED,
		},
		{
			name:       "invariant fee claim too large",
			passes:     []oversizePass{{violation: true}, {inflate: true}},
			wantPasses: []ter.Result{ter.TesSUCCESS, ter.TecINVARIANT_FAILED, ter.TecOVERSIZE},
			want:       ter.TecOVERSIZE,
			claimed:    true,
		},
		{
			name:       "dry run on open view",
			flags:      txcore.TapDRY_RUN,
			viewOpen:   true,
			passes:     []oversizePass{{inflate: true}},
			wantPasses: []ter.Result{ter.TesSUCCESS, ter.TecOVERSIZE},
			want:       ter.TecOVERSIZE,
			claimed:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := newRecordingBaseView()
			key := fundRecoveryAccount(t, view, 1_000_000, 1)
			e, observed := oversizeEngine(t, view, key, tc.flags, tc.viewOpen, tc.passes)

			res := e.Apply(deliveringTx{recoveryTx(10, 1)})

			if len(*observed) != len(tc.wantPasses) {
				t.Fatalf("invariant passes = %v, want %v", *observed, tc.wantPasses)
			}
			for i := range tc.wantPasses {
				if (*observed)[i] != tc.wantPasses[i] {
					t.Fatalf("invariant passes = %v, want %v", *observed, tc.wantPasses)
				}
			}
			dryRun := tc.flags&txcore.TapDRY_RUN != 0
			if res.Result != tc.want || res.Applied != (tc.claimed && !dryRun) {
				t.Fatalf("result/applied = %s/%t, want %s/%t", res.Result, res.Applied, tc.want, tc.claimed && !dryRun)
			}
			account := readRecoveryAccount(t, view, key)
			if account.Domain != "" {
				t.Fatal("oversized changes were written")
			}
			if !tc.claimed {
				if res.Fee != 0 || res.Metadata != nil || view.destroyed != 0 {
					t.Fatalf("fee/metadata/destroyed = %d/%v/%d, want nothing charged", res.Fee, res.Metadata != nil, view.destroyed)
				}
				if account.Balance != 1_000_000 || account.Sequence != 1 {
					t.Fatalf("balance/seq = %d/%d, want 1000000/1", account.Balance, account.Sequence)
				}
				return
			}
			if res.Fee != 10 || res.Metadata == nil || res.Metadata.TransactionResult != tc.want {
				t.Fatalf("fee/metadata = %d/%+v, want 10 and %s metadata", res.Fee, res.Metadata, tc.want)
			}
			if res.Metadata.DeliveredAmount != nil {
				t.Fatalf("DeliveredAmount = %+v, want nil on a fee claim", res.Metadata.DeliveredAmount)
			}
			if dryRun {
				if view.destroyed != 0 || account.Balance != 1_000_000 || account.Sequence != 1 {
					t.Fatalf("destroyed/balance/seq = %d/%d/%d, want a dry run to write nothing", view.destroyed, account.Balance, account.Sequence)
				}
				return
			}
			if view.destroyed != drops.XRPAmount(10) || account.Balance != 999_990 || account.Sequence != 2 {
				t.Fatalf("destroyed/balance/seq = %d/%d/%d, want 10/999990/2", view.destroyed, account.Balance, account.Sequence)
			}
		})
	}
}

// An open view builds no metadata, so its size is never checked.
// Reference: rippled ApplyStateTable.cpp:127.
func TestApplyOversizeMetadataNotCheckedOnOpenView(t *testing.T) {
	view := newRecordingBaseView()
	key := fundRecoveryAccount(t, view, 1_000_000, 1)
	e, observed := oversizeEngine(t, view, key, txcore.TapNONE, true, []oversizePass{{inflate: true}})

	res := e.Apply(deliveringTx{recoveryTx(10, 1)})

	if len(*observed) != 1 || res.Result != ter.TesSUCCESS || !res.Applied {
		t.Fatalf("passes/result/applied = %v/%s/%t, want one pass and applied tesSUCCESS", *observed, res.Result, res.Applied)
	}
	if account := readRecoveryAccount(t, view, key); len(account.Domain) != txcore.MaxVLLength {
		t.Fatalf("Domain length = %d, want the open view to keep the change", len(account.Domain))
	}
}
