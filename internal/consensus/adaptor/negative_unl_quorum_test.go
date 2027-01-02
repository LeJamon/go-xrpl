package adaptor

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestEngineRegainsQuorumThroughNegativeUNL(t *testing.T) {
	const (
		validators  = 6
		lastHealthy = 556
		disabledAt  = 4 * protocol.FlagLedgerInterval
		lastLedger  = disabledAt + 10
	)
	all.RegisterAll()
	for _, tc := range []struct {
		name   string
		silent int
	}{
		{"one silent validator keeps the quorum", 1},
		{"two silent validators lose it until one is disabled", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ids := make([]*ValidatorIdentity, validators)
				nodes := make([]consensus.NodeID, validators)
				keys := make([][33]byte, validators)
				for i := range ids {
					seed, err := addresscodec.EncodeSeed(append(make([]byte, 15), byte(i+1)), secp256k1.Algorithm{})
					require.NoError(t, err)
					ids[i], err = NewValidatorIdentity(seed)
					require.NoError(t, err)
					nodes[i], keys[i] = ids[i].NodeID, ids[i].MasterKey
				}
				svc := newTestService(t)
				a := New(Config{LedgerService: svc, Identity: ids[0], Validators: nodes, ValidatorMasterKeys: keys})
				a.sender = &fakeNetwork{}
				a.SetOperatingMode(consensus.OpModeFull)

				config := rcl.DefaultConfig()
				config.ManualTick = true
				engine := rcl.NewEngine(a, config)
				require.NoError(t, engine.Start(t.Context()))
				t.Cleanup(func() { require.NoError(t, engine.Stop()) })

				for closed := svc.GetClosedLedger(); closed.Sequence() < lastLedger; {
					for next := closed.Sequence() + 1; closed.Sequence() < next; closed = svc.GetClosedLedger() {
						time.Sleep(time.Second)
						engine.TimerEntry()
						synctest.Wait()
					}
					online := ids[1:]
					if closed.Sequence() > lastHealthy {
						online = ids[1 : validators-tc.silent]
					}
					for i, id := range online {
						v := &consensus.Validation{
							LedgerID: consensus.LedgerID(closed.Hash()), LedgerSeq: closed.Sequence(), NodeID: id.NodeID,
							SignTime: a.Now(), SeenTime: a.Now(), Full: true,
						}
						require.NoError(t, id.SignValidation(v))
						require.NoError(t, engine.OnValidation(v, uint64(i+1)))
					}

					trusted, quorum, disabled := a.GetValidationConfig()
					require.Len(t, trusted, validators)
					if closed.Sequence() < disabledAt {
						require.Equal(t, 5, quorum, "closed %d", closed.Sequence())
						require.Empty(t, disabled)
						continue
					}
					require.Equal(t, 4, quorum, "closed %d", closed.Sequence())
					require.Len(t, disabled, 1)
					require.Contains(t, nodes[validators-tc.silent:], disabled[0])
					require.Len(t, a.GetNegativeUNLMasters(), 1)
				}
				require.EqualValues(t, lastLedger, svc.GetValidatedLedgerIndex())
			})
		})
	}
}
