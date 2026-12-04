package sponsor_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	checktx "github.com/LeJamon/go-xrpl/internal/tx/check"
	sponsortx "github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	trustsettx "github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestCheckCashReleasesSponsoredCreatorLine(t *testing.T) {
	for _, testCase := range []struct {
		name             string
		casherSponsors   bool
		sponsorsCheck    bool
		createCasherLine bool
		casherOwnerCount uint32
	}{
		{name: "other", casherOwnerCount: 1},
		{name: "casherSponsorsLine", casherSponsors: true, casherOwnerCount: 2},
		{name: "casherSponsorsLineAndCheck", casherSponsors: true, sponsorsCheck: true, casherOwnerCount: 2},
		{name: "casherSponsorsLineAndCreatesOwnLine", casherSponsors: true, createCasherLine: true, casherOwnerCount: 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			env, creator, casher, issuer, other := sponsorEnv(t)
			env.EnableFeature("Checks")
			env.Close()

			require.Equal(t, "tesSUCCESS", env.Submit(trustsettx.NewTrustSet(creator.Address, tx.NewIssuedAmountFromFloat64(100, "USD", issuer.Address))).Code)
			if !testCase.createCasherLine {
				require.Equal(t, "tesSUCCESS", env.Submit(trustsettx.NewTrustSet(casher.Address, tx.NewIssuedAmountFromFloat64(100, "USD", issuer.Address))).Code)
			}
			env.Close()
			env.PayIOU(issuer, creator, issuer, "USD", 50)
			env.Close()
			zero := trustsettx.NewTrustSet(creator.Address, tx.NewIssuedAmountFromFloat64(0, "USD", issuer.Address))
			require.Equal(t, "tesSUCCESS", env.Submit(zero).Code)
			env.Close()

			lineSponsor := other
			if testCase.casherSponsors {
				lineSponsor = casher
			}
			sponsored := uint32(1)
			if testCase.sponsorsCheck {
				sponsored = 2
			}
			lineKey := keylet.Line(creator.ID, issuer.ID, "USD")
			remaining := int32(sponsored)
			require.Equal(t, "tesSUCCESS", setSponsorship(env, lineSponsor, creator, 0, &remaining).Code)
			require.Equal(t, "tesSUCCESS", transferObject(env, creator, lineKey, lineSponsor, sponsortx.SponsorshipTransferFlagCreate).Code)
			env.Close()

			seq := env.Seq(creator)
			require.Equal(t, "tesSUCCESS", env.Submit(checktx.NewCheckCreate(creator.Address, casher.Address, tx.NewIssuedAmountFromFloat64(50, "USD", issuer.Address))).Code)
			env.Close()
			checkKey := keylet.Check(creator.ID, seq)
			if testCase.sponsorsCheck {
				require.Equal(t, "tesSUCCESS", transferObject(env, creator, checkKey, casher, sponsortx.SponsorshipTransferFlagCreate).Code)
				env.Close()
			}

			creatorBefore := accountState(t, env, creator)
			require.Equal(t, uint32(2), creatorBefore.OwnerCount)
			require.Equal(t, sponsored, creatorBefore.SponsoredOwnerCount)
			require.Equal(t, sponsored, accountState(t, env, lineSponsor).SponsoringOwnerCount)
			casherBefore := accountState(t, env, casher)
			require.Equal(t, testCase.casherOwnerCount, casherBefore.OwnerCount)

			cash := checktx.NewCheckCash(casher.Address, jtx.CheckID(creator, seq))
			cash.SetExactAmount(tx.NewIssuedAmountFromFloat64(50, "USD", issuer.Address))
			result := env.Submit(cash)

			require.Equal(t, "tesSUCCESS", result.Code)
			require.Equal(t, "tesSUCCESS", result.Metadata.TransactionResult.String())
			require.Equal(t, uint64(10), result.Fee)
			require.False(t, env.TrustLineExists(creator, issuer, "USD"))
			exists, err := env.Ledger().Exists(checkKey)
			require.NoError(t, err)
			require.False(t, exists)
			casherAfter := accountState(t, env, casher)
			require.Equal(t, casherBefore.Sequence+1, casherAfter.Sequence)
			require.Equal(t, casherBefore.Balance-result.Fee, casherAfter.Balance)
			expectedOwnerCount := casherBefore.OwnerCount
			if testCase.createCasherLine {
				expectedOwnerCount++
			}
			require.Equal(t, expectedOwnerCount, casherAfter.OwnerCount)
			require.True(t, env.TrustLineExists(casher, issuer, "USD"))
			require.Equal(t, uint32(0), accountState(t, env, lineSponsor).SponsoringOwnerCount)
			creatorAfter := accountState(t, env, creator)
			require.Equal(t, creatorBefore.Balance, creatorAfter.Balance)
			require.Equal(t, uint32(0), creatorAfter.SponsoredOwnerCount)
			require.Equal(t, uint32(0), creatorAfter.OwnerCount)
		})
	}
}
