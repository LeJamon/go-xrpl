package service_test

import (
	"context"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
)

const progressTimeout = 15 * time.Second

func defaultServiceConfig() service.Config {
	return service.Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
	}
}

func accountInfo(ctx context.Context, svc *service.Service, account, ledgerIndex string) (*query.AccountInfoResult, error) {
	l, validated, err := svc.ResolveLedger(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}
	return query.AccountInfo(ctx, l, validated, account)
}

func ledgerEntry(ctx context.Context, svc *service.Service, key [32]byte, ledgerIndex string) (*query.LedgerEntryResult, error) {
	l, validated, err := svc.ResolveLedger(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}
	return query.LedgerEntry(ctx, l, validated, key)
}
