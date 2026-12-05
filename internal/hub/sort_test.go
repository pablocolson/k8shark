package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pablocolson/k8shark/pkg/api"
)

func elapsed(ms int64) *api.Entry {
	return &api.Entry{ElapsedMs: ms}
}

func entryElapsed(entries []*api.Entry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.ElapsedMs
	}
	return out
}

func TestTopNBySortDescLimitsAndOrders(t *testing.T) {
	entries := []*api.Entry{elapsed(10), elapsed(50), elapsed(5), elapsed(90), elapsed(30)}
	got := topNBySort(entries, fieldGetter("elapsedMs"), true, 3)
	want := []int64{90, 50, 30}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", entryElapsed(got), want)
	}
	for i, w := range want {
		if got[i].ElapsedMs != w {
			t.Errorf("desc top-3 = %v, want %v", entryElapsed(got), want)
			break
		}
	}
}

func TestTopNBySortAscLimitsAndOrders(t *testing.T) {
	entries := []*api.Entry{elapsed(10), elapsed(50), elapsed(5), elapsed(90), elapsed(30)}
	got := topNBySort(entries, fieldGetter("elapsedMs"), false, 3)
	want := []int64{5, 10, 30}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", entryElapsed(got), want)
	}
	for i, w := range want {
		if got[i].ElapsedMs != w {
			t.Errorf("asc bottom-3 = %v, want %v", entryElapsed(got), want)
			break
		}
	}
}

// A limit at or beyond the input size returns everything, still ordered.
func TestTopNBySortLimitBeyondInputSize(t *testing.T) {
	entries := []*api.Entry{elapsed(3), elapsed(1), elapsed(2)}
	got := topNBySort(entries, fieldGetter("elapsedMs"), true, 10)
	want := []int64{3, 2, 1}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", entryElapsed(got), want)
	}
	for i, w := range want {
		if got[i].ElapsedMs != w {
			t.Errorf("got %v, want %v", entryElapsed(got), want)
			break
		}
	}
}

// An entry missing the sorted field (l4.rttms is "" without L4) is excluded
// rather than sorted as if it were zero.
func TestTopNBySortExcludesNonNumeric(t *testing.T) {
	entries := []*api.Entry{{ElapsedMs: 1}, {ElapsedMs: 2}}
	got := topNBySort(entries, fieldGetter("l4.rttms"), true, 10)
	if len(got) != 0 {
		t.Errorf("got %d entries, want 0 (neither entry has L4)", len(got))
	}
}

func TestValidSortField(t *testing.T) {
	if !validSortField("elapsedMs") {
		t.Error("elapsedMs should be a valid (numeric) sort field")
	}
	if validSortField("protocol") {
		t.Error("protocol is enum/string, should not be a valid sort field")
	}
	if validSortField("nonexistent.field") {
		t.Error("unknown field should not be a valid sort field")
	}
}

func TestHandleEntriesSortedPagination(t *testing.T) {
	s := New(discardLogger(), Options{})
	for _, ms := range []int64{30, 50, 20, 50, 50} {
		s.store.add(elapsed(ms))
	}
	for _, tc := range []struct {
		query string
		seqs  []int64
	}{
		{"sort=elapsedMs&order=desc&limit=2", []int64{5, 4}},
		{"sort=elapsedMs&order=desc&before_elapsed_ms=50&before_seq=4", []int64{2, 1, 3}},
		{"sort=elapsedMs&order=asc&before_elapsed_ms=30&before_seq=1", []int64{5, 4, 2}},
		{"sort=seq&order=desc&before_seq=4", []int64{3, 2, 1}},
		{"sort=elapsedMs&before_elapsed_ms=50", nil},
		{"sort=elapsedMs&before_elapsed_ms=x&before_seq=4", nil},
		{"sort=seq&before_seq=x", nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/entries?"+tc.query, nil))
			if tc.seqs == nil {
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
				}
				return
			}
			var got []*api.Entry
			if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("status = %d, decode = %v: %s", rec.Code, err, rec.Body)
			}
			if len(got) != len(tc.seqs) {
				t.Fatalf("got %d entries, want %d: %s", len(got), len(tc.seqs), rec.Body)
			}
			for i, seq := range tc.seqs {
				if got[i].Seq != seq {
					t.Errorf("entry %d got seq %d, want %d", i, got[i].Seq, seq)
				}
			}
		})
	}
}
