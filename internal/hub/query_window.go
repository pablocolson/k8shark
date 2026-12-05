package hub

import (
	"fmt"
	"net/url"
	"time"

	"github.com/pablocolson/k8shark/pkg/api"
)

type queryWindow struct {
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
}

func (w queryWindow) contains(t time.Time) bool {
	return (w.Since.IsZero() || !t.Before(w.Since)) && (w.Until.IsZero() || t.Before(w.Until))
}

func parseQueryWindow(q url.Values, sinceKey, untilKey string, now time.Time) (queryWindow, error) {
	var w queryWindow
	for _, bound := range []struct {
		key string
		dst *time.Time
	}{{sinceKey, &w.Since}, {untilKey, &w.Until}} {
		if v := q.Get(bound.key); v != "" {
			t, err := parseTimeParamAt(v, now)
			if err != nil {
				return queryWindow{}, fmt.Errorf("invalid %s: %w", bound.key, err)
			}
			*bound.dst = t
		}
	}
	if !w.Since.IsZero() && !w.Until.IsZero() && !w.Since.Before(w.Until) {
		return queryWindow{}, fmt.Errorf("%s must precede %s", sinceKey, untilKey)
	}
	return w, nil
}

type retainedRange struct {
	Oldest *time.Time `json:"oldestRetained"`
	Newest *time.Time `json:"newestRetained"`
}

func (r *retainedRange) observe(e *api.Entry) {
	if r.Oldest == nil || e.Timestamp.Before(*r.Oldest) {
		r.Oldest = &e.Timestamp
	}
	if r.Newest == nil || e.Timestamp.After(*r.Newest) {
		r.Newest = &e.Timestamp
	}
}

// Coverage uses the time span of all retained traffic, independent of filters.
// The newest timestamp is included in that span, while the query end is exclusive.
func (r retainedRange) coverage(w queryWindow) string {
	switch {
	case r.Oldest == nil, !r.Oldest.Before(w.Until), r.Newest.Before(w.Since):
		return "none"
	case w.Since.Before(*r.Oldest), w.Until.After(*r.Newest):
		return "partial"
	default:
		return "full"
	}
}
