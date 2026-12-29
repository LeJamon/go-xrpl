package pseudotx_test

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap/store"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/stretchr/testify/require"
)

func TestEnableAmendment_CloseAfterMajorityLoss(t *testing.T) {
	all.RegisterAll()
	const lossWire = "120064220002000024000000002600000201501314A2B45E48A4A124D1BBA657AC7B0DC3D5EA8C256C89E8F0D8142D32960A7944" +
		"684000000000000000730081140000000000000000000000000000000000000000"
	lossID, err := protocol.Hash256FromHex("3CE56A6156DD03CF19CE1F3FCE0EA66933BC4635484644EED25BC53106F4ABAD")
	require.NoError(t, err)
	for _, tc := range []struct {
		name          string
		enabled       [][32]byte
		otherMajority bool
	}{
		{name: "last majority"},
		{name: "enabled amendment", enabled: [][32]byte{amendment.FeatureXRPFees}},
		{name: "threaded", enabled: [][32]byte{amendment.FeatureFixPreviousTxnID}},
		{name: "another majority remains", otherMajority: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := genesis.DefaultConfig()
			cfg.Amendments = tc.enabled
			g, err := genesis.Create(cfg)
			require.NoError(t, err)
			tip, err := ledger.FromGenesis(g.Header, g.StateMap, g.TxMap, drops.DefaultFees())
			require.NoError(t, err)
			db, err := nodestore.NewKVDatabase(memorydb.New(), nodestore.DatabaseConfig{})
			require.NoError(t, err)
			family := store.New(db)
			t.Cleanup(func() { require.NoError(t, family.Close()) })
			tip.SetSHAMapFamily(family)
			svc, err := service.New(service.Config{
				GenesisConfig: cfg, Table: amendment.NewTable(), NodeStore: db, SHAMapFamily: family,
			})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			node := consensus.NodeID{1}
			a := adaptor.New(adaptor.Config{LedgerService: svc, Table: svc.Table(), Validators: []consensus.NodeID{node}})
			closeAt := func(seq uint32) time.Time { return protocol.FromRippleTime(600000000 + (seq-2)*10) }
			for _, seq := range []uint32{257, 513} {
				for tip.Sequence()+1 < seq {
					at := closeAt(tip.Sequence() + 1)
					tip, err = ledger.NewOpen(tip, at)
					require.NoError(t, err)
					require.NoError(t, tip.Close(at, 0))
				}
				require.NoError(t, svc.SwitchToPreferredLedger(tip))
				svc.SetValidatedLedgerAt(tip.Sequence(), tip.Hash(), tip.CloseTime())
				vote := &consensus.Validation{
					NodeID: node, Full: true, LedgerID: tip.ParentHash(), LedgerSeq: seq - 2, SignTime: tip.ParentCloseTime(),
				}
				if seq == 257 {
					vote.Amendments = append(vote.Amendments, amendment.FeatureFixBatchV1_2)
				}
				if tc.otherMajority {
					vote.Amendments = append(vote.Amendments, amendment.FeatureFixCleanup3_1_3)
				}
				blobs := a.GenerateFlagLedgerPseudoTxs(adaptor.WrapLedger(tip), []*consensus.Validation{vote})
				if seq == 513 {
					require.Len(t, blobs, 1)
					require.Equal(t, lossWire, protocol.UpperHex(blobs[0]))
				}
				closed, err := svc.AcceptConsensusResult(t.Context(), tip, blobs, nil, closeAt(seq), true)
				require.NoError(t, err)
				require.Equal(t, seq, closed)
				tip = svc.GetClosedLedger()
			}
			h := tip.Header()
			require.Equal(t, g.Header.Drops, h.Drops)
			require.Equal(t, uint32(1), tip.TxCount())
			leaf, found, err := tip.GetTransaction(lossID)
			require.NoError(t, err)
			require.True(t, found)
			wire, meta, err := tx.SplitTxWithMetaBlobStrict(leaf)
			require.NoError(t, err)
			require.Equal(t, lossWire, protocol.UpperHex(wire))
			fields, index, ok := tx.DecodeMetadataWithIndex(meta)
			require.True(t, ok)
			require.Zero(t, index)
			require.Equal(t, "tesSUCCESS", fields["TransactionResult"])
			data, err := tip.Read(keylet.Amendments())
			require.NoError(t, err)
			sle, err := pseudo.ParseAmendmentsSLE(data)
			require.NoError(t, err)
			require.Equal(t, tc.enabled, sle.Amendments)
			if tc.otherMajority {
				require.Equal(t, []pseudo.MajorityEntry{{Amendment: amendment.FeatureFixCleanup3_1_3, CloseTime: 600002540}}, sle.Majorities)
				return
			}
			require.Empty(t, sle.Majorities)
			switch {
			case sle.ContainsAmendment(amendment.FeatureFixPreviousTxnID):
				require.Equal(t, lossID, sle.PreviousTxnID)
				require.Equal(t, uint32(513), sle.PreviousTxnLgrSeq)
			case sle.ContainsAmendment(amendment.FeatureXRPFees):
				require.Equal(t, "4A86C890D74494B43C899BB7279C62696503080E1613E02313A2915C15F9E024", protocol.Hash256Hex(h.Hash))
				require.Equal(t, "379DE5BB35C64681607EA7039D4EA01C2E99914F22330EBCB7527023BD32F49D", protocol.Hash256Hex(h.AccountHash))
				require.Equal(t, "00EB4B5BAC365E135FC55A2204C2F88043E76E6D19AC6332126C82EC77A744E6", protocol.Hash256Hex(h.TxHash))
			default:
				require.Equal(t, "1100662200000000", protocol.UpperHex(data))
				svc.SetValidatedLedgerAt(513, tip.Hash(), tip.CloseTime())
				svc.FlushPersists()
				require.EqualValues(t, 513, svc.GetValidatedLedgerIndex())
				persisted, err := family.Fetch(t.Context(), h.AccountHash)
				require.NoError(t, err)
				require.NotEmpty(t, persisted)
				next, err := ledger.NewOpen(tip, closeAt(514))
				require.NoError(t, err)
				require.NoError(t, next.Close(closeAt(514), 0))
				retained, err := next.Read(keylet.Amendments())
				require.NoError(t, err)
				require.Equal(t, data, retained)
				require.Equal(t, "201C00000000F8E5110066567DB0788C020F02780A673DC74757F23823FA3014C1866E72CC4CD8B226CD6EF4E6F010E0122723C34FEC"+
					"501314A2B45E48A4A124D1BBA657AC7B0DC3D5EA8C256C89E8F0D8142D32960A7944E1F1E1E72200000000E1E1F1031000", protocol.UpperHex(meta))
				require.Equal(t, "2E3293DEAE9A3101BF3A7991584D40605DDB1F77243C55C5E91B952095A582E1", protocol.Hash256Hex(h.ParentHash))
				require.Equal(t, "6A2B30D6FC08E8BAD1207A88891051FA966C43AB27E3252AFF88594EF7F329B6", protocol.Hash256Hex(h.Hash))
				require.Equal(t, "A552286BD2A7174808FAEE41343A0A6C12BB1A8D7C1C801A7BBC60F33FF5ED66", protocol.Hash256Hex(h.AccountHash))
				require.Equal(t, "644F238B1073166F364DAB9075D38E9B12BE0CBA3939192054D04950D8D0E199", protocol.Hash256Hex(h.TxHash))
			}
		})
	}
}
