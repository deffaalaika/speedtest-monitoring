package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

type mailKind string

const (
	kindAlert    mailKind = "alert"
	kindReminder mailKind = "reminder"
	kindRecovery mailKind = "recovery"
	kindTest     mailKind = "test"
)

var mailTitles = map[mailKind]string{
	kindAlert:    "Internet anomaly",
	kindReminder: "Internet still anomalous",
	kindRecovery: "Internet back to normal",
	kindTest:     "Alert email test",
}

var mailColors = map[mailKind]string{
	kindAlert: "#d64545", kindReminder: "#d98a1c", kindRecovery: "#2f9e63", kindTest: "#4a6fd6",
}

func fmtT(ts int64) string { return time.Unix(ts, 0).Format("02 Jan 15:04") }

func fmtDur(d time.Duration) string {
	m := int(d.Minutes())
	if h := m / 60; h > 0 {
		return fmt.Sprintf("%d h %d min", h, m%60)
	}
	return fmt.Sprintf("%d min", max(m, 1))
}

func val(p *float64, unit string) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f %s", *p, unit)
}

// dashURL is the dashboard's address for emails, and a note about where it opens. Mail is read on other
// devices, where localhost is the reader's own device, so DASHBOARD_URL can name the address that works there.
func (a *App) dashURL() (url, note string) {
	if a.cfg.DashboardURL != "" {
		return a.cfg.DashboardURL, ""
	}
	return fmt.Sprintf("http://localhost:%d", a.cfg.Port), " (only on the machine that runs the monitor)"
}

// buildMail renders the plain-text and HTML bodies for an alert, reminder or recovery mail.
func (a *App) buildMail(kind mailKind, t Test, reasons []string, base *Baseline, since int64) (subject, text, body string) {
	head := "test failed / connection down"
	if t.OK == 1 && t.Down != nil && t.Up != nil && t.Ping != nil {
		head = fmt.Sprintf("↓ %.0f / ↑ %.0f Mbps, ping %.0f ms", *t.Down, *t.Up, *t.Ping)
	}
	title := mailTitles[kind]
	color := mailColors[kind]
	subject = fmt.Sprintf("[Speedtest] %s: %s", title, head)

	var bd, bu, bp *float64
	if base != nil {
		bd, bu, bp = &base.Down, &base.Up, &base.Ping
	}
	type cmp struct{ label, now, norm string }
	rows := []cmp{
		{"Download", val(t.Down, "Mbps"), val(bd, "Mbps")},
		{"Upload", val(t.Up, "Mbps"), val(bu, "Mbps")},
		{"Ping", val(t.Ping, "ms"), val(bp, "ms")},
	}
	recent := a.recentTests(10)
	var sinceLine, confirmLine string
	if kind == kindRecovery && since > 0 {
		sinceLine = fmt.Sprintf("Issue started %s (%s ago).", fmtT(since), fmtDur(time.Since(time.Unix(since, 0))))
	}
	if kind == kindAlert || kind == kindReminder {
		confirmLine = fmt.Sprintf("Confirmed by 2 consecutive tests (%d s apart), not a brief blip.", int(a.cfg.RetestDelay.Seconds()))
	}

	// ---- plain text
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%s\n\n", strings.ToUpper(title), head)
	if len(reasons) > 0 {
		b.WriteString("Problem:\n")
		for _, r := range reasons {
			b.WriteString("- " + r + "\n")
		}
		b.WriteString("\n")
	}
	for _, l := range []string{sinceLine, confirmLine} {
		if l != "" {
			b.WriteString(l + "\n\n")
		}
	}
	fmt.Fprintf(&b, "%-10s %-14s %-14s\n", "", "Now", "Normal (median)")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-10s %-14s %-14s\n", r.label, r.now, r.norm)
	}
	fmt.Fprintf(&b, "Plan: %.0f Mbps\n", a.cfg.Plan)
	if t.Server != "" {
		fmt.Fprintf(&b, "Server: %s | ISP: %s\n", t.Server, t.ISP)
	}
	b.WriteString("\nLast 10 tests:\n")
	for _, r := range recent {
		if r.OK == 1 && r.Down != nil {
			fmt.Fprintf(&b, "%s  ↓%6.0f  ↑%6.0f  %4.0f ms %s\n", fmtT(r.TS), *r.Down, *r.Up, *r.Ping, r.Flag)
		} else {
			fmt.Fprintf(&b, "%s  FAILED (%s)\n", fmtT(r.TS), r.Err)
		}
	}
	dash, note := a.dashURL()
	fmt.Fprintf(&b, "\nDashboard: %s%s\n", dash, note)
	text = b.String()

	// ---- HTML
	e := html.EscapeString
	const td = "padding:6px 10px;border-bottom:1px solid #e7e9ee;"
	var h strings.Builder
	fmt.Fprintf(&h, `<div style="font-family:-apple-system,Segoe UI,Helvetica,Arial,sans-serif;max-width:560px;margin:0 auto;color:#1c2128">`+
		`<div style="border-left:5px solid %s;padding:6px 14px;margin-bottom:14px">`+
		`<div style="font-size:12px;letter-spacing:.08em;color:%s;font-weight:700">%s</div>`+
		`<div style="font-size:22px;font-weight:600;margin-top:2px">%s</div></div>`, color, color, e(strings.ToUpper(title)), e(head))
	if len(reasons) > 0 {
		h.WriteString(`<ul style="padding-left:20px;margin:0 0 12px">`)
		for _, r := range reasons {
			h.WriteString("<li>" + e(r) + "</li>")
		}
		h.WriteString("</ul>")
	}
	if sinceLine != "" {
		h.WriteString("<p>" + e(sinceLine) + "</p>")
	}
	if confirmLine != "" {
		h.WriteString(`<p style="color:#6b7280;font-size:13px">` + e(confirmLine) + "</p>")
	}
	fmt.Fprintf(&h, `<table style="border-collapse:collapse;width:100%%;font-size:14px;margin-bottom:6px">`+
		`<tr style="color:#6b7280;text-align:left"><th style="%s"></th><th style="%s">Now</th><th style="%s">Normal (median)</th></tr>`, td, td, td)
	for _, r := range rows {
		fmt.Fprintf(&h, `<tr><td style="%s">%s</td><td style="%sfont-weight:600">%s</td><td style="%scolor:#6b7280">%s</td></tr>`,
			td, r.label, td, e(r.now), td, e(r.norm))
	}
	meta := fmt.Sprintf("Plan %.0f Mbps", a.cfg.Plan)
	if t.Server != "" {
		meta += " · " + t.Server
	}
	if t.ISP != "" {
		meta += " · " + t.ISP
	}
	fmt.Fprintf(&h, `</table><div style="font-size:13px;color:#6b7280;margin-bottom:16px">%s</div>`, e(meta))
	fmt.Fprintf(&h, `<div style="font-weight:600;margin-bottom:4px">Last 10 tests (Mbps)</div>`+
		`<table style="border-collapse:collapse;width:100%%;font-size:13px"><tr style="color:#6b7280;text-align:left">`+
		`<th style="%s">Time</th><th style="%s">Down</th><th style="%s">Up</th><th style="%s">Ping</th></tr>`, td, td, td, td)
	for _, r := range recent {
		if r.OK == 1 && r.Down != nil {
			st := ""
			if r.Flag == "anomaly" {
				st = "color:#d64545;font-weight:600;"
			}
			fmt.Fprintf(&h, `<tr style="%s"><td style="%s">%s</td><td style="%s">%.0f</td><td style="%s">%.0f</td><td style="%s">%.0f ms</td></tr>`,
				st, td, fmtT(r.TS), td, *r.Down, td, *r.Up, td, *r.Ping)
		} else {
			fmt.Fprintf(&h, `<tr style="color:#d64545;font-weight:600"><td style="%s">%s</td><td style="%s" colspan="3">failed: %s</td></tr>`,
				td, fmtT(r.TS), td, e(r.Err))
		}
	}
	fmt.Fprintf(&h, `</table><p style="margin-top:16px"><a href="%s" style="color:#4a6fd6">Open dashboard</a>%s</p></div>`, e(dash), e(note))
	return subject, text, h.String()
}

// The scheduler sends the mail itself, so a server that goes silent must not stop the monitor.
// smtpTimeout bounds the SMTP conversation up to the mail itself. smtpAnswer bounds the wait for the
// answer to that mail: longer, because a slow server may already have it, and giving up means sending it again.
var (
	smtpTimeout = 60 * time.Second
	smtpAnswer  = 3 * time.Minute
)

var (
	errMailRefused = errors.New("the server refused this mail")               // the next one may be fine
	errNoAnswer    = errors.New("no answer to the mail, it may have arrived") // sending it again may duplicate it
)

// refusal marks a permanent no (5xx) as being about this one mail.
func refusal(err error) error {
	if permanent(err) {
		return fmt.Errorf("%w: %w", errMailRefused, err)
	}
	return err
}

// permanent tells whether err is the server's own answer, and a final one.
func permanent(err error) bool {
	var said *textproto.Error
	return errors.As(err, &said) && said.Code >= 500
}

var smtpsPort = 465 // TLS from the first byte; other ports start plain and switch with STARTTLS. A var for the tests

var smtpRoots *x509.CertPool // nil = the system's; tests trust their own server

func newMsgID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return fmt.Sprintf("<%s@speedtest-monitoring>", hex.EncodeToString(b))
}

// threadFor decides subject and Message-ID headers so that every alert, reminder and recovery
// mail sent on the same calendar day lands in one conversation in Gmail and other clients.
// All mails of a day share one subject, and replies point at the day's first mail via References.
// A new day starts a new thread.
func (a *App) threadFor(kind mailKind, defSubject string) (subject, msgID, root string) {
	msgID = newMsgID()
	if kind == kindTest {
		return defSubject, msgID, ""
	}
	now := time.Now()
	day := now.Format("2006-01-02")
	if root, subject = a.kvGet("mail_thread", ""), a.kvGet("mail_subject", ""); root != "" && subject != "" && a.kvGet("mail_day", "") == day {
		return subject, msgID, root
	}
	subject = "[Speedtest] Internet alerts · " + now.Format("Mon 02 Jan")
	a.kvSet("mail_thread", msgID)
	a.kvSet("mail_subject", subject)
	a.kvSet("mail_day", day)
	return subject, msgID, msgID
}

// sendMail delivers one multipart/alternative message over SMTP (implicit TLS on 465, STARTTLS otherwise).
// root is the Message-ID of the first mail of the conversation ("" or equal to msgID for the first mail).
func (a *App) sendMail(ctx context.Context, subject, text, body, msgID, root string) error {
	c := a.cfg
	if c.SMTPUser == "" || c.SMTPPass == "" {
		return errors.New("SMTP_USER / SMTP_PASS not set in .env")
	}
	from := mail.Address{Name: "Speedtest Monitoring", Address: c.SMTPUser}
	to := mail.Address{Address: c.AlertTo}

	var msg bytes.Buffer
	if msgID == "" {
		msgID = newMsgID()
	}
	mw := multipart.NewWriter(&msg)
	hdr := func(k, v string) { fmt.Fprintf(&msg, "%s: %s\r\n", k, v) }
	hdr("From", from.String())
	hdr("To", to.String())
	hdr("Subject", mime.QEncoding.Encode("utf-8", subject))
	hdr("Date", time.Now().Format(time.RFC1123Z))
	hdr("Message-ID", msgID)
	if root != "" && root != msgID {
		hdr("In-Reply-To", root)
		hdr("References", root)
	}
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "multipart/alternative; boundary="+mw.Boundary())
	msg.WriteString("\r\n")
	for _, p := range []struct{ typ, content string }{{"text/plain", text}, {"text/html", body}} {
		ph := textproto.MIMEHeader{}
		ph.Set("Content-Type", p.typ+"; charset=utf-8")
		ph.Set("Content-Transfer-Encoding", "quoted-printable")
		w, err := mw.CreatePart(ph)
		if err != nil {
			return err
		}
		qp := quotedprintable.NewWriter(w)
		qp.Write([]byte(p.content))
		qp.Close()
	}
	mw.Close()

	addr := net.JoinHostPort(c.SMTPHost, strconv.Itoa(c.SMTPPort))
	d := &net.Dialer{Timeout: 30 * time.Second}
	tlsCfg := &tls.Config{ServerName: c.SMTPHost, RootCAs: smtpRoots}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { raw.Close() })() // stopping the monitor ends the conversation at once
	conn := raw
	if c.SMTPPort == smtpsPort {
		conn = tls.Client(raw, tlsCfg) // the handshake happens at the first read, within the deadline
	}
	conn.SetDeadline(time.Now().Add(smtpTimeout))
	client, err := smtp.NewClient(conn, c.SMTPHost) // closes conn when it fails
	if err != nil {
		return err
	}
	defer client.Close()
	if c.SMTPPort != smtpsPort {
		if err := client.StartTLS(tlsCfg); err != nil {
			return err
		}
	}
	if err := client.Auth(smtp.PlainAuth("", c.SMTPUser, c.SMTPPass, c.SMTPHost)); err != nil {
		return err
	}
	if err := client.Mail(from.Address); err != nil {
		return err
	}
	if err := client.Rcpt(to.Address); err != nil {
		return refusal(err)
	}
	w, err := client.Data()
	if err != nil {
		return refusal(err)
	}
	if _, err = w.Write(msg.Bytes()); err != nil {
		return err
	}
	conn.SetDeadline(time.Now().Add(smtpAnswer))
	if err = w.Close(); err != nil {
		var said *textproto.Error
		if !errors.As(err, &said) {
			return fmt.Errorf("%w: %w", errNoAnswer, err)
		}
		return refusal(err)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	client.Quit() // the server accepted the mail at the end of DATA; a failed goodbye must not send it again
	return nil
}

// queueMail stores the mail in the outbox first so it survives an offline moment, then tries to send.
func (a *App) queueMail(ctx context.Context, kind mailKind, t Test, reasons []string, base *Baseline, since int64) {
	if kind == kindReminder {
		if !a.flushOutbox(ctx, true) {
			return // an earlier mail about this has not even left yet; a pile of reminders behind it helps nobody
		}
	}
	subject, text, body := a.buildMail(kind, t, reasons, base, since)
	subject, msgID, root := a.threadFor(kind, subject)
	res, err := a.db.Exec("INSERT INTO outbox(created,subject,text,html,msg_id,thread_id) VALUES(?,?,?,?,?,?)",
		time.Now().Unix(), subject, text, body, msgID, root)
	if err != nil {
		a.log.Error("queue mail", "err", err)
		return
	}
	id, _ := res.LastInsertId()
	a.flushOutbox(ctx, true)
	label := strings.ToUpper(string(kind[:1])) + string(kind[1:])
	outcome := " email sent"
	if a.outboxHas(id) && !a.delivered[id] {
		outcome = " email waiting to be sent"
	}
	detail := ": test failed / connection down"
	if t.OK == 1 && t.Down != nil {
		detail = fmt.Sprintf(": down %.0f / up %.0f Mbps, ping %.0f ms", *t.Down, *t.Up, *t.Ping)
	}
	a.addEvent(string(kind), label+outcome+detail)
}

// outboxHas tells whether this mail is still waiting.
func (a *App) outboxHas(id int64) bool {
	var n int
	a.db.QueryRow("SELECT COUNT(*) FROM outbox WHERE id=?", id).Scan(&n)
	return n > 0
}

const (
	mailRetry   = time.Minute // after a network error: the connection may be back any moment
	mailRefused = time.Hour   // after the server said no (wrong password, unknown address), or took a mail without an answer: asking every minute gets the account blocked, or fills the mailbox
)

// flushOutbox retries queued mail; unless forced it waits mailRetry, or mailRefused, after the last try.
// A mail that was itself refused or left unanswered is on hold for mailRefused, forced or not.
// It returns false when mail cannot leave now: it is too early to try, the connection or the login failed,
// or the monitor is stopping.
func (a *App) flushOutbox(ctx context.Context, force bool) bool {
	if ctx.Err() != nil || !force && time.Now().Before(a.nextFlush) {
		return false
	}
	pause := mailRetry
	defer func() { a.nextFlush = time.Now().Add(pause) }() // counted from the end: a try can take minutes
	rows, err := a.db.Query("SELECT id,subject,text,html,COALESCE(msg_id,''),COALESCE(thread_id,'') FROM outbox ORDER BY id")
	if err != nil {
		return false
	}
	type item struct {
		id                            int64
		subject, text, htm, msg, root string
	}
	var queue []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.id, &it.subject, &it.text, &it.htm, &it.msg, &it.root) == nil {
			queue = append(queue, it)
		}
	}
	rows.Close()
	for _, it := range queue {
		if a.delivered[it.id] {
			a.unqueue(it.id)
			continue
		}
		if time.Now().Before(a.hold[it.id]) {
			continue
		}
		if err := a.sendMail(ctx, it.subject, it.text, it.htm, it.msg, it.root); err != nil {
			if ctx.Err() != nil {
				return false
			}
			a.log.Warn("sending mail failed, will retry", "err", err)
			refused := errors.Is(err, errMailRefused)
			if refused || errors.Is(err, errNoAnswer) {
				if a.hold == nil {
					a.hold = map[int64]time.Time{}
				}
				a.hold[it.id] = time.Now().Add(mailRefused)
			}
			if refused {
				continue
			}
			if permanent(err) || errors.Is(err, errNoAnswer) { // no use, or too slow, for the others as well
				pause = mailRefused
			}
			return false
		}
		a.unqueue(it.id)
		a.log.Info("mail sent", "subject", it.subject)
	}
	return true
}

// unqueue takes a delivered mail out of the outbox. If that fails (a full disk), the mail is remembered
// so that it is not sent again.
func (a *App) unqueue(id int64) {
	delete(a.hold, id)
	if _, err := a.db.Exec("DELETE FROM outbox WHERE id=?", id); err != nil {
		a.log.Error("remove sent mail from the outbox", "err", err)
		if a.delivered == nil {
			a.delivered = map[int64]bool{}
		}
		a.delivered[id] = true
		return
	}
	delete(a.delivered, id)
}
