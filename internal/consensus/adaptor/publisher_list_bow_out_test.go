package adaptor

import (
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/stretchr/testify/require"
)

func TestValidatorBowsOutUntilEveryPublisherListIsLive(t *testing.T) {
	day := 24 * time.Hour
	for _, tt := range []struct {
		name       string
		lists      []time.Duration
		standalone bool
		validating bool
	}{
		{name: "live", lists: []time.Duration{day, day}, validating: true},
		{name: "never fetched", lists: []time.Duration{0}},
		{name: "expired on arrival", lists: []time.Duration{-day}},
		{name: "one of two never fetched", lists: []time.Duration{day, 0}},
		{name: "one of two expired on arrival", lists: []time.Duration{day, -day}},
		{name: "one of three never fetched", lists: []time.Duration{day, day, 0}},
		{name: "one of three expired on arrival", lists: []time.Duration{day, day, -day}},
		{name: "standalone", lists: []time.Duration{0}, standalone: true, validating: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService(t, func(cfg *service.Config) { cfg.Standalone = tt.standalone })
			cfg := &config.Config{DatabasePath: t.TempDir(), ValidationSeed: testValidatorSeed}
			var publishers []tokenFixture
			for i := range tt.lists {
				publisher := newTokenFixture(t, byte(0x71+i), 3)
				publishers = append(publishers, publisher)
				cfg.Validators.ValidatorListKeys = append(cfg.Validators.ValidatorListKeys, hex.EncodeToString(publisher.masterPub[:]))
			}
			c, err := NewFromConfig(t.Context(), cfg, svc, nil, Resources{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Stop()) })

			apply := func(i int, sequence uint32, validity time.Duration) {
				t.Helper()
				publisher, err := newValidatorIdentityFromToken(publishers[i].tokenBlock)
				require.NoError(t, err)
				defer publisher.Close()
				blob, signature := signedValidatorList(t, publishers[i], c.identity.MasterKey, sequence, time.Now().Add(validity))
				want := validatorlist.Accepted
				if validity < 0 {
					want = validatorlist.Expired
				}
				got, _, _ := c.ValidatorList.ApplyList([]byte(base64.StdEncoding.EncodeToString(publisher.SerializedMfst)), blob, signature, 1, "site://")
				require.Equal(t, want, got)
			}
			for i, validity := range tt.lists {
				if validity != 0 {
					apply(i, 1, validity)
				}
			}

			c.Adaptor.SetOperatingMode(consensus.OpModeFull)
			engine := c.Engine.(*rcl.Engine)
			closed := svc.GetClosedLedger()
			round := consensus.RoundID{Seq: closed.Sequence() + 1, ParentHash: consensus.LedgerID(closed.Hash())}
			check := func(validating bool) {
				t.Helper()
				require.NoError(t, engine.StartRound(round, true))
				mode := consensus.ModeObserving
				if validating {
					mode = consensus.ModeProposing
				}
				require.Equal(t, validating, engine.IsValidating())
				require.Equal(t, mode, engine.Mode())
				require.Equal(t, consensus.OpModeFull, c.Adaptor.GetOperatingMode())
			}
			check(tt.validating)

			for i, validity := range tt.lists {
				if validity != day {
					apply(i, 2, day)
				}
			}
			check(true)
		})
	}
}
