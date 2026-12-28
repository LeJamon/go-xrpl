package sponsor_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/applystate"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	paymenttx "github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/proposal"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestFeePayerKeepsProposalReserveRelease(t *testing.T) {
	const fee = 10
	tests := []struct {
		name     string
		amount   int64
		unfunded bool
		violate  bool
		want     string
	}{
		{name: "success", amount: 1_000_000, want: "tesSUCCESS"},
		{name: "preclaim tec", amount: 1, unfunded: true, want: "tecNO_DST_INSUF_XRP"},
		{name: "apply tec", amount: 1_000_000_000_000, want: "tecUNFUNDED_PAYMENT"},
		{name: "invariant reset", amount: 1_000_000, violate: true, want: "tecINVARIANT_FAILED"},
	}
	for _, payerRole := range []string{"delegate", "sponsor"} {
		for _, test := range tests {
			t.Run(payerRole+"/"+test.name, func(t *testing.T) {
				env, owner, destination, payer, _ := sponsorEnv(t)
				env.EnableFeature("Cosign")
				if test.unfunded {
					destination = jtx.NewAccount("unfunded")
				}
				payment := paymenttx.NewPayment(owner.Address, destination.Address, tx.NewXRPAmount(test.amount))
				payment.Fee = "10"
				if payerRole == "delegate" {
					grantDelegatePermission(t, env, owner, payer, "Payment")
					payment.Delegate = payer.Address
				} else {
					env.SetSignerList(owner, 1, []jtx.TestSigner{{Account: payer, Weight: 1}})
					flags := tx.SpfSponsorFee
					payment.Sponsor, payment.SponsorFlags = payer.Address, &flags
				}
				ticket := env.CreateTickets(owner, 1)
				env.Close()
				jtx.WithTicketSeq(payment, ticket)

				proposed, err := payment.Flatten()
				require.NoError(t, err)
				proposed["SigningPubKey"] = ""
				jtx.RequireTxSuccess(t, env.Submit(
					proposal.NewTransactionProposalCreate(payer.Address, proposed, env.NowRipple()+1000)))
				env.Close()

				ticketKey := keylet.Ticket(owner.ID, ticket)
				proposalKey := keylet.TransactionProposal(owner.ID, ticket)
				require.True(t, env.LedgerEntryExists(ticketKey))
				require.True(t, env.LedgerEntryExists(proposalKey))
				require.Equal(t, uint32(2), env.OwnerCount(owner))
				require.Equal(t, uint32(5), env.OwnerCount(payer))
				payerBalance := env.Balance(payer)

				if test.violate {
					env.SetInvariantViolationHook(func(result ter.Result, _ *applystate.ApplyStateTable) *txengine.InvariantViolationValue {
						if result == ter.TesSUCCESS {
							return txengine.NewInvariantViolation("Injected", "forced violation")
						}
						return nil
					})
				}
				signer := payer
				if payerRole == "sponsor" {
					attachSponsorSignature(t, env, payment, owner, payer)
					signer = owner
				}
				result := env.SubmitSignedWith(payment, signer)

				require.Equal(t, test.want, result.Code)
				require.True(t, result.Applied)
				require.False(t, env.LedgerEntryExists(ticketKey))
				require.False(t, env.LedgerEntryExists(proposalKey))
				require.Equal(t, payerBalance-fee, env.Balance(payer))
				require.Equal(t, uint32(1), env.OwnerCount(owner))
				require.Zero(t, env.OwnerCount(payer))
			})
		}
	}
}
