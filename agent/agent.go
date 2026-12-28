// Package agent is the conversation loop: inbound message → one turn on the
// current brain → reply on the same channel. Context is rebuilt from the
// database every turn with hard size caps, so nothing grows without bound.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nathaniasSC2/exoskeleton/channel"
	"github.com/nathaniasSC2/exoskeleton/config"
	"github.com/nathaniasSC2/exoskeleton/engine"
	"github.com/nathaniasSC2/exoskeleton/jobs"
	"github.com/nathaniasSC2/exoskeleton/prompts"
	"github.com/nathaniasSC2/exoskeleton/sched"
	"github.com/nathaniasSC2/exoskeleton/store"
	"github.com/nathaniasSC2/exoskeleton/tools"
)

// Context budget. These caps are the whole point of exo: a gateway that keeps
// one rolling session resends its whole history (~128k tokens) on every call.
const (
	recentTurns   = 12
	recentChars   = 6000
	inputClip     = 500
	replyClip     = 700
	factHits      = 6
	keepAlwaysN   = 4              // newest turns kept regardless of age
	recentMaxAge  = 72 * time.Hour // older turns drop out unless in keepAlwaysN
	debounce      = 1500 * time.Millisecond
	pendingMaxAge = 15 * time.Minute
)

type Agent struct {
	Cfg    *config.Config
	Store  *store.Store
	Reg    *tools.Registry
	Claude *engine.Claude
	Local  *engine.Local
	Jobs   *jobs.Runner

	Senders map[string]channel.Sender
	Sched   *sched.Scheduler

	// Optional hooks for a deployment built on exo.
	OnInterests func(person, text string) error // after the heartbeat saves the interests list
	Gear        func() string                   // which local model setup is loaded, for shadow rows (default: the model name)
	Busy        func() bool                     // something heavy is running on the box, for shadow rows
	// HeartbeatWake adds a deployment's own reasons to run a heartbeat that
	// would be skipped as idle (a market window, say): given the start of
	// the last heartbeat that ran the model, it returns a reason or "".
	HeartbeatWake func(last, now time.Time) string
	// HeartbeatNotes adds a deployment's own lines to the heartbeat's input,
	// under "Housekeeping:" (a duty that's due, say). Keep them short: they
	// count against BudgetDigest.
	HeartbeatNotes func(now time.Time) []string
	// HeartbeatWorkLog lists work recorded since the last heartbeat that ran
	// by people and sessions working outside the assistant (a shared work log
	// they keep), one line per entry. New entries go in the next heartbeat's
	// input (they don't wake an idle tick on their own), so the heartbeat can settle the open loops and facts that
	// work changed instead of drifting from it.
	HeartbeatWorkLog func(since, now time.Time) []string
	// Route can take a message away from the conversation before it's
	// answered: given who sent it (in.ReplyTo says which message it answers,
	// if any), it returns what to do with it instead, or nil to leave it to
	// the chat. A taken message is stored as "routed" (so a repeat delivery
	// is still ignored) and never becomes a turn. Route itself must only
	// decide (a repeat delivery asks again); the func runs once.
	Route func(p *config.Person, in channel.Inbound) func()
	// Outgoing sees every text before it's sent (turn is the reply's or the
	// notice's row in turns) and returns the text to send: a deployment can
	// add a link, or note which messages belong to what.
	Outgoing func(p *config.Person, ch string, turn int64, text string) string
	// Illustrate returns files to send along with a text that has none (a
	// picture of what it describes). It sees replies, reminders, routines and
	// notices alike, so a picture never depends on the model attaching it.
	Illustrate func(p *config.Person, text string) []string
	// CheckIn has the last word on a heartbeat's text: given its KIND line, it
	// returns the text to send and the files that go with it.
	CheckIn func(p *config.Person, msg, kind string) (string, []string)
	// ReplyTarget picks the message a turn's texts and files are sent in reply
	// to (a platform thread), after Outgoing. "" (or no hook): a reply goes in
	// the thread the person wrote in, if they wrote in one, else as a plain message.
	ReplyTarget func(p *config.Person, ch string, turn int64) string

	chans  map[string]*Channel
	mu     sync.Mutex
	wake   map[string]chan struct{}
	active sync.Map // turn ID -> *tools.Ctx
	turns  sync.Map // person -> *runningTurn: the chat turn "stop" cancels
	fo     failover
	sh     shadowState
}

func (a *Agent) Init() error {
	a.wake = map[string]chan struct{}{}
	for _, p := range a.Cfg.People {
		a.wake[p.ID] = make(chan struct{}, 1)
	}
	if a.Store.Get("mode") == "" {
		a.Store.Set("mode", "claude")
	}
	a.sh.live = make(chan shadowJob, 32)
	a.sh.hist = make(chan shadowJob, 1024)
	return a.writeDefaultPrompts()
}

// Run starts one worker per person and the failover probe. Blocks until ctx ends.
func (a *Agent) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, p := range a.Cfg.People {
		wg.Add(1)
		go func(p *config.Person) { defer wg.Done(); a.worker(ctx, p) }(p)
		a.poke(p.ID) // pick up anything that arrived just before a restart
	}
	wg.Add(3)
	go func() { defer wg.Done(); a.shadowWorker(ctx) }()
	go func() { defer wg.Done(); a.probeLoop(ctx) }()
	go func() { defer wg.Done(); a.reminderLoop(ctx) }()
	wg.Wait()
}

func (a *Agent) poke(person string) {
	select {
	case a.wake[person] <- struct{}{}:
	default:
	}
}

// ToolCtx is how the local engine finds the turn a tool call belongs to.
func (a *Agent) ToolCtx(turn int64) *tools.Ctx { return a.Lookup(fmt.Sprintf("turn:%d", turn)) }

// Lookup resolves an MCP path key ("turn:12", "job:3") to the live tool
// context it belongs to; finished turns and jobs resolve to nil.
func (a *Agent) Lookup(key string) *tools.Ctx {
	if v, ok := a.active.Load(key); ok {
		return v.(*tools.Ctx)
	}
	return nil
}

// Register makes a tool context reachable over MCP until the returned func
// runs, which also runs the context's cleanups (Ctx.OnDone).
func (a *Agent) Register(key string, c *tools.Ctx) func() {
	c.Key = key
	a.active.Store(key, c)
	return func() {
		a.active.Delete(key)
		c.Close()
	}
}

// ---- channels ----

// Channel is a messaging platform: how to send on it, who an inbound message
// is from, and where to reach a person unprompted.
type Channel struct {
	Name        string
	Label       string // how the prompt names it ("Discord DM"); "" keeps the current one
	Sender      channel.Sender
	Who         func(in channel.Inbound) *config.Person // nil result = not someone we answer
	ChatFor     func(p *config.Person) (string, error)  // the chat for unprompted messages (reminders, reports)
	TypingEvery time.Duration                           // re-send the typing indicator this often (0 = once)
}

// ChannelNames is how the prompt names each channel.
var ChannelNames = map[string]string{"discord": "Discord DM", "console": "dashboard test console"}

// AddChannel registers a channel (before Run). Its sender goes into Senders
// as given, so wrap it in channel.DryRun first if needed.
func (a *Agent) AddChannel(c Channel) {
	if a.chans == nil {
		a.chans = map[string]*Channel{}
	}
	if a.Senders == nil {
		a.Senders = map[string]channel.Sender{}
	}
	a.chans[c.Name] = &c
	if c.Sender != nil {
		a.Senders[c.Name] = c.Sender
	}
	if c.Label != "" {
		ChannelNames[c.Name] = c.Label
	}
}

// ---- inbound ----

func (a *Agent) Handle(in channel.Inbound) {
	var p *config.Person
	if in.Channel == "console" {
		p = a.Cfg.Person(in.Sender)
	} else if c := a.chans[in.Channel]; c != nil && c.Who != nil {
		p = c.Who(in)
	}
	if p == nil {
		slog.Info("ignored message from unknown sender", "channel", in.Channel) // not stored: not ours to keep
		return
	}
	if in.ReactTo != "" {
		if t := a.Store.TurnByOutGUID(in.ReactTo); t > 0 {
			a.Store.SetFeedback(t, in.Reaction, "")
			slog.Info("feedback", "turn", t, "score", in.Reaction)
		}
		return
	}
	imgs, _ := json.Marshal(in.Images)
	ev := &store.Event{Channel: in.Channel, Chat: in.Chat, Sender: in.Sender, Person: p.ID,
		GUID: in.GUID, Text: in.Text, Images: string(imgs), TS: in.TS.Unix(), ReplyTo: in.ReplyTo}
	var routed func()
	if a.Route != nil && in.Channel != "console" {
		if routed = a.Route(p, in); routed != nil {
			ev.Status = "routed"
		}
	}
	ok, err := a.Store.AddEvent(ev)
	if err != nil {
		slog.Error("store event", "err", err)
		return
	}
	if !ok {
		return // duplicate delivery
	}
	if r, ok := a.Senders[in.Channel].(channel.Reader); ok {
		go r.MarkRead(context.Background(), in.Chat)
	}
	if routed != nil {
		go routed()
		return
	}
	if isStop(in.Text) && a.stopTurn(p.ID) {
		a.Store.MarkEvents([]int64{ev.ID}, "done", 0) // answered by the stopped turn
		return
	}
	a.poke(p.ID)
}

func (a *Agent) worker(ctx context.Context, p *config.Person) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.wake[p.ID]:
		}
		// Let a burst of texts land so they're answered together, once.
		select {
		case <-ctx.Done():
			return
		case <-time.After(debounce):
		}
		evs, err := a.Store.PendingEvents(p.ID, pendingMaxAge)
		if err != nil || len(evs) == 0 {
			continue
		}
		a.process(ctx, p, evs)
		a.poke(p.ID) // anything that arrived during the turn
	}
}

func (a *Agent) process(ctx context.Context, p *config.Person, evs []*store.Event) {
	last := evs[len(evs)-1]
	var ids []int64
	var texts []string
	var images []string
	for _, e := range evs {
		ids = append(ids, e.ID)
		if e.Text != "" {
			texts = append(texts, e.Text)
		}
		var im []string
		json.Unmarshal([]byte(e.Images), &im)
		images = append(images, im...)
	}
	input := strings.Join(texts, "\n")
	if a.command(ctx, p, last, ids, input) {
		return
	}
	if a.mode() == "held" {
		a.Store.MarkEvents(ids, "held", 0) // Claude is down and the admin hasn't decided yet
		return
	}
	a.turn(ctx, p, last.Channel, last.Chat, input, images, ids)
}

// ---- the turn ----

type turnOut struct {
	reply string
	files []string
	err   *engine.Result
	req   *engine.Request // what the brain was given (shadow runs replay it on the local model)
	opts  turnOpts
}

func (a *Agent) turn(ctx context.Context, p *config.Person, ch, chat, input string, images []string, eventIDs []int64) {
	id := a.Store.StartTurn(p.ID, ch, chat, "chat", input)
	a.Store.MarkEvents(eventIDs, "done", id)
	tctx, untrack := a.trackTurn(ctx, p.ID)
	out := a.runTurn(tctx, p, id, ch, chat, input, images, false)
	if untrack() {
		a.deliver(ctx, p, ch, chat, id, stoppedReply, nil)
		return
	}
	if out.err != nil && out.err.Err != nil {
		if a.onFailure(ctx, p, out.err, eventIDs) {
			return // failover owns the reply now
		}
		out.reply = "Something broke on my end, sorry. (" + clipErr(out.err.Err) + ") Try again in a sec?"
	} else if a.mode() == "claude" {
		a.onSuccess()
		a.shadowLive(p, ch, chat, id, out)
	}
	a.deliver(ctx, p, ch, chat, id, out.reply, out.files)
}

// TurnOpts varies a turn run through Answer.
type TurnOpts struct {
	System       string          // extra system-prompt section
	Model        string          // Claude model and effort for this turn ("" = configured)
	Effort       string          //
	LocalVariant string          // the local engine's variant for this turn ("" = configured)
	Deny         map[string]bool // tools withheld (shadow runs too)
	Shadow       string          // shadow variants for this turn, e.g. "fast" ("" = EXO_SHADOW's)
	OnText       func(string)    // the reply's text as it's written, where the engine can stream it (see engine.Request)
	Test         bool            // Task only: a dry run, side effects stubbed and nothing delivered

	// Shape is Task only: it turns the reply into what is sent (a few lines and
	// a picture, say). The turn keeps the whole reply. nil sends it as it is.
	Shape func(reply string) (string, []string)
}

// ErrHeld is Answer's error while Claude is down and the admin hasn't picked a fallback.
var ErrHeld = errors.New("the brain is unavailable right now")

// Answer runs one chat turn whose reply goes back to the caller instead of
// a channel: a voice bridge, an API. It's recorded on channel ch and
// shadowed like any chat turn, with no typing indicator or check-in.
// Channel "console" keeps it out of history and shadow runs (tests).
func (a *Agent) Answer(ctx context.Context, person, ch, chat, input string, o TurnOpts) (string, error) {
	p := a.Cfg.Person(person)
	if p == nil {
		return "", fmt.Errorf("unknown person %q", person)
	}
	if input = strings.TrimSpace(input); input == "" {
		return "", fmt.Errorf("empty message")
	}
	if a.mode() == "held" {
		return "", ErrHeld
	}
	id := a.Store.StartTurn(p.ID, ch, chat, "chat", input)
	out := a.runTurnOpts(ctx, p, id, ch, chat, input, nil, turnOpts{system: o.System, model: o.Model, effort: o.Effort,
		localVariant: o.LocalVariant, deny: o.Deny, shadow: o.Shadow, noCheckIn: true, onText: o.OnText})
	if out.err != nil && out.err.Err != nil {
		return "", out.err.Err
	}
	if a.mode() == "claude" {
		a.shadowLive(p, ch, chat, id, out)
	}
	return out.reply, nil
}

// runTurn does one turn on the current brain and records it. It does not deliver.
// turnOpts vary a turn for the non-chat callers.
type turnOpts struct {
	replay       bool            // historical message: no side effects, no history
	eval         bool            // fixed eval prompt: side effects stubbed, no history, but full live context (note hints, facts)
	set          string          // toolset ("" chat, "heartbeat")
	deny         map[string]bool // tools withheld
	noRecent     bool            // skip the recent conversation (routines; the heartbeat brings its own digest)
	system       string          // extra system-prompt section (routine/heartbeat brief)
	model        string          // engine overrides for this turn
	effort       string
	localVariant string       // the local engine's variant for this turn
	noCheckIn    bool         // no progress note (the reply isn't delivered as a message)
	shadow       string       // shadow variants instead of the configured ones
	onText       func(string) // streamed reply text (Answer's OnText)
	taint        string       // the turn starts tainted, by this (a routine written after a web read)
}

func (a *Agent) runTurn(ctx context.Context, p *config.Person, id int64, ch, chat, input string, images []string, replay bool) turnOut {
	return a.runTurnOpts(ctx, p, id, ch, chat, input, images, turnOpts{replay: replay})
}

func (a *Agent) runTurnOpts(ctx context.Context, p *config.Person, id int64, ch, chat, input string, images []string, o turnOpts) turnOut {
	replay := o.replay || o.eval
	eng := engine.Engine(a.Claude)
	local := a.mode() == "local"
	if local {
		eng = a.Local
	}
	var mu sync.Mutex
	var files []string
	tc := &tools.Ctx{Person: p, Channel: ch, Chat: chat, TurnID: id, Engine: eng.Name(), Replay: replay, Set: o.set, Deny: o.deny,
		Attach: func(path string) { mu.Lock(); files = append(files, path); mu.Unlock() }}
	defer a.Register(fmt.Sprintf("turn:%d", id), tc)()
	if o.taint != "" {
		tc.Taint(o.taint)
	}

	system, hash := a.systemPrompt(p)
	if o.system != "" {
		system += "\n\n" + o.system
	}
	var history []engine.Msg
	if !replay && !o.noRecent {
		history = a.history(p, id, ch)
	}
	// History and retrieval share the channel's context budget; history's
	// window is fixed between jumps (caching), so retrieval gets what's left.
	user := a.contextBlock(p, ch, input, eng.Name(), id, o.replay || o.noRecent, capsFor(ch).Budget-len(engine.HistoryText(history)))
	blocks := []engine.Block{{Text: user}}
	for _, im := range images {
		blocks = append(blocks, engine.Block{Image: im})
	}
	seq := 0
	req := &engine.Request{TurnID: id, System: system, History: history, User: blocks, BuiltIns: a.builtIns(local), Model: o.model, Effort: a.effortFor(eng, o),
		Trace: func(kind, name, body string) {
			if kind == "tool_call" && (name == "WebFetch" || name == "WebSearch") {
				tc.Taint(name) // Claude Code's built-in web tools read untrusted content too
			}
			seq++
			a.Store.Trace(id, seq, kind, name, body)
		}}
	req.Trace("prompt", hash[:8], engine.HistoryText(history)+user)
	streamed := false // text already went out: a retry would say it twice
	if o.onText != nil {
		req.OnText = func(s string) { streamed = true; o.onText(s) }
	}

	stopTyping := a.typing(ctx, ch, chat, replay)
	start := time.Now()
	stopCheckIn := func() {}
	if !replay && o.set == "" && o.system == "" && !o.noCheckIn { // chat turns, not routines
		stopCheckIn = a.checkIn(p, ch, chat, tc, start)
	}
	timeout := a.Cfg.TurnTimeout
	if eng.Name() == "local" {
		timeout = a.Cfg.LocalTimeout
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	res := eng.Turn(tctx, req)
	if res.Err != nil && (res.Kind == engine.Overloaded || res.Kind == engine.Other) && eng.Name() == "claude" && ctx.Err() == nil && !streamed {
		req.Trace("retry", string(res.Kind), res.Err.Error())
		time.Sleep(3 * time.Second)
		res = eng.Turn(tctx, req)
	}
	cancel()
	stopTyping()
	stopCheckIn()

	t := &store.Turn{ID: id, Engine: eng.Name(), Status: "ok", Reply: strings.TrimSpace(res.Text),
		Tools: strings.Join(toolsUsed(res.Tools, tc.Used()), ", "), LatencyMS: time.Since(start).Milliseconds(),
		InTok: res.Usage.In, OutTok: res.Usage.Out, CacheRead: res.Usage.CacheRead, CacheWrite: res.Usage.CacheWrite,
		Cost: res.Usage.Cost, PromptHash: hash[:12], Attachments: strings.Join(files, "\n")}
	if res.Err != nil {
		t.Status, t.Error = string(res.Kind), res.Err.Error()
		if t.Status == "" {
			t.Status = "error"
		}
	} else if t.Reply == "" && len(files) == 0 && tc.Answer() != "" {
		t.Reply = "(" + tc.Answer() + ")" // a reaction said it all: recorded, nothing more to send
	} else if t.Reply == "" && len(files) == 0 {
		t.Status, t.Error = "error", "empty reply"
		res.Err, res.Kind = fmt.Errorf("empty reply"), engine.Other
	}
	if replay {
		t.Status = "replay"
	}
	a.Store.FinishTurn(t)
	out := turnOut{reply: t.Reply, files: files, req: req, opts: o}
	if strings.TrimSpace(res.Text) == "" && tc.Answer() != "" {
		out.reply = "" // the reaction was the answer
	}
	if res.Err != nil {
		out.err = res
	}
	return out
}

// effortFor is the per-turn effort override: Claude's effort level, or for
// the local engine a variant ("" = the configured one).
func (a *Agent) effortFor(eng engine.Engine, o turnOpts) string {
	if eng.Name() == "local" {
		return o.localVariant
	}
	return o.effort
}

func (a *Agent) builtIns(local bool) string {
	if local {
		return ""
	}
	// Claude Code's own Bash is replaced by exo's leaner shell tool: each
	// built-in's schema is paid on every call. Agent hands quality-over-speed
	// work to the "deep" sub-agent (Config.Agents).
	if a.Cfg.DeepModel == "" {
		return "WebSearch,WebFetch"
	}
	return "WebSearch,WebFetch,Agent"
}

func (a *Agent) typing(ctx context.Context, ch, chat string, replay bool) func() {
	s := a.Senders[ch]
	if s == nil || replay {
		return func() {}
	}
	every := time.Duration(0)
	if c := a.chans[ch]; c != nil {
		every = c.TypingEvery
	}
	tctx, cancel := context.WithCancel(ctx)
	go func() {
		var tick <-chan time.Time
		if every > 0 {
			t := time.NewTicker(every)
			defer t.Stop()
			tick = t.C
		}
		s.Typing(tctx, chat, true)
		for {
			select {
			case <-tctx.Done():
				s.Typing(context.Background(), chat, false)
				return
			case <-tick:
				s.Typing(tctx, chat, true)
			}
		}
	}()
	return cancel
}

// deliver reports whether the text went out (files that fail are reported to the person instead).
func (a *Agent) deliver(ctx context.Context, p *config.Person, ch, chat string, turn int64, text string, files []string) bool {
	s := a.Senders[ch]
	if s == nil {
		slog.Error("no sender for channel", "channel", ch)
		a.Store.Trace(turn, 900, "error", "send", "no sender for channel "+ch)
		return false
	}
	ok := true
	if len(files) == 0 && strings.TrimSpace(text) != "" && a.Illustrate != nil {
		if files = a.Illustrate(p, text); len(files) > 0 {
			a.Store.DB.Exec(`UPDATE turns SET attachments=? WHERE id=?`, strings.Join(files, "\n"), turn)
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if strings.TrimSpace(text) != "" && a.Outgoing != nil {
		text = a.Outgoing(p, ch, turn, text)
	}
	if to := a.replyTarget(p, ch, turn); to != "" {
		dctx = channel.WithReplyTo(dctx, to)
	}
	if strings.TrimSpace(text) != "" {
		guid, err := s.SendText(dctx, chat, text)
		if err != nil {
			slog.Error("send", "channel", ch, "err", err)
			a.Store.Trace(turn, 900, "error", "send", err.Error())
			ok = false
		}
		a.Store.AddOutGUID(turn, guid)
	}
	for _, f := range files {
		guid, err := s.SendFile(dctx, chat, f)
		if err != nil {
			slog.Error("send file", "channel", ch, "err", err)
			a.Store.Trace(turn, 901, "error", "send_file", err.Error())
			// Say so instead of dropping it (Discord refuses bot uploads over its size limit with a 413).
			size := ""
			if st, serr := os.Stat(f); serr == nil {
				size = fmt.Sprintf(", %.1f MB", float64(st.Size())/(1<<20))
			}
			why := "it didn't go through"
			if strings.Contains(err.Error(), "413") || strings.Contains(err.Error(), "too large") {
				why = "it's over the upload limit here"
			}
			s.SendText(dctx, chat, fmt.Sprintf("(Couldn't attach %s%s: %s. It's on the server at %s.)", filepath.Base(f), size, why, f))
			continue
		}
		a.Store.AddOutGUID(turn, guid)
	}
	return ok
}

// replyTarget is the message a turn's sends reply to: the deployment's pick,
// else the thread the person's message was in.
func (a *Agent) replyTarget(p *config.Person, ch string, turn int64) string {
	if a.ReplyTarget != nil {
		if to := a.ReplyTarget(p, ch, turn); to != "" {
			return to
		}
	}
	var to string
	if turn > 0 {
		a.Store.DB.QueryRow(`SELECT reply_to FROM events WHERE turn_id=? AND channel=? AND reply_to!='' ORDER BY id DESC LIMIT 1`, turn, ch).Scan(&to)
	}
	return to
}

// Notify sends something the assistant says unprompted (job reports, scheduled
// messages, failover notices) and records it so it's in context next turn.
func (a *Agent) Notify(person, ch, chat, text string) {
	a.notify(person, ch, chat, "notice", text, nil)
}

// NotifyFiles is Notify with attachments (a job's renders, files it made).
func (a *Agent) NotifyFiles(person, ch, chat, text string, files []string) {
	a.notify(person, ch, chat, "notice", text, files)
}

// Send messages a person right now on one of their text channels (default:
// their Discord DM) and records it as a notice, so the conversation knows it
// went out. It says where it landed or why it didn't: the send_message tool,
// which is how a voice call hands over links, lists and files.
func (a *Agent) Send(person, ch, text string, files []string) (string, error) {
	if ch == "" {
		ch = "discord"
	}
	p, ch, chat, err := a.resolveTarget(ch + ":" + person)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" && len(files) == 0 {
		return "", fmt.Errorf("nothing to send")
	}
	id := a.Store.AddNotice(p.ID, ch, chat, "notice", text)
	if len(files) > 0 {
		a.Store.DB.Exec(`UPDATE turns SET attachments=? WHERE id=?`, strings.Join(files, "\n"), id)
	}
	if !a.deliver(context.Background(), p, ch, chat, id, text, files) {
		return "", fmt.Errorf("%s didn't take it (see the dashboard trace for turn %d)", channelName(ch), id)
	}
	where := "delivered to " + channelName(ch)
	if t, err := a.Store.Turn(id); err == nil && strings.TrimSpace(t.OutGUIDs) != "" {
		where += " (message " + strings.TrimSpace(t.OutGUIDs) + ")"
	}
	return where, nil
}

// notify with kind "system" keeps harness chatter (/status, /help) out of the model's context.
func (a *Agent) notify(person, ch, chat, kind, text string, files []string) bool {
	p := a.Cfg.Person(person)
	if p == nil {
		return false
	}
	// Channels with no text sender of their own (a voice call) fall back to the person's Discord DM.
	if ch != "console" && a.Senders[ch] == nil {
		if c := a.chans["discord"]; c != nil && c.ChatFor != nil && a.Senders["discord"] != nil {
			if dm, err := c.ChatFor(p); err == nil && dm != "" {
				ch, chat = "discord", dm
			} else {
				slog.Error("discord fallback", "channel", ch, "err", err)
			}
		}
	}
	id := a.Store.AddNotice(person, ch, chat, kind, text)
	if len(files) > 0 {
		a.Store.DB.Exec(`UPDATE turns SET attachments=? WHERE id=?`, strings.Join(files, "\n"), id)
	}
	if ch == "console" {
		return true
	}
	return a.deliver(context.Background(), p, ch, chat, id, text, files)
}

// DeliverTarget resolves "<channel>:<person>" (e.g. "discord:alex") for scheduled jobs.
// DeliverTargetFiles is DeliverTarget with attachments (a scheduled job's files).
func (a *Agent) DeliverTargetFiles(target, text string, files []string) error {
	p, ch, chat, err := a.resolveTarget(target)
	if err != nil {
		return err
	}
	a.NotifyFiles(p.ID, ch, chat, text, files)
	return nil
}

func (a *Agent) DeliverTarget(target, text string) error {
	p, ch, chat, err := a.resolveTarget(target)
	if err != nil {
		return err
	}
	a.Notify(p.ID, ch, chat, text)
	return nil
}

// Ping sends a harness notice (a link, a status line) to a target as kind
// "system": delivered and recorded, but never part of the conversation
// (history, recall, the heartbeat).
func (a *Agent) Ping(target, text string) error {
	p, ch, chat, err := a.resolveTarget(target)
	if err != nil {
		return err
	}
	a.notify(p.ID, ch, chat, "system", text, nil)
	return nil
}

func (a *Agent) resolveTarget(target string) (*config.Person, string, string, error) {
	ch, who, _ := strings.Cut(target, ":")
	p := a.Cfg.Person(who)
	if p == nil {
		return nil, "", "", fmt.Errorf("unknown person in %q", target)
	}
	c := a.chans[ch]
	if c == nil || c.ChatFor == nil {
		return nil, "", "", fmt.Errorf("%s not available", ch)
	}
	chat, err := c.ChatFor(p)
	if err != nil {
		return nil, "", "", err
	}
	if chat == "" {
		return nil, "", "", fmt.Errorf("no chat for %q", target)
	}
	return p, ch, chat, nil
}

// reminderLoop delivers due reminders where they were set.
func (a *Agent) reminderLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, r := range a.Store.DueReminders() {
			if !a.notify(r.Person, r.Channel, r.Chat, "notice", "⏰ "+r.Text, nil) {
				slog.Error("reminder not delivered; will retry", "id", r.ID, "channel", r.Channel)
				a.Store.RetryReminder(r.ID, 5*time.Minute)
			}
		}
	}
}

// ---- prompt assembly ----

// localBrainNote tells the local model what it can't do (shadow runs add it too).
const localBrainNote = "Brain: the local model (Claude is unavailable). Background jobs run on the local model too (slower; give them small, concrete tasks); shell is read-only: say what you'd run for anything that changes the server, or hand it to a job. Before saying anything is running, done, sent, scheduled or being worked on, check it with a tool in this turn (jobs, shell, reminder); if you can't do something, say so plainly. Use the toolbox for live facts (the server, jobs, notes, older conversations) instead of memory, and web_search anything you'd otherwise be guessing; search results are only snippets, so fetch the best page before stating specifics. When asked for something done, do it with a tool (usually start_job) rather than describing a plan or asking whether you should. Never tell the person you can't do something you haven't tried with a tool this turn. Never narrate checking or fixing your own answer: they only see the final message.\n"

// contextBlock is the <context> block before the message: the fixed lines
// (time, channel, the local-brain note) and then retrieval, cut to fit budget
// characters (related older turns go first, then note hints, facts,
// reminders, running jobs).
func (a *Agent) contextBlock(p *config.Person, ch, input, eng string, turnID int64, replay bool, budget int) string {
	now := time.Now().In(a.Cfg.Loc)
	var b strings.Builder
	b.WriteString("<context>\n")
	fmt.Fprintf(&b, "Now: %s\n", now.Format("Monday, January 2, 2006, 3:04 PM MST"))
	fmt.Fprintf(&b, "From: %s via %s\n", p.Name, channelName(ch))
	if eng == "local" {
		b.WriteString(localBrainNote)
		if !replay {
			b.WriteString(a.checkedNote(p, turnID))
		}
	}
	secs := a.retrieval(p, input, turnID, replay)
	if s := secs["pending"]; s != nil { // held calls are never trimmed: the yes may come after compaction
		b.WriteString(s.text() + "\n")
		delete(secs, "pending")
	}
	order := []string{"related", "facts", "notes", "reminders", "jobs"}
	trim := []string{"related", "notes", "facts", "reminders", "jobs"}
	const end = "</context>\n\n"
	b.WriteString(fitSections(secs, order, trim, max(budget-b.Len()-len(end), 0), "\n"))
	b.WriteString(end)
	b.WriteString(input)
	return b.String()
}

// retrieval gathers the optional parts of the context block.
func (a *Agent) retrieval(p *config.Person, input string, turnID int64, replay bool) map[string]*section {
	secs := map[string]*section{}
	if !replay && len(keywords(input)) > 0 {
		// Older exchanges about the same things, beyond the recent window.
		if hits, err := a.Store.SearchTurns(p.ID, strings.Join(keywords(input), " "), 8); err == nil {
			var lines []string
			for _, t := range hits {
				if t.ID == turnID || time.Since(time.Unix(t.Started, 0)) < recentMaxAge || t.Kind == "replay" {
					continue
				}
				when := time.Unix(t.Started, 0).In(a.Cfg.Loc).Format("Mon Jan 2")
				if t.Input != "" {
					lines = append(lines, fmt.Sprintf("[%s] %s: %s → %s: %s", when, p.Name, oneLine(t.Input, 160), a.Cfg.Name, oneLine(t.Reply, 220)))
				} else {
					lines = append(lines, fmt.Sprintf("[%s] %s: %s", when, a.Cfg.Name, oneLine(t.Reply, 260)))
				}
				if len(lines) == 3 {
					break
				}
			}
			if len(lines) > 0 {
				secs["related"] = &section{title: "Earlier conversations that may be related:", lines: lines}
			}
		}
	}
	if facts, _ := a.Store.SearchFacts(p.ID, input, factHits); len(facts) > 0 {
		s := &section{title: "Saved facts that may be relevant (id, as of):"}
		for _, f := range facts {
			s.lines = append(s.lines, fmt.Sprintf("- (%d, %s) %s", f.ID, time.Unix(f.AsOf, 0).In(a.Cfg.Loc).Format("Jan 2 2006"), oneLine(f.Text, 400)))
		}
		secs["facts"] = s
	}
	if p.Admin && !replay {
		if hints := a.noteHints(input); hints != "" {
			s := &section{title: "Notes matching what they mentioned (read with notes_read before relying on details):"}
			for _, l := range strings.Split(hints, "\n") {
				if strings.TrimSpace(l) != "" {
					s.lines = append(s.lines, l)
				}
			}
			secs["notes"] = s
		}
	}
	// Calls the injection guard held, waiting on the person's yes: shown until
	// they run or expire, so a yes after compaction still finds them.
	if !replay && a.Reg != nil {
		if lines := a.Reg.PendingLines(p.ID, a.Cfg.Loc); len(lines) > 0 {
			secs["pending"] = &section{lines: lines, title: fmt.Sprintf("Waiting on %s's yes (the injection guard held these after untrusted content). "+
				"Run one only when their message says yes to it, then say what it was; skip any they declined or that's already done:", p.Name)}
		}
	}
	if rs := a.Store.PendingReminders(p.ID, 5); len(rs) > 0 {
		var xs []string
		for _, r := range rs {
			xs = append(xs, fmt.Sprintf("#%d %s: %s", r.ID, time.Unix(r.At, 0).In(a.Cfg.Loc).Format("Mon Jan 2 3:04PM"), oneLine(r.Text, 80)))
		}
		secs["reminders"] = &section{lines: []string{"Upcoming reminders: " + strings.Join(xs, "; ")}}
	}
	if p.Admin {
		rows, err := a.Store.DB.Query(`SELECT id,task,COALESCE(started,created) FROM jobs WHERE person=? AND status IN ('queued','running') ORDER BY id LIMIT 5`, p.ID)
		if err == nil {
			var js []string
			for rows.Next() {
				var id, st int64
				var task string
				rows.Scan(&id, &task, &st)
				js = append(js, fmt.Sprintf("#%d %q (%s)", id, oneLine(task, 80), time.Since(time.Unix(st, 0)).Round(time.Minute)))
			}
			rows.Close()
			if len(js) > 0 {
				secs["jobs"] = &section{lines: []string{"Background jobs running: " + strings.Join(js, "; ")}}
			}
		}
	}
	return secs
}

func (a *Agent) systemPrompt(p *config.Person) (string, string) {
	var parts []string
	parts = append(parts, a.soul(p), a.prompt("rules.md"))
	if p.Admin {
		parts = append(parts, a.prompt("admin.md"))
	}
	// The dynamic parts are capped here as well as where they're saved, so the
	// whole stays inside BudgetSystem whatever is in the database.
	if facts, _ := a.Store.Facts(p.ID, true); len(facts) > 0 {
		var lines []string
		now := time.Now()
		for _, f := range facts {
			if !f.Expired(now) {
				lines = append(lines, "- "+oneLine(f.Text, maxPinnedChars))
			}
		}
		if len(lines) > 0 {
			parts = append(parts, factsHeading(p.Name)+capLines(strings.Join(lines, "\n"), maxPinnedChars))
		}
	}
	if in := capLines(a.Store.Get("interests:"+p.ID), maxInterestsChars); in != "" {
		parts = append(parts, interestsHeading(p.Name)+in)
	}
	// Open loops change at most hourly (the heartbeat keeps them), so they sit
	// here with the other slow context, where prompt caches can reuse them.
	if loops := capLines(a.Store.Get("loops:"+p.ID), maxLoopsChars); loops != "" {
		parts = append(parts, loopsHeading+loops)
	}
	s := strings.Join(parts, "\n\n")
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:])
	a.Store.SaveSystem(h[:12], s)
	return s, h
}

// promptFS holds the built-in default prompts; later layers win (AddPrompts).
var promptFS = []fs.FS{prompts.Defaults}

// AddPrompts layers more built-in prompts over exo's: new names show up on
// the Prompts page, and the same name replaces exo's default. Call before Init.
func AddPrompts(f fs.FS) { promptFS = append(promptFS, f) }

func defaultPrompt(name string) ([]byte, error) {
	for i := len(promptFS) - 1; i >= 0; i-- {
		if b, err := fs.ReadFile(promptFS[i], name); err == nil {
			return b, nil
		}
	}
	return nil, fs.ErrNotExist
}

// prompt reads an editable prompt (the data dir's copy, else the built-in
// default) with {{name}} replaced by the assistant's name.
func (a *Agent) prompt(name string) string {
	b, err := os.ReadFile(a.Cfg.Path("prompts", name))
	if err != nil {
		b, _ = defaultPrompt(name)
	}
	return strings.ReplaceAll(strings.TrimSpace(string(b)), "{{name}}", a.Cfg.Name)
}

// soul is the persona for a person: prompts/soul-<id>.md if there is one
// (a different voice or rules per person), else soul.md.
func (a *Agent) soul(p *config.Person) string {
	if b, err := os.ReadFile(a.Cfg.Path("prompts", "soul-"+p.ID+".md")); err == nil {
		return strings.ReplaceAll(strings.TrimSpace(string(b)), "{{name}}", a.Cfg.Name)
	}
	return a.prompt("soul.md")
}

func channelName(ch string) string {
	if n := ChannelNames[ch]; n != "" {
		return n
	}
	return ch
}

// JobBrief is appended to every background job's system prompt.
func (a *Agent) JobBrief() string { return a.prompt("job.md") }

// PromptNames lists the editable prompt files.
func PromptNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range promptFS {
		fs.WalkDir(f, ".", func(p string, d fs.DirEntry, _ error) error {
			if strings.HasSuffix(p, ".md") && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
			return nil
		})
	}
	sort.Strings(out)
	return out
}

func (a *Agent) ReadPrompt(name string) string { return a.prompt(name) }

func (a *Agent) SavePrompt(name, content string) error {
	if !validPrompt(name) {
		return fmt.Errorf("unknown prompt %q", name)
	}
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if max := promptBudget(name); max > 0 && len(strings.TrimSpace(content)) > max {
		return fmt.Errorf("%s would be %d characters; its budget is %d. Trim it, or move detail into a note it tells the model to read", name, len(strings.TrimSpace(content)), max)
	}
	if err := os.WriteFile(a.Cfg.Path("prompts", name), []byte(content), 0o644); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(content))
	a.Store.SavePromptVersion(name, content, hex.EncodeToString(sum[:])[:12])
	return nil
}

func validPrompt(name string) bool {
	for _, n := range PromptNames() {
		if n == name {
			return true
		}
	}
	return false
}

func (a *Agent) writeDefaultPrompts() error {
	dir := a.Cfg.Path("prompts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, n := range PromptNames() {
		p := filepath.Join(dir, n)
		if _, err := os.Stat(p); err == nil {
			continue
		}
		b, _ := defaultPrompt(n)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		a.Store.SavePromptVersion(n, string(b), hex.EncodeToString(sum[:])[:12])
	}
	return nil
}

// ---- console + replay (dashboard) ----

// Console runs a message (and optional image) through the full pipeline
// without any real delivery.
func (a *Agent) Console(person, text string, images ...string) {
	a.Handle(channel.Inbound{Channel: "console", Chat: "console", Sender: person, Text: text, Images: images,
		GUID: fmt.Sprintf("console-%d", time.Now().UnixNano()), TS: time.Now()})
}

// Eval answers one fixed test prompt on the current brain as if the person had
// just sent it on Discord: full live context, no conversation history, side effects
// stubbed. The traced prompt is then replayed byte for byte on each local model
// (shadow history with ids), so every model sees exactly what Claude saw.
func (a *Agent) Eval(ctx context.Context, person, text string) (*store.Turn, error) {
	p := a.Cfg.Person(person)
	if p == nil {
		return nil, fmt.Errorf("unknown person")
	}
	id := a.Store.StartTurn(p.ID, "discord", "eval", "eval", text)
	a.runTurnOpts(ctx, p, id, "discord", "eval", text, nil, turnOpts{eval: true})
	return a.Store.Turn(id)
}

// Replay answers one historical message with no history and no side effects.
func (a *Agent) Replay(ctx context.Context, person, input string) (*store.Turn, error) {
	p := a.Cfg.Person(person)
	if p == nil {
		return nil, fmt.Errorf("unknown person")
	}
	id := a.Store.StartTurn(p.ID, "console", "replay", "replay", input)
	a.runTurn(ctx, p, id, "console", "replay", input, nil, true)
	return a.Store.Turn(id)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func clipErr(err error) string {
	s := err.Error()
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// Admin is the first admin (heartbeat, failover questions, self-checks).
func (a *Agent) Admin() *config.Person { return a.admin() }

// LastChat is where a person last talked to the assistant, falling back to their home channel.
func (a *Agent) LastChat(p *config.Person) (string, string) { return a.lastChat(p) }

// SystemPromptFor exposes the assembled system prompt (for `exo budget`).
func (a *Agent) SystemPromptFor(p *config.Person) string { s, _ := a.systemPrompt(p); return s }

// toolsUsed lists what a turn really did: the engine's calls with the
// toolbox wrapper replaced by the tools it ran.
func toolsUsed(engineTools, inner []string) []string {
	var out []string
	for _, t := range engineTools {
		if t != "toolbox" {
			out = append(out, t)
		}
	}
	return append(out, inner...)
}
