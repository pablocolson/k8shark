package mcp

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestDiffTraffic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   map[string]any
		params map[string]string
	}{
		{"explicit", map[string]any{
			"baseline_since": "20m", "baseline_until": "10m", "current_since": "10m", "current_until": "1s",
		}, map[string]string{
			"baselineSince": "20m", "baselineUntil": "10m", "currentSince": "10m", "currentUntil": "1s",
			"limit": "20",
		}},
		{"lookback", map[string]any{
			"lookback": "10m", "group_by": "http_route", "filter": "protocol == http",
			"rank_by": "p95Delta", "min_samples": 4, "limit": 1,
		}, map[string]string{
			"lookback": "10m", "groupBy": "http_route", "filter": "protocol == http",
			"rank": "p95Delta", "minCount": "4", "limit": "1",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/api/traffic/diff" || len(q) != len(tc.params) {
					t.Errorf("unexpected request %s", r.URL)
				}
				for key, want := range tc.params {
					if got := q.Get(key); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				_, _ = io.WriteString(w, `{"coverage":{"baseline":"none","current":"partial"},"groups":[{"novelty":"unknown"}]}`)
			}))
			defer hub.Close()
			m, isErr := callToolResult(t, New(hub.URL, "", false, discardLogger()), "diff_traffic", tc.args)
			var got struct {
				Coverage map[string]string
				Groups   []struct{ Novelty string }
			}
			if err := json.Unmarshal([]byte(resultText(t, m)), &got); isErr || err != nil ||
				got.Coverage["baseline"] != "none" || len(got.Groups) != 1 || got.Groups[0].Novelty != "unknown" {
				t.Fatal(m)
			}
		})
	}
}
