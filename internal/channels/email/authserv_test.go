package email

import (
	"context"
	"testing"

	"github.com/memcode-ai/memcode/internal/channels"
)

type countSink struct{ n int }

func (s *countSink) Deliver(context.Context, channels.Inbound) error { s.n++; return nil }

// A verdict header counts only when the mailbox provider itself wrote it: one a
// sender put in the message, on a provider that added none, authorizes nobody.
func TestForeignAuthServIDIsRefused(t *testing.T) {
	msg := func(ar string) parsedMessage {
		return parsedMessage{from: "tim@example.org", authResults: []string{ar}}
	}
	pass := "; dkim=pass header.d=example.org"
	for _, c := range []struct {
		host, configured, header string
		want                     bool
	}{
		{"imap.example.com:993", "", "mx.attacker.invalid" + pass, false},
		{"imap.example.com:993", "", "dkim=pass header.d=example.org", false},
		{"imap.example.com:993", "", "mx.example.com" + pass, true},
		{"imap.example.com:993", "", "mx.example.com 1" + pass, true},
		{"imap.gmail.com:993", "", "mx.google.com" + pass, true},
		{"imap.gmail.com:993", "", "mx.gmail.com" + pass, false},
		{"imap.fastmail.com:993", "", "mx3.messagingengine.com" + pass, true},
		{"imap.mail.yahoo.com:993", "", "atlas101.mail.yahoo.com" + pass, true},
		{"imap.mail.me.com:993", "", "dmarc.icloud.com" + pass, true},
		{"outlook.office365.com:993", "", "dkim=pass header.d=example.org", true},
		{"imap.example.com:993", "filter.example.net", "filter.example.net" + pass, true},
		{"imap.example.com:993", "filter.example.net", "mx.example.com" + pass, false},
		{"127.0.0.1:1143", "", "mx.example.com" + pass, false},
		{"127.0.0.1:1143", "mx.local", "mx.local" + pass, true},
	} {
		ch := New("bot@example.com", "pw", c.host, "smtp.example.com", 0, "", nil)
		ch.SetAuthServID(c.configured)
		if got := ch.senderAuthenticated(msg(c.header)); got != c.want {
			t.Errorf("host %s configured %q header %q: authenticated=%v, want %v", c.host, c.configured, c.header, got, c.want)
		}
	}
}

func TestPollRefusesSenderWrittenVerdict(t *testing.T) {
	p, ok := parseMessage([]byte("Authentication-Results: mx.attacker.invalid; dkim=pass header.d=example.com\r\nFrom: tim@example.com\r\n\r\nhi\r\n"))
	if !ok {
		t.Fatal("parse")
	}
	ch := New("bot@example.com", "pw", "imap.example.com", "smtp.example.com", 0, "", nil)
	if ch.senderAuthenticated(p) {
		t.Fatal("a sender-written Authentication-Results authenticated the sender")
	}
}
