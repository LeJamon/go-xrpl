package grpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	rpcv1 "github.com/LeJamon/go-xrpl/internal/grpc/pb/org/xrpl/rpc/v1"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
)

func TestLedgerEmptyResultPresence(t *testing.T) {
	key := keyFromUint(1)
	parent := newTestLedger(t, 3, nil, nil)
	current := newTestLedger(t, 4, map[[32]byte][]byte{key: pad("object", 12)}, nil)
	srv := NewServer(&fakeLookup{
		bySeq:     map[uint32]*ledger.Ledger{3: parent, 4: current},
		validated: current,
	})
	seq := ledgerSequenceSpec(4)
	for _, expand := range []bool{false, true} {
		for _, objects := range []bool{false, true} {
			resp, err := srv.GetLedger(t.Context(), &rpcv1.GetLedgerRequest{
				Ledger: seq, Transactions: true, Expand: expand, GetObjects: objects,
			})
			require.NoError(t, err)
			assert.Nil(t, resp.GetTransactions(), "expand=%t objects=%t", expand, objects)
			assert.Equal(t, header.AddRaw(current.Header(), true), resp.GetLedgerHeader())
			assert.True(t, resp.GetValidated())
			assert.Equal(t, objects, resp.GetObjectsIncluded())
			if objects {
				require.Len(t, resp.GetLedgerObjects().GetObjects(), 1)
				assert.Equal(t, key[:], resp.GetLedgerObjects().GetObjects()[0].GetKey())
			}
		}
	}

	for _, end := range [][]byte{nil, key[:]} {
		page, err := srv.GetLedgerData(t.Context(), &rpcv1.GetLedgerDataRequest{
			Ledger: seq, Marker: key[:], EndMarker: end,
		})
		require.NoError(t, err)
		assert.Nil(t, page.GetLedgerObjects())
		assert.Empty(t, page.GetMarker())
	}

	hash := current.Hash()
	for _, desired := range []*rpcv1.LedgerSpecifier{seq, ledgerHashSpec(hash[:])} {
		for _, blobs := range []bool{false, true} {
			diff, err := srv.GetLedgerDiff(t.Context(), &rpcv1.GetLedgerDiffRequest{
				BaseLedger: seq, DesiredLedger: desired, IncludeBlobs: blobs,
			})
			require.NoError(t, err)
			assert.Nil(t, diff.GetLedgerObjects())
			assert.Zero(t, proto.Size(diff))
		}
	}
}
