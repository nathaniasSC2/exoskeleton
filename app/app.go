// Package app wires the harness together: store, agent, tools, jobs, engines,
// channels, MCP server, scheduler and dashboard. cmd/exo is a thin main over
// it; a deployment with its own channels and tools builds an App, adds to it,
// and runs it:
//
//	a, err := app.New(cfg)
//	a.Reg.Add(myTools...)
//	a.Agent.AddChannel(agent.Channel{...})
//	a.AddBuiltin(sched.Entry{...}, fn)
//	err = a.Run(ctx)
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nathaniasSC2/exoskeleton/agent"
	"github.com/nathaniasSC2/exoskeleton/channel"
	"github.com/nathaniasSC2/exoskeleton/config"
	"github.com/nathaniasSC2/exoskeleton/engine"
	"github.com/nathaniasSC2/exoskeleton/jobs"
	"github.com/nathaniasSC2/exoskeleton/mcp"
	"github.com/nathaniasSC2/exoskeleton/notice"
	"github.com/nathaniasSC2/exoskeleton/sched"
	"github.com/nathaniasSC2/exoskeleton/store"
	"github.com/nathaniasSC2/exoskeleton/tools"
	"github.com/nathaniasSC2/exoskeleton/web"
)

type App struct {
	Cfg   *config.Config
	Store *store.Store
	Agent *agent.Agent
	Reg   *tools.Registry
	Jobs  *jobs.Runner
	Sched *sched.Scheduler // started by Run
	// Notices routes what scheduled work says by class (now, fyi, morning)
	// and keeps one problem to one message; Run sets its targets.
	Notices *notice.Ledger
	Web     *web.Server    // routes, pages and nav can be added before Run
	MCP     *http.ServeMux // the MCP listener's routes (/mcp/ is taken)

	// Retention is what nightly maintenance keeps (DefaultRetention unless
	// changed before Run); PruneKV and KeepNewest add a deployment's own.
	Retention Retention

	builtins []builtin
	checks   []func(context.Context) string
	starts   []func(context.Context) error
	servers  []*http.Server
	stop     context.CancelFunc
	pruneKV  map[string]int
	keep     []keepRule
	undo     func(ctx context.Context, id, cmd string) (string, error) // tests: run undos without systemd
}

type builtin struct {
	entry sched.Entry
	run   func(context.Context) (string, error)
}

// Open opens the brand's database in the data dir (<slug>.db).
func Open(cfg *config.Config) (*store.Store, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	return store.Open(cfg.Path(cfg.Slug() + ".db"))
}

// New builds everything but starts nothing.
func New(cfg *config.Config) (*App, error) {
	st, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	channel.Transcriber = strings.Fields(cfg.Transcribe)
	a := &agent.Agent{Cfg: cfg, Store: st, Senders: map[string]channel.Sender{"console": channel.Console{}}}
	runner := jobs.New(cfg, st)
	runner.Brief = a.JobBrief
	runner.Notify = a.NotifyFiles
	runner.Register = a.Register
	runner.Local = func() bool { return a.Mode() == "local" }
	if exe, err := os.Executable(); err == nil {
		runner.HookCmd = shellQuote(exe) + " job-hook" // messages sent to a job while it runs (jobs/steer.go)
	}
	var notes tools.NotesClient
	if cfg.NotesMCP != "" {
		notes = mcp.NewClient(cfg.NotesMCP)
	}
	reg := tools.New(cfg, st, runner, notes)
	a.Reg, a.Jobs = reg, runner
	a.Claude = &engine.Claude{Bin: cfg.ClaudeBin, Model: cfg.Model, Effort: cfg.Effort, Agents: cfg.Agents(),
		MCPBase: "http://" + cfg.MCPAddr, MCPToken: cfg.MCPToken, MCPName: cfg.Slug(), WorkDir: cfg.Path("work"),
		OnLimit: func(l engine.Limit) { j, _ := json.Marshal(l); st.Set("limit", string(j)) }}
	a.Local = &engine.Local{URL: cfg.LocalURL, Model: cfg.LocalModel, Registry: reg, ToolCtx: a.ToolCtx,
		Variant: cfg.LocalVariant, AnswerTokens: cfg.LocalMaxTokens}
	if err := a.Init(); err != nil {
		return nil, err
	}
	reg.Routines = a
	reg.SetInterests = a.SetInterests
	reg.SetLoops = a.SetLoops
	reg.Send = a.Send
	ap := &App{Cfg: cfg, Store: st, Agent: a, Reg: reg, Jobs: runner, MCP: http.NewServeMux(), Retention: DefaultRetention}
	ap.Sched = &sched.Scheduler{Cfg: cfg, Store: st, Deliver: a.DeliverTarget, DeliverFiles: a.DeliverTargetFiles, Routine: a.RunRoutine,
		Builtin: map[string]func(context.Context) (string, error){
			"maintenance":  ap.maintenance,
			"heartbeat":    a.Heartbeat,
			"temp-changes": ap.tempChanges,
		}}
	a.Sched = ap.Sched
	ap.Notices = &notice.Ledger{DB: st.DB, Loc: cfg.Loc, QuietFrom: cfg.QuietFrom, QuietTo: cfg.QuietTo,
		Targets: map[string]string{}, Send: a.DeliverTargetFiles}
	if err := ap.Notices.Init(); err != nil {
		return nil, fmt.Errorf("notices: %w", err)
	}
	ap.Sched.Route = func(e sched.Entry, text string, files []string, ok bool) int {
		return ap.Notices.Route(e.Source(), text, files, ok)
	}
	ap.Web = &web.Server{Agent: a, Store: st, Sched: ap.Sched, Senders: a.Senders}
	ap.MCP.Handle("/mcp/", &mcp.Server{Name: cfg.Slug(), Token: cfg.MCPToken, Registry: reg, Lookup: a.Lookup})
	return ap, nil
}

// Wrap puts a sender behind the dry-run switch.
func (ap *App) Wrap(s channel.Sender) channel.Sender {
	if ap.Cfg.DryRun {
		return &channel.DryRun{Inner: s}
	}
	return s
}

// AddBuiltin schedules a Go function next to maintenance and the heartbeat
// (its Cmd is set to its Name). Call before Run.
func (ap *App) AddBuiltin(e sched.Entry, run func(context.Context) (string, error)) {
	e.Cmd = e.Name
	ap.builtins = append(ap.builtins, builtin{e, run})
}

// AddCheck adds a nightly check to maintenance; a non-empty result is a
// problem to report.
func (ap *App) AddCheck(f func(context.Context) string) { ap.checks = append(ap.checks, f) }

// OnStart runs f when Run starts, after the built-in channels are up and
// before the listeners, the scheduler and the agent (start background
// loops, re-attach to work here). An error stops Run.
func (ap *App) OnStart(f func(context.Context) error) { ap.starts = append(ap.starts, f) }

// Listen serves h on addr while the app runs; a listener that fails stops it.
func (ap *App) Listen(name, addr string, h http.Handler) {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	ap.servers = append(ap.servers, srv)
	go func() {
		slog.Info("listening", "what", name, "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("listener", "what", name, "err", err)
			ap.stop()
		}
	}()
}

// Run starts everything and blocks until ctx ends.
func (ap *App) Run(ctx context.Context) error {
	ctx, ap.stop = context.WithCancel(ctx)
	defer ap.stop()
	cfg, a := ap.Cfg, ap.Agent

	if cfg.DiscordEnabled && cfg.DiscordToken != "" {
		dc, err := channel.NewDiscord(cfg.DiscordToken, cfg.Path("inbox"), func(id string) bool { return cfg.ByDiscord(id) != nil }, a.Handle)
		if err != nil {
			return err
		}
		// discordgo reconnects on its own only after a first successful Open, so
		// a network blip at startup would otherwise leave Discord down until a restart.
		go func() {
			for wait := 5 * time.Second; ; wait = min(2*wait, 5*time.Minute) {
				err := dc.Open()
				if err == nil {
					slog.Info("discord connected")
					return
				}
				slog.Error("discord", "err", err, "retry_in", wait)
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}()
		defer dc.Close()
		a.AddChannel(agent.Channel{Name: "discord", Sender: ap.Wrap(dc), TypingEvery: 8 * time.Second, // its indicator lasts ~10s
			Who: func(in channel.Inbound) *config.Person { return cfg.ByDiscord(in.Sender) },
			ChatFor: func(p *config.Person) (string, error) {
				if p.Discord == "" {
					return "", fmt.Errorf("%s has no Discord id", p.ID)
				}
				return dc.DM(p.Discord)
			}})
	}
	for _, f := range ap.starts {
		if err := f(ctx); err != nil {
			return err
		}
	}

	ap.Listen("mcp", cfg.MCPAddr, ap.MCP)

	ap.setTargets()
	go ap.Notices.Run(ctx)
	sc := ap.Sched
	for _, b := range ap.builtins {
		sc.Builtin[b.entry.Name] = b.run
	}
	if err := sc.Start(ap.builtinEntries()); err != nil {
		return err
	}
	defer sc.Stop()
	a.SyncRoutines()
	ap.Jobs.Resume() // re-attach to jobs that kept running while the harness was down

	ap.Web.Started = time.Now()
	ap.Listen("dashboard", cfg.DashAddr, ap.Web.Handler())

	slog.Info(cfg.Slug()+" up", "dry_run", cfg.DryRun, "schedule", cfg.ScheduleEnabled, "failover", cfg.Failover, "mode", a.Mode())
	a.Run(ctx)

	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range ap.servers {
		s.Shutdown(sctx)
	}
	return nil
}

// setTargets says who hears what (vault server/alert-routing): "now" goes
// where the first admin is texted (his home chat), "fyi" and the morning
// digest to his Discord DM.
func (ap *App) setTargets() {
	admin, home := "", ""
	for _, p := range ap.Cfg.People {
		if p.Admin && p.Discord != "" && admin == "" {
			admin = "discord:" + p.ID
		}
		if p.Admin && home == "" {
			if p.HomeChat != "" {
				home = p.HomeChat + ":" + p.ID
			} else if p.Discord != "" {
				home = "discord:" + p.ID
			}
		}
	}
	if home == "" {
		home = admin
	}
	ap.Notices.Targets["now"] = home
	ap.Notices.Targets["fyi"] = admin
	ap.Notices.Targets["morning"] = admin
}

// builtinEntries is the harness's own schedule plus the deployment's
// built-ins (schedule.json comes on top, read by the scheduler).
func (ap *App) builtinEntries() []sched.Entry {
	heartbeat := ap.Cfg.Heartbeat
	if heartbeat == "" {
		heartbeat = "0 0 31 2 *" // never fires; the entry still shows on the dashboard for Run now
	}
	entries := []sched.Entry{
		{Name: "maintenance", Cron: "40 3 * * *", Cmd: "maintenance", Class: "fyi"},
		{Name: "heartbeat", Cron: heartbeat, Cmd: "heartbeat"},
		{Name: "temp-changes", Cron: "5 * * * *", Cmd: "temp-changes", Class: "now"},
	}
	for _, b := range ap.builtins {
		entries = append(entries, b.entry)
	}
	return entries
}

// tempChanges is the hourly temp-change check (no model): it reverts or asks
// about what expired within the hour instead of waiting for the night.
func (ap *App) tempChanges(ctx context.Context) (string, error) {
	return strings.Join(ap.TempCheck(ctx, false), "\n"), nil
}

// maintenance runs nightly: apply the retention (Prune), back the database
// up, handle expired temporary changes, re-test the Claude path when the
// CLI changes, check prompt budgets, and run the added checks. It reports
// only problems (and temporary changes it put back or needs a word on); what
// it pruned is kept in kv "prune:last" for the dashboard.
func (ap *App) maintenance(ctx context.Context) (string, error) {
	cfg, st := ap.Cfg, ap.Store
	ctx = context.WithValue(ctx, maintKey{}, true)
	removed, problems := ap.Prune(ctx, false)
	summary := FormatPrune(removed, problems, false)
	st.Set("prune:last", time.Now().Format(time.RFC3339)+"\n"+summary)
	slog.Info("maintenance pruned", "summary", strings.ReplaceAll(strings.TrimSpace(summary), "\n", "; "))
	if dir := cfg.BackupDir; dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			problems = append(problems, "backup dir: "+err.Error())
		} else {
			dst := filepath.Join(dir, cfg.Slug()+"-"+time.Now().Format("20060102")+".db")
			os.Remove(dst)
			if err := st.Backup(ctx, dst); err != nil {
				problems = append(problems, "backup: "+err.Error())
			}
			olds, _ := filepath.Glob(filepath.Join(dir, cfg.Slug()+"-*.db"))
			sort.Strings(olds)
			for len(olds) > 14 {
				os.Remove(olds[0])
				olds = olds[1:]
			}
		}
	}
	problems = append(problems, ap.TempCheck(ctx, false)...)
	if p := ap.Agent.SelfCheck(ctx); p != "" {
		problems = append(problems, p)
	}
	if p := ap.Agent.OverBudget(); p != "" {
		problems = append(problems, p)
	}
	for _, f := range ap.checks {
		if p := f(ctx); p != "" {
			problems = append(problems, p)
		}
	}
	if raw, err := os.ReadFile(cfg.Path("schedule.json")); err == nil {
		var es []sched.Entry
		if err := json.Unmarshal(raw, &es); err != nil {
			problems = append(problems, "schedule.json doesn't parse: "+err.Error())
		} else {
			for _, p := range sched.Validate(es) {
				problems = append(problems, "schedule.json: "+p)
			}
		}
	}
	return strings.Join(problems, "\n"), nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
