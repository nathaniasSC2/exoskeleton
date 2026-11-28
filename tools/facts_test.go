package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nathaniasSC2/exoskeleton/store"
)

func TestLatestFutureDate(t *testing.T) {
	loc := time.UTC
	asOf := time.Date(2026, 11, 20, 15, 0, 0, 0, loc)
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, loc) }
	for _, c := range []struct {
		text string
		want time.Time
	}{
		{"Interview Monday Nov 23 2026 (about 30 min). Plan made Fri Nov 20 2026.", day(11, 23)},
		{"Sell both calls by Fri Nov 6 / Mon Nov 9 at the latest", time.Time{}},      // all past
		{"Holds Dec 2026 $40 calls and Jan 2027 $15 puts", time.Time{}},              // months, no days
		{"He decided 3 things and marched 12 miles", time.Time{}},                    // not month names
		{"Answer expected Mon Nov 30; the other one maybe December 4th", day(12, 4)}, // latest wins
		{"Trip on 2026-12-15", day(12, 15)},                                          // ISO
		{"Married June 4, 2019", time.Time{}},                                        // past year
		{"Applied today, Nov 20 2026", time.Time{}},                                  // today isn't future
		{"Won the regional final Sept 12, 2026; next race Sept 26 2027", time.Date(2027, 9, 26, 0, 0, 0, 0, loc)},
	} {
		if got := latestFutureDate(c.text, asOf, loc); !got.Equal(c.want) {
			t.Errorf("%q: got %v, want %v", c.text, got, c.want)
		}
	}
}

func TestFactExpiry(t *testing.T) {
	loc := time.UTC
	asOf := time.Date(2026, 11, 20, 15, 0, 0, 0, loc)
	exp, auto, err := factExpiry("", "Interview Monday Nov 23", asOf, loc)
	// The end of Nov 23 plus a week.
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, loc).Unix(); err != nil || !auto || exp != want {
		t.Errorf("auto: %v %v %v, want %v", time.Unix(exp, 0).UTC(), auto, err, time.Unix(want, 0).UTC())
	}
	if exp, auto, _ := factExpiry("never", "Interview Monday Nov 23", asOf, loc); exp != 0 || auto {
		t.Errorf("never: %d %v", exp, auto)
	}
	exp, auto, _ = factExpiry("2027-01-15", "Holds Jan 2027 puts", asOf, loc)
	if want := time.Date(2027, 1, 16, 0, 0, 0, 0, loc).Unix(); exp != want || auto {
		t.Errorf("explicit: %v %v", time.Unix(exp, 0).UTC(), auto)
	}
	if _, _, err := factExpiry("next week", "x", asOf, loc); err == nil {
		t.Error("a bad expires was accepted")
	}
	if exp, _, _ := factExpiry("", "Likes Ella Fitzgerald", asOf, loc); exp != 0 {
		t.Error("an undated fact got an expiry")
	}
}

func TestRememberShowsNearestAndUpdateMerges(t *testing.T) {
	r, alex, _ := testReg(t)
	ctx := context.Background()
	c := &Ctx{Person: alex, Engine: "claude"}
	call := func(name string, a Args) Result { return r.Call(ctx, c, name, a) }

	first := call("remember", Args{"fact": "Music: Alex likes Ella Fitzgerald and Nina Simone and walks with Podcasts."})
	if first.IsError || strings.Contains(first.Text, "Nearest") {
		t.Fatalf("first remember: %q", first.Text)
	}
	second := call("remember", Args{"fact": "Alex likes Ella Fitzgerald and Nina Simone, listens on Podcasts during walks."})
	if second.IsError || !strings.Contains(second.Text, "Nearest saved facts:") || !strings.Contains(second.Text, "fact 1 (as of") ||
		!strings.Contains(second.Text, "forget fact 2") {
		t.Fatalf("second remember should show fact 1 and say how to merge: %q", second.Text)
	}
	if dup := call("remember", Args{"fact": "music: alex likes ella fitzgerald and nina simone and walks with podcasts"}); !strings.Contains(dup.Text, "already saved as fact 1") {
		t.Fatalf("same words: %q", dup.Text)
	}

	up := call("update_fact", Args{"id": float64(1), "fact": "Music: Alex likes Ella Fitzgerald and Nina Simone; walks with Podcasts; prefers radio mixes."})
	if up.IsError || !strings.Contains(up.Text, "updated: fact 1") {
		t.Fatalf("update_fact: %q", up.Text)
	}
	if res := call("forget", Args{"id": float64(2)}); res.IsError {
		t.Fatalf("forget: %q", res.Text)
	}
	if res := call("update_fact", Args{"id": float64(1)}); !res.IsError {
		t.Error("update_fact with nothing to change succeeded")
	}
	if res := call("update_fact", Args{"id": float64(99), "expires": "never"}); !res.IsError {
		t.Error("update_fact on a missing fact succeeded")
	}

	// A dated fact expires on its own, and recall still finds it, marked.
	dated := call("remember", Args{"fact": "Alex has a phone interview on 2026-01-05.", "as_of": "2026-01-01"})
	if !strings.Contains(dated.Text, "expires Mon Jan 12") {
		t.Fatalf("dated fact: %q", dated.Text)
	}
	if got, _ := r.Store.SearchFacts("alex", "phone interview", 5); len(got) != 0 {
		t.Errorf("an expired fact is still context: %+v", got)
	}
	if rec := call("recall", Args{"query": "phone interview"}); !strings.Contains(rec.Text, "EXPIRED Jan 12") {
		t.Errorf("recall: %q", rec.Text)
	}
	fs, _ := r.Store.Facts("alex", false)
	var got []store.Fact
	for _, f := range fs {
		if !f.Expired(time.Now()) {
			got = append(got, f)
		}
	}
	if len(got) != 1 {
		t.Errorf("want 1 live fact after the merge, got %+v", got)
	}
}
