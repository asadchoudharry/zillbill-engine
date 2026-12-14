package engine

// Reminder email dispatch via Rektrs' own SMTP (owner order 2026-12-14):
// Google Workspace SMTP relay, sender no-reply@rektrs.com, passwordless
// and IP-restricted — the same setting the Operqon mailer uses. Templates
// follow the rektrs-mail design (dark header, cream wordmark, dark footer).
// A reminder is marked sent only after the relay accepts it; on any
// failure it stays queued and is retried on the next billing tick.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"strings"
	"time"
)

// Mailer sends one email. SMTPMailer is production; tests inject a fake.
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
		return fmt.Errorf("smtp close data: %w", err)
	}
	return c.Quit()
}

// reminderEmail renders one reminder in the rektrs-mail style.
func reminderEmail(kind, restaurant string, amountPaisa int64) (subject, html, text string) {
	amount := fmt.Sprintf("Rs %d", amountPaisa/100)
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
		`<p style="margin:0;font-size:16px;line-height:1.6;color:#334155">` + body + `</p></td></tr>` +
		`<tr><td style="background:#101820;padding:20px 32px;color:#cbd5e1;font-size:13px">Every Order. One System.<br>Rektrs (Private) Limited</td></tr>` +
		`</table></td></tr></table></body></html>`
	return subject, html, text
}

type queuedReminder struct {
	ID, AccountID, Kind, Email, Restaurant string
	AmountPaisa                            int64
}

// DispatchReminders sends every queued reminder through mailer. Sent only
// on relay acceptance; failures stay queued. Returns (sent, failed).
func (s *Store) DispatchReminders(mailer Mailer) (int, int) {
	if mailer == nil {
		return 0, 0
	}
	if s.pg != nil {
		return s.dispatchRemindersPG(mailer)
	}
	s.mu.Lock()
	var queue []queuedReminder
	for _, r := range s.Reminders {
		if r.Status != "queued" {
			continue
		}
		acc := s.Accounts[r.AccountID]
		if acc == nil {
			continue
		}
		var amount int64
		if inv := s.Invoices[r.InvoiceID]; inv != nil {
			amount = inv.AmountPaisa
		} else {
			for _, sub := range s.Subs {
				if sub.AccountID == r.AccountID {
					amount = sub.MonthlyPaisa
				}
			}
		}
		queue = append(queue, queuedReminder{r.ID, r.AccountID, r.Kind, acc.Email, acc.Restaurant, amount})
	}
	s.mu.Unlock()

	sent, failed := 0, 0
	for _, q := range queue {
		subject, html, text := reminderEmail(q.Kind, q.Restaurant, q.AmountPaisa)
		if err := mailer.Send(q.Email, subject, html, text); err != nil {
			failed++
			continue
		}
		s.mu.Lock()
		if r := s.Reminders[q.ID]; r != nil {
			r.Status = "sent"
		}
		_ = s.save()
		s.mu.Unlock()
		sent++
	}
	return sent, failed
}

func (s *Store) dispatchRemindersPG(mailer Mailer) (int, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rows, err := s.pg.Query(ctx, `
		SELECT r.id, r.account_id, r.kind, a.email, a.restaurant_name,
		       COALESCE(i.amount_paisa, sub.monthly_paisa, 0)
		FROM reminders r
		JOIN accounts a ON a.id = r.account_id
		LEFT JOIN invoices i ON i.id = r.invoice_id
		LEFT JOIN subscriptions sub ON sub.account_id = r.account_id
		WHERE r.status = 'queued'
		ORDER BY r.created_at
		LIMIT 100`)
	if err != nil {
		return 0, 1
	}
	var queue []queuedReminder
	for rows.Next() {
		var q queuedReminder
		if err := rows.Scan(&q.ID, &q.AccountID, &q.Kind, &q.Email, &q.Restaurant, &q.AmountPaisa); err == nil {
			queue = append(queue, q)
		}
	}
	rows.Close()

	sent, failed := 0, 0
	for _, q := range queue {
		subject, html, text := reminderEmail(q.Kind, q.Restaurant, q.AmountPaisa)
		if err := mailer.Send(q.Email, subject, html, text); err != nil {
			failed++
			continue
		}
		if _, err := s.pg.Exec(ctx, `UPDATE reminders SET status='sent' WHERE id=$1 AND status='queued'`, q.ID); err != nil {
			failed++
			continue
		}
		sent++
	}
	return sent, failed
}
