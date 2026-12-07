package service

import (
	"context"
	"math"
	"strconv"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/stretchr/testify/require"
)

func TestGetBookOffersMPTFunding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		funds    int64
		offer    int64
		fee      uint16
		wantGets string
		wantPays string
	}{
		{"partial offer", 80, 100, 25_000, "64", "6400000"},
		{"large balance", 300_000_000_000_000_000, 300_000_000_000_000_000, 50_000, "200000000000000000", "6666667"},
		{"maximum fee", 6_000_000_000_000_000_000, 6_000_000_000_000_000_000, 50_000, "4000000000000000000", "6666667"},
		{"minimum fee", 9_000_000_000_000_000_000, 9_000_000_000_000_000_000, 1, "8999910000899991000", "9999900"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newOfferTestService(t)
			issuerAddr, issuer := addressFromBytes(t, 0x61)
			ownerAddr, owner := addressFromBytes(t, 0x71)
			insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)
			insertAccountRoot(t, svc, ownerAddr, 1_000_000_000, 0)

			maximum := uint64(math.MaxInt64)
			id := keylet.MakeMPTID(7, issuer)
			issuance := &state.MPTokenIssuanceData{
				Issuer:            issuer,
				Sequence:          7,
				OutstandingAmount: uint64(tc.funds),
				TransferFee:       tc.fee,
				MaximumAmount:     &maximum,
			}
			issuanceData, err := state.SerializeMPTokenIssuance(issuance)
			require.NoError(t, err)
			require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))

			holdingData, err := state.SerializeMPToken(&state.MPTokenData{
				Account:           owner,
				MPTokenIssuanceID: id,
				MPTAmount:         uint64(tc.funds),
			})
			require.NoError(t, err)
			require.NoError(t, svc.openLedger.Insert(keylet.MPTokenByID(id, owner), holdingData))

			idString := mptutil.EncodeID(id)
			mptModel := state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString)
			insertOffer(t, svc, ownerAddr, 1,
				tx.NewXRPAmount(10_000_000),
				state.NewMPTAmountWithIssuanceID(tc.offer, issuerAddr, idString),
			)

			result, err := svc.GetBookOffers(
				context.Background(), mptModel, tx.NewXRPAmount(0), "", "", "current", 10, "", false,
			)
			require.NoError(t, err)
			require.Len(t, result.Offers, 1)
			offer := result.Offers[0]
			require.Equal(t, strconv.FormatInt(tc.funds, 10), offer.OwnerFunds)
			require.Equal(t, map[string]string{
				"mpt_issuance_id": idString,
				"value":           tc.wantGets,
			}, offer.TakerGetsFunded)
			require.Equal(t, tc.wantPays, offer.TakerPaysFunded)
		})
	}
}

func TestGetBookOffersCapsFundedPaysAtXRPMaximum(t *testing.T) {
	svc := newOfferTestService(t)
	issuer, _ := addressFromBytes(t, 0x61)
	owner, _ := addressFromBytes(t, 0x71)
	insertAccountRoot(t, svc, issuer, 1_000_000_000, 0)
	insertAccountRoot(t, svc, owner, 1_000_000_000, 0)
	insertTrustLine(t, svc, owner, issuer, "USD", "9.999999999999994")
	gets := tx.NewIssuedAmount(9_999_999_999_999_995, -15, "USD", issuer)
	pays := tx.NewXRPAmount(int64(state.MaxNativeDrops))
	insertOffer(t, svc, owner, 1, pays, gets)

	result, err := svc.GetBookOffers(context.Background(), gets, pays, "", "", "current", 10, "", false)
	require.NoError(t, err)
	require.Len(t, result.Offers, 1)
	require.Equal(t, "100000000000000000", result.Offers[0].TakerPaysFunded)
	require.Equal(t, map[string]string{
		"currency": "USD",
		"issuer":   issuer,
		"value":    "9.999999999999994",
	}, result.Offers[0].TakerGetsFunded)
}

func TestGetBookOffersMPTFundedPays(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(map[bool]string{false: "funded", true: "globally frozen"}[locked], func(t *testing.T) {
			svc := newOfferTestService(t)
			issuerAddr, issuer := addressFromBytes(t, 0x62)
			ownerAddr, _ := addressFromBytes(t, 0x72)
			insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)
			insertAccountRoot(t, svc, ownerAddr, 10_000_080, 0)

			maximum := uint64(1_000)
			flags := uint32(0)
			if locked {
				flags = entry.LsfMPTLocked
			}
			id := keylet.MakeMPTID(8, issuer)
			issuanceData, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
				Issuer:        issuer,
				Sequence:      8,
				MaximumAmount: &maximum,
				Flags:         flags,
			})
			require.NoError(t, err)
			require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))

			idString := mptutil.EncodeID(id)
			mptModel := state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString)
			insertOffer(t, svc, ownerAddr, 1,
				state.NewMPTAmountWithIssuanceID(1_000, issuerAddr, idString),
				tx.NewXRPAmount(100),
			)

			result, err := svc.GetBookOffers(
				context.Background(), tx.NewXRPAmount(0), mptModel, "", "", "current", 10, "", false,
			)
			require.NoError(t, err)
			require.Len(t, result.Offers, 1)
			offer := result.Offers[0]
			funds, pays := "80", "800"
			if locked {
				funds, pays = "0", "0"
			}
			require.Equal(t, funds, offer.OwnerFunds)
			require.Equal(t, funds, offer.TakerGetsFunded)
			require.Equal(t, map[string]string{
				"mpt_issuance_id": idString,
				"value":           pays,
			}, offer.TakerPaysFunded)
		})
	}
}

func TestGetBookOffersIssuerOwnedMPTAtIssuanceLimit(t *testing.T) {
	svc := newOfferTestService(t)
	issuerAddr, issuer := addressFromBytes(t, 0x63)
	insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)

	maximum := uint64(100)
	id := keylet.MakeMPTID(9, issuer)
	issuanceData, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer:            issuer,
		Sequence:          9,
		OutstandingAmount: maximum,
		MaximumAmount:     &maximum,
	})
	require.NoError(t, err)
	require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))

	idString := mptutil.EncodeID(id)
	mptModel := state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString)
	insertOffer(t, svc, issuerAddr, 1,
		tx.NewXRPAmount(10_000_000),
		state.NewMPTAmountWithIssuanceID(100, issuerAddr, idString),
	)

	result, err := svc.GetBookOffers(
		context.Background(), mptModel, tx.NewXRPAmount(0), "", "", "current", 10, "", false,
	)
	require.NoError(t, err)
	require.Len(t, result.Offers, 1)
	require.Equal(t, "0", result.Offers[0].OwnerFunds)
	require.Equal(t, map[string]string{
		"mpt_issuance_id": idString,
		"value":           "0",
	}, result.Offers[0].TakerGetsFunded)
	require.Equal(t, "0", result.Offers[0].TakerPaysFunded)
}

func TestGetBookOffersIssuerOwnedMPTUsesRunningIssuanceHeadroom(t *testing.T) {
	svc := newOfferTestService(t)
	issuerAddr, issuer := addressFromBytes(t, 0x65)
	insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)

	maximum := uint64(100)
	id := keylet.MakeMPTID(11, issuer)
	issuanceData, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer:            issuer,
		Sequence:          11,
		OutstandingAmount: 40,
		TransferFee:       25_000,
		MaximumAmount:     &maximum,
	})
	require.NoError(t, err)
	require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))

	idString := mptutil.EncodeID(id)
	mptModel := state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString)
	insertOffer(t, svc, issuerAddr, 1,
		tx.NewXRPAmount(10_000_000),
		state.NewMPTAmountWithIssuanceID(20, issuerAddr, idString),
	)
	insertOffer(t, svc, issuerAddr, 2,
		tx.NewXRPAmount(80_000_000),
		state.NewMPTAmountWithIssuanceID(80, issuerAddr, idString),
	)

	result, err := svc.GetBookOffers(
		context.Background(), mptModel, tx.NewXRPAmount(0), "", "", "current", 10, "", false,
	)
	require.NoError(t, err)
	require.Len(t, result.Offers, 2)
	first, second := result.Offers[0], result.Offers[1]
	require.Equal(t, "60", first.OwnerFunds)
	require.Nil(t, first.TakerGetsFunded)
	require.Nil(t, first.TakerPaysFunded)
	require.Empty(t, second.OwnerFunds)
	require.Equal(t, map[string]string{
		"mpt_issuance_id": idString,
		"value":           "40",
	}, second.TakerGetsFunded)
	require.Equal(t, "40000000", second.TakerPaysFunded)
}

func TestGetBookOffersMPTRejectsUnauthorizedHolding(t *testing.T) {
	svc := newOfferTestService(t)
	issuerAddr, issuer := addressFromBytes(t, 0x66)
	ownerAddr, owner := addressFromBytes(t, 0x76)
	insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)
	insertAccountRoot(t, svc, ownerAddr, 1_000_000_000, 0)

	maximum := uint64(100)
	id := keylet.MakeMPTID(12, issuer)
	issuanceData, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer:            issuer,
		Sequence:          12,
		OutstandingAmount: 50,
		MaximumAmount:     &maximum,
		Flags:             entry.LsfMPTRequireAuth,
	})
	require.NoError(t, err)
	require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))
	holdingData, err := state.SerializeMPToken(&state.MPTokenData{
		Account:           owner,
		MPTokenIssuanceID: id,
		MPTAmount:         50,
	})
	require.NoError(t, err)
	require.NoError(t, svc.openLedger.Insert(keylet.MPTokenByID(id, owner), holdingData))

	idString := mptutil.EncodeID(id)
	mptModel := state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString)
	insertOffer(t, svc, ownerAddr, 1,
		tx.NewXRPAmount(10_000_000),
		state.NewMPTAmountWithIssuanceID(50, issuerAddr, idString),
	)

	result, err := svc.GetBookOffers(
		context.Background(), mptModel, tx.NewXRPAmount(0), "", "", "current", 10, "", false,
	)
	require.NoError(t, err)
	require.Len(t, result.Offers, 1)
	require.Equal(t, "0", result.Offers[0].OwnerFunds)
	require.Equal(t, map[string]string{
		"mpt_issuance_id": idString,
		"value":           "0",
	}, result.Offers[0].TakerGetsFunded)
	require.Equal(t, "0", result.Offers[0].TakerPaysFunded)
}

func TestMultiplyByDirRateUsesRPCNumberSemantics(t *testing.T) {
	prototype := state.NewMPTAmountWithIssuanceID(
		100,
		"",
		"00000004AE123A8556F3CF91154711376AFB0F894F832B3D",
	)
	tests := []struct {
		name       string
		getsFunded int64
		rate       int64
		want       int64
	}{
		{name: "below half", getsFunded: 3, rate: 4, want: 1},
		{name: "tie to even", getsFunded: 5, rate: 5, want: 2},
		{name: "tie to odd", getsFunded: 3, rate: 5, want: 2},
		{name: "above half", getsFunded: 3, rate: 6, want: 2},
	}

	for _, test := range tests {
		dirRate := tx.NewIssuedAmount(test.rate, -1, "", "")
		got, ok := cappedBookProduct(tx.NewXRPAmount(test.getsFunded), dirRate, prototype).MPTRaw()
		require.True(t, ok)
		require.Equalf(t, test.want, got, "%s", test.name)
	}
}

func TestMultiplyByDirRatePreservesLargeMPTPrecision(t *testing.T) {
	issuanceID := "00000004AE123A8556F3CF91154711376AFB0F894F832B3D"
	amount := state.NewMPTAmountWithIssuanceID(math.MaxInt64, "", issuanceID)
	dirRate := tx.NewIssuedAmount(1, 0, "", "")

	got, ok := cappedBookProduct(amount, dirRate, amount).MPTRaw()
	require.True(t, ok)
	require.Equal(t, int64(math.MaxInt64), got)
}

func TestCappedBookProductXRPBoundary(t *testing.T) {
	const issuanceID = "00000004AE123A8556F3CF91154711376AFB0F894F832B3D"
	const limit = int64(state.MaxNativeDrops)
	rate := tx.NewIssuedAmount(1, 0, "", "")
	xrp := tx.NewXRPAmount(limit)
	atLimit := state.NewMPTAmountWithIssuanceID(limit, "", issuanceID)
	require.Equal(t, limit, cappedBookProduct(atLimit, rate, xrp).Drops())

	aboveLimit := state.NewMPTAmountWithIssuanceID(limit+1, "", issuanceID)
	require.Equal(t, limit, cappedBookProduct(aboveLimit, rate, xrp).Drops())
}

func TestNewDirRateUsesRPCNumberSemantics(t *testing.T) {
	const mantissa = uint64(10_000_000_000_000_015)
	quality := uint64(84)<<56 | mantissa // exponent -16
	got := newDirRate(quality, tx.NewXRPAmount(0))

	require.Equal(t, int64(1_000_000_000_000_002), got.Mantissa())
	require.Equal(t, -15, got.Exponent())
}

func TestGetBookOffersMPTFundedPaysNearestEven(t *testing.T) {
	svc := newOfferTestService(t)
	issuerAddr, issuer := addressFromBytes(t, 0x64)
	ownerAddr, _ := addressFromBytes(t, 0x74)
	insertAccountRoot(t, svc, ownerAddr, 10_000_003, 0)

	id := keylet.MakeMPTID(10, issuer)
	idString := mptutil.EncodeID(id)
	mptModel := state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString)
	insertOffer(t, svc, ownerAddr, 1,
		state.NewMPTAmountWithIssuanceID(3, issuerAddr, idString),
		tx.NewXRPAmount(6),
	)

	result, err := svc.GetBookOffers(
		context.Background(), tx.NewXRPAmount(0), mptModel, "", "", "current", 10, "", false,
	)
	require.NoError(t, err)
	require.Len(t, result.Offers, 1)
	require.Equal(t, "3", result.Offers[0].TakerGetsFunded)
	require.Equal(t, map[string]string{
		"mpt_issuance_id": idString,
		"value":           "2",
	}, result.Offers[0].TakerPaysFunded)
}

func TestGetBookOffersMPTTransferFeeConsumesRoundedBalance(t *testing.T) {
	for _, test := range []struct {
		name   string
		first  int64
		second string
	}{
		{"fraction rounds up", 3, "60"},
		{"even tie rounds up", 2, "61"},
		{"odd tie rounds up", 6, "57"},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc := newOfferTestService(t)
			issuerAddr, issuer := addressFromBytes(t, 0x61)
			ownerAddr, owner := addressFromBytes(t, 0x71)
			insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)
			insertAccountRoot(t, svc, ownerAddr, 1_000_000_000, 0)
			id := keylet.MakeMPTID(7, issuer)
			issuanceData, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
				Issuer: issuer, Sequence: 7, OutstandingAmount: 80, TransferFee: 25_000,
			})
			require.NoError(t, err)
			require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))
			holdingData, err := state.SerializeMPToken(&state.MPTokenData{
				Account: owner, MPTokenIssuanceID: id, MPTAmount: 80,
			})
			require.NoError(t, err)
			require.NoError(t, svc.openLedger.Insert(keylet.MPTokenByID(id, owner), holdingData))
			idString := mptutil.EncodeID(id)
			for i, amount := range []int64{test.first, 100} {
				insertOffer(t, svc, ownerAddr, uint32(i+1), tx.NewXRPAmount(amount*1_000_000), state.NewMPTAmountWithIssuanceID(amount, issuerAddr, idString))
			}
			result, err := svc.GetBookOffers(context.Background(), state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString), tx.NewXRPAmount(0), "", "", "current", 10, "", false)
			require.NoError(t, err)
			require.Len(t, result.Offers, 2)
			require.Equal(t, "80", result.Offers[0].OwnerFunds)
			require.Nil(t, result.Offers[0].TakerGetsFunded)
			require.Empty(t, result.Offers[1].OwnerFunds)
			require.Equal(t, map[string]string{"mpt_issuance_id": idString, "value": test.second}, result.Offers[1].TakerGetsFunded)
		})
	}
}

// Based on rippled OfferMPT_test.cpp (XRPLF/rippled#8213): with the smallest
// transfer fee, a maker holding 3 MPT pays 2 for its first 1-MPT offer, which
// leaves nothing for the second.
func TestGetBookOffersMPTSmallestTransferFeeRoundsOwnerCostUp(t *testing.T) {
	svc := newOfferTestService(t)
	issuerAddr, issuer := addressFromBytes(t, 0x62)
	ownerAddr, owner := addressFromBytes(t, 0x72)
	insertAccountRoot(t, svc, issuerAddr, 1_000_000_000, 0)
	insertAccountRoot(t, svc, ownerAddr, 1_000_000_000, 0)
	id := keylet.MakeMPTID(9, issuer)
	issuanceData, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 9, OutstandingAmount: 3, TransferFee: 1,
	})
	require.NoError(t, err)
	require.NoError(t, svc.openLedger.Insert(keylet.MPTIssuance(id), issuanceData))
	holdingData, err := state.SerializeMPToken(&state.MPTokenData{
		Account: owner, MPTokenIssuanceID: id, MPTAmount: 3,
	})
	require.NoError(t, err)
	require.NoError(t, svc.openLedger.Insert(keylet.MPTokenByID(id, owner), holdingData))
	idString := mptutil.EncodeID(id)
	for seq := uint32(1); seq <= 2; seq++ {
		insertOffer(t, svc, ownerAddr, seq, tx.NewXRPAmount(1_000_000), state.NewMPTAmountWithIssuanceID(1, issuerAddr, idString))
	}

	result, err := svc.GetBookOffers(context.Background(), state.NewMPTAmountWithIssuanceID(0, issuerAddr, idString), tx.NewXRPAmount(0), "", "", "current", 10, "", false)
	require.NoError(t, err)
	require.Len(t, result.Offers, 2)
	require.Equal(t, "3", result.Offers[0].OwnerFunds)
	require.Nil(t, result.Offers[0].TakerGetsFunded)
	require.Nil(t, result.Offers[0].TakerPaysFunded)
	require.Equal(t, map[string]string{"mpt_issuance_id": idString, "value": "0"}, result.Offers[1].TakerGetsFunded)
	require.Equal(t, "0", result.Offers[1].TakerPaysFunded)
}
