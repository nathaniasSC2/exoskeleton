package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/nathaniasSC2/exoskeleton/config"
)

type fileSender struct {
	fakeSender
	files []string
}

func (s *fileSender) SendFile(_ context.Context, _, path string) (string, error) {
	s.files = append(s.files, path)
	return "", nil
}

// A text that needs a picture gets one from the harness, whoever wrote it.
func TestPictures(t *testing.T) {
	a, p := testAgent(t)
	snd := &fileSender{}
	a.AddChannel(Channel{Name: "sms", Sender: snd, ChatFor: func(p *config.Person) (string, error) { return p.Handles["sms"][0], nil }})
	a.Illustrate = func(_ *config.Person, text string) []string {
		if strings.Contains(text, "chin tucks") {
			return []string{"/c/chin.png"}
		}
		return nil
	}
	a.Notify(p.ID, "sms", "+15550100", "Reminder: chin tucks")
	a.Notify(p.ID, "sms", "+15550100", "lunch")
	a.NotifyFiles(p.ID, "sms", "+15550100", "chin tucks", []string{"/own.png"})
	if got := strings.Join(snd.files, ","); got != "/c/chin.png,/own.png" {
		t.Fatalf("files = %s", got)
	}
	var att string
	a.Store.DB.QueryRow(`SELECT attachments FROM turns WHERE attachments<>'' ORDER BY id LIMIT 1`).Scan(&att)
	if att != "/c/chin.png" {
		t.Fatalf("recorded %q", att)
	}

	snd.files, snd.sent = nil, nil
	var kind string
	a.CheckIn = func(_ *config.Person, msg, k string) (string, []string) {
		kind = k
		return "do this one", []string{"/c/wall.png"}
	}
	out := a.sendCheckIn(p, "sms", "+15550100", "do that one?", "move: that", nil)
	if out != "do this one" || kind != "move: that" || strings.Join(snd.files, ",") != "/c/wall.png" || snd.sent[0] != "+15550100: do this one" {
		t.Fatalf("out %q kind %q files %v sent %v", out, kind, snd.files, snd.sent)
	}
	if a.Store.Get("heartbeat:msg") != "do this one" {
		t.Fatal("the heartbeat must remember what went out, not its draft")
	}
}
