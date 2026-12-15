package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Owner ruling 2026-12-14: POS par bhi Zill Bill apna login, Rektrs
// login nahi. Surface gate: owner session ya staff PIN session lazmi.
func TestTenantGateRequiresZillBillLogin(t *testing.T) {
	s, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	ob := Onboarding{BranchName: "Main Branch", TablesCount: 12, StaffPIN: "2468"}
	if _, _, _, _, err := s.SignupPlan("owner@example.com", "password123", "Demo Diner", "growth", false, ob, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	auth := newAuthService(OIDCConfig{}, nil)
	h := handlerWithAuth(s, OIDCConfig{}, auth)

	gate := func(uri string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/internal/tenant-gate?domain=demo-diner.zillbill.com", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Forwarded-Uri", uri)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Baghair login: browser surface launcher/login par, Rektrs nahi.
	rec := gate("/pos/")
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "demo-diner.zillbill.com") {
		t.Fatalf("unauth surface: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Baghair login API: 401.
	if rec := gate("/api/v1/orders"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth api: %d", rec.Code)
	}
	// Public customer ordering khula.
	if rec := gate("/api/v1/public/demo-diner/menu"); rec.Code != http.StatusOK {
		t.Fatalf("public api: %d", rec.Code)
	}
	// Owner Zill Bill session: surface khule.
	auth.mu.Lock()
	auth.sessions["owner-sess"] = &session{Email: "owner@example.com", ExpiresAt: time.Now().Add(time.Hour)}
	auth.mu.Unlock()
	owner := &http.Cookie{Name: sessionCookieName, Value: "owner-sess"}
	if rec := gate("/pos/", owner); rec.Code != http.StatusOK {
		t.Fatalf("owner surface: %d", rec.Code)
	}
	// Dusra signed-in user: band.
	auth.mu.Lock()
	auth.sessions["other-sess"] = &session{Email: "other@example.com", ExpiresAt: time.Now().Add(time.Hour)}
	auth.mu.Unlock()
	other := &http.Cookie{Name: sessionCookieName, Value: "other-sess"}
	if rec := gate("/pos/", other); rec.Code != http.StatusFound {
		t.Fatalf("other user surface: %d", rec.Code)
	}
	// Staff PIN session: surface khule.
	auth.mu.Lock()
	auth.staff["staff-sess"] = &staffSession{Slug: "demo-diner", ExpiresAt: time.Now().Add(time.Hour)}
	auth.mu.Unlock()
	staff := &http.Cookie{Name: staffCookieName, Value: "staff-sess"}
	if rec := gate("/kds/", staff); rec.Code != http.StatusOK {
		t.Fatalf("staff surface: %d", rec.Code)
	}
	// Launcher baghair login: hosted login + PIN, Rektrs lafz nahi.
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "demo-diner.zillbill.com"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, "Staff PIN") || !strings.Contains(body, "/login") || strings.Contains(body, "Rektrs") {
		t.Fatalf("launcher login panel missing or Rektrs present")
	}
}


func TestTenantForwardAuthReturns503WhenSessionStoreUnavailable(t *testing.T) {
 ctx:=context.Background()
 s,err:=NewStore(""); if err!=nil {t.Fatal(err)}
 ob:=Onboarding{BranchName:"Main Branch",StaffPIN:"2468"}
 if _,_,_,_,err:=s.SignupPlan("owner@example.com","password123","Demo Diner","growth",false,ob,time.Now().UTC());err!=nil{t.Fatal(err)}
 auth:=newAuthService(OIDCConfig{},nil)
 h:=handlerWithAuth(s,OIDCConfig{},auth)
 pool,err:=pgxpool.New(ctx,"postgres://test:test@127.0.0.1:1/zillbill?sslmode=disable&connect_timeout=1");if err!=nil{t.Fatal(err)};pool.Close()
 auth.store=&Store{pg:pool}
 cookie:=&http.Cookie{Name:sessionCookieName,Value:"opaque-session-cookie"}
 req:=httptest.NewRequest(http.MethodGet,"/internal/tenant-gate?domain=demo-diner.zillbill.com",nil)
 req.RemoteAddr="127.0.0.1:1234";req.Header.Set("X-Forwarded-Uri","/pos/");req.AddCookie(cookie)
 rec:=httptest.NewRecorder();h.ServeHTTP(rec,req)
 if rec.Code!=http.StatusServiceUnavailable{t.Fatalf("tenant gate status=%d body=%s, want 503",rec.Code,rec.Body)}
 launcher:=httptest.NewRequest(http.MethodGet,"/",nil);launcher.Host="demo-diner.zillbill.com";launcher.AddCookie(cookie)
 lr:=httptest.NewRecorder();h.ServeHTTP(lr,launcher)
 if lr.Code!=http.StatusServiceUnavailable{t.Fatalf("tenant launcher status=%d body=%s, want 503",lr.Code,lr.Body)}
}
