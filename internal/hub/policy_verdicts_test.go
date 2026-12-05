package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/pablocolson/k8shark/pkg/api"
)

func ciliumEntry(id string, ts time.Time, verdict, reason string, src, dst api.Endpoint, allowed, denied []api.PolicyRef) *api.Entry {
	return &api.Entry{ID: id, Protocol: api.ProtocolCilium, Timestamp: ts, Source: src, Destination: dst, Status: "success",
		Policy: &api.PolicyVerdict{Verdict: verdict, DropReason: reason, Direction: "egress", L4: "TCP", AllowedBy: allowed, DeniedBy: denied}}
}

// verdictHub builds a hub whose ring holds one captured HTTP entry and a mix
// of Cilium verdicts around it. connected sets the fake Hubble connection.
func verdictHub(t *testing.T, hubble bool, connectedFor time.Duration) (*Server, time.Time) {
	t.Helper()
	opts := Options{}
	if hubble {
		opts.Hubble = HubbleOptions{Relay: "127.0.0.1:1"}
	}
	s := New(discardLogger(), opts)
	now := time.Now()
	if hubble {
		s.hubble.active = func() bool { return true }
		if connectedFor > 0 {
			s.hubble.connected.Store(true)
			s.hubble.connectedSince.Store(now.Add(-connectedFor).UnixNano())
		}
	}
	web := api.Endpoint{IP: "10.0.0.1", Port: 40000, Namespace: "shop", Workload: "web"}
	pay := api.Endpoint{IP: "10.0.0.2", Port: 8080, Namespace: "shop", Workload: "payment"}
	other := api.Endpoint{IP: "10.0.0.9", Port: 5432, Namespace: "data", Workload: "pg"}
	webOtherPort := web
	webOtherPort.Port = 41000
	deny := api.PolicyRef{Kind: "CiliumNetworkPolicy", Namespace: "shop", Name: "deny-web"}
	for _, e := range []*api.Entry{
		ciliumEntry("v-old", now.Add(-9*time.Minute), "FORWARDED", "", web, pay, []api.PolicyRef{{Namespace: "shop", Name: "allow"}}, nil),
		ciliumEntry("v-conn", now.Add(-62*time.Second), "DROPPED", "POLICY_DENIED", web, pay, nil, []api.PolicyRef{deny}),
		ciliumEntry("v-wl", now.Add(-61*time.Second), "DROPPED", "POLICY_DENIED", webOtherPort, pay, nil, nil),
		ciliumEntry("v-ct", now.Add(-50*time.Second), "DROPPED", "CT_MAP_INSERTION_FAILED", other, pay, nil, nil),
		{ID: "http-1", Protocol: api.ProtocolHTTP, Timestamp: now.Add(-60 * time.Second), Source: web, Destination: pay, Status: "error"},
	} {
		s.store.add(e)
	}
	return s, now
}

func getVerdicts(t *testing.T, s *Server, q url.Values) (policyVerdictsResponse, int) {
	t.Helper()
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	res, err := http.Get(ts.URL + "/api/policy-verdicts?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out policyVerdictsResponse
	if res.StatusCode == http.StatusOK {
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out, res.StatusCode
}

func TestPolicyVerdictsEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hubble       bool
		connectedFor time.Duration
		query        url.Values
		wantStatus   int
		wantIDs      []string
		wantResult   string
	}{
		{name: "hubble disabled", query: url.Values{"verdict": {"AUDIT"}}, wantStatus: 200, wantResult: "coverage_unknown"},
		{name: "disconnected", hubble: true, query: url.Values{"verdict": {"AUDIT"}}, wantStatus: 200, wantResult: "coverage_unknown"},
		{name: "streaming no match", hubble: true, connectedFor: time.Hour, query: url.Values{"verdict": {"AUDIT"}},
			wantStatus: 200, wantResult: "no_observed_match"},
		{name: "connected after window start", hubble: true, connectedFor: 10 * time.Second,
			query: url.Values{"verdict": {"AUDIT"}, "since": {"5m"}}, wantStatus: 200, wantResult: "coverage_unknown"},
		{name: "drops newest first", hubble: true, connectedFor: time.Hour, query: url.Values{"verdict": {"dropped"}},
			wantStatus: 200, wantResult: "matched", wantIDs: []string{"v-ct", "v-wl", "v-conn"}},
		{name: "filter", hubble: true, connectedFor: time.Hour, query: url.Values{"filter": {`src.namespace == "data"`}},
			wantStatus: 200, wantResult: "matched", wantIDs: []string{"v-ct"}},
		{name: "correlate by entry", hubble: true, connectedFor: time.Hour, query: url.Values{"entryId": {"http-1"}},
			wantStatus: 200, wantResult: "matched", wantIDs: []string{"v-conn", "v-wl"}},
		{name: "correlation window excludes old verdicts", hubble: true, connectedFor: time.Hour,
			query: url.Values{"entryId": {"http-1"}, "verdict": {"FORWARDED"}}, wantStatus: 200, wantResult: "no_observed_match"},
		{name: "limit", hubble: true, connectedFor: time.Hour, query: url.Values{"limit": {"1"}},
			wantStatus: 200, wantResult: "matched", wantIDs: []string{"v-ct"}},
		{name: "evicted entry", query: url.Values{"entryId": {"gone"}}, wantStatus: 404},
		{name: "bad verdict", query: url.Values{"verdict": {"MAYBE"}}, wantStatus: 400},
		{name: "bad filter", query: url.Values{"filter": {"nosuch.field == 1"}}, wantStatus: 400},
		{name: "bad limit", query: url.Values{"limit": {"0"}}, wantStatus: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := verdictHub(t, tc.hubble, tc.connectedFor)
			got, status := getVerdicts(t, s, tc.query)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d", status, tc.wantStatus)
			}
			if status != 200 {
				return
			}
			if got.Coverage.Result != tc.wantResult {
				t.Errorf("result = %q (%s), want %q", got.Coverage.Result, got.Coverage.Reason, tc.wantResult)
			}
			if got.Coverage.Reason == "" && tc.wantResult != "matched" {
				t.Error("empty result without a reason")
			}
			var ids []string
			for _, m := range got.Matches {
				ids = append(ids, m.ID)
			}
			if len(ids) != len(tc.wantIDs) {
				t.Fatalf("ids = %v, want %v", ids, tc.wantIDs)
			}
			for i := range ids {
				if ids[i] != tc.wantIDs[i] {
					t.Fatalf("ids = %v, want %v", ids, tc.wantIDs)
				}
			}
			if tc.name == "limit" && (!got.Truncated || got.TotalMatches != 4) {
				t.Errorf("truncated=%v total=%d", got.Truncated, got.TotalMatches)
			}
		})
	}
}

func TestPolicyVerdictAttributionAndCorrelation(t *testing.T) {
	s, _ := verdictHub(t, true, time.Hour)
	got, _ := getVerdicts(t, s, url.Values{"entryId": {"http-1"}})
	if got.Anchor == nil || got.Anchor.ID != "http-1" {
		t.Fatalf("anchor = %+v", got.Anchor)
	}
	byID := map[string]policyVerdictMatch{}
	for _, m := range got.Matches {
		byID[m.ID] = m
	}
	conn := byID["v-conn"]
	if conn.DecidedBy != "named-policy" || len(conn.Policies) != 1 || conn.Policies[0] != "shop/deny-web" {
		t.Errorf("v-conn attribution = %+v", conn)
	}
	if want := []string{"dst.ip", "dst.port", "dst.workload", "src.ip", "src.port", "src.workload"}; !equalStrings(conn.MatchedOn, want) {
		t.Errorf("v-conn matchedOn = %v, want %v", conn.MatchedOn, want)
	}
	if conn.TimeDeltaMs == nil || *conn.TimeDeltaMs != -2000 {
		t.Errorf("v-conn timeDeltaMs = %v", conn.TimeDeltaMs)
	}
	if wl := byID["v-wl"]; wl.DecidedBy != "default-deny" || len(wl.Policies) != 0 {
		t.Errorf("v-wl attribution = %+v", wl)
	}

	all, _ := getVerdicts(t, s, url.Values{"verdict": {"DROPPED"}})
	for _, m := range all.Matches {
		if m.ID == "v-ct" && (m.DecidedBy != "non-policy" || m.DropReason != "CT_MAP_INSERTION_FAILED") {
			t.Errorf("non-policy drop = %+v", m)
		}
	}
}

func TestCorrelateVerdictReplyDirection(t *testing.T) {
	a := &api.Entry{Source: api.Endpoint{IP: "1.1.1.1", Port: 5000}, Destination: api.Endpoint{IP: "2.2.2.2", Port: 80}}
	v := &api.Entry{Source: api.Endpoint{IP: "2.2.2.2", Port: 80}, Destination: api.Endpoint{IP: "1.1.1.1", Port: 5000}}
	on, _ := correlateVerdict(a, v)
	if !equalStrings(on, []string{"dst.ip", "dst.port", "src.ip", "src.port", "reversed"}) {
		t.Errorf("matchedOn = %v", on)
	}
	if on, _ := correlateVerdict(a, &api.Entry{Destination: api.Endpoint{IP: "2.2.2.2"}}); on != nil {
		t.Errorf("destination-only agreement matched: %v", on)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
