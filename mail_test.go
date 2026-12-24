package main

import (
	"bufio"
	"context"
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
// (accepts the connection, says nothing), "no-login" (535), "no-goodbye" (hangs up at QUIT), "no-tls"
// (refuses STARTTLS), "slow" (takes 400 ms to answer the mail) or "no-answer" (takes the mail, never says so)
// or "tls" (TLS from the first byte, like port 465).
// It refuses for good any mail with the word "poison" in it.
type fakeSMTP struct {
	mode          atomic.Value
	logins, mails atomic.Int32
	hungUp        chan struct{} // "no-tls": the client closed the connection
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
	s := &fakeSMTP{hungUp: make(chan struct{}, 1)}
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
	secure := mode == "tls"
	if secure {
		c = tls.Server(c, cfg)
	}
	r := bufio.NewReader(c)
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
		case cmd == "STARTTLS" && mode == "no-tls":
			say("454 TLS not available")
			io.Copy(io.Discard, r)
			s.hungUp <- struct{}{}
			return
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
			poison := false
			for line != ".\r\n" {
				if line, err = r.ReadString('\n'); err != nil {
					return
				}
				poison = poison || strings.Contains(line, "poison")
			}
			if poison {
				say("554 refused")
				continue
			}
			s.mails.Add(1)
			switch mode {
			case "slow":
				time.Sleep(400 * time.Millisecond)
			case "no-answer":
				io.Copy(io.Discard, r)
				return
			}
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
	go func() { a.flushOutbox(context.Background(), true); close(done) }()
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
		a.flushOutbox(context.Background(), true)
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
	a.flushOutbox(context.Background(), true)
	a.flushOutbox(context.Background(), true)
	if n := s.mails.Load(); n != 1 || waiting(a) != 1 {
		t.Fatalf("one mail was delivered %d times, %d still queued", n, waiting(a))
	}
	a.db.Exec("DROP TRIGGER stuck")
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if n := s.mails.Load(); n != 2 || waiting(a) != 0 {
		t.Fatalf("%d mails delivered, %d still queued, want 2 and 0", n, waiting(a))
	}
}

func TestMailOverImplicitTLS(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "tls")
	old := smtpsPort
	smtpsPort = a.cfg.SMTPPort
	defer func() { smtpsPort = old }()
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if s.mails.Load() != 1 || waiting(a) != 0 {
		t.Fatalf("%d sent, %d queued", s.mails.Load(), waiting(a))
	}
}

// A server may take its time to answer a mail it already has. Giving up early would send it again.
func TestSlowAnswerIsWaitedFor(t *testing.T) {
	old := smtpTimeout
	smtpTimeout = 250 * time.Millisecond
	defer func() { smtpTimeout = old }()
	a := newTestApp(t)
	s := startSMTP(t, a, "slow")
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if n := s.mails.Load(); n != 1 || waiting(a) != 0 {
		t.Fatalf("one mail was delivered %d times, %d still queued", n, waiting(a))
	}
}

// Without any answer the mail may have arrived, so it is not sent again for an hour, not even when a
// new mail comes in, which does go out.
func TestUnansweredMailWaitsAnHour(t *testing.T) {
	old := smtpAnswer
	smtpAnswer = 200 * time.Millisecond
	defer func() { smtpAnswer = old }()
	a := newTestApp(t)
	s := startSMTP(t, a, "no-answer")
	queueOne(a, 0)
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if left := time.Until(a.nextFlush); s.mails.Load() != 1 || waiting(a) != 2 || left < 50*time.Minute {
		t.Fatalf("%d sent, %d queued, next try in %v, want 1, 2 and about an hour", s.mails.Load(), waiting(a), left)
	}
	s.mode.Store("")
	a.flushOutbox(context.Background(), true)
	if s.mails.Load() != 2 || waiting(a) != 1 {
		t.Fatalf("%d sent, %d queued, want the second mail gone and the first one waiting", s.mails.Load(), waiting(a))
	}
}

// A mail the server refuses for good must not hold up the ones behind it, nor be offered every minute.
func TestRefusedMailDoesNotBlockTheQueue(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "")
	a.db.Exec("INSERT INTO outbox(created,subject,text,html) VALUES(?,?,?,?)", time.Now().Unix(), "s", "poison", "h")
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if s.mails.Load() != 1 || waiting(a) != 1 {
		t.Fatalf("%d sent, %d queued, want only the refused mail waiting", s.mails.Load(), waiting(a))
	}
	n := s.logins.Load()
	a.flushOutbox(context.Background(), true)
	if s.logins.Load() != n {
		t.Fatal("the refused mail was offered again at once")
	}
	a.queueMail(context.Background(), kindReminder, Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}, []string{"x"}, nil, 0)
	if s.mails.Load() != 2 || waiting(a) != 1 {
		t.Fatalf("%d sent, %d queued, want the reminder to pass the refused mail", s.mails.Load(), waiting(a))
	}
}

func TestFailedStartTLSHangsUp(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "no-tls")
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	select {
	case <-s.hungUp:
	case <-time.After(2 * time.Second):
		t.Fatal("the connection was left open")
	}
}

func TestRefusedLoginIsNotRetriedEveryMinute(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "no-login")
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if left := time.Until(a.nextFlush); s.logins.Load() != 1 || left < 50*time.Minute {
		t.Fatalf("%d logins, next try in %v, want about an hour", s.logins.Load(), left)
	}
	a.flushOutbox(context.Background(), false)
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
	a.queueMail(context.Background(), kindAlert, bad, []string{"x"}, nil, 0)
	if m := last(); !strings.HasPrefix(m, "Alert email waiting to be sent") || waiting(a) != 1 {
		t.Fatalf("event %q, %d queued", m, waiting(a))
	}
	a.queueMail(context.Background(), kindReminder, bad, []string{"x"}, nil, 0)
	if waiting(a) != 1 {
		t.Fatalf("%d queued, want only the alert", waiting(a))
	}
	s.mode.Store("")
	a.queueMail(context.Background(), kindReminder, bad, []string{"x"}, nil, 0)
	if m := last(); !strings.HasPrefix(m, "Reminder email sent") || waiting(a) != 0 || s.mails.Load() != 2 {
		t.Fatalf("event %q, %d queued, %d delivered", m, waiting(a), s.mails.Load())
	}
}

// A mail that did arrive, but whose row could not be deleted at the time, is not reported as undelivered.
func TestDeliveredMailIsNotCountedAsUndelivered(t *testing.T) {
	a := newTestApp(t)
	startSMTP(t, a, "")
	queueOne(a, 8*24*time.Hour)
	a.db.Exec("CREATE TRIGGER stuck BEFORE DELETE ON outbox BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	a.flushOutbox(context.Background(), true)
	a.db.Exec("DROP TRIGGER stuck")
	a.prune()
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM events WHERE kind='undelivered'").Scan(&n)
	if waiting(a) != 0 || n != 0 {
		t.Fatalf("%d queued, %d undelivered events, want none", waiting(a), n)
	}
}

// Stopping the monitor does not wait for a mail server, whatever the server is doing.
func TestStoppingDoesNotWaitForTheMailServer(t *testing.T) {
	for _, mode := range []string{"silent", "no-answer"} {
		t.Run(mode, func(t *testing.T) {
			a := newTestApp(t)
			seed(a, 1) // the next speed test is half an hour away
			s := startSMTP(t, a, mode)
			queueOne(a, 0)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			done := make(chan struct{})
			go func() { a.run(ctx); close(done) }()
			time.Sleep(300 * time.Millisecond) // long enough to be waiting for the server
			stop()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("still running 2 s after the monitor was stopped")
			}
			if waiting(a) != 1 {
				t.Fatal("the mail must stay queued")
			}
			if n := s.mails.Load(); mode == "no-answer" && n != 1 {
				t.Fatalf("%d mails reached the server, want 1", n)
			}
		})
	}
}

// Once stopped, no new connection is made.
func TestStoppedMonitorSendsNothing(t *testing.T) {
	a := newTestApp(t)
	s := startSMTP(t, a, "")
	ctx, stop := context.WithCancel(context.Background())
	stop()
	a.queueMail(ctx, kindAlert, Test{TS: time.Now().Unix(), OK: 0, Err: "no route"}, []string{"x"}, nil, 0)
	if s.mails.Load() != 0 || waiting(a) != 1 {
		t.Fatalf("%d sent, %d queued, want the mail kept for the next start", s.mails.Load(), waiting(a))
	}
}

// The pause counts from the end of a try, or a slow failure would be followed by the next one at once.
func TestRetryPauseStartsAfterTheTry(t *testing.T) {
	old := smtpTimeout
	smtpTimeout = 500 * time.Millisecond
	defer func() { smtpTimeout = old }()
	a := newTestApp(t)
	startSMTP(t, a, "silent")
	queueOne(a, 0)
	a.flushOutbox(context.Background(), true)
	if left := time.Until(a.nextFlush); left < mailRetry-200*time.Millisecond {
		t.Fatalf("next try in %v, want %v", left, mailRetry)
	}
}
