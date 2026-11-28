package sched

import (
	"strings"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	good := []Entry{
		{Name: "watch", Cron: "*/2 * * * *", Class: "now", Night: true, Remind: "6h", Forget: "2h"},
		{Name: "nightly", Cron: "0 2 * * *", Class: "fyi", Clears: true},
		{Name: "check", Cron: "0 7 * * *", Class: "morning"},
		{Name: "movers", Cron: "0 18 * * *", Class: "feed", Deliver: "imessage:alex"},
	}
	if p := Validate(good); len(p) != 0 {
		t.Fatalf("good entries flagged: %v", p)
	}
	bad := []Entry{
		{Name: "old", Cron: "0 1 * * *", Deliver: "discord:alex"},
		{Name: "both", Cron: "0 1 * * *", Class: "now", Deliver: "imessage:alex"},
		{Name: "feed", Cron: "0 1 * * *", Class: "feed"},
		{Name: "odd", Cron: "0 1 * * *", Class: "loud"},
		{Name: "n", Cron: "0 1 * * *", Class: "fyi", Night: true, Remind: "soon"},
		{Name: "m1", Cron: "0 7 * * *", Class: "morning"},
		{Name: "m1", Cron: "nope", Class: "morning"},
	}
	p := strings.Join(Validate(bad), "\n")
	for _, want := range []string{"old: no class", "both: class now goes where", "feed: a feed needs", `odd: unknown class "loud"`,
		"n: night only", `n: remind "soon"`, "m1: the name is used twice", `m1: cron "nope"`, "2 entries are class morning"} {
		if !strings.Contains(p, want) {
			t.Errorf("missing %q in:\n%s", want, p)
		}
	}
}

func TestSource(t *testing.T) {
	s := Entry{Name: "w", Class: "now", Night: true, Remind: "6h", Forget: "2h", Clears: true}.Source()
	if s.Remind != 6*time.Hour || s.Forget != 2*time.Hour || !s.Night || !s.Clears || s.Class != "now" {
		t.Fatalf("%+v", s)
	}
	if (Entry{Class: "feed"}).Routed() || !(Entry{Class: "fyi"}).Routed() {
		t.Fatal("routed")
	}
}
