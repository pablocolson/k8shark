package mcp

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCompareHTTPExamples(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args           map[string]any
		status         int
		body, wantPath string
		wantQuery      string
		wantErr        bool
		wantInText     string
	}{
		{name: "relays", args: map[string]any{"failure_id": "a/b", "since": "10m", "same_caller": true}, status: 200,
			body:     `{"failure":{"id":"a/b"},"success":null,"matchedOn":["dst"],"reason":"every retained call failed","coverage":{}}`,
			wantPath: "/api/entry/a%2Fb/comparison", wantQuery: "sameCaller=true&since=10m", wantInText: "every retained call failed"},
		{name: "same_caller false omitted", args: map[string]any{"failure_id": "x", "same_caller": false}, status: 200,
			body: `{"failure":{},"success":{"id":"y"},"matchedOn":[],"coverage":{}}`, wantPath: "/api/entry/x/comparison", wantInText: `"y"`},
		{name: "expired", args: map[string]any{"failure_id": "x"}, status: 404, body: "not found", wantErr: true, wantInText: "expired"},
		{name: "not http", args: map[string]any{"failure_id": "x"}, status: 400, body: "comparison supports HTTP entries only", wantErr: true, wantInText: "HTTP entries only"},
		{name: "missing id", args: map[string]any{}, wantErr: true, wantInText: "missing required argument: failure_id"},
		{name: "non-boolean same_caller", args: map[string]any{"failure_id": "x", "same_caller": "yes"}, wantErr: true, wantInText: "must be a boolean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.EscapedPath() != tc.wantPath || r.URL.RawQuery != tc.wantQuery {
					t.Errorf("hub request %s?%s, want %s?%s", r.URL.EscapedPath(), r.URL.RawQuery, tc.wantPath, tc.wantQuery)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, "")
			defer ts.Close()
			if tc.wantPath == "" {
				tc.wantPath = "/api/entry/x/comparison"
			}
			m, isErr := callToolResult(t, s, "compare_http_examples", tc.args)
			if text := resultText(t, m); isErr != tc.wantErr || !strings.Contains(text, tc.wantInText) {
				t.Fatalf("isErr=%v text=%s", isErr, text)
			}
		})
	}
}
