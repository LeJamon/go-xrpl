package sponsor_test

import (
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	pd "github.com/LeJamon/go-xrpl/internal/testing/permissioneddomain"
	accounttx "github.com/LeJamon/go-xrpl/internal/tx/account"
	credtx "github.com/LeJamon/go-xrpl/internal/tx/credential"
	sponsortx "github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type sponsoredCredential struct {
	env      *jtx.TestEnv
	issuer   *jtx.Account
	subject  *jtx.Account
	sponsor  *jtx.Account
	other    *jtx.Account
	owner    *jtx.Account
	credType string
	key      keylet.Keylet
}

func newSponsoredCredential(t *testing.T, accepted, counterpartySponsors bool) sponsoredCredential {
	t.Helper()
	env, issuer, subject, sponsor, other := sponsorEnv(t)
	env.EnableFeature("Credentials")
	env.Close()

	credType := hex.EncodeToString([]byte("sponsored"))
	create := credtx.NewCredentialCreate(issuer.Address, subject.Address, credType)
	expiration := env.NowRipple() + 600
	create.Expiration = &expiration
	require.Equal(t, "tesSUCCESS", env.Submit(create).Code)
	env.Close()

	owner, counterparty := issuer, subject
	if accepted {
		require.Equal(t, "tesSUCCESS", env.Submit(credtx.NewCredentialAccept(subject.Address, issuer.Address, credType)).Code)
		env.Close()
		owner, counterparty = subject, issuer
	}
	if counterpartySponsors {
		sponsor = counterparty
	}

	rawType, err := hex.DecodeString(credType)
	require.NoError(t, err)
	key := keylet.Credential(subject.ID, issuer.ID, rawType)
	remaining := int32(1)
	require.Equal(t, "tesSUCCESS", setSponsorship(env, sponsor, owner, 0, &remaining).Code)
	require.Equal(t, "tesSUCCESS", transferObject(env, owner, key, sponsor, sponsortx.SponsorshipTransferFlagCreate).Code)
	env.Close()

	got, ok := objectSponsor(t, env, key)
	require.True(t, ok)
	require.Equal(t, sponsor.Address, got)
	require.Equal(t, uint32(1), accountState(t, env, sponsor).SponsoringOwnerCount)
	require.Equal(t, uint32(1), accountState(t, env, owner).SponsoredOwnerCount)

	return sponsoredCredential{
		env: env, issuer: issuer, subject: subject, sponsor: sponsor, other: other,
		owner: owner, credType: credType, key: key,
	}
}

func (c sponsoredCredential) expire() {
	c.env.AdvanceTime(11 * time.Minute)
	c.env.Close()
	c.env.Close()
}

func (c sponsoredCredential) requireReleased(t *testing.T, ownerCountBefore uint32) {
	t.Helper()
	exists, err := c.env.Ledger().Exists(c.key)
	require.NoError(t, err)
	require.False(t, exists)
	require.False(t, ownerDirectoryContains(t, c.env, c.issuer, c.key.Key))
	require.False(t, ownerDirectoryContains(t, c.env, c.subject, c.key.Key))
	require.Equal(t, uint32(0), accountState(t, c.env, c.sponsor).SponsoringOwnerCount)
	owner := accountState(t, c.env, c.owner)
	require.Equal(t, uint32(0), owner.SponsoredOwnerCount)
	require.Equal(t, ownerCountBefore-1, owner.OwnerCount)
}

func TestExpiredSponsoredCredentialDelete(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		for _, deleter := range []string{"sponsor", "counterpartySponsor", "other"} {
			t.Run(fmt.Sprintf("accepted=%t/%s", accepted, deleter), func(t *testing.T) {
				c := newSponsoredCredential(t, accepted, deleter == "counterpartySponsor")
				c.expire()
				by := c.other
				if deleter != "other" {
					by = c.sponsor
				}
				ownerCountBefore := accountState(t, c.env, c.owner).OwnerCount
				sequenceBefore := accountState(t, c.env, by).Sequence

				del := credtx.NewCredentialDelete(by.Address, c.credType)
				del.Issuer = c.issuer.Address
				del.Subject = c.subject.Address
				result := c.env.Submit(del)

				require.Equal(t, "tesSUCCESS", result.Code)
				require.Equal(t, "tesSUCCESS", result.Metadata.TransactionResult.String())
				require.Equal(t, sequenceBefore+1, accountState(t, c.env, by).Sequence)
				c.requireReleased(t, ownerCountBefore)
			})
		}
	}
}

func TestSponsoredCredentialDeleteByOwner(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%t", accepted), func(t *testing.T) {
			c := newSponsoredCredential(t, accepted, false)
			before := accountState(t, c.env, c.owner)
			del := credtx.NewCredentialDelete(c.owner.Address, c.credType)
			del.Issuer, del.Subject = c.issuer.Address, c.subject.Address
			jtx.RequireTxSuccess(t, c.env.Submit(del))
			c.requireReleased(t, before.OwnerCount)
		})
	}
}

func TestAccountDeleteReleasesSponsoredCredential(t *testing.T) {
	c := newSponsoredCredential(t, false, false)
	c.env.IncLedgerSeqForAccDel(c.subject)
	ownerCount := c.env.OwnerCount(c.owner)
	del := accounttx.NewAccountDelete(c.subject.Address, c.sponsor.Address)
	del.Fee = fmt.Sprint(c.env.ReserveIncrement())
	jtx.RequireTxSuccess(t, c.env.Submit(del))
	jtx.RequireLedgerEntryNotExists(t, c.env, keylet.Account(c.subject.ID))
	c.requireReleased(t, ownerCount)
}

func TestDomainPaymentReleasesSenderSponsoredCredential(t *testing.T) {
	c := newSponsoredCredential(t, false, false)
	c.env.EnableFeature("PermissionedDomains")
	c.env.EnableFeature("PermissionedDEX")
	c.env.EnableFeature("fixCleanup3_4_0")
	c.env.Close()
	jtx.RequireTxSuccess(t, c.env.Submit(credtx.NewCredentialCreate(c.subject.Address, c.subject.Address, c.credType)))
	domain := keylet.PermissionedDomain(c.sponsor.ID, c.env.Seq(c.sponsor))
	jtx.RequireTxSuccess(t, c.env.Submit(pd.DomainSet(c.sponsor).
		Credential(c.issuer, c.credType).Credential(c.subject, c.credType).Build()))
	c.expire()

	ownerCount := c.env.OwnerCount(c.owner)
	jtx.RequireTxSuccess(t, c.env.Submit(payment.Pay(c.sponsor, c.subject, 1_000_000).
		DomainID(hex.EncodeToString(domain.Key[:])).Build()))
	c.requireReleased(t, ownerCount)
}

func TestExpiredCredentialAcceptBySponsorReleasesReserve(t *testing.T) {
	env, issuer, subject, _, _ := sponsorEnv(t)
	env.EnableFeature("Credentials")
	env.Close()

	credType := hex.EncodeToString([]byte("sponsored"))
	create := credtx.NewCredentialCreate(issuer.Address, subject.Address, credType)
	expiration := env.NowRipple() + 20
	create.Expiration = &expiration
	require.Equal(t, "tesSUCCESS", env.Submit(create).Code)
	env.Close()

	rawType, err := hex.DecodeString(credType)
	require.NoError(t, err)
	key := keylet.Credential(subject.ID, issuer.ID, rawType)
	remaining := int32(1)
	require.Equal(t, "tesSUCCESS", setSponsorship(env, subject, issuer, 0, &remaining).Code)
	require.Equal(t, "tesSUCCESS", transferObject(env, issuer, key, subject, sponsortx.SponsorshipTransferFlagCreate).Code)
	env.Close()
	require.Equal(t, uint32(1), accountState(t, env, subject).SponsoringOwnerCount)

	env.AdvanceTime(60 * time.Second)
	env.Close()
	env.Close()

	issuerOwnerCount := accountState(t, env, issuer).OwnerCount
	subjectBefore := accountState(t, env, subject)
	result := env.Submit(credtx.NewCredentialAccept(subject.Address, issuer.Address, credType))

	require.Equal(t, "tecEXPIRED", result.Code)
	require.Equal(t, "tecEXPIRED", result.Metadata.TransactionResult.String())
	exists, err := env.Ledger().Exists(key)
	require.NoError(t, err)
	require.False(t, exists)
	subjectAfter := accountState(t, env, subject)
	require.Equal(t, subjectBefore.Sequence+1, subjectAfter.Sequence)
	require.Equal(t, subjectBefore.Balance-result.Fee, subjectAfter.Balance)
	require.Equal(t, uint32(0), subjectAfter.SponsoringOwnerCount)
	issuerAfter := accountState(t, env, issuer)
	require.Equal(t, uint32(0), issuerAfter.SponsoredOwnerCount)
	require.Equal(t, issuerOwnerCount-1, issuerAfter.OwnerCount)
}
