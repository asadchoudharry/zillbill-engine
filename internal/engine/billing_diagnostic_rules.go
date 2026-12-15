package engine

// The report identifies review candidates, not confirmed financial errors.
// Multiple subscription rows make account-level entitlement ambiguous.
type billingDiagnosticFacts struct {
	SubscriptionCount int
	TenantCount       int
	UnsuspendedCount  int
	InvoiceCount      int
	InvoiceStatus     string
	ReminderCount     int
	ReminderMatches   bool
}

const (
	issueMultipleSubscriptions = "multiple_subscriptions"
	issueMissingTenant          = "missing_tenant"
	issueTenantNotSuspended     = "tenant_not_suspended"
	issueMissingRenewal         = "missing_renewal_invoice"
	issueDuplicateRenewal       = "duplicate_renewal_invoice"
	issueMissingReminder        = "missing_renewal_reminder"
	issueReminderLink           = "incorrect_reminder_link"
	issuePaidRenewalExpired     = "paid_renewal_on_expired_subscription"
)

func validBillingDiagnosticIssue(issue string) bool {
	switch issue {
	case "", issueMultipleSubscriptions, issueMissingTenant, issueTenantNotSuspended,
		issueMissingRenewal, issueDuplicateRenewal, issueMissingReminder,
		issueReminderLink, issuePaidRenewalExpired:
		return true
	default:
		return false
	}
}

func billingDiagnosticIssues(f billingDiagnosticFacts) []string {
	issues := []string{}
	if f.SubscriptionCount != 1 {
		return append(issues, issueMultipleSubscriptions)
	}
	if f.TenantCount == 0 {
		issues = append(issues, issueMissingTenant)
	} else if f.UnsuspendedCount > 0 {
		issues = append(issues, issueTenantNotSuspended)
	}
	switch {
	case f.InvoiceCount == 0:
		issues = append(issues, issueMissingRenewal)
	case f.InvoiceCount > 1:
		issues = append(issues, issueDuplicateRenewal)
	case f.InvoiceStatus == "unpaid" && f.ReminderCount == 0:
		issues = append(issues, issueMissingReminder)
	case f.InvoiceStatus == "paid":
		issues = append(issues, issuePaidRenewalExpired)
	}
	if f.ReminderCount > 0 && (f.ReminderCount != 1 || f.InvoiceCount != 1 || !f.ReminderMatches) {
		issues = append(issues, issueReminderLink)
	}
	return issues
}

func matchesBillingDiagnosticIssue(issues []string, filter string) bool {
	if filter == "" {
		return len(issues) > 0
	}
	for _, issue := range issues {
		if issue == filter {
			return true
		}
	}
	return false
}
