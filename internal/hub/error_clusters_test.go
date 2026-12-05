package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/pablocolson/k8shark/pkg/api"
)

func TestHandleErrorClusters(t *testing.T) {
	s := New(discardLogger(), Options{BufferSize: 2500})
	add := func(ts int64, namespace, status, summary string, code int) {
		e := mkEntry(time.Unix(ts, 0), api.ProtocolHTTP, status, 1, api.Endpoint{},
			api.Endpoint{Namespace: namespace, Workload: "db"})
		e.ID = fmt.Sprintf("%d-%s-%s", ts, namespace, summary)
		e.Response.Summary, e.StatusCode = summary, code
		s.store.add(e)
	}

	add(100, "ignored", "success", "", 0)
	for i := range 12 {
		add(103+int64(i%6), "shop", "error", fmt.Sprintf("user %d missing", i), 500)
	}
	for i := range 2001 {
		add(111+int64(i%4), "shop", "error", fmt.Sprintf("user %d missing", i), 500)
	}
	add(115, "platform", "error", "user 99 missing", 500)
	add(117, "platform", "warning", "user 99 missing", 500)
	add(120, "outside", "error", "user 99 missing", 500)

	for _, tc := range []struct {
		name, args, namespace, status, baseline string
		baselineCount, count, groups            int
		first, last                             int64
	}{
		{"default ranking", "&baselineSince=101&baselineUntil=110", "shop", "error", "seen", 12, 2001, 3, 111, 114},
		{"latest first occurrence", "&rank=new&baselineSince=101&baselineUntil=110", "platform", "warning", "absent_in_retained_baseline", 0, 1, 3, 117, 117},
		{"partial baseline", "&baselineSince=90&baselineUntil=110", "shop", "error", "unknown", 12, 2001, 3, 111, 114},
		{"missing baseline", "&baselineSince=40&baselineUntil=90", "shop", "error", "unknown", 0, 2001, 3, 111, 114},
		{"increase ranking", "&rank=increase&baselineSince=100&baselineUntil=114&filter=status%20%3D%3D%20error", "shop", "error", "seen", 1513, 2001, 2, 111, 114},
		{"filtered by namespace", "&baselineSince=101&baselineUntil=110&filter=dst.namespace%20%3D%3D%20platform", "platform", "error", "absent_in_retained_baseline", 0, 1, 2, 115, 115},
		{"invalid rank", "&rank=invalid", "", "", "", 0, 0, 0, 0, 0},
		{"incomplete baseline", "&baselineSince=100", "", "", "", 0, 0, 0, 0, 0},
		{"invalid time range", "&baselineSince=110&baselineUntil=100", "", "", "", 0, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
				"/api/error-clusters?since=110&until=120&limit=1"+tc.args, nil))
			if tc.namespace == "" {
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
				}
				return
			}
			var got errorClustersResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("status = %d, decode = %v: %s", rec.Code, err, rec.Body)
			}
			if got.TotalClusters != tc.groups || !got.Truncated || got.ScannedEntries != 2017 ||
				got.Coverage.Oldest == nil || got.Coverage.Oldest.Unix() != 100 ||
				got.Coverage.Newest == nil || got.Coverage.Newest.Unix() != 120 || len(got.Clusters) != 1 {
				t.Fatalf("response: %+v", got)
			}
			c := got.Clusters[0]
			if c.DstNamespace != tc.namespace || c.DstWorkload != "db" || c.Protocol != api.ProtocolHTTP ||
				c.Status != tc.status || c.StatusCode != 500 || c.Summary != "user # missing" ||
				c.Count != tc.count || c.BaselineCount != tc.baselineCount || c.BaselineStatus != tc.baseline ||
				c.FirstSeen.Unix() != tc.first || c.LastSeen.Unix() != tc.last || c.Signature == "" ||
				c.SignatureVersion != 1 || len(c.ExampleIDs) != min(3, tc.count) {
				t.Fatalf("cluster: %+v", c)
			}
		})
	}
}

func TestHandleErrorClustersRanksByIncrease(t *testing.T) {
	s := New(discardLogger(), Options{})
	for _, sample := range []struct {
		ts  int64
		key string
	}{{10, "steady"}, {11, "steady"}, {20, "steady"}, {21, "steady"}, {22, "new"}, {30, "outside"}} {
		s.store.add(mkEntry(time.Unix(sample.ts, 0), api.ProtocolDNS, "error", 1, api.Endpoint{},
			api.Endpoint{Namespace: "prod", Workload: sample.key}))
	}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/error-clusters?since=20&until=30&baselineSince=10&baselineUntil=20&limit=1&rank=increase", nil))
	var got errorClustersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil ||
		len(got.Clusters) != 1 || got.Clusters[0].DstWorkload != "new" {
		t.Fatalf("status = %d, decode = %v: %s", rec.Code, err, rec.Body)
	}
}

func TestErrorClusterExamplesFilter(t *testing.T) {
	s := New(discardLogger(), Options{})
	for _, id := range []string{"demo/One", "demo/Two", "demo/one"} {
		e := mkEntry(time.Unix(10, 0), api.ProtocolHTTP, "error", 1, api.Endpoint{}, api.Endpoint{})
		e.ID = id
		s.store.add(e)
	}

	q := url.Values{"filter": {`protocol == http and (entry.id == "demo/One" or entry.id == "demo/Two")`}}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/entries?"+q.Encode(), nil))
	var got []api.Entry
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil ||
		len(got) != 2 || got[0].ID != "demo/Two" || got[1].ID != "demo/One" {
		t.Fatalf("status = %d, decode = %v: %s", rec.Code, err, rec.Body)
	}
}
