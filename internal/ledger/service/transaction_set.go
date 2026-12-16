package service

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/sigcache"
	"golang.org/x/sync/errgroup"
)

func prepareAgreedTransactions(ctx context.Context, blobs [][]byte, rules *amendment.Rules, replay bool) ([]openledger.PendingTx, error) {
	pending := make([]openledger.PendingTx, len(blobs))
	prewarm := !replay && len(blobs) >= 8 && runtime.GOMAXPROCS(0) > 1
	err := parseTransactionSet(ctx, blobs, func(i int, ptx openledger.PendingTx) {
		if prewarm {
			prewarmPendingSignature(ptx, rules)
		}
		pending[i] = ptx
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pending, func(ptx openledger.PendingTx) bool { return ptx.Parsed == nil }), nil
}

func prewarmPendingSignature(ptx openledger.PendingTx, rules *amendment.Rules) {
	if ptx.Parsed.TxType().IsPseudoTransaction() || sigcache.VerifiedWithRules(ptx.Hash, ptx.Parsed.GetCommon().SignatureCacheLegacyRole(rules)) {
		return
	}
	// Only positive verdicts are cached. Preflight still decides failures in protocol order.
	_ = txengine.PrewarmSignatureWithRules(ptx.Parsed, rules)
}

// Visits may run concurrently. Each successful decode owns its original slot until all workers join.
func parseTransactionSet(ctx context.Context, blobs [][]byte, visit func(int, openledger.PendingTx)) error {
	if len(blobs) == 0 {
		return ctx.Err()
	}
	g, workerCtx := errgroup.WithContext(ctx)
	var next atomic.Uint64
	for range min(runtime.GOMAXPROCS(0), len(blobs), 8) {
		g.Go(func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("prepare transaction set: %v", r)
				}
			}()
			for workerCtx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(blobs) {
					return nil
				}
				if ptx, err := openledger.ParsePendingTx(blobs[i]); err == nil {
					visit(i, ptx)
				}
			}
			return workerCtx.Err()
		})
	}
	return g.Wait()
}
