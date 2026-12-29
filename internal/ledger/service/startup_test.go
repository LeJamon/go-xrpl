package service

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	consensuscommon "github.com/LeJamon/go-xrpl/internal/consensus/common"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/localtxs"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

type failingStartupStore struct {
	nodestore.Database
	err error
}

func (s *failingStartupStore) StoreBatch(context.Context, []*nodestore.Node) error {
	return s.err
}

func TestService_StartupFreshAndNetworkAreDistinct(t *testing.T) {
	table := amendment.NewTable()
	table.Veto(amendment.DefaultYesFeatures()[0].ID)
	table.UpVote(amendment.FeatureAMM)

	fresh, err := New(Config{
		Standalone:    false,
		Startup:       StartupConfig{Mode: StartupFresh},
		GenesisConfig: genesis.DefaultConfig(),
		Table:         table,
	})
	require.NoError(t, err)
	require.NoError(t, fresh.Start())
	t.Cleanup(fresh.Stop)
	require.False(t, fresh.NeedsInitialSync())
	require.Nil(t, fresh.GetValidatedLedger())
	freshAmendments, err := fresh.GetClosedLedger().Read(keylet.Amendments())
	require.NoError(t, err)
	require.NotNil(t, freshAmendments)
	freshAmendmentSLE, err := pseudo.ParseAmendmentsSLE(freshAmendments)
	require.NoError(t, err)
	require.ElementsMatch(t, table.Desired(), freshAmendmentSLE.Amendments)

	network, err := New(Config{
		Standalone:    false,
		Startup:       StartupConfig{Mode: StartupNetwork},
		GenesisConfig: genesis.DefaultConfig(),
	})
	require.NoError(t, err)
	require.NoError(t, network.Start())
	t.Cleanup(network.Stop)
	require.True(t, network.NeedsInitialSync())
	require.Nil(t, network.GetValidatedLedger())
	networkAmendments, err := network.GetClosedLedger().Read(keylet.Amendments())
	require.NoError(t, err)
	require.Nil(t, networkAmendments)
}

func TestService_StartupFreshDurablyStoresGenesisAndInitialLedger(t *testing.T) {
	t.Parallel()
	db := newTestNodeStore(t, 1_000)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupFresh},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	for _, hash := range [][32]byte{svc.genesisLedger.Hash(), svc.GetClosedLedger().Hash()} {
		node, err := db.Fetch(t.Context(), nodestore.Hash256(hash))
		require.NoError(t, err)
		require.NotNil(t, node)
	}
}

func TestService_StartupNormalDurablyStoresAndFastLoadsInitialLedger(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	cfg := Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	}

	writer, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, writer.Start())
	initial := writer.GetClosedLedger()
	require.NotNil(t, initial)
	writer.Stop()

	for _, hash := range [][32]byte{initial.ParentHash(), initial.Hash()} {
		node, err := db.Fetch(ctx, nodestore.Hash256(hash))
		require.NoError(t, err)
		require.NotNil(t, node)
	}
	info, err := rm.Ledger().GetLedgerInfoBySeq(ctx, relationaldb.LedgerIndex(initial.Sequence()))
	require.NoError(t, err)
	require.NotNil(t, info)

	cfg.FastLoad = true
	reader, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, reader.Start())
	t.Cleanup(reader.Stop)
	require.Equal(t, initial.Hash(), reader.GetClosedLedger().Hash())
	require.Equal(t, "2", reader.GetServerInfo().CompleteLedgers)
}

func TestService_StandaloneStartupReplacesPreviousInitialLedger(t *testing.T) {
	for _, test := range []struct {
		name     string
		startup  StartupConfig
		fastLoad bool
	}{
		{name: "normal"},
		{name: "fresh", startup: StartupConfig{Mode: StartupFresh}},
		{name: "network", startup: StartupConfig{Mode: StartupNetwork}},
		{name: "load fallback", startup: StartupConfig{Mode: StartupLoadFile}, fastLoad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, rm := newStartupTestStorage(t, ctx)
			cfg := Config{
				Standalone:    true,
				GenesisConfig: genesis.DefaultConfig(),
				Startup:       test.startup,
				FastLoad:      test.fastLoad,
				NodeStore:     db,
				SHAMapFamily:  backend.New(db),
				RelationalDB:  rm,
			}
			writer, err := New(cfg)
			require.NoError(t, err)
			t.Cleanup(writer.Stop)
			require.NoError(t, writer.Start())
			initial := writer.GetClosedLedger()
			writer.Stop()

			// The startup close time is rounded to the resolution; wait until the
			// next startup rounds to a different value.
			resolution := time.Duration(initial.CloseTimeResolution()) * time.Second
			time.Sleep(time.Until(initial.CloseTime().Add(resolution / 2)))
			reader, err := New(cfg)
			require.NoError(t, err)
			t.Cleanup(reader.Stop)
			require.NoError(t, reader.Start())
			restarted := reader.GetClosedLedger()
			require.Equal(t, uint32(2), restarted.Sequence())
			require.NotEqual(t, initial.Hash(), restarted.Hash())
			require.Equal(t, "2", reader.GetServerInfo().CompleteLedgers)
			require.False(t, reader.HasCompleteLedger(1))

			tip, err := db.Fetch(ctx, validatedTipKey)
			require.NoError(t, err)
			require.NotNil(t, tip)
			hash := restarted.Hash()
			require.Equal(t, restarted.Sequence(), tip.LedgerSeq)
			require.Equal(t, hash[:], tip.Data)
			info, err := rm.Ledger().GetLedgerInfoBySeq(ctx, relationaldb.LedgerIndex(restarted.Sequence()))
			require.NoError(t, err)
			require.NotNil(t, info)
			require.Equal(t, relationaldb.Hash(hash), info.Hash)
			require.ErrorContains(t, reader.persistValidatedTip(ctx, initial), "conflicts with persisted hash")
			reader.Stop()

			cfg.Startup = StartupConfig{}
			cfg.FastLoad = true
			reloaded, err := New(cfg)
			require.NoError(t, err)
			t.Cleanup(reloaded.Stop)
			require.NoError(t, reloaded.Start())
			require.Equal(t, hash, reloaded.GetClosedLedger().Hash())
			seq, err := reloaded.AcceptLedger(ctx)
			require.NoError(t, err)
			require.Equal(t, uint32(3), seq)
			require.Equal(t, "2-3", reloaded.GetServerInfo().CompleteLedgers)
		})
	}
}

func TestService_StartupFreshFailsWhenDurableStoreFails(t *testing.T) {
	t.Parallel()
	base := newTestNodeStore(t, 1_000)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	sentinel := errors.New("store failed")
	db := &failingStartupStore{Database: base, err: sentinel}
	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupFresh},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
	})
	require.NoError(t, err)
	require.ErrorIs(t, svc.Start(), sentinel)
}

func TestService_StartupNormalFailsWhenDurableStoreFails(t *testing.T) {
	t.Parallel()
	base := newTestNodeStore(t, 1_000)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	sentinel := errors.New("store failed")
	db := &failingStartupStore{Database: base, err: sentinel}
	svc, err := New(Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
	})
	require.NoError(t, err)
	require.ErrorIs(t, svc.Start(), sentinel)
}

func TestService_StartupNormalUsesEmptyInitialAmendments(t *testing.T) {
	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupNormal},
		GenesisConfig: genesis.DefaultConfig(),
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	data, err := svc.GetClosedLedger().Read(keylet.Amendments())
	require.NoError(t, err)
	require.Nil(t, data)
}

func TestService_ExplicitLoadFailureUsesConfiguredFastLoadFallback(t *testing.T) {
	tests := []struct {
		name    string
		startup StartupConfig
	}{
		{
			name:    "latest ledger",
			startup: StartupConfig{Mode: StartupLoad},
		},
		{
			name:    "empty ledger file",
			startup: StartupConfig{Mode: StartupLoadFile},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fatalLoad, err := New(Config{
				Standalone:    false,
				Startup:       test.startup,
				GenesisConfig: genesis.DefaultConfig(),
			})
			require.NoError(t, err)
			t.Cleanup(fatalLoad.Stop)
			require.Error(t, fatalLoad.Start())

			fallback, err := New(Config{
				Standalone:    false,
				Startup:       test.startup,
				GenesisConfig: genesis.DefaultConfig(),
				FastLoad:      true,
			})
			require.NoError(t, err)
			require.NoError(t, fallback.Start())
			t.Cleanup(fallback.Stop)
			require.False(t, fallback.NeedsInitialSync())
			require.True(t, fallback.IsFastLoadProvisional())
			require.False(t, fallback.GetServerInfo().NeedsNetworkLedger)
			require.Nil(t, fallback.GetValidatedLedger())
			fallbackAmendments, err := fallback.GetClosedLedger().Read(keylet.Amendments())
			require.NoError(t, err)
			require.Nil(t, fallbackAmendments)
		})
	}
}

func TestService_StartupLoadIdentifiers(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	target := persistStartupTarget(t, ctx, db, rm, false)
	targetHash := target.Hash()

	tests := []struct {
		name string
		id   string
	}{
		{name: "latest"},
		{name: "keyword", id: "LaTeSt"},
		{name: "hash", id: fmt.Sprintf("%X", targetHash)},
		{name: "sequence", id: fmt.Sprintf("%d", target.Sequence())},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			svc, err := New(Config{
				Standalone:    true,
				Startup:       StartupConfig{Mode: StartupLoad, Ledger: test.id},
				GenesisConfig: genesis.DefaultConfig(),
				NodeStore:     db,
				SHAMapFamily:  backend.New(db),
				RelationalDB:  rm,
			})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			require.Equal(t, targetHash, svc.GetClosedLedger().Hash())
			require.Equal(t, targetHash, svc.GetValidatedLedger().Hash())
			require.False(t, svc.NeedsInitialSync())
		})
	}
}

func TestService_StartupLoadSynchronizesAmendmentTable(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	unknown := amendment.FeatureID("startup-test-unsupported-amendment")
	genesisConfig := genesis.DefaultConfig()
	genesisConfig.Amendments = append(genesisConfig.Amendments, unknown)
	target := persistStartupTargetWithGenesis(t, ctx, db, rm, genesisConfig)

	table := amendment.NewTable()
	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupLoad, Ledger: fmt.Sprintf("%X", target.Hash())},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
		Table:         table,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	require.True(t, table.IsEnabled(unknown))
	require.True(t, svc.IsAmendmentBlocked())
	require.False(t, table.NeedValidatedLedger(target.Sequence()))
}

func TestService_StartupLoadRejectsLedgerWithoutSuccessor(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	source := persistStartupTarget(t, ctx, db, rm, false)
	stateMap, err := source.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := source.TxMapSnapshot()
	require.NoError(t, err)
	hdr := source.Header()
	hdr.LedgerIndex = ^uint32(0)
	hdr.Hash = header.CalculateHash(hdr)
	maxLedger, err := ledger.NewFromHeader(hdr, stateMap, txMap, source.Fees())
	require.NoError(t, err)

	persister, err := New(Config{
		NodeStore:    db,
		SHAMapFamily: backend.New(db),
		RelationalDB: rm,
	})
	require.NoError(t, err)
	require.NoError(t, persister.persistValidatedLedger(ctx, maxLedger, false))

	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupLoad, Ledger: fmt.Sprintf("%X", maxLedger.Hash())},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	t.Cleanup(svc.Stop)
	require.ErrorContains(t, svc.Start(), "has no successor")
}

func TestService_StartupLedgerFilePersistsForSubsequentLoad(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	path := filepath.Join(t.TempDir(), "ledger.json")
	document := ledgerFileMarshal(t, map[string]any{
		"ledger": map[string]any{
			"accountState": []any{ledgerFileTestAccountRoot(ledgerFileTestIndex)},
		},
	})
	require.NoError(t, os.WriteFile(path, []byte(document), 0o600))

	importer, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupLoadFile, Ledger: path},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, importer.Start())
	importedHash := importer.GetClosedLedger().Hash()
	importer.Stop()

	reader, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupLoad},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, reader.Start())
	t.Cleanup(reader.Stop)
	require.Equal(t, importedHash, reader.GetClosedLedger().Hash())
}

func TestFeatureActivationOnStandaloneReplay(t *testing.T) {
	ctx := t.Context()
	db, rm := newStartupTestStorage(t, ctx)
	cfg := Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	}
	writer, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, writer.Start())
	parent := writer.GetClosedLedger()
	require.NoError(t, writer.persistValidatedLedger(ctx, parent, false))
	id := [32]byte{0xac}
	seq := parent.Sequence() + 1
	blob, err := consensuscommon.BuildPseudoTx(tx.TypeAmendment, func(base tx.BaseTx) tx.Transaction {
		return &pseudo.EnableAmendment{
			BaseTx:         base,
			Amendment:      protocol.Hash256Hex(id),
			LedgerSequence: &seq,
		}
	})
	require.NoError(t, err)
	_, err = writer.AcceptConsensusResult(ctx, parent, [][]byte{blob}, nil, parent.CloseTime().Add(10*time.Second), true)
	require.NoError(t, err)
	target := writer.GetClosedLedger()
	require.NoError(t, target.SetValidated())
	require.NoError(t, writer.persistValidatedLedger(ctx, target, false))
	writer.Stop()

	cfg.Startup = StartupConfig{Mode: StartupReplay, Ledger: protocol.Hash256Hex(target.Hash())}
	cfg.Table = amendment.NewTable()
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	require.False(t, svc.Table().FeatureSnapshot().IsEnabled(id))
	_, err = svc.AcceptLedger(ctx)
	require.NoError(t, err)
	require.Equal(t, target.Hash(), svc.GetClosedLedger().Hash())
	require.True(t, svc.Table().FeatureSnapshot().IsEnabled(id))
}

func TestService_StartupReplayStagesParentAndRebuildsTarget(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	parent, target, txHash := persistStartupReplayChain(t, ctx, db, rm)
	targetHash := target.Hash()
	targetHeader := target.Header()

	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupReplay, Ledger: fmt.Sprintf("%X", targetHash)},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	require.Equal(t, parent.Hash(), svc.GetClosedLedger().Hash())
	openStateRoot, err := svc.GetOpenLedger().StateMapHash()
	require.NoError(t, err)
	require.Equal(t, parent.Header().AccountHash, openStateRoot)
	hasTx, err := svc.GetOpenLedger().TxExists(txHash)
	require.NoError(t, err)
	require.True(t, hasTx)
	openResult, err := svc.GetTransaction(txHash)
	require.NoError(t, err)
	require.Zero(t, openResult.LedgerIndex)
	require.False(t, openResult.Validated)
	require.Equal(t, invalidTransactionIndex, openResult.TxIndex)
	rawTx, rawMeta, err := tx.SplitTxWithMetaBlob(openResult.TxData)
	require.NoError(t, err)
	require.NotEmpty(t, rawTx)
	require.Nil(t, rawMeta)
	_, err = tx.ParseFromBinary(rawTx)
	require.NoError(t, err)

	seq, err := svc.acceptLedgerAt(ctx, time.Unix(1, 0))
	require.NoError(t, err)
	require.Equal(t, target.Sequence(), seq)
	replayed := svc.GetClosedLedger()
	require.Equal(t, targetHash, replayed.Hash())
	require.Equal(t, targetHeader.AccountHash, replayed.Header().AccountHash)
	require.Equal(t, targetHeader.TxHash, replayed.Header().TxHash)
	require.Equal(t, protocol.ToRippleTime(targetHeader.CloseTime), protocol.ToRippleTime(replayed.Header().CloseTime))
	require.Equal(t, targetHeader.CloseTimeResolution, replayed.Header().CloseTimeResolution)
	require.Equal(t, targetHeader.CloseFlags, replayed.Header().CloseFlags)
	closedResult, err := svc.GetTransaction(txHash)
	require.NoError(t, err)
	require.Equal(t, target.Sequence(), closedResult.LedgerIndex)
	require.True(t, closedResult.Validated)
	require.Equal(t, uint32(0), closedResult.TxIndex)
	closedAccepted := ParseAcceptedTransaction(closedResult.TxData)
	require.NoError(t, closedAccepted.ParseError())
}

func TestService_StartupReplayOverridesFirstConsensusBuildOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), progressTimeout)
	defer cancel()
	db, rm := newStartupTestStorage(t, ctx)
	_, target, _ := persistStartupReplayChain(t, ctx, db, rm)
	targetHash := target.Hash()
	extraBlob, extraHash := startupPaymentBlob(t, "startup-replay-extra", 2)

	svc, err := New(Config{
		Standalone:        false,
		PersistenceMemory: &relayTestMemory{limit: shamap.DirtyWorkspaceBytes},
		Startup:           StartupConfig{Mode: StartupReplay, Ledger: fmt.Sprintf("%X", targetHash)},
		GenesisConfig:     genesis.DefaultConfig(),
		NodeStore:         db,
		SHAMapFamily:      backend.New(db),
		RelationalDB:      rm,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	// Leave exactly one slot for consensus, including its nested startup replay.
	releases := make([]func(), 0, persistenceAdmissionLimit-1)
	for range persistenceAdmissionLimit - 1 {
		release, err := svc.acquirePersistenceAdmission(ctx)
		require.NoError(t, err)
		t.Cleanup(release)
		releases = append(releases, release)
	}
	parent := svc.GetClosedLedger()
	seq, err := svc.AcceptConsensusResult(
		ctx,
		parent,
		[][]byte{extraBlob},
		nil,
		time.Unix(1, 0),
		false,
	)
	require.NoError(t, err)
	for _, release := range releases {
		release()
	}
	require.Equal(t, target.Sequence(), seq)
	require.Equal(t, targetHash, svc.GetClosedLedger().Hash())
	require.NoError(t, svc.waitSpeculativeSuccessor(t.Context()))
	hasExtra, err := svc.OpenLedgerHasTx(extraHash)
	require.NoError(t, err)
	require.True(t, hasExtra)

	parent = svc.GetClosedLedger()
	seq, err = svc.AcceptConsensusResult(ctx, parent, nil, nil, target.CloseTime().Add(time.Minute), true)
	require.NoError(t, err)
	require.Equal(t, target.Sequence()+1, seq)
	require.NotEqual(t, targetHash, svc.GetClosedLedger().Hash())
}

func TestService_StartupReplayStandaloneRetriesAfterOpenViewFailure(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	_, target, _ := persistStartupReplayChain(t, ctx, db, rm)
	targetHash := target.Hash()

	svc, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupReplay, Ledger: fmt.Sprintf("%X", targetHash)},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	closed := svc.closedLedger
	legacyOpen := svc.openLedger
	current := svc.openLedgerView.Current()
	svc.localTxs.PushBack(current.Sequence(), openledger.PendingTx{Blob: []byte{0xff}, Hash: [32]byte{1}})

	_, err = svc.acceptLedgerAt(ctx, time.Unix(1, 0))
	require.Error(t, err)
	require.NotNil(t, svc.startupReplay)
	require.Same(t, closed, svc.closedLedger)
	require.Same(t, legacyOpen, svc.openLedger)
	require.Same(t, current, svc.openLedgerView.Current())

	svc.localTxs = localtxs.New()
	seq, err := svc.acceptLedgerAt(ctx, time.Unix(1, 0))
	require.NoError(t, err)
	require.Equal(t, target.Sequence(), seq)
	require.Equal(t, targetHash, svc.closedLedger.Hash())
	require.Nil(t, svc.startupReplay)
}

func TestService_StartupReplayConsensusRetriesAfterOpenViewFailure(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	_, target, _ := persistStartupReplayChain(t, ctx, db, rm)
	targetHash := target.Hash()

	svc, err := New(Config{
		Standalone:    false,
		Startup:       StartupConfig{Mode: StartupReplay, Ledger: fmt.Sprintf("%X", targetHash)},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	closed := svc.closedLedger
	legacyOpen := svc.openLedger
	current := svc.openLedgerView.Current()
	svc.localTxs.PushBack(current.Sequence(), openledger.PendingTx{Blob: []byte{0xff}, Hash: [32]byte{1}})

	_, err = svc.AcceptConsensusResult(ctx, closed, nil, nil, time.Unix(1, 0), true)
	require.Error(t, err)
	require.NotNil(t, svc.startupReplay)
	require.Same(t, closed, svc.closedLedger)
	require.Same(t, legacyOpen, svc.openLedger)
	require.Same(t, current, svc.openLedgerView.Current())

	svc.localTxs = localtxs.New()
	seq, err := svc.AcceptConsensusResult(ctx, closed, nil, nil, time.Unix(1, 0), true)
	require.NoError(t, err)
	require.Equal(t, target.Sequence(), seq)
	require.Equal(t, targetHash, svc.closedLedger.Hash())
	require.Nil(t, svc.startupReplay)
}

func TestService_StartupReplaySettingsReadFaultRetriesWithoutBlocking(t *testing.T) {
	for _, standalone := range []bool{true, false} {
		name := "consensus"
		if standalone {
			name = "standalone"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db, rm := newStartupTestStorage(t, ctx)
			genesisConfig := genesis.DefaultConfig()
			genesisConfig.Amendments = [][32]byte{amendment.FeatureXRPFees}
			_, target, _ := persistStartupReplayChainWithConfig(t, ctx, db, rm, Config{
				GenesisConfig: genesisConfig,
				Startup:       StartupConfig{Mode: StartupFresh},
			})
			targetHash := target.Hash()

			svc, err := New(Config{
				Standalone:    standalone,
				Startup:       StartupConfig{Mode: StartupReplay, Ledger: fmt.Sprintf("%X", targetHash)},
				GenesisConfig: genesisConfig,
				NodeStore:     db,
				SHAMapFamily:  backend.New(db),
				RelationalDB:  rm,
			})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)

			parent := svc.GetClosedLedger()
			require.True(t, parent.Rules().Enabled(amendment.FeatureXRPFees))
			feeKey := keylet.Fees()
			feeData, err := parent.Read(feeKey)
			require.NoError(t, err)
			require.NotEmpty(t, feeData)
			family := backend.New(db)
			fault := &oneShotSettingsReadError{
				Family: family,
				leaf:   sha512half.Sum(protocol.HashPrefixLeafNode().Bytes(), feeData, feeKey.Key[:]),
				err:    errors.New("transient startup replay fee settings read"),
			}

			// Startup loading reads the fee leaf while constructing the closed
			// ledger, so bind an equivalent cold parent before exercising the
			// production close entry point.
			stateMap, err := shamap.NewFromRootHashContext(ctx, shamap.TypeState, parent.Header().AccountHash, family)
			require.NoError(t, err)
			require.Zero(t, parent.Header().TxHash)
			txMap := shamap.New(shamap.TypeTransaction)
			cold, err := ledger.NewClosedFromHeaderContext(ctx, parent.Header(), stateMap, txMap, parent.Fees())
			require.NoError(t, err)
			cold.SetStateMapFamily(fault)
			replay, err := inbound.NewStoredLedgerReplay(cold, target, nil)
			require.NoError(t, err)
			svc.mu.Lock()
			oldReplay := svc.startupReplay
			svc.closedLedger = cold
			svc.startupReplay = replay
			svc.mu.Unlock()
			oldReplay.ReleaseMemory()

			closeLedger := func() (uint32, error) {
				if standalone {
					return svc.AcceptLedger(ctx)
				}
				return svc.AcceptConsensusResult(ctx, cold, nil, nil, target.CloseTime(), true)
			}
			_, err = closeLedger()
			require.ErrorIs(t, err, fault.err)
			require.Same(t, cold, svc.GetClosedLedger())
			require.NotNil(t, svc.startupReplay)
			require.False(t, svc.ReplayBlocked())

			_, err = closeLedger()
			require.NoError(t, err)
			require.Equal(t, targetHash, svc.GetClosedLedger().Hash())
			require.Nil(t, svc.startupReplay)
			require.False(t, svc.ReplayBlocked())
		})
	}
}

func TestService_StartupReplayCancelsAfterPreferredLedgerSwitch(t *testing.T) {
	ctx := context.Background()
	db, rm := newStartupTestStorage(t, ctx)
	_, target, _ := persistStartupReplayChain(t, ctx, db, rm)
	targetHash := target.Hash()

	svc, err := New(Config{
		Standalone:    false,
		Startup:       StartupConfig{Mode: StartupReplay, Ledger: fmt.Sprintf("%X", targetHash)},
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	require.NoError(t, svc.SwitchToPreferredLedger(target))
	seq, err := svc.AcceptConsensusResult(
		ctx,
		target,
		nil,
		nil,
		target.CloseTime().Add(time.Minute),
		true,
	)
	require.NoError(t, err)
	require.Equal(t, target.Sequence()+1, seq)
	require.NotEqual(t, targetHash, svc.GetClosedLedger().Hash())
}

func newStartupTestStorage(t *testing.T, ctx context.Context) (nodestore.Database, *sqlitedb.RepositoryManager) {
	t.Helper()
	db := newTestNodeStore(t, 10_000)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	rm := newTestRepositories(t, ctx)
	return db, rm
}

func persistStartupTarget(
	t *testing.T,
	ctx context.Context,
	db nodestore.Database,
	rm *sqlitedb.RepositoryManager,
	withTransaction bool,
) *ledger.Ledger {
	t.Helper()
	if withTransaction {
		_, target, _ := persistStartupReplayChain(t, ctx, db, rm)
		return target
	}
	return persistStartupTargetWithGenesis(t, ctx, db, rm, genesis.DefaultConfig())
}

func persistStartupTargetWithGenesis(
	t *testing.T,
	ctx context.Context,
	db nodestore.Database,
	rm *sqlitedb.RepositoryManager,
	genesisConfig genesis.Config,
) *ledger.Ledger {
	t.Helper()
	writer, err := New(Config{
		Standalone:    true,
		Startup:       StartupConfig{Mode: StartupFresh},
		GenesisConfig: genesisConfig,
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, writer.Start())
	_, err = writer.AcceptLedger(ctx)
	require.NoError(t, err)
	writer.FlushPersists()
	target := writer.GetValidatedLedger()
	writer.Stop()
	return target
}

func persistStartupReplayChain(
	t *testing.T,
	ctx context.Context,
	db nodestore.Database,
	rm *sqlitedb.RepositoryManager,
) (*ledger.Ledger, *ledger.Ledger, [32]byte) {
	return persistStartupReplayChainWithConfig(t, ctx, db, rm, Config{GenesisConfig: genesis.DefaultConfig()})
}

func persistStartupReplayChainWithConfig(
	t *testing.T,
	ctx context.Context,
	db nodestore.Database,
	rm *sqlitedb.RepositoryManager,
	cfg Config,
) (*ledger.Ledger, *ledger.Ledger, [32]byte) {
	t.Helper()
	cfg.Standalone = true
	cfg.NodeStore = db
	cfg.SHAMapFamily = backend.New(db)
	cfg.RelationalDB = rm
	writer, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, writer.Start())
	parent := writer.GetClosedLedger()
	require.NoError(t, writer.persistValidatedLedger(ctx, parent, false))

	blob, txHash := startupPaymentBlob(t, "startup-replay-destination", 1)
	parsed, err := tx.ParseFromBinary(blob)
	require.NoError(t, err)
	result, err := writer.SubmitTransaction(parsed, blob, false)
	require.NoError(t, err)
	require.True(t, result.Applied)
	_, err = writer.AcceptLedger(ctx)
	require.NoError(t, err)
	writer.FlushPersists()
	target := writer.GetValidatedLedger()
	writer.Stop()
	return parent, target, txHash
}

func startupPaymentBlob(t testing.TB, destinationName string, sequence uint32) ([]byte, [32]byte) {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	destination := jtx.NewAccount(destinationName)
	transaction := payment.Pay(master, destination, 1_000_000).Sequence(sequence).Build()
	env.SignWith(transaction, master)
	txJSON, err := transaction.Flatten()
	require.NoError(t, err)
	blobHex, err := binarycodec.Encode(txJSON)
	require.NoError(t, err)
	blob, err := hex.DecodeString(blobHex)
	require.NoError(t, err)
	txHash, err := tx.ComputeTransactionHash(transaction)
	require.NoError(t, err)
	return blob, txHash
}
