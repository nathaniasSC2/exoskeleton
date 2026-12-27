// Package notice decides how scheduled work reaches a person, so one problem
// goes out on one channel, once (Nathan's rule of 2026-11-28; vault note
// server/alert-routing).
//
// A schedule entry names a class instead of a channel, and Targets maps each
// class to a delivery target:
//
//	now      needs him today: a text to his home chat. Between QuietFrom and
//	         QuietTo it waits and goes out as one text when the quiet ends,
//	         unless the entry sets Night.
//	fyi      can wait: queued for the morning digest.
//	morning  the morning check: its output goes out with the queued FYI.
//	feed     not routed here: the entry's own deliver target, as before.
//
// A line of output can carry a key: NOW[key] text, FYI[key] text, or
// KEY[key] text (the entry's own class). The tag is taken off before anything
// is sent. The ledger (table notices) remembers every key told, whoever told
// it: a key that is still open is not told again, except as the entry's
// reminder (Remind), and a key nobody has reported for Forget is news again.
// Output with no keys is keyed by its whole text, so the same report twice is
// one report. In output with keys, an untagged line is keyed by its own text,
// except a line ending in ":", which is a heading: it goes only with a new
// line under it. Tag a line when another source can say the same thing in
// other words (both must use the same key), or when its wording changes
// while the problem stays the same.
//
// An entry with Clears reports every open problem on every run, so a key it
// told that is missing from its next good run is fixed: "Fixed: <what it
// said>" goes in the next digest.
package notice

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultForget: a key nobody reported for this long is news when it comes
// back. Long enough that a daily report of the same open problem stays one
// notice.
const DefaultForget = 36 * time.Hour

// What Route did with an output (the runs table's delivered column).
const (
	Silent = 0 // nothing to say
	Sent   = 1 // sent, or queued for the morning
	Told   = 2 // everything in it had been told already
)

const digestMax = 6000

// Classes routed here.
var Classes = map[string]bool{"now": true, "fyi": true, "morning": true}

// Source is what Route needs to know about the entry that spoke.
type Source struct {
	Name   string
	Class  string        // now | fyi | morning
	Night  bool          // now: send during quiet hours too
	Remind time.Duration // re-tell an open key this often (0: never)
	Forget time.Duration // a key unseen this long is news again (0: DefaultForget)
	Clears bool          // reports every open problem on every run
}

type Ledger struct {
	DB                 *sql.DB
	Loc                *time.Location
	QuietFrom, QuietTo int               // local hours, [from, to)
	Targets            map[string]string // class -> target ("imessage:alex"); "morning" falls back to "fyi"
	Send               func(target, text string, files []string) error
	// DigestBy: if no morning entry has sent the digest by this time of day
	// (after midnight, local), the flush sends it to the fyi target. 0: 7:30.
	DigestBy time.Duration
	// Compact turns the morning message into what is sent: a few lines and a
	// picture, say, with the whole text kept where he can open it. It gets
	// everything queued, uncut. nil: the text goes as it is, up to digestMax.
	Compact func(text string, now time.Time) (string, []string)
	Now     func() time.Time // tests

	mu sync.Mutex
}

const schema = `
CREATE TABLE IF NOT EXISTS notices (
  key TEXT PRIMARY KEY, class TEXT NOT NULL, owner TEXT NOT NULL, text TEXT NOT NULL,
  first INTEGER NOT NULL, told INTEGER NOT NULL, seen INTEGER NOT NULL, fixed INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS notice_queue (
  id INTEGER PRIMARY KEY, kind TEXT NOT NULL, source TEXT NOT NULL, target TEXT NOT NULL,
  text TEXT NOT NULL, files TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS notice_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);`

// Init creates the ledger's tables.
func (l *Ledger) Init() error {
	_, err := l.DB.Exec(schema)
	return err
}

func (l *Ledger) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Ledger) loc() *time.Location {
	if l.Loc != nil {
		return l.Loc
	}
	return time.Local
}

// Quiet reports whether t is inside the quiet hours.
func (l *Ledger) Quiet(t time.Time) bool {
	if l.QuietFrom == l.QuietTo {
		return false
	}
	h := t.In(l.loc()).Hour()
	if l.QuietFrom < l.QuietTo {
		return h >= l.QuietFrom && h < l.QuietTo
	}
	return h >= l.QuietFrom || h < l.QuietTo
}

var tagRe = regexp.MustCompile(`^(\s*)(NOW|FYI|KEY)\[([^\]\s]{1,200})\] ?(.*)$`)

type line struct {
	class, key, text string
}

func parse(text, class string) []line {
	var out []line
	for _, l := range strings.Split(text, "\n") {
		if m := tagRe.FindStringSubmatch(l); m != nil {
			c := class
			switch m[2] {
			case "NOW":
				c = "now"
			case "FYI":
				c = "fyi"
			}
			out = append(out, line{class: c, key: m[3], text: m[1] + m[4]})
			continue
		}
		out = append(out, line{class: class, text: l})
	}
	return out
}

// Strip takes the key tags off output that isn't routed.
func Strip(text string) string {
	if !strings.Contains(text, "[") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if m := tagRe.FindStringSubmatch(l); m != nil {
			lines[i] = m[1] + m[4]
		}
	}
	return strings.Join(lines, "\n")
}

// Route sends, queues or drops one run's output and returns Silent, Sent or
// Told. ok is whether the run succeeded (Clears only counts good runs).
func (l *Ledger) Route(src Source, text string, files []string, ok bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	var order []string
	groups := map[string][]line{}
	for _, ln := range parse(text, src.Class) {
		if _, had := groups[ln.class]; !had {
			order = append(order, ln.class)
		}
		groups[ln.class] = append(groups[ln.class], ln)
	}
	keys := map[string]bool{}
	sent, told := false, false
	note := func(s int) {
		sent = sent || s == Sent
		told = told || s == Told
	}
	for _, class := range order {
		var out string
		if class == "morning" {
			out = strings.TrimSpace(joinText(groups[class]))
		} else {
			var dup bool
			out, dup = l.filter(src, class, groups[class], now, keys)
			if dup && out == "" {
				note(Told)
				continue
			}
		}
		var fs []string
		if class == src.Class {
			fs = files
		}
		if out == "" && len(fs) == 0 && class != "morning" {
			continue
		}
		switch class {
		case "now":
			target := l.Targets["now"]
			if !src.Night && l.Quiet(now) {
				l.enqueue("held", src.Name, target, out, fs, now)
			} else if err := l.send(target, out, fs); err != nil {
				slog.Warn("notice: send", "source", src.Name, "err", err)
				continue
			}
			note(Sent)
		case "fyi":
			l.enqueue("fyi", src.Name, l.Targets["fyi"], out, fs, now)
			note(Sent)
		case "morning":
			if l.sendDigest(l.morningTarget(), out, fs, now) {
				note(Sent)
			}
		}
	}
	if src.Clears && ok {
		l.clear(src, keys, now)
	}
	switch {
	case sent:
		return Sent
	case told:
		return Told
	}
	return Silent
}

func joinText(g []line) string {
	parts := make([]string, len(g))
	for i, ln := range g {
		parts[i] = ln.text
	}
	return strings.Join(parts, "\n")
}

// filter keeps what hasn't been told. dup: something in it had been.
func (l *Ledger) filter(src Source, class string, g []line, now time.Time, keys map[string]bool) (string, bool) {
	tagged := false
	for _, ln := range g {
		if ln.key != "" {
			tagged = true
			break
		}
	}
	if !tagged {
		body := strings.TrimSpace(joinText(g))
		if body == "" {
			return "", false
		}
		if !l.fresh(src.Name+"#"+shortHash(body), class, src, body, now) {
			return "", true
		}
		return body, false
	}
	var keep []string
	kept, dup := 0, false
	for _, ln := range g {
		body := strings.TrimSpace(ln.text)
		key := ln.key
		switch {
		case key != "":
			keys[key] = true
		case body == "" || strings.HasSuffix(body, ":"): // spacing and headings go only with something under them
			keep = append(keep, ln.text)
			continue
		default: // an untagged line among keyed ones is keyed by its own text
			key = src.Name + "#" + shortHash(body)
		}
		if l.fresh(key, class, src, body, now) {
			keep = append(keep, ln.text)
			kept++
		} else {
			dup = true
		}
	}
	if kept == 0 {
		return "", dup
	}
	return tidy(keep), dup
}

// tidy joins lines, dropping headings left with nothing under them and
// runs of blank lines.
func tidy(lines []string) string {
	var out []string
	for i, ln := range lines {
		body := strings.TrimSpace(ln)
		if body == "" && (len(out) == 0 || strings.TrimSpace(out[len(out)-1]) == "") {
			continue
		}
		if strings.HasSuffix(body, ":") {
			next := ""
			for _, n := range lines[i+1:] {
				if strings.TrimSpace(n) != "" {
					next = strings.TrimSpace(n)
					break
				}
			}
			if next == "" || strings.HasSuffix(next, ":") {
				continue
			}
		}
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func shortHash(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:6])
}

// fresh reports whether key is news, and records it either way.
func (l *Ledger) fresh(key, class string, src Source, text string, now time.Time) bool {
	forget := src.Forget
	if forget <= 0 {
		forget = DefaultForget
	}
	t := now.Unix()
	text = oneLine(text, 500)
	var told, seen, fixed int64
	err := l.DB.QueryRow(`SELECT told, seen, fixed FROM notices WHERE key=?`, key).Scan(&told, &seen, &fixed)
	if err != nil || fixed > 0 || t-seen > int64(forget/time.Second) {
		l.DB.Exec(`INSERT INTO notices(key,class,owner,text,first,told,seen,fixed) VALUES(?,?,?,?,?,?,?,0)
			ON CONFLICT(key) DO UPDATE SET class=excluded.class, owner=excluded.owner, text=excluded.text,
			first=excluded.first, told=excluded.told, seen=excluded.seen, fixed=0`,
			key, class, src.Name, text, t, t, t)
		return true
	}
	// A reminder a little early still counts: the source keeps its own clock.
	if src.Remind > 0 && t-told >= int64(src.Remind/time.Second)*9/10 {
		l.DB.Exec(`UPDATE notices SET told=?, seen=?, text=? WHERE key=?`, t, t, text, key)
		return true
	}
	l.DB.Exec(`UPDATE notices SET seen=? WHERE key=?`, t, key)
	return false
}

// clear marks the keys src told that its good run no longer reports as
// fixed; a fixed "now" problem gets one line in the digest.
func (l *Ledger) clear(src Source, keys map[string]bool, now time.Time) {
	rows, err := l.DB.Query(`SELECT key, class, text FROM notices WHERE owner=? AND fixed=0 AND key NOT LIKE '%#%'`, src.Name)
	if err != nil {
		return
	}
	type gone struct{ key, class, text string }
	var gs []gone
	for rows.Next() {
		var g gone
		rows.Scan(&g.key, &g.class, &g.text)
		if !keys[g.key] {
			gs = append(gs, g)
		}
	}
	rows.Close()
	for _, g := range gs {
		l.DB.Exec(`UPDATE notices SET fixed=? WHERE key=?`, now.Unix(), g.key)
		if g.class == "now" {
			l.enqueue("fyi", src.Name, l.Targets["fyi"], "Fixed: "+strings.TrimLeft(g.text, "-• "), nil, now)
		}
	}
}

func (l *Ledger) send(target, text string, files []string) error {
	if target == "" {
		return fmt.Errorf("no target")
	}
	if l.Send == nil {
		return fmt.Errorf("no sender")
	}
	return l.Send(target, text, files)
}

func (l *Ledger) enqueue(kind, source, target, text string, files []string, now time.Time) {
	l.DB.Exec(`INSERT INTO notice_queue(kind,source,target,text,files,at) VALUES(?,?,?,?,?,?)`,
		kind, source, target, text, strings.Join(files, "\n"), now.Unix())
}

func (l *Ledger) morningTarget() string {
	if t := l.Targets["morning"]; t != "" {
		return t
	}
	return l.Targets["fyi"]
}

type queued struct {
	id                   int64
	source, target, text string
	files                []string
	at                   int64
}

func (l *Ledger) queued(kind string) []queued {
	rows, err := l.DB.Query(`SELECT id, source, target, text, files, at FROM notice_queue WHERE kind=? ORDER BY id`, kind)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []queued
	for rows.Next() {
		var q queued
		var files string
		rows.Scan(&q.id, &q.source, &q.target, &q.text, &files, &q.at)
		for _, f := range strings.Split(files, "\n") {
			if f = strings.TrimSpace(f); f != "" {
				if _, err := os.Stat(f); err == nil {
					q.files = append(q.files, f)
				}
			}
		}
		out = append(out, q)
	}
	return out
}

func (l *Ledger) drop(qs []queued) {
	for _, q := range qs {
		l.DB.Exec(`DELETE FROM notice_queue WHERE id=?`, q.id)
	}
}

// Digest is the queued FYI as one message (empty when nothing is queued).
func (l *Ledger) Digest() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	text, _, _ := l.compose(l.queued("fyi"))
	return text
}

func (l *Ledger) compose(qs []queued) (string, []string, []queued) {
	if len(qs) == 0 {
		return "", nil, nil
	}
	var b strings.Builder
	b.WriteString("FYI since the last digest:")
	var files []string
	used := qs
	for i, q := range qs {
		item := fmt.Sprintf("\n\n%s, %s:\n%s", q.source, time.Unix(q.at, 0).In(l.loc()).Format("Mon 3:04 PM"), q.text)
		if l.Compact == nil && b.Len()+len(item) > digestMax && i > 0 {
			fmt.Fprintf(&b, "\n\n…and %d more on the dashboard's schedule page.", len(qs)-i)
			break
		}
		b.WriteString(item)
		files = append(files, q.files...)
	}
	return b.String(), files, used
}

// sendDigest sends the morning check's own output with the queued FYI.
func (l *Ledger) sendDigest(target, head string, headFiles []string, now time.Time) bool {
	qs := l.queued("fyi")
	digest, files, used := l.compose(qs)
	l.setMeta("digest-day", now.In(l.loc()).Format("2006-01-02"))
	msg := strings.TrimSpace(strings.TrimSpace(head) + "\n\n" + digest)
	files = append(append([]string(nil), headFiles...), files...)
	if msg == "" && len(files) == 0 {
		return false
	}
	if l.Compact != nil && msg != "" {
		var pics []string
		msg, pics = l.Compact(msg, now)
		files = append(pics, files...)
	}
	if err := l.send(target, msg, files); err != nil {
		slog.Warn("notice: digest", "err", err)
		return false
	}
	l.drop(used)
	return true
}

func (l *Ledger) setMeta(k, v string) {
	l.DB.Exec(`INSERT INTO notice_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
}

func (l *Ledger) meta(k string) string {
	var v string
	l.DB.QueryRow(`SELECT v FROM notice_meta WHERE k=?`, k).Scan(&v)
	return v
}

// Flush sends what waited out the quiet hours (one message per target) and,
// past DigestBy with no morning entry having sent it today, the digest.
func (l *Ledger) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.Quiet(now) {
		return
	}
	held := l.queued("held")
	byTarget := map[string][]queued{}
	var targets []string
	for _, q := range held {
		if _, had := byTarget[q.target]; !had {
			targets = append(targets, q.target)
		}
		byTarget[q.target] = append(byTarget[q.target], q)
	}
	for _, t := range targets {
		qs := byTarget[t]
		var texts, files []string
		for _, q := range qs {
			if q.text != "" {
				texts = append(texts, q.text)
			}
			files = append(files, q.files...)
		}
		if err := l.send(t, strings.Join(texts, "\n\n"), files); err != nil {
			slog.Warn("notice: held", "target", t, "err", err)
			continue
		}
		l.drop(qs)
	}
	by := l.DigestBy
	if by <= 0 {
		by = 7*time.Hour + 30*time.Minute
	}
	local := now.In(l.loc())
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, l.loc())
	if now.Sub(midnight) >= by && l.meta("digest-day") != local.Format("2006-01-02") {
		if len(l.queued("fyi")) > 0 {
			l.sendDigest(l.Targets["fyi"], "", nil, now)
		}
		l.setMeta("digest-day", local.Format("2006-01-02"))
	}
}

// Prune forgets keys nobody has reported for 30 days.
func (l *Ledger) Prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.DB.Exec(`DELETE FROM notices WHERE seen < ?`, l.now().Add(-30*24*time.Hour).Unix())
}

// Run flushes once a minute until ctx ends, and prunes daily.
func (l *Ledger) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	last := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			l.Flush()
			if time.Since(last) > 24*time.Hour {
				l.Prune()
				last = time.Now()
			}
		}
	}
}

// Open is one key the ledger holds (for the dashboard and `notices list`).
type Open struct {
	Key, Class, Owner, Text string
	First, Told, Seen       int64
	Fixed                   int64
}

// Recent lists keys seen in the last d, newest first.
func (l *Ledger) Recent(d time.Duration) []Open {
	rows, err := l.DB.Query(`SELECT key,class,owner,text,first,told,seen,fixed FROM notices WHERE seen>=? ORDER BY seen DESC LIMIT 200`,
		l.now().Add(-d).Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Open
	for rows.Next() {
		var o Open
		rows.Scan(&o.Key, &o.Class, &o.Owner, &o.Text, &o.First, &o.Told, &o.Seen, &o.Fixed)
		out = append(out, o)
	}
	return out
}

// Queued is what waits for the morning: kind ("held" or "fyi"), source, text.
func (l *Ledger) Queued() [][3]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out [][3]string
	for _, kind := range []string{"held", "fyi"} {
		for _, q := range l.queued(kind) {
			out = append(out, [3]string{kind, q.source, q.text})
		}
	}
	return out
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > n {
		return string([]rune(s)[:n]) + "…"
	}
	return s
}
