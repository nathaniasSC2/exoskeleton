package jobs

import (
	"strings"
	"testing"
	"time"
)

func bash(cmd string) map[string]any { return map[string]any{"command": cmd} }

// Commands that only wait for or look at something aren't work by themselves.
// The cases are from real fix jobs (#172, #174, #179).
func TestWatching(t *testing.T) {
	watch := []string{
		`sleep 30; tail -5 /tmp/j1/render.log`,
		`until grep -qE "RENDER DONE|Traceback|Error" /srv/x/render.log; do sleep 15; done; tail -15 /srv/x/render.log`,
		`for i in $(seq 116); do pgrep -f "stream-shorts/.venv/bin/python longrender.py" >/dev/null || break; sleep 5; done; cat /tmp/j172/render.log`,
		`timeout 595 bash -c 'until grep -q " min," /tmp/j172/r3.log; do sleep 3; done'; cat /tmp/j172/r3.log`,
		`pgrep -fa "longrender.py|ffmpeg" | cut -c1-250; ls -la /srv/out 2>&1`,
		`ffprobe -v error -show_entries format=duration -of csv=p=0 /srv/out/x.mp4`,
		`until ! pgrep -x ffmpeg >/dev/null; do sleep 2; done; ls -la /tmp/j172/v.jpg`,
		``,
	}
	for _, c := range watch {
		if !watching("Bash", bash(c)) {
			t.Errorf("should be watching: %s", c)
		}
	}
	work := []string{
		`cd /opt/repos/StreamShorts; python3 - <<'EOF'
p='x.py'; s=open(p).read()
EOF`,
		`kill 562460; sleep 1; pgrep -af "longrender.py" | head -3`,
		`sed -i 's/a/b/' supercut.py`,
		`cat > /tmp/j179/fix1.py <<'EOF'
print(1)
EOF`,
		`echo done >> /tmp/j1/notes.txt`,
		`nohup bash run-render.sh > /tmp/j1/render.log 2>&1 &`,
		`ffmpeg -loglevel error -y -ss 375 -i out.mp4 -frames:v 1 last.jpg`,
		`timeout 600 .venv/bin/python vodmap.py 2026-12-11 --grade`,
		`pgrep -f "[e]ngines.98745" | xargs -r kill`,
		`~/bin/studio-redo note 2026-12-12-vod -- renders done`,
	}
	for _, c := range work {
		if watching("Bash", bash(c)) {
			t.Errorf("should be work: %s", c)
		}
	}
	if watching("Read", map[string]any{"file_path": "/tmp/j1/frame.jpg"}) || watching("Edit", nil) {
		t.Error("reading and editing files is work")
	}
	if !watching("Monitor", nil) || !watching("TodoWrite", nil) {
		t.Error("Monitor and TodoWrite only wait or plan")
	}
}

func TestJudge(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	win := 20 * time.Minute
	at := func(minAgo int) time.Time { return now.Add(-time.Duration(minAgo) * time.Minute) }
	cpu := func(p *progress, perMin time.Duration) { // a sample a minute for the last 25 minutes
		for m := 25; m >= 0; m-- {
			p.addCPU(at(m), time.Duration(25-m)*perMin)
		}
	}

	// A session polling a render that died: the same wait, again and again, no CPU.
	var stuck progress
	for m := 19; m >= 0; m -= 2 {
		stuck.addCall(at(m), "Bash", bash("sleep 60; tail -3 /tmp/j1/render.log"))
		stuck.addCall(at(m), "Bash", bash("pgrep -f longrender.py"))
	}
	cpu(&stuck, 100*time.Millisecond)
	if ok, why := stuck.judge(now, win); ok || !strings.Contains(why, "most repeated 10 times") || !strings.Contains(why, "sleep 60") {
		t.Errorf("a self-watching loop should stall: %v %s", ok, why)
	}

	// The same waits while its own render burns CPU: working.
	var render progress
	render.calls = stuck.calls
	cpu(&render, 3*time.Minute)
	if ok, why := render.judge(now, win); !ok {
		t.Errorf("a running render is work: %s", why)
	}

	// Editing and checking frames with no CPU of its own: working.
	var edit progress
	edit.addCall(at(15), "Edit", map[string]any{"file_path": "/opt/repos/x/master.py"})
	edit.addCall(at(10), "Bash", bash("ffmpeg -ss 10 -i out.mp4 -frames:v 1 a.jpg"))
	edit.addCall(at(9), "Read", map[string]any{"file_path": "/tmp/j1/a.jpg"})
	cpu(&edit, 0)
	if ok, why := edit.judge(now, win); !ok {
		t.Errorf("edits and frame checks are work: %s", why)
	}

	// Old work doesn't count: the window is the last 20 minutes.
	var old progress
	old.calls = edit.calls
	for i := range old.calls {
		old.calls[i].at = old.calls[i].at.Add(-time.Hour)
	}
	cpu(&old, 0)
	if ok, _ := old.judge(now, win); ok {
		t.Error("work from an hour ago shouldn't keep a job going")
	}

	// Silent with no CPU (a hung tool call): stalled. Without CPU samples, the
	// CPU can't count either way.
	var silent progress
	if ok, why := silent.judge(now, win); ok || !strings.Contains(why, "not measured") {
		t.Errorf("no calls and no samples: %v %s", ok, why)
	}
	cpu(&silent, 0)
	if ok, _ := silent.judge(now, win); ok {
		t.Error("a hung job should stall")
	}

	// A re-attach with 6 minutes of samples: CPU is judged for that span.
	var short progress
	for m := 6; m >= 0; m-- {
		short.addCPU(at(m), time.Duration(6-m)*20*time.Second)
	}
	if ok, why := short.judge(now, win); !ok {
		t.Errorf("2 minutes of CPU in 6 is work: %s", why)
	}
}

func TestProcCPU(t *testing.T) {
	if procCPU(0) != 0 || procCPU(-1) != 0 {
		t.Error("no pid, no CPU")
	}
}
