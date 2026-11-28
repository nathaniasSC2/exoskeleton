package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nathaniasSC2/exoskeleton/store"
	"github.com/nathaniasSC2/exoskeleton/tools"
)

type fakeNotes struct{ results []map[string]any }

func (f fakeNotes) Call(_ context.Context, tool string, _ map[string]any) (string, error) {
	b, _ := json.Marshal(map[string]any{"result": map[string]any{"results": f.results}})
	return string(b), nil
}

func TestNoteHintsSkipOldDatedHistory(t *testing.T) {
	a, _ := testAgent(t)
	a.Cfg.NotesDated, a.Cfg.NotesDatedDays = []string{"log", "weekly"}, 14
	now := time.Now().In(a.Cfg.Loc)
	day := func(d int) string { return now.AddDate(0, 0, -d).Format("2006-01-02") }
	hit := func(permalink, file, updated string) map[string]any {
		return map[string]any{"title": permalink, "permalink": permalink, "file_path": file, "updated_at": updated,
			"content": "body of " + permalink}
	}
	a.Reg = tools.New(a.Cfg, a.Store, nil, fakeNotes{[]map[string]any{
		hit("nate/kiki-exoskeleton/weekly/"+day(34), "kiki-exoskeleton/weekly/"+day(34)+".md", now.Format(time.RFC3339)), // old by name, even if touched
		hit("nate/log/"+day(20), "log/"+day(20)+".md", ""),
		hit("nate/projects/old-but-current", "projects/old-but-current.md", now.AddDate(0, 0, -60).Format(time.RFC3339)), // not dated history
		hit("nate/log/"+day(3), "log/"+day(3)+".md", ""),
		hit("nate/kiki-exoskeleton/weekly/notes", "kiki-exoskeleton/weekly/notes.md", now.AddDate(0, 0, -40).Format(time.RFC3339Nano)), // no date in name: by updated_at
		hit("nate/projects/weekly-planner", "projects/weekly-planner.md", ""),
	}})
	got := a.noteHints("what did the stalebusterzz weekly review say about heartbeat costs")
	for _, want := range []string{"old-but-current", "nate/log/" + day(3), "weekly-planner"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
	for _, gone := range []string{day(34), day(20), "weekly/notes"} {
		if strings.Contains(got, gone) {
			t.Errorf("old dated note %s was hinted:\n%s", gone, got)
		}
	}
	// Off when unconfigured.
	if a.Cfg.NotesDated = nil; a.oldDated("nate/log/2020-01-01", "log/2020-01-01.md", "", now) {
		t.Error("filter ran with no dated folders configured")
	}
}

func TestExpiredPinnedFactLeavesSystemPrompt(t *testing.T) {
	a, p := testAgent(t)
	now := time.Now().Unix()
	a.Store.SaveFact(store.Fact{Person: p.ID, Text: "Alex has a dentist visit on Friday", Pinned: true, Expires: now - 60})
	a.Store.SaveFact(store.Fact{Person: p.ID, Text: "Alex has a cat named Miso", Pinned: true})
	sys, _ := a.systemPrompt(p)
	if strings.Contains(sys, "dentist") || !strings.Contains(sys, "cat named Miso") {
		t.Fatalf("pinned facts in the system prompt:\n%s", sys)
	}
}

func TestHeartbeatNotesInDigest(t *testing.T) {
	a, p := testAgent(t)
	now := time.Now()
	if d := a.heartbeatDigest(p, now.Add(-2*time.Hour), now, "x"); strings.Contains(d, "Housekeeping") {
		t.Fatal("housekeeping section with no hook")
	}
	a.HeartbeatNotes = func(time.Time) []string { return []string{"Vault hygiene is due (last run 9 days ago)."} }
	if d := a.heartbeatDigest(p, now.Add(-2*time.Hour), now, "x"); !strings.Contains(d, "Housekeeping:\nVault hygiene is due") {
		t.Fatalf("digest:\n%s", d)
	}
}
