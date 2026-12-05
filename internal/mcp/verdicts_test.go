package mcp

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFindPolicyVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       map[string]any
		hubStatus  int
		hubBody    string
		wantQuery  map[string]string
		wantErr    bool
		wantInText string
	}{
		{name: "relays arguments", hubStatus: 200,
			args:       map[string]any{"entry_id": "e1", "filter": "protocol == cilium", "since": "10m", "until": "1m", "verdict": "DROPPED", "limit": 500},
			hubBody:    `{"hubble":{"enabled":true},"coverage":{"result":"matched"},"matches":[{"id":"v1","decidedBy":"default-deny"}],"truncated":false}`,
			wantQuery:  map[string]string{"entryId": "e1", "filter": "protocol == cilium", "since": "10m", "until": "1m", "verdict": "DROPPED", "limit": "200"},
			wantInText: `"decidedBy": "default-deny"`},
		{name: "coverage unknown passes through", hubStatus: 200, args: map[string]any{},
			hubBody:    `{"hubble":{"enabled":false},"coverage":{"result":"coverage_unknown","reason":"Hubble integration is disabled"},"matches":[],"truncated":false}`,
			wantQuery:  map[string]string{"limit": "20"},
			wantInText: "coverage_unknown"},
		{name: "expired anchor", hubStatus: 404, hubBody: "entry not found", args: map[string]any{"entry_id": "old"},
			wantErr: true, wantInText: "expired"},
		{name: "invalid verdict rejected locally", args: map[string]any{"verdict": "dropped"}, wantErr: true, wantInText: "invalid verdict"},
		{name: "hub 400", hubStatus: 400, hubBody: "invalid filter: unknown field", args: map[string]any{"filter": "x == 1"},
			wantErr: true, wantInText: "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/policy-verdicts" {
					t.Errorf("path %s", r.URL.Path)
				}
				for k, v := range tc.wantQuery {
					if got := r.URL.Query().Get(k); got != v {
						t.Errorf("query %s = %q, want %q", k, got, v)
					}
				}
				w.WriteHeader(tc.hubStatus)
				_, _ = io.WriteString(w, tc.hubBody)
			}, "")
			defer ts.Close()
			m, isErr := callToolResult(t, s, "find_policy_verdicts", tc.args)
			if text := resultText(t, m); isErr != tc.wantErr || !strings.Contains(text, tc.wantInText) {
				t.Fatalf("isErr=%v text=%s", isErr, text)
			}
		})
	}
}
