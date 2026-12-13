package jobs

// Steering: messages for a job while it runs. A job is a headless Claude
// Code session (claude -p), which reads nothing after its prompt, so a job
// started with Runner.HookCmd set gets two Claude Code hooks that call
// `<HookCmd> <base>` (Hook below): after every tool call (PostToolUse adds
// the messages to what the session sees next) and when it's about to finish
// (Stop blocks the finish, with the messages as the reason, so it carries on
// with them instead). Messages wait in <base>.steer until a hook takes them;
// the refs of the ones taken are appended to <base>.steered. A message for a
// job in the middle of a long command reaches it when that command ends.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// SteerMsg is one queued message. Ref is the caller's own id for it.
type SteerMsg struct {
	Ref  string `json:"ref"`
	Text string `json:"text"`
	At   int64  `json:"at"`
}

// ErrNotSteerable: the job started without the hooks (before HookCmd was set).
var ErrNotSteerable = errors.New("this job started before jobs could take messages while they run")

func (r *Runner) base(id int64) string { return r.Cfg.Path("jobs", fmt.Sprint(id)) }

// Steerable reports whether messages can reach job id while it runs: it was
// started with the hooks, or it's queued and will be.
func (r *Runner) Steerable(id int64) bool {
	if _, err := os.Stat(r.base(id) + ".settings.json"); err == nil {
		return true
	}
	var st string
	r.Store.DB.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&st)
	return st == "queued" && r.HookCmd != ""
}

// Steer queues a message for a queued or running job. It reaches the session
// after its current step; Steered reports when it has.
func (r *Runner) Steer(id int64, ref, text string) error {
	var st, person string
	if err := r.Store.DB.QueryRow(`SELECT status,person FROM jobs WHERE id=?`, id).Scan(&st, &person); err != nil {
		return fmt.Errorf("no job #%d", id)
	}
	if st != "queued" && st != "running" {
		return fmt.Errorf("job #%d isn't running (%s)", id, st)
	}
	if !r.Steerable(id) {
		return ErrNotSteerable
	}
	name := person
	if p := r.Cfg.Person(person); p != nil {
		name = p.Name
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("empty message")
	}
	b, _ := json.Marshal(SteerMsg{Ref: ref, At: time.Now().Unix(),
		Text: fmt.Sprintf("%s sent this message to job #%d while it runs. Read it now and adjust: it can change or add to the task.\n\n%s", name, id, text)})
	return withLock(r.base(id), func() error {
		f, err := os.OpenFile(r.base(id)+".steer", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(b, '\n'))
		return err
	})
}

// Steered lists the refs of the messages job id's session has read.
func (r *Runner) Steered(id int64) map[string]bool {
	out := map[string]bool{}
	b, _ := os.ReadFile(r.base(id) + ".steered")
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out[l] = true
		}
	}
	return out
}

// Unread takes the messages a finished job never read (it ended first).
func (r *Runner) Unread(id int64) []SteerMsg {
	var out []SteerMsg
	withLock(r.base(id), func() error {
		out = readSteer(r.base(id) + ".steer")
		os.Remove(r.base(id) + ".steer")
		return nil
	})
	return out
}

func readSteer(path string) []SteerMsg {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []SteerMsg
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var m SteerMsg
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Text != "" {
			out = append(out, m)
		}
	}
	return out
}

// hookSettings is the --settings file that wires a job's hooks to its queue.
func hookSettings(cmd, base string) []byte {
	h := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd + " " + shellQuote(base), "timeout": 20}}}}
	b, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PostToolUse": h, "Stop": h}})
	return b
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Hook is the hook command's work (`exo job-hook <base>`): Claude Code's hook
// input on in, and on out what the session should see. It hands over every
// queued message at once. Nothing queued: no output, and the session goes on.
func Hook(base string, in io.Reader, out io.Writer) error {
	var ev struct {
		Event string `json:"hook_event_name"`
	}
	json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&ev)
	var msgs []SteerMsg
	err := withLock(base, func() error {
		msgs = readSteer(base + ".steer")
		if len(msgs) == 0 {
			return nil
		}
		var refs strings.Builder
		for _, m := range msgs {
			refs.WriteString(m.Ref + "\n")
		}
		f, err := os.OpenFile(base+".steered", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(refs.String())
		f.Close()
		if err != nil {
			return err
		}
		return os.Remove(base + ".steer")
	})
	if err != nil || len(msgs) == 0 {
		return err
	}
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.Text)
	}
	text := strings.Join(texts, "\n\n---\n\n")
	var resp any
	switch ev.Event {
	case "Stop", "SubagentStop":
		resp = map[string]any{"decision": "block", "reason": text}
	default:
		resp = map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": firstNonEmpty(ev.Event, "PostToolUse"), "additionalContext": text}}
	}
	return json.NewEncoder(out).Encode(resp)
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
