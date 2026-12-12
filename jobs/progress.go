package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A job isn't stopped at a fixed time. At its limit (Cfg.JobTimeout, or its
// own Opts.Limit) and every Cfg.JobCheck after, it is asked whether it did
// real work in the last JobCheck: tool calls that aren't the same command
// again or only a look at its own log, files written, or a process of its own
// (a render, a replay being filmed) burning CPU. While it has, it goes on, up
// to Cfg.JobCeiling. One that has only been watching itself is stopped.
// Long video renders (2026-12-12: 3 of 11 fix jobs were killed at 90 minutes
// mid-render) go on; a session stuck polling a render that died doesn't.

// Thresholds of the progress check.
const (
	workCalls = 3                // different working tool calls in the window
	workCPU   = 2 * time.Minute  // CPU its own processes (not Claude Code itself) used in the window
	cpuEvery  = time.Minute      // how often the unit's CPU is sampled
	minCPUWin = 5 * time.Minute  // CPU samples needed before CPU can count
	stallWait = 10 * time.Minute // after a re-attach, time to gather CPU samples before a check
)

type call struct {
	at        time.Time
	name, sig string
	raw       string // the call as made, for the report
	watching  bool   // only waits for or looks at something; never work by itself
}

type cpuSample struct {
	at   time.Time
	work time.Duration // the unit's CPU minus Claude Code's own
}

// progress is what the check judges a job by.
type progress struct {
	calls []call
	cpu   []cpuSample
}

var digits = regexp.MustCompile(`[0-9]+`)

// addCall records a tool call. Numbers are ignored when comparing calls, so
// "sleep 30; tail log" and "sleep 45; tail log" are the same command.
func (p *progress) addCall(at time.Time, name string, input any) {
	in, _ := json.Marshal(input)
	sig := name + " " + digits.ReplaceAllString(strings.Join(strings.Fields(string(in)), " "), "0")
	raw := name + " " + strings.Join(strings.Fields(string(in)), " ")
	p.calls = append(p.calls, call{at: at, name: name, sig: sig, raw: raw, watching: watching(name, input)})
	if len(p.calls) > 2000 {
		p.calls = p.calls[len(p.calls)-1000:]
	}
}

func (p *progress) addCPU(at time.Time, work time.Duration) {
	p.cpu = append(p.cpu, cpuSample{at, work})
	if len(p.cpu) > 600 {
		p.cpu = p.cpu[len(p.cpu)-300:]
	}
}

// cpuSince is the CPU its own processes used from the first sample at or
// after since to the last, and the time that covers.
func (p *progress) cpuSince(since time.Time) (used, span time.Duration) {
	var first *cpuSample
	for i := range p.cpu {
		if !p.cpu[i].at.Before(since) {
			first = &p.cpu[i]
			break
		}
	}
	if first == nil {
		return 0, 0
	}
	last := p.cpu[len(p.cpu)-1]
	return max(0, last.work-first.work), last.at.Sub(first.at)
}

// judge says whether the job did real work in the window before now, and
// what it saw, in words.
func (p *progress) judge(now time.Time, window time.Duration) (bool, string) {
	since := now.Add(-window)
	var n, watch int
	seen := map[string]int{}
	top, topN := "", 0
	for _, c := range p.calls {
		if c.at.Before(since) {
			continue
		}
		n++
		seen[c.sig]++
		if seen[c.sig] > topN {
			top, topN = c.raw, seen[c.sig]
		}
		if c.watching {
			watch++
		}
	}
	work := map[string]bool{}
	for _, c := range p.calls {
		if !c.at.Before(since) && !c.watching {
			work[c.sig] = true
		}
	}
	used, span := p.cpuSince(since)
	cpuKnown := span >= minCPUWin
	cpu := "its processes' CPU not measured yet"
	if cpuKnown {
		cpu = fmt.Sprintf("its own processes used %s of CPU", human(used))
	}
	calls := fmt.Sprintf("%d tool calls, %d of them different work", n, len(work))
	if topN >= 3 {
		calls += fmt.Sprintf(", the most repeated %d times (%s)", topN, clip(top, 80))
	}
	what := fmt.Sprintf("in the last %s: %s; %s", human(window), calls, cpu)
	// CPU is scaled to the time it covers, so a short span after a re-attach
	// isn't held to the whole window's amount.
	cpuWork := cpuKnown && float64(used) >= float64(workCPU)*float64(span)/float64(window)
	return len(work) >= workCalls || cpuWork, what
}

// watchCmd are commands that only wait or look: a loop of nothing but these
// is a job watching itself, not working.
var watchCmd = map[string]bool{"sleep": true, "tail": true, "cat": true, "ls": true, "pgrep": true, "ps": true,
	"date": true, "wc": true, "du": true, "df": true, "stat": true, "head": true, "grep": true, "echo": true,
	"true": true, "false": true, "uptime": true, "nvidia-smi": true, "free": true, "top": true, "wait": true,
	"test": true, "[": true, "[[": true, "]": true, "]]": true, "cut": true, "sort": true, "uniq": true, "jobs": true,
	"ffprobe": true, "seq": true, "break": true, "continue": true, "exit": true, "for": true, "printf": true,
	"pidof": true, "find": true, "file": true}

// shell keywords and prefixes that start a command without being one
var cmdPrefix = map[string]bool{"until": true, "while": true, "do": true, "then": true, "else": true, "if": true,
	"elif": true, "!": true, "time": true, "sudo": true, "nohup": true, "nice": true, "done": true, "fi": true,
	"{": true, "}": true}

var redirect = regexp.MustCompile(`^[0-9&]?>>?(.*)$`)

// watching reports whether a tool call only waits for or looks at something.
func watching(name string, input any) bool {
	switch name {
	case "Monitor", "BashOutput", "TaskOutput", "ScheduleWakeup", "TodoWrite":
		return true
	case "Bash":
	default:
		return false
	}
	in, _ := input.(map[string]any)
	cmd, _ := in["command"].(string)
	return watchingScript(cmd, 0)
}

func watchingScript(script string, depth int) bool {
	for _, words := range simpleCommands(script) {
		for len(words) > 0 && (cmdPrefix[words[0]] || strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "-")) {
			words = words[1:] // until, do, VAR=x, sudo ... in front
		}
		if len(words) > 0 && words[0] == "timeout" { // timeout [-s X] 600 CMD...
			words = words[1:]
			for len(words) > 0 && (strings.HasPrefix(words[0], "-") || digits.MatchString(words[0]) && strings.Trim(words[0], "0123456789smhd.") == "") {
				words = words[1:]
			}
		}
		if len(words) == 0 {
			continue
		}
		if (words[0] == "bash" || words[0] == "sh") && len(words) >= 3 && words[1] == "-c" && depth < 3 {
			if !watchingScript(words[2], depth+1) {
				return false
			}
			continue
		}
		if !watchCmd[words[0]] {
			return false
		}
		for i, w := range words { // writing a file is work, even with cat or echo
			if m := redirect.FindStringSubmatch(w); m != nil {
				target := m[1]
				if target == "" && i+1 < len(words) {
					target = words[i+1]
				}
				if target != "/dev/null" && !strings.HasPrefix(target, "&") {
					return false
				}
			}
		}
	}
	return true
}

// simpleCommands splits a shell script into its simple commands' words,
// honouring quotes: a rough parse, enough to tell a wait loop from work.
func simpleCommands(s string) [][]string {
	var out [][]string
	var words []string
	var w strings.Builder
	inWord := false
	endWord := func() {
		if inWord {
			words = append(words, w.String())
			w.Reset()
			inWord = false
		}
	}
	endCmd := func() {
		endWord()
		if len(words) > 0 {
			out = append(out, words)
			words = nil
		}
	}
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '\'' || c == '"':
			inWord = true
			for i++; i < len(rs) && rs[i] != c; i++ {
				if c == '"' && rs[i] == '\\' && i+1 < len(rs) {
					i++
				}
				w.WriteRune(rs[i])
			}
		case c == '\\' && i+1 < len(rs):
			i++
			w.WriteRune(rs[i])
			inWord = true
		case c == ';' || c == '|' || c == '\n' || c == '(' || c == ')' || c == '`':
			endCmd()
		case c == '&':
			if inWord && strings.HasSuffix(w.String(), ">") || i+1 < len(rs) && rs[i+1] == '>' { // 2>&1, &>file
				w.WriteRune(c)
				inWord = true
			} else {
				endCmd()
			}
		case c == '$' && i+1 < len(rs) && rs[i+1] == '(':
			endCmd()
		case c == ' ' || c == '\t':
			endWord()
		default:
			w.WriteRune(c)
			inWord = true
		}
	}
	endCmd()
	return out
}

// unitCPU is the CPU a job's unit has used, less Claude Code's own: what its
// renders, scripts and tools used. ok is false while the unit can't be read.
func (r *Runner) unitCPU(id int64) (work time.Duration, ok bool) {
	out, err := exec.Command("systemctl", "show", "-p", "CPUUsageNSec", "-p", "MainPID", r.unitName(id)).Output()
	if err != nil {
		return 0, false
	}
	var total uint64
	var pid int
	for _, l := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "CPUUsageNSec":
			if total, err = strconv.ParseUint(v, 10, 64); err != nil {
				return 0, false // "[not set]": no CPU accounting
			}
		case "MainPID":
			pid, _ = strconv.Atoi(v)
		}
	}
	return max(0, time.Duration(total)-procCPU(pid)), true
}

// procCPU is one process's own CPU time (not its children's), from /proc.
func procCPU(pid int) time.Duration {
	if pid <= 0 {
		return 0
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(raw)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:]) // the name can hold spaces
	if len(f) < 13 {
		return 0
	}
	ut, _ := strconv.ParseInt(f[11], 10, 64) // fields 14 and 15 of stat, in clock ticks (100 a second)
	st, _ := strconv.ParseInt(f[12], 10, 64)
	return time.Duration(ut+st) * 10 * time.Millisecond
}
