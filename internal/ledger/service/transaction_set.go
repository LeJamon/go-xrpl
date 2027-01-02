package service

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/sigcache"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
	"golang.org/x/sync/errgroup"
)

var (
	parsePendingTx   = openledger.ParsePendingTx
	prewarmSignature = txengine.PrewarmSignatureWithRules
)

func prepareAgreedTransactions(ctx context.Context, blobs [][]byte, rules *amendment.Rules, replay bool, logger xrpllog.Logger) ([]openledger.PendingTx, error) {
	pending := make([]openledger.PendingTx, len(blobs))
	prewarm := !replay && len(blobs) >= 8 && runtime.GOMAXPROCS(0) > 1
	err := parseTransactionSet(ctx, blobs, logger, func(i int, ptx openledger.PendingTx) {
		if prewarm {
			prewarmPendingSignature(ptx, rules, logger)
		}
		pending[i] = ptx
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pending, func(ptx openledger.PendingTx) bool { return ptx.Parsed == nil }), nil
}

func prewarmPendingSignature(ptx openledger.PendingTx, rules *amendment.Rules, logger xrpllog.Logger) {
	// Only positive verdicts are cached. Preflight still decides failures, panics included, in protocol order.
	defer func() {
		if r := recover(); r != nil {
			logger.Warn("transaction signature prewarm panicked", "tx", fmt.Sprintf("%X", ptx.Hash), "panic", r)
		}
	}()
	if ptx.Parsed.TxType().IsPseudoTransaction() || sigcache.VerifiedWithRules(ptx.Hash, ptx.Parsed.GetCommon().SignatureCacheLegacyRole(rules)) {
		return
	}
	_ = prewarmSignature(ptx.Parsed, rules)
}

// parsePendingTxSafely drops a transaction whose decoding panics, like any other undecodable blob.
func parsePendingTxSafely(blob []byte, logf func(string, ...any)) (ptx openledger.PendingTx, err error) {
	defer func() {
		if r := recover(); r != nil {
			hash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob)
			logf("transaction decode panicked", "tx", fmt.Sprintf("%X", hash), "panic", r)
			ptx, err = openledger.PendingTx{}, fmt.Errorf("parse transaction: %v", r)
		}
	}()
	return parsePendingTx(blob)
}

// Visits may run concurrently. Each successful decode owns its original slot until all workers join.
func parseTransactionSet(ctx context.Context, blobs [][]byte, logger xrpllog.Logger, visit func(int, openledger.PendingTx)) error {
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
				if ptx, err := parsePendingTxSafely(blobs[i], logger.Warn); err == nil {
					visit(i, ptx)
				}
			}
			return workerCtx.Err()
		})
	}
	return g.Wait()
}
