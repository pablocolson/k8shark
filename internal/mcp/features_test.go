package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestGetNamespaceFlows(t *testing.T) {
	enabled := `{"edges":[{"src":"a","dst":"b","expected":false},{"src":"a","dst":"c","expected":false},{"src":"b","dst":"c","expected":true}],` +
		`"namespaces":["a","b","c"],"coverage":{"enabled":true,"totalEdges":3},"inventory":{"ready":true}}`
	for _, tc := range []struct {
		name, body, wantQuery string
		args                  map[string]any
		wantEnabled           bool
		wantEdges             int
		wantTruncated         bool
	}{
		{name: "disabled", body: `{"edges":[],"namespaces":[],"coverage":{"enabled":false}}`, args: map[string]any{}},
		{name: "limited", body: enabled, wantEnabled: true, wantEdges: 2, wantTruncated: true,
			args:      map[string]any{"limit": 2, "unexpected_only": true, "since": "5m", "filter": "protocol == http"},
			wantQuery: "filter=protocol+%3D%3D+http&since=5m&unexpectedOnly=true"},
		{name: "all", body: enabled, wantEnabled: true, wantEdges: 3, args: map[string]any{"unexpected_only": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/namespaces/flows" || r.URL.RawQuery != tc.wantQuery {
					t.Errorf("hub request %s", r.URL)
				}
				_, _ = io.WriteString(w, tc.body)
			}, "")
			defer ts.Close()
			m, isErr := callToolResult(t, s, "get_namespace_flows", tc.args)
			var got struct {
				Enabled   bool              `json:"enabled"`
				Edges     []json.RawMessage `json:"edges"`
				Truncated bool              `json:"truncated"`
				Reason    string            `json:"reason"`
				Coverage  map[string]any    `json:"coverage"`
			}
			text := resultText(t, m)
			if err := json.Unmarshal([]byte(text), &got); err != nil || isErr {
				t.Fatalf("isErr=%v %v %s", isErr, err, text)
			}
			if got.Enabled != tc.wantEnabled || len(got.Edges) != tc.wantEdges || got.Truncated != tc.wantTruncated {
				t.Errorf("got %s", text)
			}
			if !tc.wantEnabled && !strings.Contains(got.Reason, "disabled") {
				t.Errorf("disabled without reason: %s", text)
			}
			if tc.wantEnabled && got.Coverage["totalEdges"] != float64(3) {
				t.Errorf("coverage not relayed: %s", text)
			}
		})
	}
}

func TestGetAppSecStatus(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"enabled":false,"mirrored":0,"dropped":0}`, "disabled on the hub"},
		{`{"enabled":true,"endpoint":"http://crowdsec:7422/","mirrored":4,"verdicts":{"ban":1}}`, `"ban": 1`},
	} {
		s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/appsec" {
				t.Errorf("path %s", r.URL.Path)
			}
			_, _ = io.WriteString(w, tc.body)
		}, "")
		m, isErr := callToolResult(t, s, "get_appsec_status", nil)
		ts.Close()
		if text := resultText(t, m); isErr || !strings.Contains(text, tc.want) {
			t.Errorf("isErr=%v text=%s, want %q", isErr, text, tc.want)
		}
	}
}
