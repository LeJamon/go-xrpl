package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestHeaderDiscoveryWireHeaderForms(t *testing.T) {
	for _, tc := range []struct {
		name     string
		suffix   int
		prefixed bool
		truncate bool
		accepted bool
	}{
		{name: "raw", accepted: true},
		{name: "one trailing byte", suffix: 1, accepted: true},
		{name: "four trailing bytes", suffix: 4, accepted: true},
		{name: "ignored trailing hash", suffix: 32, accepted: true},
		{name: "thirty-six trailing bytes", suffix: 36, accepted: true},
		{name: "long suffix", suffix: 64, accepted: true},
		{name: "ledger-master prefix", prefixed: true},
		{name: "prefix and trailing hash", prefixed: true, suffix: 32},
		{name: "truncated", truncate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			base := f.svc.GetClosedLedger()
			link := buildAlternativeReplaySuccessor(t, base, time.Second)
			startTestHeaderDiscovery(t, f.router, base.Sequence(), link, 7, catchupSourceQuorum)
			data := header.AddRaw(link.ledger.Header(), false)
			data = append(data, make([]byte, tc.suffix)...)
			if tc.prefixed {
				data = append(protocol.HashPrefixLedgerMaster().Bytes(), data...)
			}
			if tc.truncate {
				data = data[:header.SizeBase-1]
			}
			f.router.handleMessage(&peermanagement.InboundMessage{
				PeerID: 7, Type: message.TypeLedgerData,
				Payload: encodePayload(t, &message.LedgerData{
					LedgerHash: link.hash[:], LedgerSeq: link.seq,
					InfoType: message.LedgerInfoBase,
					Nodes:    []message.LedgerNode{{NodeData: data}},
				}),
			})
			entry, published := f.router.catchupReplay.view.SeqHash(link.seq)
			if tc.accepted {
				require.True(t, published)
				require.True(t, entry.haveParent)
				require.Equal(t, link.hash, entry.hash)
				require.Equal(t, base.Hash(), entry.parentHash)
				require.Empty(t, f.net.calls("IncPeerBadData"))
			} else {
				require.False(t, published)
				bad := f.net.calls("IncPeerBadData")
				require.Len(t, bad, 1)
				require.Equal(t, "ledger-header-ancestry", bad[0].reason)
			}
			require.Equal(t, base.Hash(), f.svc.GetValidatedLedger().Hash())
		})
	}
}

func TestHeaderDiscoveryWireEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name       string
		age        time.Duration
		gap        int
		emptyError bool
		errorFlag  bool
		wantReason string
		silentDrop bool
	}{
		{name: "fresh at sequence limit", age: 10 * time.Second, gap: 10},
		{name: "fresh beyond sequence limit", age: 10 * time.Second, gap: 11, silentDrop: true},
		{name: "stale beyond sequence limit", age: 11 * time.Second, gap: 11},
		{name: "valid header with error flag", age: 11 * time.Second, gap: 11, errorFlag: true},
		{name: "empty unavailable reply", age: 90 * time.Second, gap: 1, emptyError: true, wantReason: "ledger-data-count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withUNL())
			svc := f.svc
			base := svc.GetClosedLedger()
			svc.SetValidatedLedgerAgeClock(func() time.Time { return base.CloseTime().Add(tc.age) })
			require.Equal(t, tc.age, svc.GetValidatedLedgerAge())
			parent := base
			var target standardReplayTestLink
			for range tc.gap {
				target = buildAlternativeReplaySuccessor(t, parent, time.Second)
				parent = target.ledger
			}
			startTestHeaderDiscovery(t, f.router, base.Sequence(), target, 7, catchupSourceQuorum)
			data := &message.LedgerData{
				LedgerHash: target.hash[:], LedgerSeq: target.seq, InfoType: message.LedgerInfoBase,
				Nodes: []message.LedgerNode{{NodeData: target.response.LedgerHeader}},
			}
			if tc.emptyError {
				data.Nodes = nil
			}
			if tc.emptyError || tc.errorFlag {
				data.Error = message.ReplyErrorNoLedger
				data.ErrorSet = true
			}
			f.router.handleMessage(&peermanagement.InboundMessage{
				PeerID: 7, Type: message.TypeLedgerData, Payload: encodePayload(t, data),
			})
			bad := f.net.calls("IncPeerBadData")
			if tc.silentDrop {
				require.Empty(t, bad)
				require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
				require.Empty(t, f.router.catchupReplay.headerDiscovery.session.headers)
			} else if tc.wantReason != "" {
				require.Len(t, bad, 1)
				require.Equal(t, tc.wantReason, bad[0].reason)
				require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
				require.Empty(t, f.router.catchupReplay.headerDiscovery.session.headers)
			} else {
				require.Empty(t, bad)
				require.Contains(t, f.router.catchupReplay.headerDiscovery.session.headers, target.seq)
				require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 2)
			}
			require.Equal(t, base.Hash(), svc.GetValidatedLedger().Hash())
		})
	}
}

func TestHeaderDiscoveryWaitsForValidationWindow(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	parent := base
	var target standardReplayTestLink
	for range 30 {
		target = buildAlternativeReplaySuccessor(t, parent, time.Second)
		parent = target.ledger
	}
	f.router.catchupReplay.recordValidationCatchupTarget(target.seq, target.hash, 7, catchupSourceQuorum)
	f.svc.SetValidatedLedgerAgeClock(func() time.Time { return base.CloseTime().Add(10 * time.Second) })
	f.router.catchupReplay.armCatchupTowardTargetWithPeer(7)
	require.Nil(t, f.router.catchupReplay.headerDiscovery.session)
	require.Empty(t, f.net.calls("RequestLedgerHeaderFromPeer"))
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	f.svc.SetValidatedLedgerAgeClock(func() time.Time { return base.CloseTime().Add(11 * time.Second) })
	f.router.catchupReplay.armCatchupTowardTargetWithPeer(7)
	require.NotNil(t, f.router.catchupReplay.headerDiscovery.session)
	require.Len(t, f.net.calls("RequestLedgerHeaderFromPeer"), 1)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}
