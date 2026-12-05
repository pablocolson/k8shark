package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pablocolson/k8shark/pkg/api"
)

// MCP-7: initialize returns a non-empty instructions field steering an agent
// toward the cheap aggregate tools before raw entries.
func TestInitializeIncludesInstructions(t *testing.T) {
	s := New("http://hub.invalid", "", false, discardLogger())
	resp := s.dispatch(context.Background(), rpcRequest{Method: "initialize", ID: json.RawMessage("1")})
	if resp.Error != nil {
		t.Fatalf("initialize returned an error: %+v", resp.Error)
	}
	result, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("result type = %T, want map[string]any", resp.Result)
	}
	instructions, _ := result["instructions"].(string)
	if instructions == "" {
		t.Fatal("initialize result has no instructions")
	}
	if !strings.Contains(instructions, "get_stats") {
		t.Errorf("instructions = %q, want it to mention get_stats", instructions)
	}
}

// MCP-7: every tool is annotated readOnlyHint=true except start_pcap, the one
// tool that changes state.
func TestToolDefsReadOnlyHintExceptStartPcap(t *testing.T) {
	s := New("http://hub.invalid", "", true, discardLogger())
	defs := s.toolDefs()

	seenStartPcap := false
	for _, d := range defs {
		if d.Annotations == nil {
			t.Errorf("tool %q has no annotations", d.Name)
			continue
		}
		if d.Name == "start_pcap" {
			seenStartPcap = true
			if d.Annotations.ReadOnlyHint {
				t.Errorf("start_pcap readOnlyHint = true, want false (it mutates capture state)")
			}
			continue
		}
		if !d.Annotations.ReadOnlyHint {
			t.Errorf("tool %q readOnlyHint = false, want true", d.Name)
		}
	}
	if !seenStartPcap {
		t.Fatal("start_pcap not registered with allowCapture=true")
	}
}

func TestReadToolsRelayHubQueries(t *testing.T) {
	const filter = `protocol == "http" and dst.namespace == "shop"`
	const fields = `{"fields":[{"name":"dst.namespace","type":"string","operators":["==","in"],"values":[` +
		`{"value":"a","count":10},{"value":"b","count":9},{"value":"c","count":8},{"value":"d","count":7},` +
		`{"value":"e","count":6},{"value":"f","count":5},{"value":"g","count":4},{"value":"h","count":3},` +
		`{"value":"i","count":2},{"value":"j","count":1}]},` +
		`{"name":"http.method","type":"enum","operators":["=="],"values":[{"value":"GET","count":1}]},` +
		`{"name":"request.path","type":"freetext","operators":["contains"]}]}`
	for _, tc := range []struct {
		name, tool, path string
		args             map[string]any
		query            url.Values
		hubBody, want    string
	}{
		{
			name: "summary with arguments", tool: "get_traffic_summary", path: "/api/summary",
			args:    map[string]any{"group_by": "namespace", "filter": filter, "since": "15m", "until": "5m", "limit": 4},
			query:   url.Values{"groupBy": {"namespace"}, "filter": {filter}, "since": {"15m"}, "until": {"5m"}, "limit": {"4"}},
			hubBody: `{"groupBy":"namespace","total":1,"totalContributions":2,"groupCountMode":"distinctEndpoints","groups":[{"key":"shop","count":1}]}`,
		},
		{
			name: "summary defaults", tool: "get_traffic_summary", path: "/api/summary",
			query: url.Values{"limit": {"25"}}, hubBody: `{"groupBy":"workload","groups":[]}`,
		},
		{
			name: "timeline with arguments", tool: "get_timeline", path: "/api/timeline",
			args:    map[string]any{"filter": filter, "since": "15m", "until": "1m", "bucket_seconds": 30},
			query:   url.Values{"filter": {filter}, "since": {"15m"}, "until": {"1m"}, "bucket": {"30"}},
			hubBody: `{"bucketSeconds":30,"buckets":[{"start":"2026-03-10T12:00:00Z","entries":12,"errors":2}]}`,
		},
		{
			name: "timeline defaults", tool: "get_timeline", path: "/api/timeline",
			query: url.Values{}, hubBody: `{"bucketSeconds":60,"buckets":[]}`,
		},
		{
			name: "workers", tool: "get_workers", path: "/api/workers",
			query: url.Values{}, hubBody: `[{"node":"node-a","connected":true,"capturePaused":false}]`,
		},
		{
			name: "fields", tool: "list_filter_fields", path: "/api/fields",
			query: url.Values{}, hubBody: fields,
			want: `[{"name":"dst.namespace","type":"string","operators":["==","in"],"values":["a","b","c","d","e","f","g","h"]},` +
				`{"name":"http.method","type":"enum","operators":["=="],"values":["GET"]},` +
				`{"name":"request.path","type":"freetext","operators":["contains"]}]`,
		},
		{
			name: "namespaces", tool: "list_namespaces", path: "/api/summary",
			query:   url.Values{"groupBy": {"namespace"}, "limit": {"200"}},
			hubBody: `{"groupBy":"namespace","groups":[{"key":"shop","count":1}]}`,
		},
		{
			name: "workloads", tool: "list_workloads", path: "/api/summary",
			query:   url.Values{"groupBy": {"workload"}, "limit": {"200"}},
			hubBody: `{"groupBy":"workload","groups":[{"key":"shop/api","count":1}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != tc.path || !reflect.DeepEqual(r.URL.Query(), tc.query) {
					t.Errorf("hub request = %s %s, want GET %s query %v", r.Method, r.URL, tc.path, tc.query)
				}
				_, _ = w.Write([]byte(tc.hubBody))
			}, "")
			defer ts.Close()

			m, isErr := callToolResult(t, s, tc.tool, tc.args)
			text := resultText(t, m)
			if isErr {
				t.Fatalf("tool returned an error: %s", text)
			}
			expected := tc.want
			if expected == "" {
				expected = tc.hubBody
			}
			var got, want any
			if err := json.Unmarshal([]byte(expected), &want); err != nil {
				t.Fatalf("invalid expected JSON: %v", err)
			}
			if err := json.Unmarshal([]byte(text), &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("tool result = %s, decode=%v; want %s", text, err, expected)
			}
		})
	}
}

// MCP-5: a full page (returned count == limit) hints the before_seq cursor to
// keep paging older; a partial page (fewer entries than limit, meaning the
// buffer's been exhausted) does not.
func TestHandleListEntriesBeforeSeqAndNextPageHint(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		entries := []api.Entry{
			{ID: "a", Seq: 10, Protocol: api.ProtocolHTTP},
			{ID: "b", Seq: 9, Protocol: api.ProtocolHTTP},
		}
		if limit < len(entries) {
			entries = entries[:limit]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(entries)
	}))
	defer srv.Close()

	s := &Server{hubURL: srv.URL, http: &http.Client{Timeout: 5 * time.Second}, log: discardLogger()}

	out, err := s.handleListEntries(context.Background(), map[string]any{"limit": float64(2), "before_seq": float64(11)})
	if err != nil {
		t.Fatalf("handleListEntries: %v", err)
	}
	if !strings.Contains(gotQuery, "before_seq=11") {
		t.Errorf("hub query = %q, want it to carry before_seq=11", gotQuery)
	}
	if !strings.Contains(out, `"seq": 10`) {
		t.Errorf("output missing a seq field:\n%s", out)
	}
	if !strings.Contains(out, "next page: call again with before_seq=9") {
		t.Errorf("full page should hint the next before_seq:\n%s", out)
	}

	out, err = s.handleListEntries(context.Background(), map[string]any{"limit": float64(5)})
	if err != nil {
		t.Fatalf("handleListEntries: %v", err)
	}
	if strings.Contains(out, "next page") {
		t.Errorf("a partial page must not hint a next page:\n%s", out)
	}
}

// MCP-5: oversized tool output is capped with an explicit, non-silent notice
// rather than an unbounded (or silently mangled) result.
func TestCapText(t *testing.T) {
	short := "hello"
	if got := capText(short); got != short {
		t.Errorf("capText(short) = %q, want unchanged", got)
	}

	big := strings.Repeat("a", maxToolTextBytes+500)
	got := capText(big)
	if len(got) <= maxToolTextBytes {
		t.Fatalf("capped output should include the truncation notice, making it longer than the raw cap")
	}
	if !strings.HasPrefix(got, strings.Repeat("a", maxToolTextBytes)) {
		t.Error("capText should preserve the first maxToolTextBytes bytes verbatim")
	}
	if !strings.Contains(got, "truncated") || !strings.Contains(got, "before_seq") {
		t.Errorf("capText output missing an explicit truncation notice: %q", got[len(got)-200:])
	}

	// A multi-byte rune sitting right at the cut point must not be split
	// into invalid UTF-8.
	multibyte := strings.Repeat("a", maxToolTextBytes-1) + "é" + "bbb" // é is 2 bytes in UTF-8
	got = capText(multibyte)
	notice := strings.Index(got, "\n\n... [truncated")
	if notice < 0 {
		t.Fatal("expected a truncation notice")
	}
	if !utf8.ValidString(got[:notice]) {
		t.Errorf("truncated prefix is not valid UTF-8: %q", got[:notice])
	}
}

func TestTrafficSummaryRankingArgs(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/summary" || q.Get("sort") != "p95" ||
			q.Get("order") != "asc" || q.Get("minCount") != "4" || q.Get("since") != "15m" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"groups":[],"totalGroups":0,"truncated":false}`)
	}))
	defer hub.Close()
	m, isErr := callToolResult(t, New(hub.URL, "", false, discardLogger()), "get_traffic_summary",
		map[string]any{"sort": "p95", "order": "asc", "min_count": 4, "since": "15m"})
	if isErr || !strings.Contains(resultText(t, m), "totalGroups") {
		t.Fatal(m)
	}
}
