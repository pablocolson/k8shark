package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// handleFindPolicyVerdicts relays /api/policy-verdicts: retained Cilium
// verdicts, optionally correlated with one captured entry, plus whether an
// empty answer means "nothing observed" or "not collected".
func (s *Server) handleFindPolicyVerdicts(ctx context.Context, args map[string]any) (string, error) {
	q := url.Values{}
	for arg, param := range map[string]string{"entry_id": "entryId", "filter": "filter", "verdict": "verdict"} {
		if v := argString(args, arg); v != "" {
			q.Set(param, v)
		}
	}
	setTimeArgs(q, args)
	q.Set("limit", strconv.Itoa(min(max(argInt(args, "limit", 20), 1), 200)))
	body, status, err := s.get(ctx, "/api/policy-verdicts?"+q.Encode())
	if err != nil {
		return "", err
	}
	switch status {
	case http.StatusOK:
		return prettyJSON(body, "policy verdicts")
	case http.StatusNotFound:
		if id := argString(args, "entry_id"); id != "" {
			return "", fmt.Errorf("entry %s has expired from the hub's ring buffer (or never existed); correlate by filter and since/until instead", id)
		}
	}
	return "", fmt.Errorf("hub returned %d: %s", status, strings.TrimSpace(string(body)))
}
