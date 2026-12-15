package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func customerIntegrityHandler(s *Store, email string) (http.Handler, *http.Cookie) {
	auth := newAuthService(OIDCConfig{}, nil)
	auth.mu.Lock()
	auth.sessions["customer-integrity-session"] = &session{
		Email: email, Name: "External Identity", ExpiresAt: time.Now().Add(time.Hour),
	}
	auth.mu.Unlock()
	return handlerWithAuth(s, OIDCConfig{}, auth), &http.Cookie{Name: sessionCookieName, Value: "customer-integrity-session"}
}

func customerIntegrityRequest(h http.Handler, method, path string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCustomerProfileAndInvoiceHistoryPreserveUnonboardedAndOptionalStates(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "external-owner@example.test"
	h, cookie := customerIntegrityHandler(s, email)

	profile := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/profile", cookie, "")
	if profile.Code != http.StatusOK || !strings.Contains(profile.Body.String(), email) ||
		!strings.Contains(profile.Body.String(), "External Identity") {
		t.Fatalf("unonboarded profile contract changed: %d %s", profile.Code, profile.Body)
	}
	invoices := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/invoices", cookie, "")
	if invoices.Code != http.StatusOK || !strings.Contains(invoices.Body.String(), `"invoices":[]`) {
		t.Fatalf("unonboarded invoice history must be empty, not unavailable: %d %s", invoices.Code, invoices.Body)
	}
	updated := customerIntegrityRequest(h, http.MethodPut, "/api/v1/customer/profile", cookie,
		`{"display_name":"External Owner","phone":"+1 555 123 4567"}`)
	if updated.Code != http.StatusOK || !strings.Contains(updated.Body.String(), "External Owner") {
		t.Fatalf("unonboarded profile update contract changed: %d %s", updated.Code, updated.Body)
	}

	created, _, err := s.Onboard(context.Background(), email, "External Owner", "Optional Invoice Cafe", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	delete(s.Invoices, created.Invoice.ID)
	invoices = customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/invoices", cookie, "")
	if invoices.Code != http.StatusOK || !strings.Contains(invoices.Body.String(), `"invoices":[]`) {
		t.Fatalf("empty optional invoice history changed: %d %s", invoices.Code, invoices.Body)
	}
	statement := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/invoices/"+created.Invoice.ID+"/statement", cookie, "")
	if statement.Code != http.StatusNotFound {
		t.Fatalf("deleted optional invoice statement = %d %s, want 404", statement.Code, statement.Body)
	}
}

func TestCustomerProfileAndInvoiceReadsRejectCorruptJSONAccountAndInvoiceRecords(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	const email = "corrupt-owner@example.test"
	h, cookie := customerIntegrityHandler(s, email)
	s.Accounts["nil-account"] = nil

	if _, err := s.readCustomerProfile(context.Background(), email, "Owner", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("profile read with nil account = %v, want errCustomerStoreUnavailable", err)
	}
	if _, err := s.listCustomerInvoices(context.Background(), email, "", 25, 0); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("invoice list with nil account = %v, want errCustomerStoreUnavailable", err)
	}
	if rec := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/profile", cookie, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt profile route = %d %s, want 503", rec.Code, rec.Body)
	}
	if rec := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/invoices", cookie, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt invoice route = %d %s, want 503", rec.Code, rec.Body)
	}

	delete(s.Accounts, "nil-account")
	created, _, err := s.Onboard(context.Background(), email, "Owner", "Corrupt Invoice Cafe", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	s.Invoices["nil-invoice"] = nil
	if _, err := s.listCustomerInvoices(context.Background(), email, "", 25, 0); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("invoice list with nil invoice = %v, want errCustomerStoreUnavailable", err)
	}
	if _, err := s.customerInvoiceStatement(context.Background(), email, "nil-invoice"); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("invoice statement with nil invoice = %v, want errCustomerStoreUnavailable", err)
	}
	if rec := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/invoices", cookie, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt invoice list route = %d %s, want 503", rec.Code, rec.Body)
	}
	if rec := customerIntegrityRequest(h, http.MethodGet, "/api/v1/customer/invoices/nil-invoice/statement", cookie, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt invoice statement route = %d %s, want 503", rec.Code, rec.Body)
	}
	if created.Invoice == nil {
		t.Fatal("fixture invoice unexpectedly nil")
	}
}

func TestCustomerAccountResolutionRejectsDuplicateNormalizedEmails(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := s.Onboard(context.Background(), "duplicate@example.test", "Owner", "Duplicate Cafe", "growth", false, Onboarding{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	s.Accounts["duplicate-case"] = &Account{
		ID: "duplicate-case", Email: "DUPLICATE@EXAMPLE.TEST", Restaurant: "Other", Slug: "other",
	}
	if _, err := s.customerAccountByEmail(context.Background(), created.Account.Email); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("duplicate normalized email error = %v, want errCustomerStoreUnavailable", err)
	}
	if _, err := s.readCustomerProfile(context.Background(), created.Account.Email, "Owner", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("duplicate profile account error = %v, want errCustomerStoreUnavailable", err)
	}
	if _, err := s.listCustomerInvoices(context.Background(), created.Account.Email, "", 25, 0); !errors.Is(err, errCustomerStoreUnavailable) {
		t.Fatalf("duplicate invoice account error = %v, want errCustomerStoreUnavailable", err)
	}
}

func TestCustomerProfileAndInvoicesPostgresKeepUnonboardedAndOptionalInvoice(t *testing.T) {
	s, other := billingTestStores(t)
	ctx := context.Background()
	profile, err := other.readCustomerProfile(ctx, "not-onboarded@example.test", "External Identity", time.Now().UTC())
	if err != nil || profile.Email != "not-onboarded@example.test" || profile.DisplayName != "External Identity" {
		t.Fatalf("unonboarded PostgreSQL profile=%+v err=%v", profile, err)
	}
	empty, err := other.listCustomerInvoices(ctx, "not-onboarded@example.test", "", 25, 0)
	if err != nil || len(empty.Invoices) != 0 {
		t.Fatalf("unonboarded PostgreSQL invoice history=%+v err=%v", empty, err)
	}

	f := seedBillingFixture(t, s, "customer-optional-invoice", time.Now().UTC())
	if _, err := s.pg.Exec(ctx, "DELETE FROM invoices WHERE account_id=$1", f.account); err != nil {
		t.Fatal(err)
	}
	list, err := other.listCustomerInvoices(ctx, f.slug+"@example.test", "", 25, 0)
	if err != nil || len(list.Invoices) != 0 {
		t.Fatalf("optional PostgreSQL invoice history=%+v err=%v", list, err)
	}
	if _, err := other.customerInvoiceStatement(ctx, f.slug+"@example.test", f.invoice); !errors.Is(err, errInvoiceStatementNotFound) {
		t.Fatalf("deleted PostgreSQL invoice statement error=%v, want not found", err)
	}
}

func TestCustomerInvoiceAndProfilePostgresRejectAmbiguousAccountAndStorageFailure(t *testing.T) {
	t.Run("ambiguous normalized email", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "customer-duplicate-email", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), `INSERT INTO accounts(id,email,restaurant_name,slug,password_hash,created_at)
			VALUES($1,$2,'Duplicate','duplicate-account','test-only',now())`, newID(), strings.ToUpper(f.slug)+"@EXAMPLE.TEST"); err != nil {
			t.Fatal(err)
		}
		if _, err := other.readCustomerProfile(context.Background(), f.slug+"@example.test", "Owner", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("ambiguous profile account error=%v, want errCustomerStoreUnavailable", err)
		}
		if _, err := other.listCustomerInvoices(context.Background(), f.slug+"@example.test", "", 25, 0); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("ambiguous invoice account error=%v, want errCustomerStoreUnavailable", err)
		}
		if _, err := other.customerInvoiceStatement(context.Background(), f.slug+"@example.test", f.invoice); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("ambiguous statement account error=%v, want errCustomerStoreUnavailable", err)
		}
	})

	t.Run("accounts unavailable", func(t *testing.T) {
		s, other := billingTestStores(t)
		f := seedBillingFixture(t, s, "customer-account-table-down", time.Now().UTC())
		if _, err := s.pg.Exec(context.Background(), "ALTER TABLE accounts RENAME TO accounts_unavailable"); err != nil {
			t.Fatal(err)
		}
		if _, err := other.readCustomerProfile(context.Background(), f.slug+"@example.test", "Owner", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("profile account query error=%v, want errCustomerStoreUnavailable", err)
		}
		if _, err := other.listCustomerInvoices(context.Background(), f.slug+"@example.test", "", 25, 0); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("invoice account query error=%v, want errCustomerStoreUnavailable", err)
		}
		if _, err := other.customerInvoiceStatement(context.Background(), f.slug+"@example.test", f.invoice); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("statement account query error=%v, want errCustomerStoreUnavailable", err)
		}
		if _, err := other.updateCustomerProfile(context.Background(), f.slug+"@example.test", "Owner", "", time.Now().UTC()); !errors.Is(err, errCustomerStoreUnavailable) {
			t.Fatalf("profile update account query error=%v, want errCustomerStoreUnavailable", err)
		}
	})
}
