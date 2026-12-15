package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAdminKPIJSONSnapshot(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s.Subs["old"] = &Subscription{ID: "old", AccountID: "a", Status: "expired", CurrentPeriodEnd: now}
	s.Subs["a"] = &Subscription{ID: "a", AccountID: "a", Status: "expired", CurrentPeriodEnd: now.Add(time.Hour)}
	s.Subs["z"] = &Subscription{ID: "z", AccountID: "a", Status: "trial", MonthlyPaisa: 1200000, CurrentPeriodEnd: now.Add(time.Hour)}
	s.Subs["b"] = &Subscription{ID: "b", AccountID: "b", Status: "active", MonthlyPaisa: 600000}
	s.Subs["c"] = &Subscription{ID: "c", AccountID: "c", Status: "expired"}
	s.Subs["orphan"] = &Subscription{ID: "orphan", AccountID: "no-tenant", Status: "active", MonthlyPaisa: 999999}
	s.Tenants["a1"] = &Tenant{AccountID: "a", Status: "provisioned"}
	s.Tenants["a2"] = &Tenant{AccountID: "a", Status: "suspended"}
	s.Tenants["b"] = &Tenant{AccountID: "b", Status: "provisioned"}
	s.Tenants["c"] = &Tenant{AccountID: "c", Status: "suspended"}
	s.Tenants["d"] = &Tenant{AccountID: "no-subscription", Status: "provisioned"}
	s.Invoices["u1"] = &Invoice{Status: "unpaid", AmountPaisa: 1200000}
	s.Invoices["u2"] = &Invoice{Status: "unpaid", AmountPaisa: 600000}
	s.Invoices["p"] = &Invoice{Status: "paid", AmountPaisa: 345678}
	s.Invoices["v"] = &Invoice{Status: "void", AmountPaisa: 999999}
	for i := 0; i < 725; i++ {
		status := "new"
		if i >= 620 {
			status = "closed"
		}
		s.DemoRequests[fmt.Sprint(i)] = &DemoRequest{Status: status, CreatedAt: now.Add(time.Duration(i) * time.Second)}
	}
	want := AdminKPIs{TenantsTotal: 5, Trial: 2, Active: 1, Expired: 1, Suspended: 2,
		ExpectedMonthlyPaisa: 3000000, UnpaidInvoices: 2, UnpaidPaisa: 1800000,
		PaidPaisa: 345678, DemoRequestsPending: 620, DemoRequestsTotal: 725}
	for i := 0; i < 10; i++ {
		got, err := s.AdminStats(context.Background())
		if err != nil || got != want {
			t.Fatalf("snapshot %d: got %+v, want %+v, err %v", i, got, want, err)
		}
	}
}

func TestAdminKPIJSONUnavailable(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := s.AdminStats(ctx); !errors.Is(err, context.Canceled) || got != (AdminKPIs{}) {
		t.Fatalf("canceled read: %+v %v", got, err)
	}
	s.Invoices["nil"] = nil
	if got, err := s.AdminStats(context.Background()); !errors.Is(err, errAdminKPIInvalid) || got != (AdminKPIs{}) {
		t.Fatalf("invalid record: %+v %v", got, err)
	}
	delete(s.Invoices, "nil")
	s.Invoices["a"] = &Invoice{Status: "paid", AmountPaisa: 1 << 53}
	if got, err := s.AdminStats(context.Background()); !errors.Is(err, errAdminKPIInvalid) || got != (AdminKPIs{}) {
		t.Fatalf("unsafe JSON money value: %+v %v", got, err)
	}
	s.Invoices["b"] = &Invoice{Status: "paid", AmountPaisa: 1<<63 - 1}
	if got, err := s.AdminStats(context.Background()); !errors.Is(err, errAdminKPIInvalid) || got != (AdminKPIs{}) {
		t.Fatalf("overflowed money aggregate: %+v %v", got, err)
	}
}
