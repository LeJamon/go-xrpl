package pathfinder

import (
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/keylet"
)

func bookSide(issue payment.Issue) keylet.BookSide {
	if issue.IsMPT {
		return keylet.MPTSide(issue.MPTID)
	}
	return keylet.IssueSide(keylet.CurrencyBytes(issue.Currency), issue.Issuer)
}

func (pf *Pathfinder) CompletePaths() [][]payment.PathStep {
	return pf.completePaths
}

func pathHasSeen(path []payment.PathStep, account [20]byte, currency string) bool {
	return pathHasSeenIssue(path, account, payment.Issue{Currency: currency})
}
