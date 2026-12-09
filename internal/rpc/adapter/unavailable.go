package adapter

import (
	"context"
	"fmt"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

// unavailableBackend serves an adapter built without a ledger service. It
// answers what the service answers before reading its own state: static data,
// cancelled contexts and invalid arguments. Every other call reaches the nil
// embedded Backend and panics, as a call on a nil service did.
type unavailableBackend struct{ Backend }

func (unavailableBackend) GetGenesisAccount() (string, error) {
	_, address, err := genesis.GenerateGenesisAccountID()
	return address, err
}

func (u unavailableBackend) GetAutofillFee(parsedTx tx.Transaction, unlimited bool, mult, div int) (uint64, error) {
	if mult < 0 || div <= 0 {
		return 0, fmt.Errorf("autofill fee: invalid fee limit factors mult=%d div=%d", mult, div)
	}
	return u.Backend.GetAutofillFee(parsedTx, unlimited, mult, div)
}

func (u unavailableBackend) GetLedgerByHashContext(ctx context.Context, hash [32]byte) (*ledger.Ledger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetLedgerByHashContext(ctx, hash)
}

func (u unavailableBackend) GetAccountInfo(ctx context.Context, account, ledgerIndex string) (*query.AccountInfoResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountInfo(ctx, account, ledgerIndex)
}

func (u unavailableBackend) GetAccountChannels(ctx context.Context, account, destinationAccount, ledgerIndex string, limit uint32, marker string) (*query.AccountChannelsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountChannels(ctx, account, destinationAccount, ledgerIndex, limit, marker)
}

func (u unavailableBackend) GetAccountCurrencies(ctx context.Context, account, ledgerIndex string) (*query.AccountCurrenciesResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountCurrencies(ctx, account, ledgerIndex)
}

func (u unavailableBackend) GetAccountCurrenciesPage(ctx context.Context, account, ledgerIndex string, limit uint32, marker string) (*query.AccountCurrenciesResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.(accountCurrenciesPagerBackend).GetAccountCurrenciesPage(ctx, account, ledgerIndex, limit, marker)
}

func (u unavailableBackend) GetAccountLines(ctx context.Context, account, ledgerIndex, peer string, limit uint32, marker string) (*query.AccountLinesResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountLines(ctx, account, ledgerIndex, peer, limit, marker)
}

func (u unavailableBackend) GetAccountNFTs(ctx context.Context, account, ledgerIndex string, limit uint32, marker string) (*query.AccountNFTsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountNFTs(ctx, account, ledgerIndex, limit, marker)
}

func (u unavailableBackend) GetAccountObjects(ctx context.Context, account, ledgerIndex string, filter []entry.Type, limit uint32, marker string) (*query.AccountObjectsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountObjects(ctx, account, ledgerIndex, filter, limit, marker)
}

func (u unavailableBackend) GetAccountOffers(ctx context.Context, account, ledgerIndex string, limit uint32, marker string) (*query.AccountOffersResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetAccountOffers(ctx, account, ledgerIndex, limit, marker)
}

func (u unavailableBackend) GetOwnerInfo(ctx context.Context, account, ledgerIndex string) (*query.OwnerInfoResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetOwnerInfo(ctx, account, ledgerIndex)
}

func (u unavailableBackend) GetBookOffers(ctx context.Context, takerGets, takerPays tx.Amount, taker, domainHex, ledgerIndex string, limit uint32, marker string, withProofs bool) (*query.BookOffersResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetBookOffers(ctx, takerGets, takerPays, taker, domainHex, ledgerIndex, limit, marker, withProofs)
}

func (u unavailableBackend) GetGatewayBalances(ctx context.Context, account string, hotWallets []string, ledgerIndex string) (*query.GatewayBalancesResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetGatewayBalances(ctx, account, hotWallets, ledgerIndex)
}

func (u unavailableBackend) GetNFTBuyOffers(ctx context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string) (*query.NFTOffersResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetNFTBuyOffers(ctx, nftID, ledgerIndex, limit, marker)
}

func (u unavailableBackend) GetNFTSellOffers(ctx context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string) (*query.NFTOffersResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetNFTSellOffers(ctx, nftID, ledgerIndex, limit, marker)
}

func (u unavailableBackend) GetNoRippleCheck(ctx context.Context, account, role, ledgerIndex string, limit uint32, transactions bool) (*query.NoRippleCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.GetNoRippleCheck(ctx, account, role, ledgerIndex, limit, transactions)
}

func (u unavailableBackend) GetNoRippleCheckPage(ctx context.Context, account, role, ledgerIndex string, limit uint32, marker string, transactions bool) (*query.NoRippleCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.Backend.(noRippleCheckPagerBackend).GetNoRippleCheckPage(ctx, account, role, ledgerIndex, limit, marker, transactions)
}
