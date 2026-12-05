package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFindErrorClusters(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/error-clusters" || q.Get("filter") != "protocol == http" ||
			q.Get("until") != "5m" || q.Get("since") != "10m" || q.Get("limit") != "3" ||
			q.Get("baselineSince") != "15m" || q.Get("baselineUntil") != "10m" || q.Get("rank") != "increase" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"clusters":[{"signature":"s","baselineStatus":"unknown"}],"totalClusters":1,"truncated":false}`)
	}))
	defer hub.Close()
	m, isErr := callToolResult(t, New(hub.URL, "", false, discardLogger()), "find_error_clusters", map[string]any{
		"filter": "protocol == http", "since": "10m", "until": "5m", "limit": 3,
		"baseline_since": "15m", "baseline_until": "10m", "rank": "increase",
	})
	var got struct {
		Clusters      []struct{ BaselineStatus string }
		TotalClusters int
	}
	if err := json.Unmarshal([]byte(resultText(t, m)), &got); isErr || err != nil ||
		got.TotalClusters != 1 || len(got.Clusters) != 1 || got.Clusters[0].BaselineStatus != "unknown" {
		t.Fatal(m)
	}
}
