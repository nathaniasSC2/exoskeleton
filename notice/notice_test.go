package notice

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nathaniasSC2/exoskeleton/store"
)

type sent struct{ target, text string }

func newLedger(t *testing.T, clock *time.Time) (*Ledger, *[]sent) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	var out []sent
	l := &Ledger{DB: st.DB, Loc: pt, QuietFrom: 22, QuietTo: 7,
		Targets: map[string]string{"now": "imessage:nathan", "fyi": "discord:nathan"},
		Send:    func(target, text string, files []string) error { out = append(out, sent{target, text}); return nil },
		Now:     func() time.Time { return *clock }}
	if err := l.Init(); err != nil {
		t.Fatal(err)
	}
	return l, &out
}

var pt = time.FixedZone("PT", -8*3600)

func at(day, h, m int) time.Time { return time.Date(2026, 11, day, h, m, 0, 0, pt) }

// 2026-11-28: the stopped upload queue went out three times (02:00 Discord,
// 06:00 heartbeat, 08:05 iMessage). Keyed, it is one text when the quiet ends.
func TestQueueStopTellsOnce(t *testing.T) {
	clock := at(28, 2, 0)
	l, out := newLedger(t, &clock)
	nightly := Source{Name: "yt-upload-nightly", Class: "fyi"}
	morning := Source{Name: "yt-morning", Class: "fyi"}
	check := Source{Name: "health-sentinel", Class: "morning"}

	st := l.Route(nightly, "FYI[ytw:0rQ2:tags] YouTube: Mass Vikings is scheduled, but tags not set: the API refused.\n"+
		"NOW[queue-failed:youtube:2026-11-28-short] YouTube upload FAILED for How many Vikings beat 18 Tanks and Thors? The queue is stopped until someone looks.", nil, false)
	if st != Sent || len(*out) != 0 {
		t.Fatalf("at 02:00 nothing goes out (quiet), it waits: status %d, sent %v", st, *out)
	}
	clock = at(28, 6, 59)
	l.Flush()
	if len(*out) != 0 {
		t.Fatal("still quiet at 06:59")
	}
	clock = at(28, 7, 0)
	l.Route(check, "", nil, true) // the morning check: nothing wrong, so just the digest
	l.Flush()
	if len(*out) != 2 {
		t.Fatalf("want the digest and the held text, got %v", *out)
	}
	if (*out)[0].target != "discord:nathan" || !strings.Contains((*out)[0].text, "tags not set") || strings.Contains((*out)[0].text, "FYI[") {
		t.Fatalf("digest: %+v", (*out)[0])
	}
	if (*out)[1].target != "imessage:nathan" || !strings.Contains((*out)[1].text, "queue is stopped") {
		t.Fatalf("held text: %+v", (*out)[1])
	}
	clock = at(28, 8, 5)
	st = l.Route(morning, "Live on YouTube: Mass Vikings shouldn't work against turtle mech\n"+
		"NOW[queue-failed:youtube:2026-11-28-short] FAILED uploads, queue stopped: How many Vikings beat 18 Tanks and Thors?", nil, true)
	if len(*out) != 2 {
		t.Fatalf("08:05 must not text the stop again: %v", (*out)[2:])
	}
	if st != Sent {
		t.Fatalf("the live line is still news for the digest: %d", st)
	}
	if q := l.Queued(); len(q) != 1 || strings.Contains(q[0][2], "FAILED") {
		t.Fatalf("queued: %v", q)
	}
}

// live-check said the same "NOT LIVE" at 12:20 and 18:20; with Clears, the
// day it's live again goes in the digest once.
func TestSameReportTwiceAndFixed(t *testing.T) {
	clock := at(26, 12, 20)
	l, out := newLedger(t, &clock)
	live := Source{Name: "live-check", Class: "fyi", Clears: true}
	msg := "NOW[late:youtube:2026-11-24-stim] NOT LIVE on YouTube though due: Is stim worth it? (Unlisted, due 2026-11-24 12:00)"
	if l.Route(live, msg, nil, true) != Sent || len(*out) != 1 {
		t.Fatalf("first: %v", *out)
	}
	clock = at(26, 18, 20)
	if st := l.Route(live, msg, nil, true); st != Told || len(*out) != 1 {
		t.Fatalf("second: status %d, %v", st, *out)
	}
	clock = at(27, 12, 20)
	l.Route(live, "", nil, true) // live now: nothing to say, and the key is fixed
	if q := l.Queued(); len(q) != 1 || !strings.HasPrefix(q[0][2], "Fixed: NOT LIVE") {
		t.Fatalf("fixed line: %v", q)
	}
	clock = at(27, 18, 20)
	if l.Route(live, msg, nil, true) != Sent || len(*out) != 2 {
		t.Fatal("back after a fix is news again")
	}
}

// Streamer.bot down at 09:26, 10:26, 10:52, 11:40, 12:54 on 11-28: the stream
// watch forgets a cleared problem at once. Within the 2 h forget it's one
// text; its own 6 h reminder still goes.
func TestFlappingIsOneProblem(t *testing.T) {
	clock := at(28, 9, 26)
	l, out := newLedger(t, &clock)
	watch := Source{Name: "stream-watch", Class: "now", Night: true, Remind: 6 * time.Hour, Forget: 2 * time.Hour}
	msg := "NLF-420 stream watch:\nKEY[stream:streamerbot] - Streamer.bot isn't running, so chat bot, alerts and Ko-fi are all down."
	for _, hm := range [][2]int{{9, 26}, {10, 26}, {10, 52}, {11, 40}, {12, 54}} {
		clock = at(28, hm[0], hm[1])
		l.Route(watch, msg, nil, true)
	}
	if len(*out) != 1 || (*out)[0].text != "NLF-420 stream watch:\n- Streamer.bot isn't running, so chat bot, alerts and Ko-fi are all down." {
		t.Fatalf("want one text, got %v", *out)
	}
	clock = at(28, 15, 20) // the watch's own 6 h reminder (a few minutes early is fine)
	l.Route(watch, msg, nil, true)
	if len(*out) != 2 {
		t.Fatal("reminder dropped")
	}
	clock = at(28, 23, 30) // night: the stream watch still texts
	l.Route(watch, "NLF-420 stream watch:\nKEY[stream:seat0] - seat0 isn't owned by nathan.", nil, true)
	if len(*out) != 3 {
		t.Fatal("Night entries text during quiet hours")
	}
	clock = at(29, 2, 0) // gone for 2 h+, then back: news
	l.Route(watch, msg, nil, true)
	if len(*out) != 4 {
		t.Fatal("a problem back after the forget window is news")
	}
}

// A fixed line rides along even when the problems in the same output are old.
func TestUntaggedHeadingsDropWithTheirLines(t *testing.T) {
	clock := at(28, 9, 0)
	l, out := newLedger(t, &clock)
	watch := Source{Name: "stream-watch", Class: "now", Night: true, Forget: 2 * time.Hour}
	l.Route(watch, "NLF-420 stream watch:\nKEY[stream:keyring] - A keyring prompt is waiting.", nil, true)
	clock = at(28, 9, 10)
	if st := l.Route(watch, "NLF-420 stream watch:\nKEY[stream:keyring] - A keyring prompt is waiting.", nil, true); st != Told || len(*out) != 1 {
		t.Fatalf("heading alone must not go: %v", *out)
	}
	clock = at(28, 9, 20)
	l.Route(watch, "NLF-420 stream watch:\nKEY[stream:fixed:sunshine:1764350400] - fixed: Sunshine restarted.\nKEY[stream:keyring] - A keyring prompt is waiting.", nil, true)
	if len(*out) != 2 || (*out)[1].text != "NLF-420 stream watch:\n- fixed: Sunshine restarted." {
		t.Fatalf("got %v", *out)
	}
}

// Among keyed lines, an untagged line is keyed by its own text, so only what
// changed goes.
func TestUntaggedLinesAmongKeys(t *testing.T) {
	clock := at(27, 2, 0)
	l, _ := newLedger(t, &clock)
	nightly := Source{Name: "yt-upload-nightly", Class: "fyi"}
	l.Route(nightly, "KEY[yt-wait:a] YouTube: A did not go up: waiting for its review.\nYouTube: skipped the Short B (thumbs-down).", nil, true)
	clock = at(28, 2, 0)
	l.Route(nightly, "KEY[yt-wait:a] YouTube: A did not go up: waiting for its review.\nYouTube: skipped the Short C (thumbs-down).", nil, true)
	q := l.Queued()
	if len(q) != 2 || q[1][2] != "YouTube: skipped the Short C (thumbs-down)." {
		t.Fatalf("queued: %q", q)
	}
	if got := tidy([]string{"A:", "", "B:", "- b", "C:"}); got != "B:\n- b" {
		t.Fatalf("tidy: %q", got)
	}
}

// Output without keys is keyed by its whole text.
func TestWholeTextKey(t *testing.T) {
	clock := at(27, 21, 0)
	l, out := newLedger(t, &clock)
	caps := Source{Name: "capabilities", Class: "fyi"}
	l.Route(caps, "Kiki's nightly self-test found problems:\n- Blender MCP add-on: refused", nil, true)
	clock = at(28, 21, 0)
	if st := l.Route(caps, "Kiki's nightly self-test found problems:\n- Blender MCP add-on: refused", nil, true); st != Told {
		t.Fatalf("same report next night: %d", st)
	}
	if q := l.Queued(); len(q) != 1 {
		t.Fatalf("queued %v", q)
	}
	_ = out
}

// With no morning entry, the digest still goes after DigestBy, once a day.
func TestDigestFallbackAndHeartbeatView(t *testing.T) {
	clock := at(28, 3, 15)
	l, out := newLedger(t, &clock)
	l.Route(Source{Name: "study-nightly", Class: "fyi"}, "Watched 5 of our videos.", nil, true)
	clock = at(28, 7, 10)
	l.Flush()
	if len(*out) != 0 {
		t.Fatal("before 7:30 the morning entry may still send it")
	}
	clock = at(28, 7, 31)
	l.Flush()
	if len(*out) != 1 || !strings.Contains((*out)[0].text, "study-nightly, Sat 3:15 AM:\nWatched 5") {
		t.Fatalf("fallback digest: %v", *out)
	}
	clock = at(28, 9, 0)
	l.Route(Source{Name: "comments", Class: "fyi"}, "2 new comments.", nil, true)
	l.Flush()
	if len(*out) != 1 {
		t.Fatal("one digest a day: later FYI waits for tomorrow")
	}
}

func TestStrip(t *testing.T) {
	in := "Head\nNOW[a:b] one\n  KEY[c] - two\n[not a tag] three"
	if got := Strip(in); got != "Head\none\n  - two\n[not a tag] three" {
		t.Fatalf("got %q", got)
	}
}

// Compact gets the whole morning, uncut, and what it returns is what goes out, its picture first.
func TestCompact(t *testing.T) {
	clock := at(28, 3, 0)
	l, _ := newLedger(t, &clock)
	var text, whole string
	var files []string
	l.Send = func(_, tx string, fs []string) error { text, files = tx, fs; return nil }
	l.Compact = func(s string, _ time.Time) (string, []string) { whole = s; return "short", []string{"card.png"} }
	l.Route(Source{Name: "a", Class: "fyi"}, "first "+strings.Repeat("x", digestMax), nil, true)
	l.Route(Source{Name: "b", Class: "fyi"}, "the last thing queued", nil, true)
	clock = at(28, 7, 0)
	l.Route(Source{Name: "check", Class: "morning"}, "All clear.", []string{"own.png"}, true)
	if text != "short" || strings.Join(files, ",") != "card.png,own.png" {
		t.Fatalf("sent %q %v", text, files)
	}
	if !strings.HasPrefix(whole, "All clear.") || !strings.Contains(whole, "the last thing queued") {
		t.Fatalf("Compact got %d characters, not the whole morning", len(whole))
	}
	if len(l.Queued()) != 0 {
		t.Fatal("the queue wasn't emptied")
	}
}
