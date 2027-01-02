package node

import (
	"context"
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

func (r *nodeRuntime) newConsensus(ctx context.Context) (*adaptor.Components, error) {
	var validationRepo relationaldb.ValidationRepository
	if r.repo != nil {
		validationRepo = r.repo.Validation()
	}
	var resources adaptor.Resources
	if r.appConfig.NodeDB.EarliestSeq > 0 || r.rotator != nil {
		resources.Floor = minimumOnlineFloorFunc(r.retentionFloor)
	}
	opts := r.overlayOptions(ctx)
	if r.memory != nil {
		resources.ServeMemory = r.memory.ledgerServe
		parent := r.memory.acquisition
		budget, err := shamap.NewAcquisitionBudgetWithParent(parent.Limit(), parent)
		if err != nil {
			return nil, fmt.Errorf("configure acquisition memory: %w", err)
		}
		resources.AcquisitionMemory = budget
	} else {
		resources.AcquisitionMemory = shamap.NewAcquisitionBudget(r.appConfig.Acquisition.ResolvedMemoryBytes())
	}
	if r.nodeFamily != nil {
		resources.Family = r.nodeFamily
	}
	c, err := adaptor.NewFromConfig(ctx, r.appConfig, r.ledger, validationRepo, resources, opts...)
	if err != nil {
		resources.AcquisitionMemory.Close()
		return nil, fmt.Errorf("create consensus components: %w", err)
	}
	return c, nil
}

func (r *nodeRuntime) overlayOptions(ctx context.Context) []peermanagement.Option {
	ledger := r.ledger
	opts := []peermanagement.Option{
		peermanagement.WithLedgerHintProvider(func() (peermanagement.LedgerHints, bool) {
			cl := ledger.GetClosedLedger()
			if cl == nil {
				return peermanagement.LedgerHints{}, false
			}
			return peermanagement.LedgerHints{Closed: cl.Hash(), Parent: cl.ParentHash()}, true
		}),
		peermanagement.WithValidLedgerProvider(func() (uint32, time.Duration, bool) {
			vl := ledger.GetValidatedLedger()
			if vl == nil {
				return 0, 0, false
			}
			age := time.Since(vl.CloseTime())
			return vl.Sequence(), age, true
		}),
		// The relay cache also covers queued transactions.
		peermanagement.WithTxRecordProvider(func(hash [32]byte) (peermanagement.TxRecord, bool) {
			blob, included, deferred, ok := ledger.TransactionForRelay(hash)
			if !ok {
				return peermanagement.TxRecord{}, false
			}
			status := message.TxStatusNew
			if included {
				status = message.TxStatusCurrent
			}
			return peermanagement.TxRecord{
				RawTransaction: blob,
				Status:         status,
				Deferred:       deferred,
			}, true
		}),
	}
	if store := r.nodeStore; store != nil {
		opts = append(opts, peermanagement.WithNodeObjectProvider(func(hash [32]byte) ([]byte, bool) {
			node, err := store.Fetch(ctx, nodestore.Hash256(hash))
			if err != nil || node == nil {
				return nil, false
			}
			return node.Data, true
		}))
	}
	if ft := ledger.FeeTrack(); ft != nil {
		opts = append(opts,
			peermanagement.WithClusterFeeSink(ft.SetClusterFee),
			peermanagement.WithLocalLoadFeeProvider(func() (uint32, time.Duration) {
				return ft.LocalFee(), ledger.GetValidatedLedgerAge()
			}),
		)
	}
	if r.memory != nil {
		opts = append(opts,
			peermanagement.WithMemoryBudgets(r.memory.inbound, r.memory.outbound, r.memory.outboundCritical))
	}
	return opts
}

func (r *nodeRuntime) bindConsensusMaintenance() {
	if r.rotator != nil {
		state, ledger := r.consensus.Adaptor, r.ledger
		ageThreshold := 60 * time.Second
		if r.appConfig.NodeDB.AgeThresholdSeconds > 0 {
			ageThreshold = time.Duration(r.appConfig.NodeDB.AgeThresholdSeconds) * time.Second
		}
		recoveryWait := 5 * time.Second
		if r.appConfig.NodeDB.RecoveryWaitSeconds > 0 {
			recoveryWait = time.Duration(r.appConfig.NodeDB.RecoveryWaitSeconds) * time.Second
		}
		r.rotator.SetHealthCheck(func() bool {
			if state.GetOperatingMode() != consensus.OpModeFull {
				return false
			}
			validated := ledger.GetValidatedLedger()
			return validated != nil && time.Since(validated.CloseTime()) <= ageThreshold
		}, recoveryWait)
	}

	if router := r.consensus.Router; router != nil && r.cleanerSource != nil {
		r.cleanerSource.SetReacquire(func(ctx context.Context, hash [32]byte, seq uint32) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			_, started, _ := router.RequestLedger(hash, seq)
			if !started {
				return fmt.Errorf("ledger_cleaner: unable to acquire ledger %d", seq)
			}
			return nil
		})
	}
}

func (r *nodeRuntime) bindPeerControl(ctx context.Context, overlay *peermanagement.Overlay) {
	if reservations := overlay.PeerReservations(); reservations != nil {
		r.services.PeerReservationAdd = func(nodePublic, description string) (string, bool, error) {
			prev, err := reservations.Insert(&peermanagement.PeerReservation{NodeID: nodePublic, Description: description})
			if prev != nil {
				return prev.Description, true, err
			}
			return "", false, err
		}
		r.services.PeerReservationDel = func(nodePublic string) (string, bool, error) {
			prev, err := reservations.Erase(nodePublic)
			if prev != nil {
				return prev.Description, true, err
			}
			return "", false, err
		}
		r.services.PeerReservationList = func() []types.PeerReservationEntry {
			list := reservations.List()
			out := make([]types.PeerReservationEntry, 0, len(list))
			for _, entry := range list {
				out = append(out, types.PeerReservationEntry{NodePublic: entry.NodeID, Description: entry.Description})
			}
			return out
		}
	}
	logger := r.serverLog
	r.peerConnectScheduler = newPeerConnectScheduler(
		ctx,
		overlay.ConnectContext,
		defaultPeerConnectWorkers,
		defaultPeerConnectQueue,
		func(addr string, err error) {
			logger.Warn("Peer connection attempt failed", "addr", addr, "err", err)
		},
	)
	r.services.PeerConnect = r.peerConnectScheduler.Enqueue
	if router := r.consensus.Router; router != nil {
		r.services.FetchInfoClear = router.ClearFetchInfo
		r.services.RequestLedger = rpcadapter.NewLedgerRequester(r.ledger.AcquireLocalLedger, router.AcquireLedger)
	}
}
