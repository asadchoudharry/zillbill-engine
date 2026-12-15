package engine

import (
	"errors"
	"fmt"
	"time"
)

const (
	reminderMaxAttempts = 5
	reminderReviewAfter = 5 * time.Minute
	reminderBatchSize   = 100
)

var errReminderDeliveryUncertain = errors.New("relay acceptance uncertain")

// Billing status is assessed immediately before claiming work. This avoids
// dispatching an old trial or already-paid renewal after a relay outage.
func reminderEligibility(r Reminder, subStatus string, periodEnd *time.Time, invoiceStatus, invoiceKind string, invoiceEnd *time.Time, now time.Time) string {
	if periodEnd == nil {
		return "subscription_missing"
	}
	key := fmt.Sprintf("%s|%s|%s", r.AccountID, r.Kind, periodEnd.UTC().Format(time.RFC3339))
	if r.DedupeKey != key {
		return "period_changed"
	}
	switch r.Kind {
	case "trial_ending", "period_ending":
		expected := "trial"
		if r.Kind == "period_ending" {
			expected = "active"
		}
		if subStatus != expected || !now.Before(*periodEnd) || periodEnd.Sub(now) > 24*time.Hour {
			return "period_not_due"
		}
	case "renewal_invoice":
		if r.InvoiceID == "" || invoiceKind != "renewal" || invoiceEnd == nil ||
			!invoiceEnd.Equal(*periodEnd) || invoiceStatus != "unpaid" {
			return "invoice_not_due"
		}
		if subStatus != "expired" || now.Before(*periodEnd) {
			return "subscription_not_expired"
		}
	default:
		return "unknown_kind"
	}
	return ""
}

func reminderRetryAt(now time.Time, attempts int) *time.Time {
	if attempts < 1 || attempts >= reminderMaxAttempts {
		return nil
	}
	next := now.UTC().Add(time.Hour * time.Duration(1<<uint(attempts-1)))
	return &next
}

// No raw relay response is persisted or exposed. An ambiguous DATA
// acknowledgement or interrupted worker is never automatically replayed.
func reminderFinished(r Reminder, sendErr error, now time.Time) Reminder {
	r.NextAttemptAt = nil
	r.SentAt = nil
	if sendErr == nil {
		t := now.UTC()
		r.Status, r.LastOutcome, r.SentAt = "sent", "relay_accepted", &t
	} else if errors.Is(sendErr, errReminderDeliveryUncertain) {
		r.Status, r.LastOutcome = "uncertain", "acceptance_unknown"
	} else if r.AttemptCount >= reminderMaxAttempts {
		r.Status, r.LastOutcome = "failed", "retry_limit"
	} else {
		r.Status, r.LastOutcome = "queued", "relay_rejected"
		r.NextAttemptAt = reminderRetryAt(now, r.AttemptCount)
	}
	return r
}

func reminderClaimed(r Reminder, now time.Time, suppression string) Reminder {
	r.NextAttemptAt = nil
	if suppression != "" {
		r.Status, r.LastOutcome = "suppressed", suppression
		return r
	}
	t := now.UTC()
	r.Status, r.LastOutcome = "sending", "dispatching"
	r.AttemptCount++
	r.LastAttemptAt = &t
	return r
}

func reminderInterrupted(r Reminder, now time.Time) bool {
	return r.Status == "sending" && (r.LastAttemptAt == nil || !r.LastAttemptAt.After(now.Add(-reminderReviewAfter)))
}

func reminderDue(r Reminder, now time.Time) bool {
	return r.Status == "queued" && (r.NextAttemptAt == nil || !r.NextAttemptAt.After(now))
}

func reminderCanFinish(current, claimed Reminder) bool {
	// A slow worker may obtain a definitive response after it was flagged
	// interrupted. It still owns the same attempt and no new send was started.
	return current.AttemptCount == claimed.AttemptCount &&
		(current.Status == "sending" || (current.Status == "uncertain" && current.LastOutcome == "interrupted"))
}
