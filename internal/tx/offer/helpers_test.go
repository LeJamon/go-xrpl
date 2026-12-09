package offer

import (
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
)

func legacyOfferNumberContext() state.NumberContext {
	return state.NewNumberContext(state.MantissaScaleSmall, false)
}

func offerDivRoundStrict(num, den tx.Amount, native bool, currency, issuer string, roundUp bool) tx.Amount {
	return offerDivRoundStrictWithNumberContext(num, den, native, currency, issuer, roundUp, legacyOfferNumberContext())
}

func offerMulRound(v1, v2 tx.Amount, native bool, currency, issuer string, roundUp bool) tx.Amount {
	return offerMulRoundWithNumberContext(v1, v2, native, currency, issuer, roundUp, legacyOfferNumberContext())
}

func offerMulRoundLike(v1, v2, resultAsset tx.Amount, roundUp bool) tx.Amount {
	return offerMulRoundLikeWithNumberContext(v1, v2, resultAsset, roundUp, legacyOfferNumberContext())
}

func offerDivRoundStrictLike(num, den, resultAsset tx.Amount, roundUp bool) tx.Amount {
	return offerDivRoundStrictLikeWithNumberContext(num, den, resultAsset, roundUp, legacyOfferNumberContext())
}
