package mcp

import (
	"context"
	"net/url"
	"strconv"
)

func (s *Server) handleDiffTraffic(ctx context.Context, args map[string]any) (string, error) {
	q := url.Values{}
	for arg, param := range map[string]string{
		"baseline_since": "baselineSince", "baseline_until": "baselineUntil",
		"current_since": "currentSince", "current_until": "currentUntil",
		"group_by": "groupBy", "filter": "filter", "lookback": "lookback", "rank_by": "rank",
	} {
		if v := argString(args, arg); v != "" {
			q.Set(param, v)
		}
	}
	q.Set("limit", strconv.Itoa(max(1, argInt(args, "limit", 20))))
	if _, ok := args["min_samples"]; ok {
		q.Set("minCount", strconv.Itoa(argInt(args, "min_samples", 1)))
	}
	return s.getPretty(ctx, "/api/traffic/diff?"+q.Encode(), "traffic diff")
}
