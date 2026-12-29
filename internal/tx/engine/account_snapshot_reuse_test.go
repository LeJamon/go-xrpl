package engine

import (
	"bytes"
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
)

const accountSnapshotTestAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

type accountSnapshotApplyTx struct {
	*txcore.BaseTx
}

func (*accountSnapshotApplyTx) Apply(*txcore.ApplyContext) ter.Result {
	return ter.TesSUCCESS
}

type accountReadSequenceView struct {
	*mockBaseView
	accountKey [32]byte
	responses  [][]byte
	buffer     []byte
	readErrAt  int
	readErr    error
	reads      int
}

func (v *accountReadSequenceView) Read(k keylet.Keylet) ([]byte, error) {
	if k.Key != v.accountKey {
		return v.mockBaseView.Read(k)
	}
	v.reads++
	if v.readErrAt == v.reads {
		return nil, v.readErr
	}
	if response := v.reads - 1; response < len(v.responses) {
		v.buffer = append(v.buffer[:0], v.responses[response]...)
		return v.buffer, nil
	}
	return v.mockBaseView.Read(k)
}

func newAccountSnapshotApplyTx() *accountSnapshotApplyTx {
	tx := txcore.NewBaseTx(txcore.TypeAccountSet, accountSnapshotTestAccount)
	tx.Common.Fee = "10"
	sequence := uint32(1)
	tx.Common.Sequence = &sequence
	return &accountSnapshotApplyTx{BaseTx: tx}
}

func accountSnapshotData(t *testing.T, balance uint64, flags uint32) ([]byte, [32]byte) {
	t.Helper()
	accountID, err := state.DecodeAccountID(accountSnapshotTestAccount)
	if err != nil {
		t.Fatal(err)
	}
	data, err := state.SerializeAccountRoot(&state.AccountRoot{
		Account:  accountSnapshotTestAccount,
		Balance:  balance,
		Flags:    flags,
		Sequence: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data, keylet.Account(accountID).Key
}

func TestAccountRootForApplyRequiresExactSnapshotAndTransfersOwnership(t *testing.T) {
	data, _ := accountSnapshotData(t, 1_000_000, 0)
	accountID, err := state.DecodeAccountID(accountSnapshotTestAccount)
	if err != nil {
		t.Fatal(err)
	}
	preclaimAccount, err := state.ParseAccountRoot(data)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := &sourceAccountSnapshot{
		accountID: accountID,
		data:      bytes.Clone(data),
		account:   preclaimAccount,
	}

	wrongID := accountID
	wrongID[0] ^= 1
	other, _, err := accountRootForApply(data, wrongID, snapshot)
	if err != nil || other == preclaimAccount {
		t.Fatalf("snapshot reused for another account or failed to decode: %v", err)
	}

	reused, original, err := accountRootForApply(bytes.Clone(data), accountID, snapshot)
	if err != nil {
		t.Fatalf("matching account parse: %v", err)
	}
	if reused != preclaimAccount || snapshot.account != nil || !bytes.Equal(original, data) {
		t.Fatal("matching snapshot did not transfer AccountRoot ownership")
	}

	changedData, _ := accountSnapshotData(t, 1_000_000, state.LsfRequireDestTag)
	changed, _, err := accountRootForApply(changedData, accountID, snapshot)
	if err != nil {
		t.Fatalf("changed account parse: %v", err)
	}
	if changed.Flags != state.LsfRequireDestTag {
		t.Fatalf("changed account flags = %d, want %d", changed.Flags, state.LsfRequireDestTag)
	}
}

func TestApplySourceAccountChangedBetweenPreclaimAndApplyIsReparsed(t *testing.T) {
	original, accountKey := accountSnapshotData(t, 1_000_000, 0)
	changed, _ := accountSnapshotData(t, 1_000_000, state.LsfRequireDestTag)
	view := &accountReadSequenceView{
		mockBaseView: newMockBaseView(),
		accountKey:   accountKey,
		responses:    [][]byte{original, changed},
	}
	view.data[accountKey] = original

	engine := NewEngine(view, txcore.EngineConfig{
		BaseFee:                   10,
		LedgerSequence:            100,
		Rules:                     amendment.AllSupportedRules(),
		SkipSignatureVerification: true,
		OpenLedger:                false,
	})
	result := engine.Apply(newAccountSnapshotApplyTx())
	if result.Result != ter.TesSUCCESS || !result.Applied {
		t.Fatalf("result/applied = %s/%v, want tesSUCCESS/true", result.Result, result.Applied)
	}
	if view.reads < 2 {
		t.Fatalf("source account reads = %d, want at least preclaim and apply reads", view.reads)
	}
	account, err := state.ParseAccountRoot(view.data[accountKey])
	if err != nil {
		t.Fatal(err)
	}
	if account.Flags != state.LsfRequireDestTag {
		t.Fatalf("applied flags = %d, want %d from changed second read", account.Flags, state.LsfRequireDestTag)
	}
}

func TestApplySourceAccountReadErrorAfterPreclaimIsPreserved(t *testing.T) {
	original, accountKey := accountSnapshotData(t, 1_000_000, 0)
	readErr := errors.New("source account read failed during apply")
	view := &accountReadSequenceView{
		mockBaseView: newMockBaseView(),
		accountKey:   accountKey,
		responses:    [][]byte{original},
		readErrAt:    2,
		readErr:      readErr,
	}
	view.data[accountKey] = original

	engine := NewEngine(view, txcore.EngineConfig{
		BaseFee:                   10,
		LedgerSequence:            100,
		Rules:                     amendment.AllSupportedRules(),
		SkipSignatureVerification: true,
		OpenLedger:                false,
	})
	result := engine.Apply(newAccountSnapshotApplyTx())
	if result.Result != ter.TefEXCEPTION || result.Applied {
		t.Fatalf("result/applied = %s/%v, want tefEXCEPTION/false", result.Result, result.Applied)
	}
	if !errors.Is(result.Cause, readErr) {
		t.Fatalf("cause = %v, want source read error", result.Cause)
	}
	if view.reads < 2 {
		t.Fatalf("source account reads = %d, want at least preclaim and apply reads", view.reads)
	}
	if got := view.data[accountKey]; !bytes.Equal(got, original) {
		t.Fatal("source account changed after apply read error")
	}
}
