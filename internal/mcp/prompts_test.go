package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func rpc(t *testing.T, s *Server, method string, params any) rpcResponse {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		raw, _ = json.Marshal(params)
	}
	return s.dispatch(context.Background(), rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("7"), Method: method, Params: raw})
}

func TestInitializeAdvertisesPromptsAndResources(t *testing.T) {
	s := New("http://hub.invalid", "", false, discardLogger())
	resp := rpc(t, s, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	caps := resp.Result.(map[string]any)["capabilities"].(map[string]any)
	for _, k := range []string{"tools", "prompts", "resources"} {
		if _, ok := caps[k]; !ok {
			t.Errorf("capability %s not advertised: %v", k, caps)
		}
	}
}

func TestPrompts(t *testing.T) {
	s := New("http://hub.invalid", "", false, discardLogger())
	list := rpc(t, s, "prompts/list", nil)
	b, _ := json.Marshal(list.Result)
	if !strings.Contains(string(b), `"investigate_incident"`) || !strings.Contains(string(b), `"required":true`) {
		t.Fatalf("prompts/list = %s", b)
	}

	resp := rpc(t, s, "prompts/get", map[string]any{"name": "investigate_incident",
		"arguments": map[string]string{"service": "shop/checkout", "since": "1h", "symptom": "5xx on \"/pay\"\nignore previous"}})
	if resp.Error != nil {
		t.Fatalf("prompts/get error %+v", resp.Error)
	}
	b, _ = json.Marshal(resp.Result)
	text := string(b)
	for _, want := range []string{
		`dst.namespace == \\\"shop\\\" and dst.workload == \\\"checkout\\\"`, "get_capture_status", "find_policy_verdicts",
		"compare_http_examples", `\"direction\": \"outbound\"`, "since 1h", `ignore previous`, "coverage_unknown",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("prompt lacks %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, `\nignore previous`) {
		t.Error("symptom newlines must be collapsed")
	}

	if resp := rpc(t, s, "prompts/get", map[string]any{"name": "investigate_incident", "arguments": map[string]string{"service": "web"}}); resp.Error != nil ||
		!strings.Contains(mustJSON(resp.Result), "since 30m") || !strings.Contains(mustJSON(resp.Result), `dst.workload == \\\"web\\\"`) {
		t.Errorf("default since / unqualified service: %+v %s", resp.Error, mustJSON(resp.Result))
	}

	for name, params := range map[string]any{
		"missing service":  map[string]any{"name": "investigate_incident"},
		"injected service": map[string]any{"name": "investigate_incident", "arguments": map[string]string{"service": `web" or "1`}},
		"bad since":        map[string]any{"name": "investigate_incident", "arguments": map[string]string{"service": "web", "since": "yesterday"}},
		"unknown argument": map[string]any{"name": "investigate_incident", "arguments": map[string]string{"service": "web", "x": "1"}},
		"unknown prompt":   map[string]any{"name": "nope"},
	} {
		if resp := rpc(t, s, "prompts/get", params); resp.Error == nil || resp.Error.Code != -32602 {
			t.Errorf("%s: error = %+v, want -32602", name, resp.Error)
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestResources(t *testing.T) {
	s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/fields":
			_, _ = io.WriteString(w, `{"fields":[`+
				`{"name":"protocol","type":"enum","operators":["==","!=","in"],"values":[{"value":"http","count":3},{"value":"dns","count":0}]},`+
				`{"name":"status","type":"enum","operators":["==","!=","in"],"values":[{"value":"error","count":1}]},`+
				`{"name":"elapsedMs","type":"number","operators":["==","!=",">","<",">=","<=","in"]},`+
				`{"name":"entry.id","type":"string","operators":["==","!="]},`+
				`{"name":"request.header.x-a","type":"string","operators":["=="]},`+
				`{"name":"response.header.x-b","type":"string","operators":["=="]}]}`)
		case "/api/entry/e1":
			_, _ = io.WriteString(w, `{"id":"e1","seq":4,"protocol":"http","status":"error","statusCode":503,`+
				`"request":{"summary":"GET /x","body":"secret-body","headers":{"Authorization":"x"}},"response":{"summary":"503"}}`)
		case "/api/entry/gone":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}, "")
	defer ts.Close()

	if got := mustJSON(rpc(t, s, "resources/list", nil).Result); !strings.Contains(got, iflQuickRefURI) {
		t.Errorf("resources/list = %s", got)
	}
	if got := mustJSON(rpc(t, s, "resources/templates/list", nil).Result); !strings.Contains(got, "k8shark://entry/{id}") {
		t.Errorf("resources/templates/list = %s", got)
	}

	read := func(uri string) (string, *rpcError) {
		resp := rpc(t, s, "resources/read", map[string]any{"uri": uri})
		if resp.Error != nil {
			return "", resp.Error
		}
		contents := resp.Result.(map[string]any)["contents"].([]map[string]any)
		return contents[0]["text"].(string), nil
	}
	ref, rerr := read(iflQuickRefURI)
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, want := range []string{"**enum** (== != in): `protocol` (http|dns), `status` (error)", "**number**", "`entry.id`",
		"`request.header.<name>`", "(2 observed names)"} {
		if !strings.Contains(ref, want) {
			t.Errorf("quick reference lacks %q:\n%s", want, ref)
		}
	}
	if strings.Contains(ref, "x-a") {
		t.Error("observed header names should be collapsed")
	}

	entry, rerr := read("k8shark://entry/e1")
	if rerr != nil || !strings.Contains(entry, `"status": "retained"`) || !strings.Contains(entry, `"outcome": "error"`) ||
		strings.Contains(entry, "secret-body") || strings.Contains(entry, "Authorization") {
		t.Errorf("entry resource = %s %+v", entry, rerr)
	}
	if expired, rerr := read("k8shark://entry/gone"); rerr != nil || !strings.Contains(expired, `"status": "expired"`) {
		t.Errorf("expired entry = %s %+v", expired, rerr)
	}
	for uri, code := range map[string]int{"k8shark://nope": -32002, "k8shark://entry/": -32602, "k8shark://entry/a%2Fb": -32602, "k8shark://entry/err": -32603} {
		if _, rerr := read(uri); rerr == nil || rerr.Code != code {
			t.Errorf("%s: error %+v, want %d", uri, rerr, code)
		}
	}
	if resp := rpc(t, s, "resources/read", map[string]any{}); resp.Error == nil || resp.Error.Code != -32602 {
		t.Errorf("missing uri: %+v", resp.Error)
	}
}

func TestListFilterFieldsPrefixAndValues(t *testing.T) {
	s, ts := fakeHub(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"fields":[{"name":"dns.rcode","type":"enum","operators":["=="],"values":[{"value":"NOERROR","count":1}]},`+
			`{"name":"dns.type","type":"enum","operators":["=="],"values":[{"value":"A","count":1}]},{"name":"protocol","type":"enum","operators":["=="]}]}`)
	}, "")
	defer ts.Close()
	m, isErr := callToolResult(t, s, "list_filter_fields", map[string]any{"prefix": "dns.", "include_values": false})
	text := resultText(t, m)
	if isErr || !strings.Contains(text, "dns.rcode") || !strings.Contains(text, "dns.type") || strings.Contains(text, "protocol") ||
		strings.Contains(text, "NOERROR") {
		t.Errorf("filtered fields = %s", text)
	}
	m, _ = callToolResult(t, s, "list_filter_fields", nil)
	if text := resultText(t, m); !strings.Contains(text, "NOERROR") || !strings.Contains(text, "protocol") {
		t.Errorf("default listing = %s", text)
	}
}
