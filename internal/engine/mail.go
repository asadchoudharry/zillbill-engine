package engine

// Reminder email dispatch via Rektrs' own SMTP (owner order 2026-12-14):
// Google Workspace SMTP relay, sender no-reply@rektrs.com, passwordless
// and IP-restricted — the same setting the Operqon mailer uses. Templates
// follow the rektrs-mail design (dark header, cream wordmark, dark footer).
// A reminder is marked sent only after the relay accepts it. Definite
// failures may be retried; ambiguous acceptance is held for review.

import (
	"errors"
	htmlstd "html"
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"strings"
	"time"
)

// Mailer sends one email. A nil error means relay acceptance, not inbox
// delivery. Definite rejection returns an error; ambiguous acceptance must
// wrap errReminderDeliveryUncertain so billing does not resend it blindly.
type Mailer interface {
	Send(to, subject, htmlBody, textBody string) error
}

type SMTPConfig struct {
	Host     string
	Port     string
	From     string // bare address, e.g. no-reply@rektrs.com
	FromName string // display name, e.g. Rektrs
}

// SMTPConfigFromEnv reads ZILLBILL_SMTP_*; empty Host disables dispatch.
func SMTPConfigFromEnv() SMTPConfig {
	return SMTPConfig{
		Host:     os.Getenv("ZILLBILL_SMTP_HOST"),
		Port:     envOr("ZILLBILL_SMTP_PORT", "587"),
		From:     envOr("ZILLBILL_SMTP_FROM", "no-reply@rektrs.com"),
		FromName: envOr("ZILLBILL_SMTP_FROM_NAME", "Rektrs"),
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type SMTPMailer struct{ Cfg SMTPConfig }

func (m SMTPMailer) Send(to, subject, htmlBody, textBody string) error {
	addr := net.JoinHostPort(m.Cfg.Host, m.Cfg.Port)
	// Force IPv4: the relay allowlist registers the server IPv4, and the
	// Operqon mailer does the same (OPERQON_MAIL_SMTP_IPV4_ONLY).
	d := net.Dialer{Timeout: 30 * time.Second}
	conn, err := d.Dial("tcp4", addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, m.Cfg.Host)
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer c.Close()
	if err := c.StartTLS(&tls.Config{ServerName: m.Cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
		return fmt.Errorf("smtp starttls: %w", err)
	}
	// Passwordless relay: no AUTH, the source IP is the credential.
	if err := c.Mail(m.Cfg.From); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	boundary := "zillbill-" + newID()
	msg := strings.Join([]string{
		"From: " + m.Cfg.FromName + " <" + m.Cfg.From + ">",
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="` + boundary + `"`,
		"",
		"--" + boundary,
		"Content-Type: text/plain; charset=utf-8",
		"",
		textBody,
		"--" + boundary,
		"Content-Type: text/html; charset=utf-8",
		"",
		htmlBody,
		"--" + boundary + "--",
		"",
	}, "\r\n")
	if _, err := w.Write([]byte(msg)); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		// DATA completion may have reached the relay before the connection
		// dropped. Only a definite negative SMTP response is safe to retry.
		var reply *textproto.Error
		if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
			return fmt.Errorf("smtp close data: %w", err)
		}
		return fmt.Errorf("%w: smtp acknowledgement unavailable", errReminderDeliveryUncertain)
	}
	// The relay already accepted DATA. A failed QUIT does not undo acceptance.
	_ = c.Quit()
	return nil
}

// reminderEmail renders one reminder in the rektrs-mail style.
func reminderEmail(kind, restaurant string, amountPaisa int64) (subject, html, text string) {
	amount := fmt.Sprintf("Rs %d", amountPaisa/100)
	if amountPaisa%100 != 0 {
		amount = strings.Replace(statementAmount(amountPaisa), "PKR ", "Rs ", 1)
	}
	var headline, body string
	switch kind {
	case "trial_ending":
		subject = "Your Zill Bill trial ends soon"
		headline = "Your trial ends soon"
		body = "Your 3-day free trial for " + restaurant + " is about to end. Pay your invoice of " + amount + " to keep your restaurant running without interruption."
	case "period_ending":
		subject = "Your Zill Bill subscription renews soon"
		headline = "Renewal coming up"
		body = "Your Zill Bill subscription for " + restaurant + " renews soon. The renewal amount is " + amount + "."
	default: // renewal_invoice
		subject = "Your Zill Bill renewal invoice is ready"
		headline = "Renewal invoice ready"
		body = "A renewal invoice of " + amount + " is ready for " + restaurant + ". Please pay it to reactivate your subscription."
	}
	text = headline + "\n\n" + body + "\n\nEvery Order. One System.\nRektrs (Private) Limited"
	html = `<!doctype html><html><body style="margin:0;background:#f7f8f3;font-family:Arial,Helvetica,sans-serif">` +
		`<table role="presentation" width="100%" cellpadding="0" cellspacing="0"><tr><td align="center">` +
		`<table role="presentation" width="600" cellpadding="0" cellspacing="0" style="max-width:600px;width:100%">` +
		`<tr><td style="background:#101820;padding:24px 32px;color:#f7f8f3;font-size:22px;font-weight:bold">Rektrs</td></tr>` +
		`<tr><td style="background:#ffffff;padding:32px;color:#101820">` +
		`<h1 style="margin:0 0 16px;font-size:24px">` + headline + `</h1>` +
		`<p style="margin:0;font-size:16px;line-height:1.6;color:#334155">` + htmlstd.EscapeString(body) + `</p></td></tr>` +
		`<tr><td style="background:#101820;padding:20px 32px;color:#cbd5e1;font-size:13px">Every Order. One System.<br>Rektrs (Private) Limited</td></tr>` +
		`</table></td></tr></table></body></html>`
	return subject, html, text
}

