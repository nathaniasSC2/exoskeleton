package app

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nathaniasSC2/exoskeleton/notice"
	"github.com/nathaniasSC2/exoskeleton/sched"
	"github.com/nathaniasSC2/exoskeleton/store"
)

func (ap *App) noticesCmd(args []string, w io.Writer) error {
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	loc := ap.Cfg.Loc
	switch sub {
	case "list":
		for _, o := range ap.Notices.Recent(7 * 24 * time.Hour) {
			state := "open"
			if o.Fixed > 0 {
				state = "fixed " + time.Unix(o.Fixed, 0).In(loc).Format("Jan 2 3:04PM")
			}
			fmt.Fprintf(w, "%-40s %-4s %-20s told %s, seen %s, %s\n    %s\n", o.Key, o.Class, o.Owner,
				time.Unix(o.Told, 0).In(loc).Format("Jan 2 3:04PM"), time.Unix(o.Seen, 0).In(loc).Format("Jan 2 3:04PM"), state, o.Text)
		}
	case "queued":
		for _, q := range ap.Notices.Queued() {
			fmt.Fprintf(w, "[%s] %s:\n%s\n\n", q[0], q[1], q[2])
		}
	case "check":
		es, err := ap.scheduleFile()
		if err != nil {
			return err
		}
		probs := sched.Validate(es)
		for _, p := range probs {
			fmt.Fprintln(w, p)
		}
		if len(probs) > 0 {
			return fmt.Errorf("schedule.json: %d problem(s)", len(probs))
		}
		fmt.Fprintf(w, "schedule.json: %d entries, all follow the routing rule\n", len(es))
	case "replay":
		fs := flag.NewFlagSet("notices replay", flag.ContinueOnError)
		days := fs.Int("days", 14, "how far back")
		verbose := fs.Bool("v", false, "print every message the routing would send")
		file := fs.String("schedule", "", "a schedule.json to replay with (default: the live one)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return ap.replay(*days, *verbose, *file, w)
	default:
		return fmt.Errorf("notices: list | queued | check | replay [-days N] [-schedule F] [-v]")
	}
	return nil
}

func (ap *App) scheduleFile() ([]sched.Entry, error) {
	raw, err := os.ReadFile(ap.Cfg.Path("schedule.json"))
	if err != nil {
		return nil, err
	}
	var es []sched.Entry
	if err := json.Unmarshal(raw, &es); err != nil {
		return nil, fmt.Errorf("schedule.json: %w", err)
	}
	return es, nil
}

// replay runs the last days' scheduled outputs through a scratch ledger with
// today's classes, and compares what went out then with what would now.
// Old outputs carry no keys, so only whole-text repeats and the routing
// show; keyed sources do better from here on.
func (ap *App) replay(days int, verbose bool, file string, w io.Writer) error {
	es, err := ap.scheduleFile()
	if file != "" {
		raw, rerr := os.ReadFile(file)
		if rerr != nil {
			return rerr
		}
		es = nil
		err = json.Unmarshal(raw, &es)
	}
	if err != nil {
		return err
	}
	byName := map[string]sched.Entry{}
	for _, e := range append(es, ap.builtinEntries()...) {
		byName[e.Name] = e
	}
	dir, err := os.MkdirTemp("", "notices-replay-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	scratch, err := store.Open(filepath.Join(dir, "replay.db"))
	if err != nil {
		return err
	}
	defer scratch.DB.Close()
	var clock time.Time
	type msg struct {
		at           time.Time
		target, text string
	}
	var sent []msg
	l := &notice.Ledger{DB: scratch.DB, Loc: ap.Cfg.Loc, QuietFrom: ap.Cfg.QuietFrom, QuietTo: ap.Cfg.QuietTo,
		Targets: map[string]string{}, Now: func() time.Time { return clock },
		Send: func(target, text string, files []string) error {
			sent = append(sent, msg{clock, target, text})
			return nil
		}}
	if err := l.Init(); err != nil {
		return err
	}
	saved := ap.Notices
	ap.Notices = l
	ap.setTargets()
	ap.Notices = saved

	since := time.Now().AddDate(0, 0, -days).Unix()
	rows, err := ap.Store.DB.Query(`SELECT name, started, COALESCE(exit,0), output, delivered FROM runs WHERE started>=? AND finished IS NOT NULL ORDER BY started, id`, since)
	if err != nil {
		return err
	}
	type tally struct{ runs, before, after, told int }
	per := map[string]*tally{}
	type run struct {
		name    string
		started int64
		exit    int
		out     string
		before  int
	}
	var runs []run
	for rows.Next() {
		var r run
		rows.Scan(&r.name, &r.started, &r.exit, &r.out, &r.before)
		runs = append(runs, r)
	}
	rows.Close()
	before := 0
	for _, r := range runs {
		clock = time.Unix(r.started, 0)
		l.Flush()
		e, ok := byName[r.name]
		t := per[r.name]
		if t == nil {
			t = &tally{}
			per[r.name] = t
		}
		t.runs++
		if r.before == 1 {
			t.before++
			before++
		}
		if !ok || !e.Routed() {
			if r.before == 1 { // feeds and anything unrouted go as before
				sent = append(sent, msg{clock, e.Deliver, r.out})
				t.after++
			}
			continue
		}
		text, files := sched.Attachments(r.out)
		n := len(sent)
		if l.Route(e.Source(), text, files, r.exit == 0) == notice.Told {
			t.told++
		}
		t.after += len(sent) - n
	}
	clock = time.Now()
	l.Flush()

	var names []string
	for n := range per {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Fprintf(w, "Last %d days, %d runs. Messages then: %d. With today's routing: %d (digests and held texts each count once).\n\n", days, len(runs), before, len(sent))
	fmt.Fprintf(w, "%-26s %6s %6s %8s %s\n", "entry", "runs", "then", "class", "held back as already told")
	for _, n := range names {
		t := per[n]
		if t.before == 0 && t.told == 0 {
			continue
		}
		fmt.Fprintf(w, "%-26s %6d %6d %8s %d\n", n, t.runs, t.before, firstNonEmpty(byName[n].Class, "-"), t.told)
	}
	byTarget := map[string]int{}
	for _, m := range sent {
		byTarget[m.target]++
	}
	fmt.Fprintf(w, "\nWould have gone to: ")
	var ts []string
	for t, c := range byTarget {
		ts = append(ts, fmt.Sprintf("%s %d", firstNonEmpty(t, "(nowhere)"), c))
	}
	sort.Strings(ts)
	fmt.Fprintln(w, strings.Join(ts, ", "))
	if verbose {
		for _, m := range sent {
			fmt.Fprintf(w, "\n--- %s → %s\n%s\n", m.at.In(ap.Cfg.Loc).Format("Mon Jan 2 3:04PM"), m.target, m.text)
		}
	}
	return nil
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
