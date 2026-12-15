package engine

import (
	"reflect"
	"testing"
)

func TestBillingDiagnosticRules(t *testing.T) {
	clean := billingDiagnosticFacts{SubscriptionCount: 1, TenantCount: 1, InvoiceCount: 1,
		InvoiceStatus: "unpaid", ReminderCount: 1, ReminderMatches: true}
	cases := []struct {
		name string
		edit func(*billingDiagnosticFacts)
		want []string
	}{
		{"clean", func(f *billingDiagnosticFacts) {}, []string{}},
		{"missing tenant", func(f *billingDiagnosticFacts) { f.TenantCount = 0 }, []string{issueMissingTenant}},
		{"unsuspended", func(f *billingDiagnosticFacts) { f.UnsuspendedCount = 1 }, []string{issueTenantNotSuspended}},
		{"missing renewal", func(f *billingDiagnosticFacts) { f.InvoiceCount = 0; f.ReminderCount = 0 }, []string{issueMissingRenewal}},
		{"duplicate renewal", func(f *billingDiagnosticFacts) { f.InvoiceCount = 2; f.ReminderCount = 0 }, []string{issueDuplicateRenewal}},
		{"unpaid without reminder", func(f *billingDiagnosticFacts) { f.ReminderCount = 0 }, []string{issueMissingReminder}},
		{"wrong reminder link", func(f *billingDiagnosticFacts) { f.ReminderMatches = false }, []string{issueReminderLink}},
		{"duplicate key", func(f *billingDiagnosticFacts) { f.ReminderCount = 2 }, []string{issueReminderLink}},
		{"void without reminder", func(f *billingDiagnosticFacts) { f.InvoiceStatus = "void"; f.ReminderCount = 0 }, []string{}},
		{"paid without reminder", func(f *billingDiagnosticFacts) { f.InvoiceStatus = "paid"; f.ReminderCount = 0 }, []string{issuePaidRenewalExpired}},
		{"ambiguous subscriptions", func(f *billingDiagnosticFacts) { f.SubscriptionCount = 2; f.TenantCount = 0; f.InvoiceCount = 0 }, []string{issueMultipleSubscriptions}},
		{"multiple findings", func(f *billingDiagnosticFacts) { f.UnsuspendedCount = 1; f.InvoiceCount = 0 }, []string{issueTenantNotSuspended, issueMissingRenewal, issueReminderLink}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := clean
			tc.edit(&f)
			if got := billingDiagnosticIssues(f); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBillingDiagnosticFilter(t *testing.T) {
	issues := []string{issueMissingTenant, issueMissingRenewal}
	if !matchesBillingDiagnosticIssue(issues, "") ||
		!matchesBillingDiagnosticIssue(issues, issueMissingTenant) ||
		matchesBillingDiagnosticIssue(issues, issueMissingReminder) ||
		matchesBillingDiagnosticIssue(nil, "") {
		t.Fatal("finding filter mismatch")
	}
	if !validBillingDiagnosticIssue("") || !validBillingDiagnosticIssue(issueReminderLink) ||
		validBillingDiagnosticIssue("unknown") {
		t.Fatal("invalid issue validation")
	}
}
