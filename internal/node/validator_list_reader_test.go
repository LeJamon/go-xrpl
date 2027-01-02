package node

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	rpctypes "github.com/LeJamon/go-xrpl/internal/rpc/types"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestPublisherInfosProjectsStates(t *testing.T) {
	cases := []struct {
		name       string
		status     validatorlist.PublisherStatus
		pending    bool
		available  bool
		remainingN int
	}{
		{name: "unavailable", status: validatorlist.StatusUnavailable},
		{name: "available", status: validatorlist.StatusAvailable, available: true},
		{name: "expired", status: validatorlist.StatusExpired},
		{name: "revoked", status: validatorlist.StatusRevoked},
		{name: "pending", status: validatorlist.StatusUnavailable, pending: true, remainingN: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := validatorlist.PublisherInfo{MasterKey: [33]byte{0xed, 1}, Status: tc.status}
			if tc.pending {
				info.Remaining = map[uint32]*validatorlist.RemainingInfo{9: {
					Sequence: 9, Effective: time.Now().Add(time.Hour), EffectiveSet: true,
				}}
			}
			got := publisherInfos([]validatorlist.PublisherInfo{info})
			if len(got) != 1 || got[0].Available != tc.available || got[0].Status != tc.status.String() {
				t.Fatalf("projection: got %+v", got)
			}
			if len(got[0].Remaining) != tc.remainingN {
				t.Fatalf("remaining: got %d want %d", len(got[0].Remaining), tc.remainingN)
			}
		})
	}
}

func validatorListRPCJSON(t *testing.T, name string, reader rpctypes.ValidatorListReader) []byte {
	t.Helper()
	registry, err := handlers.BuildRegistry()
	require.NoError(t, err)
	method, ok := registry.Get(name)
	require.True(t, ok)
	result, rpcErr := method.Handle(&rpctypes.RpcContext{
		Context:    t.Context(),
		Role:       rpctypes.RoleAdmin,
		ApiVersion: rpctypes.ApiVersion1,
		Services:   rpctypes.NewTestServiceGraph(&rpctypes.ServiceContainer{ValidatorList: reader}),
	}, nil)
	require.Nil(t, rpcErr)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	return raw
}

func TestValidatorsRPCEffectiveTime(t *testing.T) {
	epoch := time.Unix(protocol.RippleEpochUnix, 0).UTC()
	for _, tc := range []struct {
		name      string
		set       bool
		effective time.Time
		want      string
	}{
		{name: "absent", effective: epoch},
		{name: "explicit zero", set: true, effective: epoch},
		{name: "nonzero", set: true, effective: epoch.Add(123 * time.Second), want: "2000-Jan-01 00:02:03 UTC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expiration := epoch.Add(time.Hour)
			projected := publisherInfos([]validatorlist.PublisherInfo{{
				Effective: tc.effective, EffectiveSet: tc.set, Expiration: expiration,
				Remaining: map[uint32]*validatorlist.RemainingInfo{2: {
					Sequence: 2, Effective: tc.effective, EffectiveSet: tc.set, Expiration: expiration,
				}},
			}})
			require.Equal(t, tc.set, projected[0].EffectiveSet)
			raw := validatorListRPCJSON(t, "validators", httpProviderValidatorList{publishers: projected})
			var response struct {
				Publishers []map[string]json.RawMessage `json:"publisher_lists"`
			}
			require.NoError(t, json.Unmarshal(raw, &response))
			require.Len(t, response.Publishers, 1)
			current := response.Publishers[0]
			var remaining []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(current["remaining"], &remaining))
			require.Len(t, remaining, 1)
			for _, entry := range []map[string]json.RawMessage{current, remaining[0]} {
				if tc.want == "" {
					require.NotContains(t, entry, "effective")
				} else {
					var got string
					require.NoError(t, json.Unmarshal(entry["effective"], &got))
					require.Equal(t, tc.want, got)
				}
			}
		})
	}
}

func TestSiteInfosProjection(t *testing.T) {
	got := siteInfos([]validatorlist.SiteInfo{{
		URI:                "https://a (redirects to https://b)",
		RefreshSeconds:     150,
		LastDispositionSet: true,
		LastDisposition:    validatorlist.Malformed,
	}})
	if len(got) != 1 || got[0].URI != "https://a (redirects to https://b)" ||
		got[0].RefreshIntervalMin != 2 || got[0].LastDisposition != validatorlist.Invalid.String() {
		t.Fatalf("site projection: got %+v", got)
	}
}

func TestValidatorListSitesRPC(t *testing.T) {
	whole, fraction := ".000000000", ".345678987"
	switch runtime.GOOS {
	case "darwin", "ios":
		whole, fraction = ".000000", ".345678"
	case "windows":
		whole, fraction = ".0000000", ".3456789"
	}
	uris := []string{"https://a.example/list", "https://b.example/list", "https://c.example/list"}
	now := time.Date(2026, 11, 20, 13, 0, 0, 0, time.FixedZone("UTC+1", 3600))
	agg, err := validatorlist.New(validatorlist.Config{
		SiteURIs: uris,
		Clock:    func() time.Time { return now },
	})
	require.NoError(t, err)
	last := now.Add(345678987 * time.Nanosecond)
	agg.UpdateSiteState(uris[1], last, time.Time{}, "bad response", validatorlist.Malformed, 150, last.Add(150*time.Second))
	agg.UpdateSiteState(uris[2], now, now, "", validatorlist.Accepted, 300, now.Add(5*time.Minute))
	services := rpctypes.NewTestServiceGraph(&rpctypes.ServiceContainer{
		ValidatorList: &validatorListReader{agg: agg},
		BetaRPCAPI:    true,
	})
	server := rpc.NewServer(rpc.ServerOptions{Services: services, Timeout: time.Second})
	_, loopback, err := net.ParseCIDR("127.0.0.1/32")
	require.NoError(t, err)
	handler := rpc.PortMiddleware(&rpc.PortContext{AdminNets: []net.IPNet{*loopback}}, server)
	want := fmt.Sprintf(`{"result":{"status":"success","validator_sites":[{
		"uri":"https://a.example/list", "refresh_interval_min":5,
		"next_refresh_time":"2026-Nov-20 12:05:00%[1]s UTC"
	},{
		"uri":"https://b.example/list", "refresh_interval_min":2,
		"last_refresh_time":"2026-Nov-20 12:00:00%[2]s UTC", "last_refresh_status":"invalid",
		"last_refresh_message":"bad response", "next_refresh_time":"2026-Nov-20 12:02:30%[2]s UTC"
	},{
		"uri":"https://c.example/list", "refresh_interval_min":5,
		"last_refresh_time":"2026-Nov-20 12:00:00%[1]s UTC", "last_refresh_status":"accepted",
		"next_refresh_time":"2026-Nov-20 12:05:00%[1]s UTC"
	}]}}`, whole, fraction)
	for _, params := range []string{`{}`, `{"api_version":1}`, `{"api_version":2}`, `{"api_version":3}`} {
		t.Run(params, func(t *testing.T) {
			body := `{"method":"validator_list_sites","params":[` + params + `]}`
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:1234"
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code)
			require.JSONEq(t, want, rr.Body.String())
		})
	}
}

func TestValidatorListReaderNilIsSafe(t *testing.T) {
	for _, reader := range []*validatorListReader{nil, {}} {
		if reader.HasConfiguredPublishers() || reader.PublisherCount() != 0 || reader.Threshold() != 0 || reader.IsUNLBlocked() {
			t.Fatal("nil reader returned configured state")
		}
		if reader.Publishers() != nil || reader.Sites() != nil || reader.TrustedMasterKeys() != nil || reader.ListedValidators() != nil {
			t.Fatal("nil reader returned non-empty projection")
		}
	}
}
