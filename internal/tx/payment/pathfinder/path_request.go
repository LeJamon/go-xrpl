package pathfinder

import (
	"bytes"
	"math"
	"slices"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// Pathfinding search levels mirror rippled's config defaults
// (Config.h: PATH_SEARCH_FAST=2, PATH_SEARCH=2, PATH_SEARCH_MAX=3).
// A fast update runs at SearchLevelFast and a full update at
// SearchLevelDefault. SearchLevelMax is the default ceiling for repeated
// updates.
const (
	SearchLevelFast    = 2
	SearchLevelDefault = 2
	SearchLevelMax     = 3
)

// PathAlternative represents one possible payment path with its cost.
type PathAlternative struct {
	// SourceAmount is the amount the source must send.
	SourceAmount tx.Amount
	// DestinationAmount is the amount actually delivered. Only meaningful
	// to report for convert-all requests, where it is the discovered
	// maximum instead of the requested amount.
	DestinationAmount tx.Amount
	// PathsComputed is the set of paths found for this alternative.
	PathsComputed [][]payment.PathStep
}

// PathRequestResult holds the complete result of a pathfinding request.
type PathRequestResult struct {
	Alternatives          []PathAlternative
	DestinationCurrencies []string
	SourceAssetCount      int
	Failed                bool
}

// PathRequest represents a single pathfinding request.
// Reference: rippled PathRequest class
type PathRequest struct {
	srcAccount       [20]byte
	dstAccount       [20]byte
	dstAmount        tx.Amount
	sendMax          *tx.Amount
	sourceCurrencies []payment.Issue // Explicit source currencies (or auto-discovered)
	convertAll       bool
	maxPaths         int
	searchLevel      int
	searchLevelMax   int
	domainID         *[32]byte
	lastSuccess      bool
	context          map[payment.Issue][][]payment.PathStep
}

// IsValidAsset reports whether an amount carries an asset that path finding
// may use. Parsed MPT amounts must encode a non-zero issuer in their issuance
// ID, matching rippled's validAsset check.
func IsValidAsset(amount tx.Amount) bool {
	issue := payment.GetIssue(amount)
	return issue.IsConsistent() && (issue.IsMPT || issue.IsXRP() || !tx.IsBadCurrency(issue.Currency))
}

// ParseSourceMPTID parses the uint192 syntax accepted for an MPT entry in
// source_currencies. In addition to a full-width ID, rippled accepts the
// literal "0" as the zero uint192 value.
func ParseSourceMPTID(value string) ([24]byte, bool) {
	if value == "0" {
		return [24]byte{}, true
	}
	id, err := mptutil.DecodeID(value)
	return id, err == nil
}

// NewPathRequest creates a new path request from the given parameters.
func NewPathRequest(
	srcAccount, dstAccount [20]byte,
	dstAmount tx.Amount,
	sendMax *tx.Amount,
	sourceCurrencies []payment.Issue,
	convertAll bool,
) *PathRequest {
	return &PathRequest{
		srcAccount:       srcAccount,
		dstAccount:       dstAccount,
		dstAmount:        dstAmount,
		sendMax:          sendMax,
		sourceCurrencies: sourceCurrencies,
		convertAll:       convertAll,
		maxPaths:         maxReturnedPaths,
		searchLevel:      SearchLevelDefault,
		searchLevelMax:   SearchLevelMax,
		context:          make(map[payment.Issue][][]payment.PathStep),
	}
}

// SetSearchLevel overrides the search depth used by Execute. Mirrors
// raising PATH_SEARCH in rippled's config (e.g. Path_test's pathTestEnv
// uses 7).
func (pr *PathRequest) SetSearchLevel(level int) {
	pr.searchLevel = level
}

// SetSearchLevelMax sets the ceiling for adaptive persistent searches.
func (pr *PathRequest) SetSearchLevelMax(level int) {
	pr.searchLevelMax = level
}

// SetDomainID restricts pathfinding and liquidity calculation to one
// permissioned domain.
func (pr *PathRequest) SetDomainID(domainID *[32]byte) {
	pr.domainID = domainID
}

// ExecuteUpdate adapts the search depth and retains paths found by earlier
// updates of the same persistent request.
func (pr *PathRequest) ExecuteUpdate(ledger tx.LedgerView, fast, loaded bool) *PathRequestResult {
	pr.adjustSearchLevel(fast, loaded)
	result := pr.Execute(ledger)
	pr.lastSuccess = result != nil && len(result.Alternatives) != 0
	return result
}

func (pr *PathRequest) adjustSearchLevel(fast, loaded bool) {
	switch {
	case pr.searchLevel == 0:
		if loaded || fast {
			pr.searchLevel = SearchLevelFast
		} else {
			pr.searchLevel = SearchLevelDefault
		}
	case pr.searchLevel == SearchLevelFast && !fast:
		pr.searchLevel = SearchLevelDefault
		if loaded && SearchLevelDefault > SearchLevelFast {
			pr.searchLevel--
		}
	case pr.lastSuccess:
		if pr.searchLevel > SearchLevelDefault || loaded && pr.searchLevel > SearchLevelFast {
			pr.searchLevel--
		}
	case !loaded && pr.searchLevel < pr.searchLevelMax:
		pr.searchLevel++
	case loaded && pr.searchLevel > SearchLevelFast:
		pr.searchLevel--
	}
}

// Execute runs the pathfinding algorithm and returns the result.
// Reference: rippled PathRequest::doUpdate()
func (pr *PathRequest) Execute(ledger tx.LedgerView) (result *PathRequestResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if !payment.IsFlowArithmeticPanic(recovered) {
				panic(recovered)
			}
			result = &PathRequestResult{Failed: true}
		}
	}()
	cache := NewRippleLineCache(ledger)
	parentCloseTime := ledgerParentCloseTime(ledger)
	calculationOptions := newFlowCalculationSettings(ledger, parentCloseTime).options()
	if pr.domainID != nil {
		calculationOptions = append(calculationOptions, payment.WithDomainID(pr.domainID))
	}

	// Determine source currencies
	srcCurrencies := slices.Clone(pr.sourceCurrencies)
	if len(srcCurrencies) == 0 && pr.sendMax != nil {
		// Use send_max currency
		issue := issueFromTxAmount(*pr.sendMax)
		srcCurrencies = []payment.Issue{issue}
	}
	if len(srcCurrencies) == 0 {
		// Auto-discover from account's trust lines.
		// Reference: rippled PathRequest::findPaths() auto-discovery.
		// rippled's accountSourceCurrencies returns just Currency values (no issuer).
		// The issuer is then set to the SOURCE ACCOUNT for non-XRP currencies:
		//   sourceCurrencies.insert({c, c.isZero() ? xrpAccount() : *raSrcAccount});
		discovered := AccountSourceCurrencies(pr.srcAccount, cache)
		sameAccount := pr.srcAccount == pr.dstAccount
		dstIssue := payment.GetIssue(pr.dstAmount)
		seenAssets := make(map[string]bool)
		for issue := range discovered {
			assetKey := issue.Currency
			if issue.IsMPT {
				assetKey = mptutil.EncodeID(issue.MPTID)
			}
			if seenAssets[assetKey] {
				continue
			}
			seenAssets[assetKey] = true
			// Skip if same account sending same currency to itself
			if sameAccount && samePathfindingAsset(issue, dstIssue) {
				continue
			}
			// More than maxAutoSrcCur auto-discovered currencies fails the
			// whole request, matching rippled PathRequest::findPaths.
			if len(srcCurrencies) >= maxAutoSrcCur {
				return &PathRequestResult{Failed: true}
			}
			// Build issue with source account as issuer (matching rippled)
			var srcIssue payment.Issue
			if issue.IsMPT {
				srcIssue = issue
			} else if issue.Currency == "XRP" || issue.Currency == "" {
				srcIssue = payment.Issue{Currency: "XRP"}
			} else {
				srcIssue = payment.Issue{Currency: issue.Currency, Issuer: pr.srcAccount}
			}
			srcCurrencies = append(srcCurrencies, srcIssue)
		}
	}

	result = &PathRequestResult{}

	// Compute destination currencies
	destCurrencies := AccountDestCurrencies(pr.dstAccount, cache)
	seenDestCurrencies := make(map[string]struct{})
	for issue := range destCurrencies {
		currency := issue.Currency
		if issue.IsMPT {
			currency = mptutil.EncodeID(issue.MPTID)
		}
		if _, exists := seenDestCurrencies[currency]; exists {
			continue
		}
		seenDestCurrencies[currency] = struct{}{}
		result.DestinationCurrencies = append(result.DestinationCurrencies, currency)
	}

	if pr.context == nil {
		pr.context = make(map[payment.Issue][][]payment.PathStep)
	}

	// When convertAll is true, replace destination amount with largest possible.
	// Reference: rippled convertAmount(saDstAmount, convert_all_) in PathRequest::findPaths()
	// and Pathfinder::computePathRanks()
	effectiveDstAmount := pr.dstAmount
	if pr.convertAll {
		effectiveDstAmount = largestAmount(pr.dstAmount)
	}

	slices.SortFunc(srcCurrencies, comparePathIssues)
	srcCurrencies = slices.CompactFunc(srcCurrencies, func(a, b payment.Issue) bool {
		return comparePathIssues(a, b) == 0
	})
	result.SourceAssetCount = len(srcCurrencies)
	for _, srcIssue := range srcCurrencies {
		rankIssue := srcIssue
		if !rankIssue.IsXRP() && !rankIssue.IsMPT {
			rankIssue.Issuer = pr.srcAccount
		}
		var srcAmount tx.Amount
		if pr.sendMax != nil {
			srcAmount = *pr.sendMax
		} else if srcIssue.IsXRP() {
			srcAmount = state.NewXRPAmountFromInt(-1)
		} else if srcIssue.IsMPT {
			srcAmount = state.NewMPTAmountWithIssuanceID(
				-1,
				state.EncodeAccountIDSafe(srcIssue.Issuer),
				mptutil.EncodeID(srcIssue.MPTID),
			)
		} else {
			srcAmount = state.NewIssuedAmountFromValue(-1, 0, srcIssue.Currency, state.EncodeAccountIDSafe(rankIssue.Issuer))
		}

		// Run pathfinding
		pf := NewPathfinderForIssue(
			ledger, cache,
			pr.srcAccount, pr.dstAccount,
			effectiveDstAmount, srcAmount,
			rankIssue,
			pr.convertAll,
			parentCloseTime,
		)
		pf.setDomainID(pr.domainID)

		if !pf.FindPaths(pr.searchLevel) {
			continue
		}

		pf.ComputePathRanks(pr.maxPaths)

		extraPaths := pr.context[srcIssue]
		bestPaths, fullLiquidityPath := pf.GetBestPaths(pr.maxPaths, extraPaths, srcIssue.Issuer)
		pr.context[srcIssue] = bestPaths

		if pr.sendMax == nil && !srcIssue.IsXRP() && !srcIssue.IsMPT && srcIssue.Issuer != ([20]byte{}) {
			srcAmount.Issuer = state.EncodeAccountIDSafe(srcIssue.Issuer)
		}

		// An empty path set is still tried: rippled runs rippleCalc with
		// default paths allowed, so a working default path yields an
		// alternative with empty paths_computed (PathRequest::findPaths).

		quote := payment.RippleCalculate(
			payment.NewPaymentSandbox(ledger),
			pr.srcAccount, pr.dstAccount,
			effectiveDstAmount,
			&srcAmount,
			bestPaths,
			true, // add default path (matches rippled PathRequest behavior)
			pr.convertAll,
			false,
			[32]byte{}, 0,
			calculationOptions...,
		)

		// If insufficient and we have a full-liquidity path, try adding it
		if !pr.convertAll && len(fullLiquidityPath) > 0 && shouldRetryWithFullLiquidityPath(quote.Result) {
			bestPaths = append(bestPaths, fullLiquidityPath)
			quote = payment.RippleCalculate(
				payment.NewPaymentSandbox(ledger),
				pr.srcAccount, pr.dstAccount,
				effectiveDstAmount,
				&srcAmount,
				bestPaths,
				true, // add default path
				false,
				false,
				[32]byte{}, 0,
				calculationOptions...,
			)
		}

		if quote.Result == ter.TesSUCCESS {
			// Set the source amount's issuer the way rippled does
			// (rc.actualAmountIn.setIssuer(sourceAccount)): the explicit
			// issue account, or the source account itself for IOUs.
			sourceAmount := payment.FromEitherAmount(quote.ActualIn)
			if !sourceAmount.IsNative() && !sourceAmount.IsMPT() {
				if srcIssue.Issuer != ([20]byte{}) {
					sourceAmount.Issuer = state.EncodeAccountIDSafe(srcIssue.Issuer)
				} else {
					sourceAmount.Issuer = state.EncodeAccountIDSafe(pr.srcAccount)
				}
			}

			alt := PathAlternative{
				SourceAmount:      sourceAmount,
				DestinationAmount: payment.FromEitherAmount(quote.ActualOut),
				PathsComputed:     bestPaths,
			}
			result.Alternatives = append(result.Alternatives, alt)
		}
	}

	return result
}

// comparePathIssues matches Asset ordering used for AMM and book keys: MPT
// issuance IDs sort before issued assets, which sort by currency then issuer.
// XRP issuers are equivalent because the issuer is not part of an XRP Issue.
func comparePathIssues(a, b payment.Issue) int {
	if a.IsMPT != b.IsMPT {
		if a.IsMPT {
			return -1
		}
		return 1
	}
	if a.IsMPT {
		return bytes.Compare(a.MPTID[:], b.MPTID[:])
	}
	ca, cb := keylet.CurrencyBytes(a.Currency), keylet.CurrencyBytes(b.Currency)
	if c := bytes.Compare(ca[:], cb[:]); c != 0 || ca == ([20]byte{}) {
		return c
	}
	return bytes.Compare(a.Issuer[:], b.Issuer[:])
}

func shouldRetryWithFullLiquidityPath(result ter.Result) bool {
	return result == ter.TerNO_LINE || result == ter.TecPATH_PARTIAL
}

type parentCloseTimeView interface {
	ParentCloseTime() time.Time
}

func ledgerParentCloseTime(view tx.LedgerView) uint32 {
	provider, ok := view.(parentCloseTimeView)
	if !ok {
		return 0
	}
	closeTime := provider.ParentCloseTime()
	if closeTime.IsZero() {
		return 0
	}
	seconds := closeTime.Unix() - protocol.RippleEpochUnix
	if seconds <= 0 {
		return 0
	}
	if seconds > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(seconds)
}

// issueFromTxAmount extracts an Issue from a tx.Amount.
func issueFromTxAmount(amt tx.Amount) payment.Issue {
	return payment.GetIssue(amt)
}

// AccountExists checks if an account exists in the ledger.
func AccountExists(ledger tx.LedgerView, account [20]byte) bool {
	exists, _ := ledger.Exists(keylet.Account(account))
	return exists
}
