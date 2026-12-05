package mcp

import (
	"context"
	"net/url"
	"strconv"
)

func (s *Server) handleFindErrorClusters(ctx context.Context, args map[string]any) (string, error) {
	q := url.Values{}
	for arg, param := range map[string]string{
		"filter": "filter", "rank": "rank",
		"baseline_since": "baselineSince", "baseline_until": "baselineUntil",
	} {
		if v := argString(args, arg); v != "" {
			q.Set(param, v)
		}
	}
	setTimeArgs(q, args)
	q.Set("limit", strconv.Itoa(max(1, argInt(args, "limit", 20))))
	return s.getPretty(ctx, "/api/error-clusters?"+q.Encode(), "error clusters")
}
