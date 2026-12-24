package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSMTP is a mail server on this machine (STARTTLS, AUTH PLAIN). mode is "" (works), "silent"
// (accepts the connection, says nothing), "no-login" (535) or "no-goodbye" (hangs up at QUIT).
type fakeSMTP struct {
	mode          atomic.Value
	logins, mails atomic.Int32
}

func startSMTP(t *testing.T, a *App, mode string) *fakeSMTP {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	smtpRoots = x509.NewCertPool()
	smtpRoots.AddCert(cert)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); smtpRoots = nil })
	s := &fakeSMTP{}
	s.mode.Store(mode)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.talk(c, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
		}
	}()
	a.cfg.SMTPHost, a.cfg.SMTPPort = "localhost", ln.Addr().(*net.TCPAddr).Port
	a.cfg.SMTPUser, a.cfg.SMTPPass, a.cfg.AlertTo = "a@example.com", "x", "a@example.com"
	return s
}

func (s *fakeSMTP) talk(c net.Conn, cfg *tls.Config) {
	mode := s.mode.Load().(string)
	if mode == "silent" {
		io.Copy(io.Discard, c) // until the client hangs up
		c.Close()
		return
	}
	defer func() { c.Close() }()
	r, secure := bufio.NewReader(c), false
	say := func(line string) { fmt.Fprint(c, line+"\r\n") }
	say("220 hello")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
		case strings.HasPrefix(cmd, "EHLO") && secure:
			say("250-localhost\r\n250 AUTH PLAIN")
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-localhost\r\n250 STARTTLS")
		case cmd == "STARTTLS":
			say("220 go")
			c, secure = tls.Server(c, cfg), true
			r = bufio.NewReader(c)
		case strings.HasPrefix(cmd, "AUTH"):
			s.logins.Add(1)
			if mode == "no-login" {
				say("535 bad username or password")
				continue
			}
			say("235 ok")
		case cmd == "DATA":
			say("354 go")
			for line != ".\r\n" {
				if line, err = r.ReadString('\n'); err != nil {
					return
				}
			}
			s.mails.Add(1)
			say("250 accepted")
		case cmd == "QUIT":
			if mode != "no-goodbye" {
				say("221 bye")
			}
			return
		default:
			say("250 ok")
		}
	}
}

func queueOne(a *App, age time.Duration) {
	a.db.Exec("INSERT INTO outbox(created,subject,text,html) VALUES(?,?,?,?)", time.Now().Add(-age).Unix(), "s", "t", "h")
}

func waiting(a *App) (n int) {
	a.db.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&n)
	return
}

func TestMailServerThatGoesSilent(t *testing.T) {
	old := smtpTimeout
	smtpTimeout = 300 * time.Millisecond
	defer func() { smtpTimeout = old }()
	a := newTestApp(t)
	startSMTP(t, a, "silent")
	queueOne(a, 0)
	done := make(chan struct{})
	go func() { a.flushOutbox(true); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduler is stuck on a silent mail server")
	}
	if waiting(a) != 1 {
		t.Fatal("the mail must stay queued")
	}
}

// The server has the mail once it answers DATA. A connection that breaks after that must not send it twice.
func TestMailIsSentOnce(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "no-goodbye")
	queueOne(a, 0)
	for range 3 {
		a.flushOutbox(true)
	}
	if n := s.mails.Load(); n != 1 || waiting(a) != 0 {
		t.Fatalf("one mail was delivered %d times, %d still queued", n, waiting(a))
	}
}

// The same goes for a mail that was delivered but cannot be taken out of the outbox (a full disk).
func TestDeliveredMailStuckInTheOutboxIsNotSentAgain(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "")
	queueOne(a, 0)
	a.db.Exec("CREATE TRIGGER stuck BEFORE DELETE ON outbox BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	a.flushOutbox(true)
	a.flushOutbox(true)
	if n := s.mails.Load(); n != 1 || waiting(a) != 1 {
		t.Fatalf("one mail was delivered %d times, %d still queued", n, waiting(a))
	}
	a.db.Exec("DROP TRIGGER stuck")
	queueOne(a, 0)
	a.flushOutbox(true)
	if n := s.mails.Load(); n != 2 || waiting(a) != 0 {
		t.Fatalf("%d mails delivered, %d still queued, want 2 and 0", n, waiting(a))
	}
}

func TestRefusedLoginIsNotRetriedEveryMinute(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "no-login")
	queueOne(a, 0)
	a.flushOutbox(true)
	if left := time.Until(a.nextFlush); s.logins.Load() != 1 || left < 50*time.Minute {
		t.Fatalf("%d logins, next try in %v, want about an hour", s.logins.Load(), left)
	}
	a.flushOutbox(false)
	if s.logins.Load() != 1 {
		t.Fatal("tried to log in again at once")
	}
}

func TestQueuedMailOutlastsALongOutage(t *testing.T) {
	a := newTestApp(t)
	queueOne(a, 3*24*time.Hour)
	a.prune()
	if waiting(a) != 1 {
		t.Fatal("the alert of an outage that began 3 days ago was thrown away unsent")
	}
	queueOne(a, 8*24*time.Hour)
	a.prune()
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM events WHERE kind='undelivered'").Scan(&n)
	if waiting(a) != 1 || n != 1 {
		t.Fatalf("%d queued, %d events, want the 8 day old mail gone and mentioned", waiting(a), n)
	}
}

// The event says what happened, and reminders do not pile up behind an alert that cannot leave.
func TestEventSaysWhetherTheMailLeft(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "no-login")
	last := func() (m string) { a.db.QueryRow("SELECT msg FROM events ORDER BY id DESC LIMIT 1").Scan(&m); return }
	bad := Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}
	a.queueMail(kindAlert, bad, []string{"x"}, nil, 0)
	if m := last(); !strings.HasPrefix(m, "Alert email waiting to be sent") || waiting(a) != 1 {
		t.Fatalf("event %q, %d queued", m, waiting(a))
	}
	a.queueMail(kindReminder, bad, []string{"x"}, nil, 0)
	if waiting(a) != 1 {
		t.Fatalf("%d queued, want only the alert", waiting(a))
	}
	s.mode.Store("")
	a.queueMail(kindReminder, bad, []string{"x"}, nil, 0)
	if m := last(); !strings.HasPrefix(m, "Reminder email sent") || waiting(a) != 0 || s.mails.Load() != 2 {
		t.Fatalf("event %q, %d queued, %d delivered", m, waiting(a), s.mails.Load())
	}
}
