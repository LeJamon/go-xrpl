package nft_test

import (
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireSerializedResult(t *testing.T, result jtx.TxResult, expectedCode string) {
	t.Helper()
	assert.Equal(t, expectedCode, result.Code)
	require.True(t, result.Applied)
	require.NotNil(t, result.Metadata)

	metadataBlob, err := tx.SerializeMetadata(result.Metadata)
	require.NoError(t, err)
	decoded, err := binarycodec.Decode(hex.EncodeToString(metadataBlob))
	require.NoError(t, err)
	assert.Equal(t, expectedCode, decoded["TransactionResult"])
}

func TestNFTokenMintOfferPreclaimOrder(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("NFTokenMintOffer")
	env.EnableFeature("fixEnforceNFTokenTrustlineV2")

	issuer := jtx.NewAccount("issuer")
	minter := jtx.NewAccount("minter")
	refusing := jtx.NewAccount("refusing")
	eligible := jtx.NewAccount("eligible")
	missing := jtx.NewAccount("missing")
	env.Fund(issuer, minter, refusing, eligible)
	env.Close()

	// Leave the minter's USD trust line unauthorized so the destination decides which error wins.
	jtx.RequireTxSuccess(t, env.Submit(accountset.AccountSet(issuer).RequireAuth().Build()))
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(minter, issuer.IOU("USD", 1000)).Build()))
	env.EnableDisallowIncomingNFTokenOffer(refusing)
	env.Close()

	nftID := nft.GetNextNFTokenID(env, minter, 0, 0, 0)
	ordinaryMint := env.SubmitSigned(nft.NFTokenMint(minter, 0).Build())
	requireSerializedResult(t, ordinaryMint, "tesSUCCESS")
	env.Close()

	amount := issuer.IOU("USD", 10)
	for _, tc := range []struct {
		name        string
		destination *jtx.Account
		wantCode    string
	}{
		{"missing", missing, "tecNO_DST"},
		{"refusing", refusing, "tecNO_PERMISSION"},
		{"eligible", eligible, "tecNO_AUTH"},
	} {
		t.Run("standaloneOffer/"+tc.name, func(t *testing.T) {
			offer := nft.NFTokenCreateSellOffer(minter, nftID, amount).Destination(tc.destination)
			requireSerializedResult(t, env.SubmitSigned(offer.Build()), tc.wantCode)
		})
		t.Run("mintWithOffer/"+tc.name, func(t *testing.T) {
			mint := nft.NFTokenMint(minter, 0).Amount(amount).Destination(tc.destination)
			requireSerializedResult(t, env.SubmitSigned(mint.Build()), tc.wantCode)
		})
	}
}

func TestNFTokenOfferMPTPreclaimOrder(t *testing.T) {
	account := jtx.NewAccount("minter")
	other := jtx.NewAccount("other")
	missing := jtx.NewAccount("missing")
	for _, tc := range []struct {
		name        string
		issuer      [20]byte
		expiration  uint32
		destination *jtx.Account
		want        string
	}{
		{name: "nonissuer freeze check", issuer: other.ID, want: jtx.TefEXCEPTION},
		{name: "invalid issuer", want: jtx.TemBAD_CURRENCY},
		{name: "expiration before freeze", issuer: other.ID, expiration: 1, want: jtx.TecEXPIRED},
		{name: "issuer destination before trustline V2", issuer: account.ID, destination: missing, want: jtx.TecNO_DST},
		{name: "issuer trustline V2", issuer: account.ID, want: jtx.TefEXCEPTION},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("NFTokenMintOffer")
			env.EnableFeature("fixCleanup3_4_0")
			env.EnableFeature("fixEnforceNFTokenTrustlineV2")
			env.Fund(account)
			env.Close()
			tokenID := nft.GetNextNFTokenID(env, account, 0, 0, 0)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(account, 0).Build()))
			env.Close()
			issuance := keylet.MakeMPTID(1, tc.issuer)
			price := state.NewMPTAmountWithIssuanceID(1, "", mptutil.EncodeID(issuance))
			create := nft.NFTokenCreateSellOffer(account, tokenID, price).Fee(env.BaseFee())
			mint := nft.NFTokenMint(account, 0).Amount(price).Fee(env.BaseFee())
			if tc.expiration != 0 {
				create.Expiration(tc.expiration)
				mint.Expiration(tc.expiration)
			}
			if tc.destination != nil {
				create.Destination(tc.destination)
				mint.Destination(tc.destination)
			}

			for _, operation := range []struct {
				name string
				txn  tx.Transaction
			}{
				{"create", create.Build()},
				{"mint", mint.Build()},
			} {
				t.Run(operation.name, func(t *testing.T) {
					seq, balance := env.Seq(account), env.Balance(account)
					owners, minted := env.OwnerCount(account), env.MintedCount(account)
					result := env.SubmitSignedBinary(operation.txn)
					require.Equal(t, tc.want, result.Code)
					require.Equal(t, owners, env.OwnerCount(account))
					require.Equal(t, minted, env.MintedCount(account))
					jtx.RequireLedgerEntryNotExists(t, env, keylet.NFTokenOffer(account.ID, seq))
					if tc.want == jtx.TecEXPIRED || tc.want == jtx.TecNO_DST {
						require.True(t, result.Applied)
						require.Equal(t, seq+1, env.Seq(account))
						require.Equal(t, balance-env.BaseFee(), env.Balance(account))
					} else {
						require.False(t, result.Applied)
						require.Equal(t, seq, env.Seq(account))
						require.Equal(t, balance, env.Balance(account))
					}
				})
			}
		})
	}
}

func TestNFTokenOfferHistoricalXRPPrice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cleanup bool
	}{
		{"before cleanup", false},
		{"after cleanup", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("NFTokenMintOffer")
			if tc.cleanup {
				env.EnableFeature("fixCleanup3_2_0")
			} else {
				env.DisableFeature("fixCleanup3_2_0")
			}
			seller := jtx.NewAccount("seller")
			env.Fund(seller)
			env.Close()
			id := nft.GetNextNFTokenID(env, seller, 0, 0, 0)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(seller, 0).Build()))
			env.Close()

			price := tx.NewXRPAmount(int64(state.MaxNativeDrops) + 1)
			for _, operation := range []struct {
				name string
				txn  tx.Transaction
			}{
				{"create", nft.NFTokenCreateSellOffer(seller, id, price).Fee(env.BaseFee()).Build()},
				{"mint", nft.NFTokenMint(seller, 0).Amount(price).Fee(env.BaseFee()).Build()},
			} {
				t.Run(operation.name, func(t *testing.T) {
					seq := env.Seq(seller)
					key := keylet.NFTokenOffer(seller.ID, seq)
					result := env.SubmitSignedBinary(operation.txn)
					if tc.cleanup {
						require.Equal(t, jtx.TemBAD_AMOUNT, result.Code)
						require.False(t, result.Applied)
						jtx.RequireLedgerEntryNotExists(t, env, key)
						return
					}
					jtx.RequireTxSuccess(t, result)
					raw, err := env.LedgerEntry(key)
					require.NoError(t, err)
					offer, err := state.ParseNFTokenOffer(raw)
					require.NoError(t, err)
					require.Equal(t, price, offer.Amount)
					metadata, err := tx.SerializeMetadata(result.Metadata)
					require.NoError(t, err)
					require.NotEmpty(t, metadata)
					env.Close()
				})
			}
		})
	}
}
