package hub

// GET /api/policy-verdicts searches the retained Cilium verdict entries
// (protocol == cilium, streamed from Hubble) — optionally around one captured
// entry, correlating by endpoints and time — and says how much the answer can
// be trusted: an empty result while Hubble is off, idle or disconnected is
// "coverage unknown", not "nothing was dropped".

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pablocolson/k8shark/pkg/api"
)

const (
	defaultVerdictLimit = 20
	maxVerdictLimit     = 200
	// verdictCorrelationWindow is how far either side of an anchor entry a
	// verdict may lie when the caller gives no explicit since/until. Cilium
	// decides once per new flow, often well before the L7 request we saw.
	verdictCorrelationWindow = 2 * time.Minute
)

// policyVerdictMatch is one compact row of /api/policy-verdicts.
type policyVerdictMatch struct {
	ID         string    `json:"id"`
	Timestamp  time.Time `json:"timestamp"`
	Verdict    string    `json:"verdict"`
	Direction  string    `json:"direction,omitempty"`
	Event      string    `json:"event,omitempty"`
	DropReason string    `json:"dropReason,omitempty"`
	L4         string    `json:"l4,omitempty"`
	Src        string    `json:"src"`
	Dst        string    `json:"dst"`
	// Policies are the policies Cilium named for this verdict (allowing for
	// FORWARDED, denying for DROPPED, both for AUDIT).
	Policies []string `json:"policies"`
	// DecidedBy says what Cilium attributes the verdict to: "named-policy",
	// "default-deny" (POLICY_DENIED with no rule allowing it), "non-policy"
	// (a drop for another reason, e.g. CT_MAP_INSERTION_FAILED) or "unknown".
	DecidedBy   string   `json:"decidedBy"`
	MatchedOn   []string `json:"matchedOn,omitempty"`
	TimeDeltaMs *int64   `json:"timeDeltaMs,omitempty"`
	score       int
}

type policyVerdictCoverage struct {
	// Result is "matched", "no_observed_match" (Hubble was streaming and the
	// retained verdicts cover the window, yet nothing matched) or
	// "coverage_unknown" (Hubble disabled, disconnected or idle, or the window
	// predates the retained verdicts).
	Result        string     `json:"result"`
	Reason        string     `json:"reason,omitempty"`
	Window        windowJSON `json:"window"`
	RetainedSince *time.Time `json:"retainedVerdictsSince"`
	RetainedUntil *time.Time `json:"retainedVerdictsUntil"`
	RetainedCount int        `json:"retainedVerdicts"`
	// CollectedSince is the start of the span verdicts are known to be
	// complete for: the later of the current Hubble connection and the
	// oldest entry still in the ring (null while not streaming).
	CollectedSince *time.Time `json:"collectedSince"`
	// WindowCoverage is full|partial|none for the window against
	// [collectedSince, now].
	WindowCoverage  string `json:"windowCoverage"`
	ScannedVerdicts int    `json:"scannedVerdicts"`
	ringOldest      *time.Time
	window          queryWindow
}

type policyVerdictsResponse struct {
	Hubble       hubbleStatus          `json:"hubble"`
	Anchor       *verdictAnchor        `json:"anchor,omitempty"`
	Coverage     policyVerdictCoverage `json:"coverage"`
	Matches      []policyVerdictMatch  `json:"matches"`
	TotalMatches int                   `json:"totalMatches"`
	Truncated    bool                  `json:"truncated"`
}

type verdictAnchor struct {
	ID        string       `json:"id"`
	Timestamp time.Time    `json:"timestamp"`
	Protocol  api.Protocol `json:"protocol"`
	Src       string       `json:"src"`
	Dst       string       `json:"dst"`
}

func (s *Server) handlePolicyVerdicts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := positiveQueryInt(q, "limit", defaultVerdictLimit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	limit = min(limit, maxVerdictLimit)
	verdict := strings.ToUpper(q.Get("verdict"))
	switch verdict {
	case "", "FORWARDED", "DROPPED", "AUDIT", "ERROR":
	default:
		http.Error(w, "verdict must be FORWARDED, DROPPED, AUDIT or ERROR", http.StatusBadRequest)
		return
	}
	pred, err := CompileFilter(q.Get("filter"))
	if err != nil {
		http.Error(w, "invalid filter: "+err.Error(), http.StatusBadRequest)
		return
	}
	window, err := parseQueryWindow(q, "since", "until", time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var anchor *api.Entry
	if id := q.Get("entryId"); id != "" {
		if anchor = s.store.get(id); anchor == nil {
			http.Error(w, "entry not found (evicted from the ring buffer or never existed)", http.StatusNotFound)
			return
		}
		if window.Since.IsZero() {
			window.Since = anchor.Timestamp.Add(-verdictCorrelationWindow)
		}
		if window.Until.IsZero() {
			window.Until = anchor.Timestamp.Add(verdictCorrelationWindow)
		}
	}
	now := time.Now()
	res := findPolicyVerdicts(s.store.snapshotEntries(s.store.capacity), anchor, pred, verdict, window)
	res.Hubble = s.hubble.status()
	res.Coverage.Result, res.Coverage.Reason = verdictCoverageResult(&res, now)
	res.Truncated = res.TotalMatches > limit
	res.Matches = res.Matches[:min(len(res.Matches), limit)]
	writeJSON(w, res)
}

func findPolicyVerdicts(entries []*api.Entry, anchor *api.Entry, pred Predicate, verdict string, window queryWindow) policyVerdictsResponse {
	res := policyVerdictsResponse{Matches: []policyVerdictMatch{}}
	var retained, ring retainedRange
	for _, e := range entries {
		ring.observe(e)
		if e.Protocol != api.ProtocolCilium || e.Policy == nil {
			continue
		}
		retained.observe(e)
		res.Coverage.RetainedCount++
		if !window.contains(e.Timestamp) || (verdict != "" && e.Policy.Verdict != verdict) || !pred(e) {
			continue
		}
		res.Coverage.ScannedVerdicts++
		m := verdictMatch(e)
		if anchor != nil {
			m.MatchedOn, m.score = correlateVerdict(anchor, e)
			if m.MatchedOn == nil {
				continue
			}
			d := e.Timestamp.Sub(anchor.Timestamp).Milliseconds()
			m.TimeDeltaMs = &d
		}
		res.Matches = append(res.Matches, m)
	}
	slices.SortFunc(res.Matches, func(a, b policyVerdictMatch) int {
		if anchor != nil {
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(absMs(a.TimeDeltaMs), absMs(b.TimeDeltaMs)), cmp.Compare(a.ID, b.ID))
		}
		return cmp.Or(b.Timestamp.Compare(a.Timestamp), cmp.Compare(a.ID, b.ID))
	})
	res.TotalMatches = len(res.Matches)
	res.Coverage.Window = windowOut(window)
	res.Coverage.window = window
	res.Coverage.RetainedSince, res.Coverage.RetainedUntil = retained.Oldest, retained.Newest
	res.Coverage.ringOldest = ring.Oldest
	if anchor != nil {
		res.Anchor = &verdictAnchor{ID: anchor.ID, Timestamp: anchor.Timestamp, Protocol: anchor.Protocol,
			Src: endpointText(anchor.Source), Dst: endpointText(anchor.Destination)}
	}
	return res
}

func absMs(p *int64) int64 {
	if p == nil {
		return 0
	}
	if *p < 0 {
		return -*p
	}
	return *p
}

func verdictMatch(e *api.Entry) policyVerdictMatch {
	pv := e.Policy
	m := policyVerdictMatch{
		ID: e.ID, Timestamp: e.Timestamp, Verdict: pv.Verdict, Direction: pv.Direction, Event: pv.Event,
		DropReason: pv.DropReason, L4: pv.L4, Src: endpointText(e.Source), Dst: endpointText(e.Destination),
		Policies: []string{}, DecidedBy: "unknown",
	}
	refs := pv.AllowedBy
	switch pv.Verdict {
	case "DROPPED":
		refs = pv.DeniedBy
	case "AUDIT":
		refs = append(append([]api.PolicyRef(nil), pv.AllowedBy...), pv.DeniedBy...)
	}
	for _, ref := range refs {
		m.Policies = append(m.Policies, ref.Key())
	}
	switch {
	case len(m.Policies) > 0:
		m.DecidedBy = "named-policy"
	case pv.DropReason == "POLICY_DENIED":
		m.DecidedBy = "default-deny"
	case pv.Verdict == "DROPPED" && pv.DropReason != "":
		m.DecidedBy = "non-policy"
	}
	return m
}

// correlateVerdict reports which fields tie verdict v to anchor a, in either
// direction (a reply-direction verdict swaps source and destination). It
// requires both ends to agree on some identity — the destination by IP or
// namespace/workload, the source likewise — and returns nil otherwise. The
// score ranks exact IP:port agreement above workload-only agreement.
func correlateVerdict(a, v *api.Entry) ([]string, int) {
	best, bestScore := []string(nil), 0
	for _, reversed := range []bool{false, true} {
		src, dst := v.Source, v.Destination
		if reversed {
			src, dst = dst, src
		}
		var on []string
		score := 0
		dstOK, srcOK := false, false
		if dst.IP != "" && dst.IP == a.Destination.IP {
			on, score, dstOK = append(on, "dst.ip"), score+3, true
			if dst.Port > 0 && dst.Port == a.Destination.Port {
				on, score = append(on, "dst.port"), score+2
			}
		}
		if sameWorkload(dst, a.Destination) {
			on, score, dstOK = append(on, "dst.workload"), score+2, true
		}
		if src.IP != "" && src.IP == a.Source.IP {
			on, score, srcOK = append(on, "src.ip"), score+3, true
			if src.Port > 0 && src.Port == a.Source.Port {
				on, score = append(on, "src.port"), score+4 // same connection
			}
		}
		if sameWorkload(src, a.Source) {
			on, score, srcOK = append(on, "src.workload"), score+2, true
		}
		if !dstOK || !srcOK {
			continue
		}
		if reversed {
			on = append(on, "reversed")
			score--
		}
		if score > bestScore {
			best, bestScore = on, score
		}
	}
	return best, bestScore
}

func sameWorkload(x, y api.Endpoint) bool {
	return x.Namespace != "" && x.Workload != "" && x.Namespace == y.Namespace && x.Workload == y.Workload
}

// endpointText labels an endpoint as its graph node label plus the port.
func endpointText(ep api.Endpoint) string {
	label := nodeLabel(&ep)
	if ep.Port > 0 {
		label += ":" + strconv.Itoa(ep.Port)
	}
	return label
}

// verdictCoverageResult fills the collected span and window coverage, then
// classifies the result. Only the current connection's span counts as
// complete: the hub doesn't remember when earlier streams were up.
func verdictCoverageResult(res *policyVerdictsResponse, now time.Time) (string, string) {
	h := res.Hubble
	res.Coverage.WindowCoverage = "none"
	if h.Connected && h.ConnectedSince != nil {
		since := *h.ConnectedSince
		if o := res.Coverage.ringOldest; o != nil && o.After(since) {
			since = *o
		}
		res.Coverage.CollectedSince = &since
		w := res.Coverage.window
		if w.Since.IsZero() {
			w.Since = since
		}
		if w.Until.IsZero() || w.Until.After(now) {
			w.Until = now
		}
		res.Coverage.WindowCoverage = retainedRange{Oldest: &since, Newest: &now}.coverage(w)
	}
	switch {
	case res.TotalMatches > 0:
		if !h.Enabled || !h.Connected || !h.Streaming {
			return "matched", "matches come from verdicts retained earlier; Hubble is not streaming now, so newer verdicts may be missing"
		}
		return "matched", ""
	case !h.Enabled:
		return "coverage_unknown", "Hubble integration is disabled (hub --hubble-relay unset): Cilium verdicts are not collected"
	case !h.Connected:
		reason := "hub is not connected to hubble-relay"
		if h.Error != "" {
			reason += ": " + h.Error
		}
		return "coverage_unknown", reason
	case !h.Streaming:
		return "coverage_unknown", "Hubble stream is idle (no viewer recently); verdicts during idle periods were not collected"
	case res.Coverage.WindowCoverage != "full":
		return "coverage_unknown", "the window is not fully inside the span verdicts were collected for (coverage " +
			res.Coverage.WindowCoverage + "): Hubble connected or the ring starts after the window began"
	}
	return "no_observed_match", "Hubble was streaming and retained verdicts cover the window, but none matched. " +
		"Cilium emits verdicts per new flow and for drops, so long-lived allowed connections may have no verdict"
}

// windowJSON renders a query window with unset (open) bounds omitted rather
// than as the zero time.
type windowJSON struct {
	Since *time.Time `json:"since,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

func windowOut(w queryWindow) windowJSON {
	var out windowJSON
	if !w.Since.IsZero() {
		out.Since = &w.Since
	}
	if !w.Until.IsZero() {
		out.Until = &w.Until
	}
	return out
}
