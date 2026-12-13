package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nathaniasSC2/exoskeleton/channel"
	"github.com/nathaniasSC2/exoskeleton/config"
)

// A message Route takes never becomes a turn, runs its handler once even when
// the platform delivers it twice, and anything Route leaves stays a chat message.
func TestRoute(t *testing.T) {
	a, p := testAgent(t)
	a.AddChannel(Channel{Name: "sms", Sender: &fakeSender{},
		Who:     func(in channel.Inbound) *config.Person { return a.Cfg.ByHandle("sms", in.Sender) },
		ChatFor: func(p *config.Person) (string, error) { return p.Handles["sms"][0], nil }})
	ran := make(chan string, 4)
	a.Route = func(_ *config.Person, in channel.Inbound) func() {
		if in.ReplyTo != "out-1" {
			return nil
		}
		return func() { ran <- in.Text }
	}
	reply := channel.Inbound{Channel: "sms", Chat: "c1", Sender: "+15550100", GUID: "g1", Text: "use the blue one", ReplyTo: "out-1", TS: time.Now()}
	a.Handle(reply)
	a.Handle(reply) // BlueBubbles posts a message again on every receipt
	a.Handle(channel.Inbound{Channel: "sms", Chat: "c1", Sender: "+15550100", GUID: "g2", Text: "hi", TS: time.Now()})
	select {
	case got := <-ran:
		if got != "use the blue one" {
			t.Fatalf("routed %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the reply wasn't routed")
	}
	time.Sleep(100 * time.Millisecond)
	if len(ran) != 0 {
		t.Fatal("a repeat delivery was routed again")
	}
	evs, _ := a.Store.PendingEvents(p.ID, time.Hour)
	if len(evs) != 1 || evs[0].Text != "hi" {
		t.Fatalf("pending events = %+v", evs)
	}
}

// Outgoing sees each text with its turn and can change what goes out.
func TestOutgoing(t *testing.T) {
	a, p := testAgent(t)
	snd := &fakeSender{}
	a.AddChannel(Channel{Name: "sms", Sender: snd, ChatFor: func(p *config.Person) (string, error) { return p.Handles["sms"][0], nil }})
	var turns []int64
	a.Outgoing = func(_ *config.Person, ch string, turn int64, text string) string {
		turns = append(turns, turn)
		if strings.HasPrefix(text, "Job #") {
			return text + "\nlink"
		}
		return text
	}
	a.Notify(p.ID, "sms", "+15550100", "Job #4 done")
	a.Notify(p.ID, "sms", "+15550100", "hello")
	if len(snd.sent) != 2 || snd.sent[0] != "+15550100: Job #4 done\nlink" || snd.sent[1] != "+15550100: hello" {
		t.Fatalf("sent = %q", snd.sent)
	}
	if len(turns) != 2 || turns[0] == 0 || turns[0] == turns[1] {
		t.Fatalf("turns = %v", turns)
	}
	if tr, _ := a.Store.Turn(turns[0]); tr.Reply != "Job #4 done" {
		t.Fatalf("stored %q: the conversation keeps what was said, not the link", tr.Reply)
	}
}

type threadSender struct {
	fakeSender
	to []string
}

func (s *threadSender) SendText(ctx context.Context, chat, text string) (string, error) {
	s.to = append(s.to, channel.ReplyToFrom(ctx))
	return "out-" + text, nil
}

// A reply goes in the thread he wrote in, unless ReplyTarget picks one.
func TestReplyThread(t *testing.T) {
	a, p := testAgent(t)
	snd := &threadSender{}
	a.AddChannel(Channel{Name: "sms", Sender: snd,
		Who:     func(in channel.Inbound) *config.Person { return a.Cfg.ByHandle("sms", in.Sender) },
		ChatFor: func(p *config.Person) (string, error) { return p.Handles["sms"][0], nil }})
	a.Handle(channel.Inbound{Channel: "sms", Chat: "c1", Sender: "+15550100", GUID: "g1", Text: "about that", ReplyTo: "root-9", TS: time.Now()})
	a.Handle(channel.Inbound{Channel: "sms", Chat: "c1", Sender: "+15550100", GUID: "g2", Text: "hi", TS: time.Now()})
	evs, _ := a.Store.PendingEvents(p.ID, time.Hour)
	t1, t2 := a.Store.StartTurn(p.ID, "sms", "c1", "chat", "x"), a.Store.StartTurn(p.ID, "sms", "c1", "chat", "y")
	a.Store.MarkEvents([]int64{evs[0].ID}, "done", t1)
	a.Store.MarkEvents([]int64{evs[1].ID}, "done", t2)
	a.deliver(context.Background(), p, "sms", "c1", t1, "threaded", nil)
	a.deliver(context.Background(), p, "sms", "c1", t2, "plain", nil)
	a.ReplyTarget = func(_ *config.Person, _ string, turn int64) string {
		if turn == t2 {
			return "job-root"
		}
		return ""
	}
	a.deliver(context.Background(), p, "sms", "c1", t2, "picked", nil)
	if strings.Join(snd.to, ",") != "root-9,,job-root" {
		t.Fatalf("reply targets = %q", snd.to)
	}
}
