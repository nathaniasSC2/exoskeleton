package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/nathaniasSC2/exoskeleton/config"
	"github.com/nathaniasSC2/exoskeleton/engine"
	"github.com/nathaniasSC2/exoskeleton/sched"
	"github.com/nathaniasSC2/exoskeleton/store"
	"github.com/nathaniasSC2/exoskeleton/tools"
)

// Everything here is the assistant acting without being messaged: routines
// it was asked to set up, the heartbeat, and self-checks. All of it runs as
// normal turns (so it's traced on the dashboard) but never in the chat context
// except for what it actually decides to say.

const maxRoutines = 20

// ---- routines (tools.RoutineManager) ----

func (a *Agent) AddRoutine(c *tools.Ctx, name, spec, task, notify string) (string, error) {
	name, task = strings.TrimSpace(name), strings.TrimSpace(task)
	if name == "" || task == "" {
		return "", fmt.Errorf("name and task are required")
	}
	if err := sched.ValidCron(spec); err != nil {
		return "", fmt.Errorf("bad cron %q: %v", spec, err)
	}
	if notify != "always" {
		notify = "notable"
	}
	if len(a.Store.Routines(c.Person.ID, false)) >= maxRoutines {
		return "", fmt.Errorf("already %d routines; remove one first", maxRoutines)
	}
	id, err := a.Store.AddRoutine(&store.Routine{Person: c.Person.ID, Channel: c.Channel, Chat: c.Chat,
		Name: name, Cron: spec, Task: task, Notify: notify})
	if err != nil {
		return "", err
	}
	a.SyncRoutines()
	next := ""
	if t := a.Sched.Next(routineEntryName(id, name)); !t.IsZero() {
		next = ", next run " + t.In(a.Cfg.Loc).Format("Mon Jan 2 3:04 PM")
	}
	return fmt.Sprintf("routine #%d %q set (%s%s)", id, name, spec, next), nil
}

func (a *Agent) ListRoutines(person string) string {
	rs := a.Store.Routines(person, false)
	if len(rs) == 0 {
		return "no routines"
	}
	var b strings.Builder
	for _, r := range rs {
		state := "on"
		if !r.Enabled {
			state = "paused"
		}
		fmt.Fprintf(&b, "#%d %s [%s, %s, notify %s]: %s\n", r.ID, r.Name, r.Cron, state, r.Notify, oneLine(r.Task, 120))
	}
	return b.String()
}

func (a *Agent) ChangeRoutine(person string, id int64, action string) (string, error) {
	ok := false
	switch action {
	case "pause":
		ok = a.Store.SetRoutineEnabled(person, id, false)
	case "resume":
		ok = a.Store.SetRoutineEnabled(person, id, true)
	case "remove":
		ok = a.Store.DeleteRoutine(person, id)
	default:
		return "", fmt.Errorf("unknown action %q", action)
	}
	if !ok {
		return "", fmt.Errorf("no routine #%d", id)
	}
	a.SyncRoutines()
	return fmt.Sprintf("routine #%d %s", id, map[string]string{"pause": "paused", "resume": "resumed", "remove": "removed"}[action]), nil
}

func routineEntryName(id int64, name string) string { return fmt.Sprintf("routine #%d %s", id, name) }

// SyncRoutines pushes the enabled routines into the scheduler.
func (a *Agent) SyncRoutines() {
	if a.Sched == nil {
		return
	}
	var es []sched.Entry
	for _, r := range a.Store.Routines("", true) {
		es = append(es, sched.Entry{Name: routineEntryName(r.ID, r.Name), Cron: r.Cron, Cmd: fmt.Sprintf("routine:%d", r.ID)})
	}
	a.Sched.SetRoutines(es)
}

const routineBrief = `# Scheduled routine

Nobody messaged you: this is a recurring task you were asked to run. Do the task now with your tools, checking real sources. Then write the message the person gets, in your normal texting voice: short, specific, no preamble about it being a routine.

If notify is "notable" and there's nothing new or worth their attention, reply with exactly SILENT and nothing else.`

// routineOpts: a routine written in a turn that read the web (its task
// carries tools.WebMark) starts every run tainted, so what the injection
// guard holds still waits for the person's yes.
func routineOpts(task string) turnOpts {
	o := turnOpts{noRecent: true, system: routineBrief, deny: map[string]bool{"routine": true, "cancel_job": true}}
	if strings.Contains(task, tools.WebMark) {
		o.taint = "a routine written after a web read"
	}
	return o
}

// RunRoutine runs one routine now (the scheduler's hook).
func (a *Agent) RunRoutine(ctx context.Context, id int64) (string, error) {
	r, err := a.Store.Routine(id)
	if err != nil {
		return "", fmt.Errorf("no routine #%d", id)
	}
	if !r.Enabled {
		return "paused", nil
	}
	p := a.Cfg.Person(r.Person)
	if p == nil {
		return "", fmt.Errorf("unknown person %q", r.Person)
	}
	if a.mode() == "held" {
		a.Store.RoutineRan(id, "skipped: Claude unavailable")
		return "skipped: Claude unavailable", nil
	}
	input := fmt.Sprintf("Routine #%d %q (runs %s, notify %s). Task:\n%s", r.ID, r.Name, r.Cron, r.Notify, r.Task)
	tid := a.Store.StartTurn(p.ID, r.Channel, r.Chat, "routine", input)
	out := a.runTurnOpts(ctx, p, tid, r.Channel, r.Chat, input, nil, routineOpts(r.Task))
	if out.err != nil && out.err.Err != nil {
		a.Store.RoutineRan(id, "failed: "+out.err.Err.Error())
		return "", out.err.Err
	}
	reply := strings.TrimSpace(out.reply)
	if strings.EqualFold(strings.Trim(reply, ". "), "SILENT") || reply == "" {
		a.Store.RoutineRan(id, "silent")
		return "silent", nil
	}
	a.NotifyFiles(p.ID, r.Channel, r.Chat, reply, out.files)
	a.Store.RoutineRan(id, reply)
	return reply, nil
}

// Task runs a turn nobody typed, for a deployment's own hooks (a summary after
// a voice call, say): the caller writes the input and the brief (o.System),
// it's recorded as kind with no recent conversation attached, and the reply
// goes to the person on ch (their chat there, as for reminders) unless it's
// exactly SILENT. Like a routine's message, the reply lands in the
// conversation as a notice. It returns the reply ("" when silent). With
// o.Test it's a dry run: side effects stubbed, recorded on the console, nothing sent.
func (a *Agent) Task(ctx context.Context, person, ch, kind, input string, o TurnOpts) (string, error) {
	p, ch, chat, err := a.resolveTarget(ch + ":" + person)
	if err != nil {
		return "", err
	}
	if a.mode() == "held" {
		return "", ErrHeld
	}
	rec, recChat := ch, chat
	if o.Test {
		rec, recChat = "console", "console"
	}
	tid := a.Store.StartTurn(p.ID, rec, recChat, kind, input)
	out := a.runTurnOpts(ctx, p, tid, rec, recChat, input, nil, turnOpts{noRecent: true, eval: o.Test, system: o.System,
		model: o.Model, effort: o.Effort, localVariant: o.LocalVariant, deny: o.Deny, noCheckIn: true})
	if out.err != nil && out.err.Err != nil {
		return "", out.err.Err
	}
	reply := strings.TrimSpace(out.reply)
	if strings.EqualFold(strings.Trim(reply, ". "), "SILENT") {
		return "", nil
	}
	if !o.Test {
		text, files := reply, out.files
		if o.Shape != nil {
			var pics []string
			text, pics = o.Shape(reply)
			files = append(pics, files...)
		}
		a.NotifyFiles(p.ID, ch, chat, text, files)
	}
	return reply, nil
}

// ---- heartbeat ----

// governHeartbeat says whether the saved plan-usage reading (the kv "limit"
// value, set at unix time at) should hold the heartbeat back. Only a Claude
// call refreshes that reading, and a skipped heartbeat makes none, so taking it
// at face value let one reading keep every heartbeat off for hours: on
// 2026-11-08 a five-hour reading of 80% at noon skipped every heartbeat until
// the next morning, and the evening patch decision with them. So a reading
// holds the heartbeat back at most once (skippedOn is the at of the reading
// that last did), and never after its window has reset. While usage really is
// high, each fresh reading still buys one skip.
func governHeartbeat(v string, at int64, skippedOn string, now int64) (bool, string) {
	var l engine.Limit
	if v == "" || json.Unmarshal([]byte(v), &l) != nil {
		return false, ""
	}
	if l.ResetsAt > 0 && now >= l.ResetsAt {
		return false, ""
	}
	if skippedOn != "" && skippedOn == strconv.FormatInt(at, 10) {
		return false, ""
	}
	if l.FiveHour >= 0.8 || l.SevenDay >= 0.85 {
		return true, fmt.Sprintf("skipped: plan usage high (5h %.0f%%, 7d %.0f%%)", l.FiveHour*100, l.SevenDay*100)
	}
	return false, ""
}

// Heartbeat reviews what's happened since the last one: learns (facts, notes,
// the interests list), follows up on what the admin cares about, takes only
// safe actions, and messages them at most once, only when it's worth it.
func (a *Agent) Heartbeat(ctx context.Context) (string, error) {
	p := a.admin()
	if p == nil {
		return "", fmt.Errorf("no admin person")
	}
	if a.mode() == "held" {
		return "skipped: Claude unavailable", nil
	}
	// Governor: a subscription is usually shared with the person's own Claude
	// Code work, so an hourly heartbeat backs off when usage runs hot.
	if a.mode() == "claude" {
		v, at := a.Store.GetAt("limit")
		if skip, why := governHeartbeat(v, at, a.Store.Get("heartbeat:skipped-on"), time.Now().Unix()); skip {
			a.Store.Set("heartbeat:skipped-on", strconv.FormatInt(at, 10))
			return why, nil
		}
	}
	now := time.Now()
	last := now.Add(-24 * time.Hour)
	if v := a.Store.Get("heartbeat:at"); v != "" {
		var ts int64
		if _, err := fmt.Sscan(v, &ts); err == nil {
			last = time.Unix(ts, 0)
		}
	}
	// Idle ticks cost nothing: the model runs only when something changed
	// (heartbeatWake). heartbeat:at stays at the last tick that ran, so the
	// next one that does still covers everything since.
	why := "a manual run"
	if !sched.Manual(ctx) {
		why = a.heartbeatWake(p, last, now)
		if why == "" && a.Cfg.HeartbeatIdleSkip {
			// Logged as well as recorded in runs: until 2026-11-28 a skip left
			// nothing in the journal, so "is the skip working?" meant a query.
			slog.Info("heartbeat skipped: nothing new", "since", last.In(a.Cfg.Loc).Format("Mon 15:04"))
			return "skipped: nothing new since " + last.In(a.Cfg.Loc).Format("Mon 3:04 PM"), nil
		}
	}
	slog.Info("heartbeat runs", "why", why, "since", last.In(a.Cfg.Loc).Format("Mon 15:04"))
	input := a.heartbeatDigest(p, last, now, why)

	ch, chat := a.lastChat(p)
	tid := a.Store.StartTurn(p.ID, ch, chat, "heartbeat", input)
	out := a.runTurnOpts(ctx, p, tid, ch, chat, input, nil, turnOpts{noRecent: true, set: "heartbeat",
		system: a.prompt("heartbeat.md"),
		deny:   map[string]bool{"start_job": true, "cancel_job": true, "send_file": true, "routine": true, "blender": true, "unreal": true, "graphics": true, "desktop": true}})
	if out.err != nil && out.err.Err != nil {
		return "", out.err.Err
	}
	msg, kind, log := parseHeartbeat(out.reply)
	a.Store.Set("heartbeat:at", fmt.Sprint(now.Unix()))
	a.Store.Set("heartbeat:done", fmt.Sprint(time.Now().Unix())) // see loopsSeen
	a.Store.Set("heartbeat:log", log)
	h := now.In(a.Cfg.Loc).Hour()
	if msg == "" || inQuiet(h, a.Cfg.QuietFrom, a.Cfg.QuietTo) { // quiet hours are a hard rule, not a suggestion
		a.Store.Set("heartbeat:msg", "")
		return "silent (" + why + ")\n" + log, nil
	}
	msg = a.sendCheckIn(p, ch, chat, msg, kind, out.files)
	return "messaged (" + why + "): " + msg + "\n" + log, nil
}

// sendCheckIn sends a heartbeat's text the way CheckIn wants it and returns what went out.
func (a *Agent) sendCheckIn(p *config.Person, ch, chat, msg, kind string, files []string) string {
	if a.CheckIn != nil {
		var extra []string
		msg, extra = a.CheckIn(p, msg, kind)
		files = append(files, extra...)
	}
	a.Store.Set("heartbeat:msg", strings.TrimSpace(msg))
	a.NotifyFiles(p.ID, ch, chat, msg, files)
	return msg
}

// recentHeartbeatTexts lists what the heartbeat itself texted between from and
// to (unix), oldest first, so check-ins can vary from day to day instead of
// repeating yesterday's stretch or question. A MESSAGE written in quiet hours was
// never sent, so it's left out.
func recentHeartbeatTexts(st *store.Store, person string, from, to int64, loc *time.Location, quietFrom, quietTo int) []string {
	rows, err := st.DB.Query(`SELECT started,COALESCE(reply,'') FROM turns WHERE person=? AND kind='heartbeat' AND started>=? AND started<? ORDER BY id`, person, from, to)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ts int64
		var r string
		if rows.Scan(&ts, &r) != nil {
			continue
		}
		at := time.Unix(ts, 0).In(loc)
		if m, _ := splitHeartbeat(r); m != "" && !inQuiet(at.Hour(), quietFrom, quietTo) {
			out = append(out, fmt.Sprintf("- %s: %s", at.Format("Mon 3:04PM"), oneLine(m, 200)))
		}
	}
	return out
}

// inQuiet reports whether hour h falls in [from, to), wrapping midnight.
func inQuiet(h, from, to int) bool {
	if from == to {
		return false
	}
	if from < to {
		return h >= from && h < to
	}
	return h >= from || h < to
}

// splitHeartbeat reads "MESSAGE: ... LOG: ..." (MESSAGE may be SILENT).
func splitHeartbeat(s string) (msg, log string) {
	msg, _, log = parseHeartbeat(s)
	return msg, log
}

// SetLoops saves the open-loops list (what's pending, promised or
// unresolved): 8 lines and maxLoopsChars at most, since it's in every
// system prompt. An over-long list is refused so the model rewrites it
// shorter, rather than losing its last lines without knowing.
func (a *Agent) SetLoops(person, text string) error {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > 8 {
		lines = lines[:8]
	}
	text = strings.TrimSpace(strings.Join(lines, "\n"))
	if len(text) > maxLoopsChars {
		return fmt.Errorf("the open loops are %d characters; the limit is %d, so shorten them (a line each: what, and when or what triggers it) and save again", len(text), maxLoopsChars)
	}
	a.Store.Set("loops:"+person, text)
	return nil
}

// SetInterests saves the interests list (shown in every chat's system
// prompt): 12 lines and maxInterestsChars at most; longer is refused.
func (a *Agent) SetInterests(person, text string) error {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > 12 {
		lines = lines[:12]
	}
	text = strings.Join(lines, "\n")
	if len(text) > maxInterestsChars {
		return fmt.Errorf("the interests list is %d characters; the limit is %d, so tighten the lines (topic, why, what's next with a date) and save again", len(text), maxInterestsChars)
	}
	a.Store.Set("interests:"+person, text)
	if a.OnInterests != nil {
		return a.OnInterests(person, text)
	}
	return nil
}

// ---- self-checks (run by nightly maintenance) ----

// SelfCheck re-tests the full chat path when the Claude Code CLI changes
// version (its flags are exo's contract with it), and at least weekly.
// Returns a problem description, or "" when all is well.
func (a *Agent) SelfCheck(ctx context.Context) string {
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	out, err := exec.CommandContext(vctx, a.Cfg.ClaudeBin, "--version").Output()
	cancel()
	if err != nil {
		return "Claude Code CLI isn't runnable: " + err.Error()
	}
	ver := strings.TrimSpace(string(out))
	var last int64
	fmt.Sscan(a.Store.Get("selftest:at"), &last)
	if ver == a.Store.Get("claude:version") && time.Since(time.Unix(last, 0)) < 7*24*time.Hour {
		return ""
	}
	if a.mode() != "claude" {
		return "" // can't test the Claude path during an outage; try tomorrow
	}
	p := a.admin()
	tid := a.Store.StartTurn(p.ID, "console", "selftest", "selftest", "self-test")
	res := a.runTurnOpts(ctx, p, tid, "console", "selftest", "Self-test: call the jobs tool once, then reply with exactly SELFTEST OK.", nil,
		turnOpts{noRecent: true})
	t, _ := a.Store.Turn(tid)
	if res.err != nil || !strings.Contains(res.reply, "SELFTEST OK") || t == nil || !strings.Contains(t.Tools, "jobs") {
		why := "no tool call"
		if res.err != nil && res.err.Err != nil {
			why = res.err.Err.Error()
		}
		return fmt.Sprintf("Self-test failed after Claude Code %s: %s. See dashboard turn #%d.", ver, oneLine(why, 200), tid)
	}
	a.Store.Set("claude:version", ver)
	a.Store.Set("selftest:at", fmt.Sprint(time.Now().Unix()))
	return ""
}
