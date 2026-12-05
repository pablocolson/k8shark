package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// handleCompareHTTPExamples relays /api/entry/{id}/comparison: the failing
// HTTP entry next to the nearest retained success on the same route.
func (s *Server) handleCompareHTTPExamples(ctx context.Context, args map[string]any) (string, error) {
	id := argString(args, "failure_id")
	if id == "" {
		return "", fmt.Errorf("missing required argument: failure_id")
	}
	q := url.Values{}
	setTimeArgs(q, args)
	if v, ok := args["same_caller"].(bool); ok && v {
		q.Set("sameCaller", "true")
	}
	path := "/api/entry/" + url.PathEscape(id) + "/comparison"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	body, status, err := s.get(ctx, path)
	if err != nil {
		return "", err
	}
	switch status {
	case http.StatusOK:
		return prettyJSON(body, "comparison")
	case http.StatusNotFound:
		return "", fmt.Errorf("entry %s has expired from the hub's ring buffer (or never existed)", id)
	}
	return "", fmt.Errorf("hub returned %d: %s", status, strings.TrimSpace(string(body)))
}
