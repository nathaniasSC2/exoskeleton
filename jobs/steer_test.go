package jobs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nathaniasSC2/exoskeleton/config"
	"github.com/nathaniasSC2/exoskeleton/store"
)

func steerRunner(t *testing.T) *Runner {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	os.MkdirAll(filepath.Join(dir, "jobs"), 0o755)
	r := New(&config.Config{DataDir: dir, People: []*config.Person{{ID: "alex", Name: "Alex"}}}, st)
	r.HookCmd = "/bin/exo job-hook"
	return r
}

// A message for a running job waits until a hook takes it: after a tool call
// it's added context, at the finish it blocks the stop; taken once only.
func TestSteerHook(t *testing.T) {
	r := steerRunner(t)
	r.Store.DB.Exec(`INSERT INTO jobs(id,person,channel,chat,task,workdir,created,status) VALUES(7,'alex','console','c','t','/tmp',1,'running')`)
	if err := r.Steer(7, "m1", "use the blue one"); err != ErrNotSteerable {
		t.Fatalf("a job started without hooks took a message: %v", err)
	}
	os.WriteFile(r.base(7)+".settings.json", hookSettings(r.HookCmd, r.base(7)), 0o600)
	if err := r.Steer(7, "m1", "use the blue one"); err != nil {
		t.Fatal(err)
	}
	r.Steer(7, "m2", "and skip the intro")
	var out bytes.Buffer
	if err := Hook(r.base(7), strings.NewReader(`{"hook_event_name":"PostToolUse"}`), &out); err != nil {
		t.Fatal(err)
	}
	var raw map[string]map[string]string
	json.Unmarshal(out.Bytes(), &raw)
	ctx := raw["hookSpecificOutput"]["additionalContext"]
	if raw["hookSpecificOutput"]["hookEventName"] != "PostToolUse" || !strings.Contains(ctx, "use the blue one") || !strings.Contains(ctx, "skip the intro") || !strings.Contains(ctx, "Alex sent") {
		t.Fatalf("hook output %s", out.String())
	}
	if s := r.Steered(7); !s["m1"] || !s["m2"] {
		t.Fatalf("steered = %v", s)
	}
	out.Reset()
	Hook(r.base(7), strings.NewReader(`{"hook_event_name":"Stop"}`), &out)
	if out.Len() != 0 {
		t.Fatalf("a message was handed over twice: %s", out.String())
	}
	r.Steer(7, "m3", "one more thing")
	Hook(r.base(7), strings.NewReader(`{"hook_event_name":"Stop"}`), &out)
	var stop map[string]string
	json.Unmarshal(out.Bytes(), &stop)
	if stop["decision"] != "block" || !strings.Contains(stop["reason"], "one more thing") {
		t.Fatalf("stop hook output %s", out.String())
	}
	r.Store.DB.Exec(`UPDATE jobs SET status='done' WHERE id=7`)
	if err := r.Steer(7, "m4", "late"); err == nil {
		t.Fatal("a finished job took a message")
	}
}

// Messages a job never read come back once it's over.
func TestSteerUnread(t *testing.T) {
	r := steerRunner(t)
	r.Store.DB.Exec(`INSERT INTO jobs(id,person,channel,chat,task,workdir,created,status) VALUES(8,'alex','console','c','t','/tmp',1,'queued')`)
	if err := r.Steer(8, "q1", "while queued"); err != nil {
		t.Fatalf("a queued job refused a message: %v", err)
	}
	u := r.Unread(8)
	if len(u) != 1 || u[0].Ref != "q1" || len(r.Unread(8)) != 0 {
		t.Fatalf("unread = %+v", u)
	}
}

// The settings file points both hooks at the job's queue, quoted.
func TestHookSettings(t *testing.T) {
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct{ Type, Command string }
		}
	}
	json.Unmarshal(hookSettings("/bin/exo job-hook", "/data/it's/jobs/9"), &s)
	for _, ev := range []string{"PostToolUse", "Stop"} {
		h := s.Hooks[ev]
		if len(h) != 1 || h[0].Hooks[0].Command != `/bin/exo job-hook '/data/it'\''s/jobs/9'` {
			t.Fatalf("%s hook = %+v", ev, h)
		}
	}
}
