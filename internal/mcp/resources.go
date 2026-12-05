package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/pablocolson/k8shark/pkg/api"
)

const (
	iflQuickRefURI   = "k8shark://ifl/quick-reference"
	entryURIPrefix   = "k8shark://entry/"
	entryURITemplate = entryURIPrefix + "{id}"
)

func resourceList() map[string]any {
	return map[string]any{"resources": []map[string]any{{
		"uri":         iflQuickRefURI,
		"name":        "IFL quick reference",
		"description": "Filter syntax plus every field grouped by type and operators, generated from the hub's live field catalog.",
		"mimeType":    "text/markdown",
	}}}
}

func resourceTemplateList() map[string]any {
	return map[string]any{"resourceTemplates": []map[string]any{{
		"uriTemplate": entryURITemplate,
		"name":        "Captured entry",
		"description": "Compact summary of one retained entry (no bodies or headers); reports expired once the hub evicts it.",
		"mimeType":    "application/json",
	}}}
}

// readResource serves resources/read. A hub failure is a JSON-RPC error; an
// evicted entry is a normal result that says so.
func (s *Server) readResource(ctx context.Context, params json.RawMessage) (map[string]any, *rpcError) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.URI == "" {
		return nil, &rpcError{Code: -32602, Message: "invalid resources/read params: uri required"}
	}
	var text, mime string
	var err error
	switch {
	case p.URI == iflQuickRefURI:
		mime = "text/markdown"
		text, err = s.iflQuickReference(ctx)
	case strings.HasPrefix(p.URI, entryURIPrefix):
		id, uerr := url.PathUnescape(strings.TrimPrefix(p.URI, entryURIPrefix))
		if uerr != nil || id == "" || strings.ContainsAny(id, "/?#") {
			return nil, &rpcError{Code: -32602, Message: "invalid entry URI: " + p.URI}
		}
		mime = "application/json"
		text, err = s.entryResource(ctx, id)
	default:
		return nil, &rpcError{Code: -32002, Message: "resource not found: " + p.URI}
	}
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: err.Error()}
	}
	return map[string]any{"contents": []map[string]any{{"uri": p.URI, "mimeType": mime, "text": capText(text)}}}, nil
}

func (s *Server) entryResource(ctx context.Context, id string) (string, error) {
	body, status, err := s.get(ctx, "/api/entry/"+url.PathEscape(id))
	if err != nil {
		return "", err
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return marshalPretty(map[string]any{
			"id": id, "status": "expired",
			"reason": "the entry is no longer in the hub's ring buffer (evicted) or never existed",
		}, "entry")
	default:
		return "", fmt.Errorf("hub returned %d: %s", status, strings.TrimSpace(string(body)))
	}
	var e api.Entry
	if err := json.Unmarshal(body, &e); err != nil {
		return "", fmt.Errorf("decoding entry: %w", err)
	}
	record, err := listEntryRecord(e)
	if err != nil {
		return "", err
	}
	var rec map[string]any
	if err := json.Unmarshal(record, &rec); err != nil {
		return "", err
	}
	rec["status"], rec["outcome"] = "retained", e.Status
	return marshalPretty(rec, "entry")
}

type catalogField struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	Operators []string `json:"operators"`
	Values    []struct {
		Value string `json:"value"`
		Count int64  `json:"count"`
	} `json:"values"`
}

func (s *Server) fieldCatalog(ctx context.Context) ([]catalogField, error) {
	var catalog struct {
		Fields []catalogField `json:"fields"`
	}
	if err := s.getJSON(ctx, "/api/fields", &catalog); err != nil {
		return nil, err
	}
	return catalog.Fields, nil
}

// iflQuickReference renders the hub's field catalog as a compact Markdown
// reference: fields grouped by (type, operators), enum domains inline, and
// header fields collapsed to one pattern line.
func (s *Server) iflQuickReference(ctx context.Context) (string, error) {
	fields, err := s.fieldCatalog(ctx)
	if err != nil {
		return "", err
	}
	type group struct {
		typ, ops string
		names    []string
	}
	groups := map[string]*group{}
	var order []string
	headers := 0
	for _, f := range fields {
		if strings.HasPrefix(f.Name, "request.header.") || strings.HasPrefix(f.Name, "response.header.") {
			headers++
			continue
		}
		name := "`" + f.Name + "`"
		if f.Type == "enum" && len(f.Values) > 0 {
			vals := make([]string, 0, 8)
			for _, v := range f.Values[:min(len(f.Values), 8)] {
				vals = append(vals, v.Value)
			}
			name += " (" + strings.Join(vals, "|")
			if len(f.Values) > 8 {
				name += "|…"
			}
			name += ")"
		}
		key := f.Type + " " + strings.Join(f.Operators, " ")
		g := groups[key]
		if g == nil {
			g = &group{typ: f.Type, ops: strings.Join(f.Operators, " ")}
			groups[key] = g
			order = append(order, key)
		}
		g.names = append(g.names, name)
	}
	var b strings.Builder
	b.WriteString("# IFL quick reference\n\n" +
		"`field op value`, combined with `and`, `or`, `not` and parentheses. Quote strings (`\"shop\"`); numbers bare. " +
		"`field in (\"a\", \"b\")` tests membership; `matches` takes an RE2 regex; `==` against a CIDR (`dst.ip == \"10.0.0.0/8\"`) " +
		"tests containment. A bare quoted token is a full-text match. Unknown fields are an error, never a silent " +
		"match-nothing. `namespace` matches either endpoint.\n\n" +
		"Examples: `response.status >= 500 and dst.namespace == \"shop\"`; `elapsedMs > 500`; " +
		"`protocol == \"dns\" and dns.outcome != \"answer\"`; `policy.verdict == \"DROPPED\"`.\n\n" +
		"## Fields by type (operators)\n")
	sort.SliceStable(order, func(i, j int) bool { return groups[order[i]].typ < groups[order[j]].typ })
	for _, key := range order {
		g := groups[key]
		fmt.Fprintf(&b, "\n**%s** (%s): %s\n", g.typ, g.ops, strings.Join(g.names, ", "))
	}
	fmt.Fprintf(&b, "\n**headers** (string ops): `request.header.<name>`, `response.header.<name>` (%d observed names)\n", headers)
	b.WriteString("\nFor observed values of a field, call list_filter_fields with prefix and include_values.\n")
	return b.String(), nil
}
