package tools

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nathaniasSC2/exoskeleton/store"
)

// Facts are the person's long-term memory. Before 2026-11-28 remember only
// refused exact repeats and facts never aged, so the store filled with
// near-duplicates and plans whose dates had passed (an interview, an exit
// plan) that kept being served as context. Now remember shows the nearest
// saved facts so the model can fold a repeat or a change into the old one
// (update_fact), and facts carry as_of and expires.

const nearFacts = 3

// dateTTL is how long a fact that names a future date stays context after
// that date: long enough to ask how it went.
const dateTTL = 7 * 24 * time.Hour

func (r *Registry) remember(_ context.Context, c *Ctx, a Args) Result {
	loc := r.Cfg.Loc
	now := time.Now().In(loc)
	asOf, err := factDay(a.S("as_of"), loc, false)
	if err != nil {
		return Result{Text: "as_of: " + err.Error(), IsError: true}
	}
	if asOf.IsZero() {
		asOf = now
	}
	text := a.S("fact")
	if c.TaintedBy() != "" {
		text = markWeb(text)
	}
	exp, auto, err := factExpiry(a.S("expires"), text, asOf, loc)
	if err != nil {
		return Result{Text: "expires: " + err.Error(), IsError: true}
	}
	id, dup, err := r.Store.SaveFact(store.Fact{Person: c.Person.ID, Text: text, Source: fmt.Sprintf("turn %d", c.TurnID),
		AsOf: asOf.Unix(), Expires: exp})
	if err != nil {
		return Result{Text: err.Error(), IsError: true}
	}
	if dup {
		return Result{Text: fmt.Sprintf("already saved as fact %d (same words); nothing new stored", id)}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "saved (fact %d", id)
	switch {
	case exp > 0 && auto:
		fmt.Fprintf(&b, ", expires %s: a week after the date it names; update_fact can change that", lastDay(exp, loc).Format("Mon Jan 2"))
	case exp > 0:
		fmt.Fprintf(&b, ", expires %s", lastDay(exp, loc).Format("Mon Jan 2"))
	}
	b.WriteString(")")
	near, _ := r.Store.FindFacts(c.Person.ID, text, nearFacts, store.FactQuery{Pinned: true, Expired: true, Except: id})
	if len(near) > 0 {
		b.WriteString("\nNearest saved facts:\n")
		for _, f := range near {
			b.WriteString(r.factLine(f, now) + "\n")
		}
		fmt.Fprintf(&b, "If one of these says the same thing, or the new fact changes or replaces it, keep one fact: update_fact the older one with the combined, current sentence, then forget fact %d.", id)
	}
	return Result{Text: strings.TrimSpace(b.String())}
}

func (r *Registry) updateFact(_ context.Context, c *Ctx, a Args) Result {
	loc := r.Cfg.Loc
	id := a.I("id")
	old, err := r.Store.Fact(c.Person.ID, id)
	if err != nil {
		return Result{Text: err.Error(), IsError: true}
	}
	var u store.FactUpdate
	text := old.Text
	if t := a.S("fact"); t != "" {
		if c.TaintedBy() != "" {
			t = markWeb(t)
		}
		u.Text, text = &t, t
	}
	if s := a.S("as_of"); s != "" {
		d, err := factDay(s, loc, false)
		if err != nil {
			return Result{Text: "as_of: " + err.Error(), IsError: true}
		}
		v := d.Unix()
		u.AsOf = &v
	}
	asOf := time.Now().In(loc)
	if u.AsOf != nil {
		asOf = time.Unix(*u.AsOf, 0).In(loc)
	}
	if s := a.S("expires"); s != "" || u.Text != nil {
		// A rewritten fact gets its expiry worked out again unless one is given.
		exp, _, err := factExpiry(s, text, asOf, loc)
		if err != nil {
			return Result{Text: "expires: " + err.Error(), IsError: true}
		}
		u.Expires = &exp
	}
	if u.Text == nil && u.AsOf == nil && u.Expires == nil {
		return Result{Text: "nothing to change: give fact, as_of or expires", IsError: true}
	}
	if err := r.Store.UpdateFact(c.Person.ID, id, u); err != nil {
		return Result{Text: err.Error(), IsError: true}
	}
	f, _ := r.Store.Fact(c.Person.ID, id)
	return Result{Text: "updated: " + r.factLine(f, time.Now().In(loc))}
}

func (r *Registry) forget(_ context.Context, c *Ctx, a Args) Result {
	if r.Store.DeleteFact(c.Person.ID, a.I("id")) {
		return Result{Text: "deleted"}
	}
	return Result{Text: "no such fact", IsError: true}
}

func (r *Registry) recall(_ context.Context, c *Ctx, a Args) Result {
	q := a.S("query")
	now := time.Now().In(r.Cfg.Loc)
	var b strings.Builder
	// Expired facts are still history worth finding ("how did the interview
	// go?"), so recall shows them, marked.
	facts, _ := r.Store.FindFacts(c.Person.ID, q, 8, store.FactQuery{Expired: true})
	for _, f := range facts {
		b.WriteString(r.factLine(f, now) + "\n")
	}
	turns, _ := r.Store.SearchTurns(c.Person.ID, q, 8)
	sort.Slice(turns, func(i, j int) bool { return turns[i].ID < turns[j].ID })
	for _, t := range turns {
		when := time.Unix(t.Started, 0).In(r.Cfg.Loc).Format("Jan 2 2006")
		if t.Input != "" {
			fmt.Fprintf(&b, "[%s] %s: %s\n", when, c.Person.Name, clip(t.Input, 300))
		}
		fmt.Fprintf(&b, "[%s] %s: %s\n", when, r.Cfg.Name, clip(t.Reply, 400))
	}
	if b.Len() == 0 {
		return Result{Text: "nothing found"}
	}
	return Result{Text: b.String()}
}

// factLine is how a fact is shown to the model: id, as-of date, expiry.
func (r *Registry) factLine(f store.Fact, now time.Time) string {
	loc := r.Cfg.Loc
	tags := []string{"as of " + time.Unix(f.AsOf, 0).In(loc).Format("Jan 2 2006")}
	if f.Pinned {
		tags = append(tags, "pinned")
	}
	if f.Expires > 0 {
		when := lastDay(f.Expires, loc).Format("Jan 2")
		if f.Expired(now) {
			tags = append(tags, "EXPIRED "+when+", may be out of date")
		} else {
			tags = append(tags, "expires "+when)
		}
	}
	return fmt.Sprintf("fact %d (%s): %s", f.ID, strings.Join(tags, ", "), clip(f.Text, 400))
}

// factDay reads YYYY-MM-DD as the start (or, with end, the end) of that local day.
func factDay(s string, loc *time.Location, end bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	d, err := time.ParseInLocation("2006-01-02", s, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("use YYYY-MM-DD")
	}
	if end {
		d = d.AddDate(0, 0, 1)
	}
	return d, nil
}

// factExpiry works out a fact's expiry (unix; 0 = never). An explicit value
// wins: "never", or YYYY-MM-DD (it expires at the end of that day). Otherwise
// a fact that names a date after asOf is about something coming up, and
// expires dateTTL after the latest such date; anything else never expires.
// auto says the expiry came from the text.
func factExpiry(given, text string, asOf time.Time, loc *time.Location) (exp int64, auto bool, err error) {
	switch g := strings.ToLower(strings.TrimSpace(given)); g {
	case "never", "none", "0":
		return 0, false, nil
	case "":
	default:
		d, err := factDay(g, loc, true)
		if err != nil {
			return 0, false, err
		}
		return d.Unix(), false, nil
	}
	if last := latestFutureDate(text, asOf, loc); !last.IsZero() {
		return last.AddDate(0, 0, 1).Add(dateTTL).Unix(), true, nil
	}
	return 0, false, nil
}

var (
	// "Nov 23", "Monday Nov 23 2026", "November 23rd, 2026", "Sept 12" and "2026-11-23".
	// A month with no day ("Dec 2026 calls") is not a date here.
	// Month names are whole words ("decided 3 things" is not Dec 3).
	factMonthDayRe = regexp.MustCompile(`(?i)\b(jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|sep(?:t(?:ember)?)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)\.?\s+(\d{1,2})(?:st|nd|rd|th)?\b(?:,?\s+(\d{4})\b)?`)
	factISORe      = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
	factMonths     = map[string]time.Month{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "sept": 9, "oct": 10, "nov": 11, "dec": 12}
)

// latestFutureDate is the latest calendar day the text names that falls after
// asOf's day (zero if none). A date with no year takes asOf's year.
func latestFutureDate(text string, asOf time.Time, loc *time.Location) time.Time {
	asOf = asOf.In(loc)
	today := time.Date(asOf.Year(), asOf.Month(), asOf.Day(), 0, 0, 0, 0, loc)
	var best time.Time
	consider := func(y, m, d int) {
		if m < 1 || m > 12 || d < 1 || d > 31 {
			return
		}
		t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, loc)
		if t.Day() != d { // Feb 30
			return
		}
		if t.After(today) && t.After(best) {
			best = t
		}
	}
	for _, m := range factMonthDayRe.FindAllStringSubmatch(text, -1) {
		y := asOf.Year()
		if m[3] != "" {
			y, _ = strconv.Atoi(m[3])
		}
		d, _ := strconv.Atoi(m[2])
		consider(y, int(factMonths[strings.ToLower(m[1][:3])]), d)
	}
	for _, m := range factISORe.FindAllStringSubmatch(text, -1) {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		consider(y, mo, d)
	}
	return best
}

// lastDay is the last day a fact with this expiry still counts: an expiry is
// midnight at the end of that day.
func lastDay(exp int64, loc *time.Location) time.Time { return time.Unix(exp-1, 0).In(loc) }
