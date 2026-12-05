package pathfinder

import (
	"sort"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// ComputePathRanks evaluates all discovered paths and ranks them by quality,
// liquidity, and length. Subtracts default path liquidity first.
// Reference: rippled Pathfinder::computePathRanks()
func (pf *Pathfinder) ComputePathRanks(maxPaths int) {
	pf.pathRanks = nil

	// Reference: rippled mRemainingAmount = convertAmount(mDstAmount, convert_all_)
	// For convert_all_ (partial payments), use the largest possible amount
	// to find maximum liquidity. Otherwise use the exact destination amount.
	convertedAmount := pf.dstAmount
	if pf.convertAll {
		convertedAmount = largestAmount(pf.dstAmount)
	}

	// Try default path first to see how much it can deliver
	// (empty paths = default path only)
	defaultRC := payment.RippleCalculate(
		payment.NewPaymentSandbox(pf.ledger),
		pf.srcAccount, pf.dstAccount,
		convertedAmount,
		&pf.srcAmount,
		nil,  // no explicit paths
		true, // add default path
		true, // partial payment allowed (to measure liquidity)
		false,
		[32]byte{}, 0,
		pf.calculationOptions()...,
	)

	// Calculate remaining amount needed after default path
	pf.remainingAmount = payment.ToEitherAmount(convertedAmount)
	if defaultRC.Result == ter.TesSUCCESS {
		pf.remainingAmount = pf.remainingAmount.Sub(defaultRC.ActualOut)
		if pf.remainingAmount.IsNegative() || pf.remainingAmount.IsZero() {
			// Default path handles everything — no need for explicit paths
			// Still rank them for informational purposes
		}
	}

	pf.rankPaths(maxPaths, pf.completePaths, pf.remainingAmount)
}

// rankMinAmount computes the minimum useful destination amount used to probe
// path liquidity during ranking:
//   - For convert_all_: largestAmount, to find the highest-liquidity paths.
//   - Otherwise: dstAmount / (maxPaths + 2).
//
// Reference: rippled saMinDstAmount in Pathfinder::rankPaths()
func (pf *Pathfinder) rankMinAmount(maxPaths int) tx.Amount {
	if pf.convertAll {
		return largestAmount(pf.dstAmount)
	}
	minAmount := pf.dstAmount
	divisor := int64(maxPaths + 2)
	if minAmount.IsNative() {
		if drops := minAmount.Drops(); drops > 0 {
			return state.NewXRPAmountFromInt(drops / divisor)
		}
		return minAmount
	}
	if minAmount.IsMPT() && pf.calculation.numberContext.MPTokensV2Enabled() {
		// divide() takes the Number path for an MPT, rounded to nearest.
		ctx := pf.calculation.numberContext
		quotient := ctx.FromAmount(minAmount, state.RoundToNearest).DivRounded(ctx.Int(divisor), state.RoundToNearest)
		return ctx.ToAmount(quotient, minAmount, state.RoundToNearest)
	}
	if !minAmount.IsZero() && !minAmount.IsNegative() {
		return minAmount.DivWithNumberContext(
			state.NewXRPAmountFromInt(divisor),
			pf.calculation.numberContext,
			false,
		)
	}
	return minAmount
}

// rankPaths evaluates each path and builds the ranked list.
// Reference: rippled Pathfinder::rankPaths()
func (pf *Pathfinder) rankPaths(maxPaths int, paths [][]payment.PathStep, remainingAmount payment.EitherAmount) {
	minAmount := pf.rankMinAmount(maxPaths)

	for i, path := range paths {
		if len(path) == 0 {
			continue
		}

		liquidity, quality, ok := pf.getPathLiquidity(path, minAmount)
		if !ok {
			continue
		}

		pf.pathRanks = append(pf.pathRanks, PathRank{
			Quality:   quality,
			Length:    len(path),
			Liquidity: liquidity,
			Index:     i,
		})
	}

	// Sort: quality ascending (lower=better), then liquidity descending,
	// then length ascending, then index descending (tiebreaker)
	sort.Slice(pf.pathRanks, func(i, j int) bool {
		ri, rj := pf.pathRanks[i], pf.pathRanks[j]
		if !pf.convertAll && ri.Quality != rj.Quality {
			return ri.Quality < rj.Quality
		}
		cmp := ri.Liquidity.Compare(rj.Liquidity)
		if cmp != 0 {
			return cmp > 0 // Higher liquidity is better
		}
		if ri.Length != rj.Length {
			return ri.Length < rj.Length
		}
		return ri.Index > rj.Index // Higher index breaks ties
	})
}

// getPathLiquidity tests a path via RippleCalculate to determine its quality
// and liquidity.
// Reference: rippled Pathfinder::getPathLiquidity()
func (pf *Pathfinder) getPathLiquidity(path []payment.PathStep, minAmount tx.Amount) (payment.EitherAmount, uint64, bool) {
	// Wrap path in a path set
	paths := [][]payment.PathStep{path}

	// First pass: test with minimum amount
	// For convertAll, minAmount is already set to largestAmount by rankPaths
	testAmount := minAmount

	rc := payment.RippleCalculate(
		payment.NewPaymentSandbox(pf.ledger),
		pf.srcAccount, pf.dstAccount,
		testAmount,
		&pf.srcAmount,
		paths,
		false, // no default path
		pf.convertAll,
		false,
		[32]byte{}, 0,
		pf.calculationOptions()...,
	)

	if rc.Result != ter.TesSUCCESS {
		return payment.EitherAmount{}, 0, false
	}

	// Calculate quality from actual amounts
	// Reference: rippled getRate(actualAmountOut, actualAmountIn)
	quality := computeQuality(rc.ActualOut, rc.ActualIn, pf.calculation.numberContext)
	totalLiquidity := rc.ActualOut

	// Second pass: test for full remaining liquidity (unless convertAll)
	if !pf.convertAll {
		remaining := payment.ToEitherAmount(pf.dstAmount).Sub(rc.ActualOut)
		if !remaining.IsZero() && !remaining.IsNegative() {
			remainingAmt := payment.FromEitherAmount(remaining)
			extraRC := payment.RippleCalculate(
				rc.Sandbox,
				pf.srcAccount, pf.dstAccount,
				remainingAmt,
				&pf.srcAmount,
				paths,
				false,
				true, // partial payment to measure total liquidity
				false,
				[32]byte{}, 0,
				pf.calculationOptions()...,
			)
			if extraRC.Result == ter.TesSUCCESS {
				totalLiquidity = totalLiquidity.Add(extraRC.ActualOut)
			}
		}
	}

	return totalLiquidity, quality, true
}

// computeQuality calculates the quality ratio as out/in encoded as uint64.
// Lower values represent better quality.
// Reference: rippled getRate(actualAmountOut, actualAmountIn)
func computeQuality(out, in payment.EitherAmount, ctx state.NumberContext) uint64 {
	outAmt := payment.FromEitherAmount(out)
	inAmt := payment.FromEitherAmount(in)
	return state.GetRateWithNumberContext(outAmt, inAmt, ctx)
}

// largestAmount returns the largest possible amount for the given currency.
// For XRP, returns the initial supply (100 billion XRP).
// For IOUs, returns the maximum representable amount.
// Reference: rippled largestAmount() in PathfinderUtils.h
func largestAmount(amt tx.Amount) tx.Amount {
	if amt.IsNative() {
		// INITIAL_XRP = 100 billion XRP = 100,000,000,000 * 1,000,000 drops
		return state.NewXRPAmountFromInt(100_000_000_000_000_000)
	}
	if amt.IsMPT() {
		return state.NewMPTAmountWithIssuanceID(9_223_372_036_854_775_807, amt.Issuer, amt.MPTIssuanceID())
	}
	return state.NewIssuedAmountFromValue(
		state.MaxMantissa,
		state.MaxExponent,
		amt.Currency,
		amt.Issuer,
	)
}

// GetBestPaths selects the best paths from the ranked list.
// Returns up to maxPaths paths, plus optionally a fullLiquidityPath that
// can cover the entire payment by itself.
// Reference: rippled Pathfinder::getBestPaths()
func (pf *Pathfinder) GetBestPaths(maxPaths int, extraPaths [][]payment.PathStep, srcIssuer [20]byte) (bestPaths [][]payment.PathStep, fullLiquidityPath []payment.PathStep) {
	issuerIsSender := pf.sourceIssue().IsXRP() || srcIssuer == pf.srcAccount

	// Rank extra paths
	var extraRanks []PathRank
	if len(extraPaths) > 0 {
		// Create a temporary pathfinder-like ranking
		for i, path := range extraPaths {
			if len(path) == 0 {
				continue
			}
			minAmount := pf.rankMinAmount(maxPaths)
			liquidity, quality, ok := pf.getPathLiquidity(path, minAmount)
			if ok {
				extraRanks = append(extraRanks, PathRank{
					Quality:   quality,
					Length:    len(path),
					Liquidity: liquidity,
					Index:     i,
				})
			}
		}
		sort.Slice(extraRanks, func(i, j int) bool {
			ri, rj := extraRanks[i], extraRanks[j]
			if !pf.convertAll && ri.Quality != rj.Quality {
				return ri.Quality < rj.Quality
			}
			cmp := ri.Liquidity.Compare(rj.Liquidity)
			if cmp != 0 {
				return cmp > 0
			}
			return ri.Length < rj.Length
		})
	}

	// Merge-iterate both ranked lists
	// Reference: rippled Pathfinder::getBestPaths()
	pi := 0 // index into pf.pathRanks
	ei := 0 // index into extraRanks
	remaining := pf.remainingAmount
	dstEither := payment.ToEitherAmount(pf.dstAmount)

	for pi < len(pf.pathRanks) || ei < len(extraRanks) {
		pathsLeft := maxPaths - len(bestPaths)
		if !(pathsLeft > 0 || len(fullLiquidityPath) == 0) {
			break
		}

		// Select the better of the two lists
		// Reference: rippled can advance both when quality and liquidity are equal
		var rank PathRank
		var path []payment.PathStep
		usePath := false
		useExtraPath := false

		if pi >= len(pf.pathRanks) {
			useExtraPath = true
		} else if ei >= len(extraRanks) {
			usePath = true
		} else if extraRanks[ei].Quality < pf.pathRanks[pi].Quality {
			useExtraPath = true
		} else if extraRanks[ei].Quality > pf.pathRanks[pi].Quality {
			usePath = true
		} else if extraRanks[ei].Liquidity.Compare(pf.pathRanks[pi].Liquidity) > 0 {
			useExtraPath = true
		} else if extraRanks[ei].Liquidity.Compare(pf.pathRanks[pi].Liquidity) < 0 {
			usePath = true
		} else {
			// Equal quality and liquidity — advance both
			useExtraPath = true
			usePath = true
		}

		if usePath {
			rank = pf.pathRanks[pi]
			path = pf.completePaths[rank.Index]
		} else {
			rank = extraRanks[ei]
			path = extraPaths[rank.Index]
		}

		if useExtraPath {
			ei++
		}
		if usePath {
			pi++
		}

		if len(path) == 0 {
			continue
		}

		// For non-sender issuers, check if path starts with the right issuer
		// Reference: rippled isDefaultPath + issuer check
		startsWithIssuer := false
		if !issuerIsSender && usePath {
			// isDefaultPath: path.size() == 1
			if len(path) == 1 {
				continue
			}
			firstAcct, _ := state.DecodeAccountID(path[0].Account)
			if firstAcct != srcIssuer {
				continue
			}
			startsWithIssuer = true
		}

		finalPath := path
		if startsWithIssuer && len(path) > 1 {
			// Remove issuer from path start
			finalPath = path[1:]
		}

		if pathsLeft > 1 || (pathsLeft > 0 && rank.Liquidity.Compare(remaining) >= 0) {
			bestPaths = append(bestPaths, finalPath)
			remaining = remaining.Sub(rank.Liquidity)
		} else if pathsLeft == 0 && rank.Liquidity.Compare(dstEither) >= 0 && fullLiquidityPath == nil {
			fullLiquidityPath = finalPath
		}
	}

	return bestPaths, fullLiquidityPath
}
