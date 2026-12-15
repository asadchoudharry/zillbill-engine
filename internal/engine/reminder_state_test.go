package engine

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

var errTestReminderRejected = errors.New("test relay rejection")

func TestReminderRetryState(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	r := Reminder{Status: "queued"}
	for attempt := 1; attempt <= reminderMaxAttempts; attempt++ {
		if !reminderDue(r, now) {
			t.Fatalf("attempt %d not due", attempt)
		}
		r = reminderClaimed(r, now, "")
		if r.AttemptCount != attempt || r.Status != "sending" || reminderDue(r, now) {
			t.Fatalf("claim %d: %+v", attempt, r)
		}
		r = reminderFinished(r, errTestReminderRejected, now)
		if attempt == reminderMaxAttempts {
			if r.Status != "failed" || r.NextAttemptAt != nil || reminderDue(r, now.AddDate(0, 1, 0)) {
				t.Fatalf("exhausted retry: %+v", r)
			}
			break
		}
		want := now.Add(time.Hour * time.Duration(1<<uint(attempt-1)))
		if r.Status != "queued" || r.NextAttemptAt == nil || !r.NextAttemptAt.Equal(want) ||
			reminderDue(r, want.Add(-time.Second)) {
			t.Fatalf("backoff %d: %+v", attempt, r)
		}
		now = want
	}
}

func TestReminderAmbiguousOutcome(t *testing.T) {
	now := time.Now().UTC()
	claim := reminderClaimed(Reminder{Status: "queued"}, now, "")
	result := reminderFinished(claim, fmt.Errorf("relay: %w", errReminderDeliveryUncertain), now)
	if result.Status != "uncertain" || result.NextAttemptAt != nil || reminderDue(result, now.AddDate(0, 1, 0)) {
		t.Fatalf("ambiguous send was made retryable: %+v", result)
	}
	if reminderInterrupted(claim, now.Add(reminderReviewAfter-time.Second)) ||
		!reminderInterrupted(claim, now.Add(reminderReviewAfter)) {
		t.Fatal("interruption cutoff mismatch")
	}
	interrupted := claim
	interrupted.Status, interrupted.LastOutcome = "uncertain", "interrupted"
	if !reminderCanFinish(interrupted, claim) || reminderCanFinish(result, claim) {
		t.Fatal("attempt completion guard mismatch")
	}
	accepted := reminderFinished(claim, nil, now)
	if accepted.Status != "sent" || accepted.SentAt == nil || !accepted.SentAt.Equal(now) {
		t.Fatalf("relay acceptance not recorded: %+v", accepted)
	}
}

func TestReminderEligibility(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	end := now.Add(12 * time.Hour)
	r := Reminder{AccountID: "a", Kind: "trial_ending", DedupeKey: "a|trial_ending|" + end.Format(time.RFC3339)}
	if got := reminderEligibility(r, "trial", &end, "", "", nil, now); got != "" {
		t.Fatal(got)
	}
	if got := reminderEligibility(r, "active", &end, "", "", nil, now); got != "period_not_due" {
		t.Fatal(got)
	}
	later := end.AddDate(0, 1, 0)
	if got := reminderEligibility(r, "trial", &later, "", "", nil, now); got != "period_changed" {
		t.Fatal(got)
	}
	if got := reminderEligibility(r, "trial", &end, "", "", nil, end); got != "period_not_due" {
		t.Fatal(got)
	}
	r.Kind, r.InvoiceID, r.DedupeKey = "renewal_invoice", "i", "a|renewal_invoice|"+end.Format(time.RFC3339)
	if got := reminderEligibility(r, "expired", &end, "unpaid", "renewal", &end, end); got != "" {
		t.Fatal(got)
	}
	for _, status := range []string{"paid", "void", ""} {
		if got := reminderEligibility(r, "expired", &end, status, "renewal", &end, end); got != "invoice_not_due" {
			t.Fatal(got)
		}
	}
	if got := reminderEligibility(r, "active", &end, "unpaid", "renewal", &end, end); got != "subscription_not_expired" {
		t.Fatal(got)
	}
	suppressed := reminderClaimed(r, now, "invoice_not_due")
	if suppressed.Status != "suppressed" || suppressed.AttemptCount != 0 || suppressed.LastAttemptAt != nil {
		t.Fatalf("suppression consumed a send attempt: %+v", suppressed)
	}
}
