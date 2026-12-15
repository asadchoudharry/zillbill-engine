package engine

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Handler keeps the loopback/dev behaviour: no OIDC issuer configured, so
// the X-Admin-Email header check applies. Production wiring must use
// HandlerWithConfig with ZILLBILL_OIDC_ISSUER set (see oidc.go).
func Handler(s *Store) http.Handler {
	return HandlerWithConfig(s, OIDCConfig{AllowHeaderAdmin: true})
}

func HandlerWithConfig(s *Store, cfg OIDCConfig) http.Handler {
	return handlerWithAuth(s, cfg, nil)
}

// handlerWithAuth lets tests inject an auth service with live sessions.
func handlerWithAuth(s *Store, cfg OIDCConfig, injected *authService) http.Handler {
	verifier := newOIDCVerifier(cfg)
	limit := func(v, def int) int {
		if v == 0 {
			return def
		}
		return v
	}
	signupRL := newRateLimiter(limit(cfg.SignupRateLimit, 10), time.Hour)
	demoRL := newRateLimiter(limit(cfg.DemoRateLimit, 10), time.Hour)
	loginRL := newRateLimiter(limit(cfg.LoginRateLimit, 30), 10*time.Minute)
	auth := injected
	if auth == nil {
		auth = newAuthService(cfg, verifier)
	}
	auth.store = s
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok", "service": "zillbill-engine"})
	})
	mux.HandleFunc("GET /api/v1/packages", func(w http.ResponseWriter, r *http.Request) {
		growth, _ := PlanByID(DefaultPlanID)
		writeJSON(w, 200, map[string]any{
			"plans":   Plans,
			"package": map[string]any{"id": growth.ID, "name": growth.Name, "monthly_paisa": growth.MonthlyPaisa, "branches": growth.Branches, "users": growth.Users, "trial_days": TrialDays},
			// Sendqon integration only — no Sendqon pricing here; its
			// official plans live on its own website.
			"integrations": []map[string]any{{"name": "Sendqon", "description": "SMS and WhatsApp customer messaging through your own Sendqon account", "website": "https://sendqon.rektrs.com"}},
		})
	})
	// Website password signup is gone (single flow, owner correction
	// 2026-12-14): register in Keycloak, then POST /api/v1/onboarding
	// with the session cookie. 410 so old clients fail loudly, not silently.
	mux.HandleFunc("POST /api/v1/signup", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 410, map[string]string{"error": "signup has moved: register first, then complete onboarding from your dashboard"})
	})
	// Public Book-a-Demo lead capture for the landing form. Real storage
	// only: 201 means the row/map entry exists, bad input is a 400.
	mux.HandleFunc("POST /api/v1/demo-requests", rateLimited(demoRL, func(w http.ResponseWriter, r *http.Request) {
		var in DemoRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if err := dec.Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		// Server-owned fields: never trust client-supplied id/status/time.
		in.ID, in.Status, in.CreatedAt = "", "", time.Time{}
		created, err := s.CreateDemoRequest(in, time.Now().UTC())
		if err != nil {
			if errors.Is(err, ErrInvalidDemoRequest) {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, 500, map[string]string{"error": "could not store demo request"})
			}
			return
		}
		writeJSON(w, 201, map[string]string{"id": created.ID, "status": created.Status})
	}))
	// Website lead webhook (owner website server.ts LEAD_WEBHOOK_URL):
	// Bearer-token authenticated, maps the website inquiry payload onto a
	// stored DemoRequest. Token unset = endpoint disabled (503), wrong
	// token = 401. 201 only when the lead is really stored.
	mux.HandleFunc("POST /api/v1/lead-webhook", rateLimited(demoRL, func(w http.ResponseWriter, r *http.Request) {
		if cfg.LeadWebhookToken == "" {
			writeJSON(w, 503, map[string]string{"error": "lead webhook not configured"})
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(cfg.LeadWebhookToken)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		var in struct {
			ReferenceID     string   `json:"referenceId"`
			InquiryType     string   `json:"inquiryType"`
			FullName        string   `json:"fullName"`
			WorkEmail       string   `json:"workEmail"`
			Phone           string   `json:"phone"`
			BusinessName    string   `json:"businessName"`
			CityCountry     string   `json:"cityCountry"`
			BusinessType    string   `json:"businessType"`
			BranchCount     string   `json:"branchCount"`
			SelectedPlan    string   `json:"selectedPlan"`
			SelectedModules []string `json:"selectedModules"`
			Message         string   `json:"message"`
			SourcePath      string   `json:"sourcePath"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if err := dec.Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		locations := 1
		if parts := strings.FieldsFunc(in.BranchCount, func(c rune) bool { return c < '0' || c > '9' }); len(parts) > 0 {
			if n, err := strconv.Atoi(parts[0]); err == nil && n > 0 {
				locations = n
			}
		}
		phone := strings.TrimSpace(in.Phone)
		if phone == "" {
			phone = "not provided"
		}
		msg := strings.TrimSpace(strings.Join([]string{
			"Website inquiry " + in.ReferenceID + " (" + in.InquiryType + ")",
			"Plan: " + in.SelectedPlan,
			"Modules: " + strings.Join(in.SelectedModules, ", "),
			"Source: " + in.SourcePath,
			in.Message,
		}, "\n"))
		created, err := s.CreateDemoRequest(DemoRequest{
			FullName: in.FullName, BusinessEmail: in.WorkEmail, Phone: phone,
			RestaurantName: in.BusinessName, BusinessType: in.BusinessType,
			Locations: locations, Country: in.CityCountry, Message: msg,
		}, time.Now().UTC())
		if err != nil {
			if errors.Is(err, ErrInvalidDemoRequest) {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, 500, map[string]string{"error": "could not store lead"})
			}
			return
		}
		writeJSON(w, 201, map[string]string{"id": created.ID, "status": created.Status, "referenceId": in.ReferenceID})
	}))
	// Engine password login is gone too: Keycloak is the only login.
	mux.HandleFunc("POST /api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 410, map[string]string{"error": "login has moved to the Zill Bill sign-in page"})
	})
	// Login callback (BFF): browser posts code+verifier, engine exchanges
	// server-side with the confidential client secret and sets an
	// httpOnly session cookie. Tokens never reach browser JS (auth.go).
	mux.HandleFunc("POST /api/v1/auth/callback", rateLimited(loginRL, func(w http.ResponseWriter, r *http.Request) {
		if auth.authMode() == "own" {
			writeJSON(w, 503, map[string]string{"error": "Rektrs ID login is disabled; use the Zill Bill login"})
			return
		}
		auth.handleCallback(w, r)
	}))
	registerOwnAuthRoutes(mux, s, auth, loginRL, signupRL)
	registerOIDCIssuerRoutes(mux, auth)
	mux.HandleFunc("GET /api/v1/auth/me", auth.handleMe)
	mux.HandleFunc("POST /api/v1/auth/logout", auth.handleLogout)
	registerOnboardingRoutes(mux, s, auth)
	registerCustomerRoutes(mux, s, auth)
	registerCustomerAccountRoutes(mux, s, auth)
	// Tenant access gate for subdomain routing (ZB-4): allowed only while
	// the tenant is provisioned and its subscription is in period.
	mux.HandleFunc("GET /api/v1/tenant/{slug}/access", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		allowed, tenantStatus, subStatus, err := s.TenantAccess(ctx, r.PathValue("slug"), time.Now().UTC())
		if errors.Is(err, ErrTenantNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant access lookup unavailable; retry the request"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"slug": r.PathValue("slug"), "allowed": allowed,
			"tenant_status": tenantStatus, "subscription_status": subStatus})
	})
	// Super admin only. Accepted credentials, in order: the BFF session
	// cookie of a master-admin login (the /admin panel), a Keycloak JWT
	// (Bearer) whose email claim is the master admin, and — dev/header
	// mode only — the X-Admin-Email header (oidc.go). A logged-in
	// non-master session is a clean 403; no credentials is a 401.
	admin := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sess, sessionErr := auth.sessionFromRequestResult(r)
			if errors.Is(sessionErr, errAuthStoreUnavailable) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
				return
			}
			if sess != nil {
				if !sess.MasterAdmin || !IsMasterAdmin(sess.Email) {
					writeJSON(w, 403, map[string]string{"error": "master admin only"})
					return
				}
				next(w, r)
				return
			}
			if cfg.Issuer != "" {
				authz := r.Header.Get("Authorization")
				token, ok := strings.CutPrefix(authz, "Bearer ")
				if !ok || token == "" {
					if !(cfg.AllowHeaderAdmin && IsMasterAdmin(r.Header.Get("X-Admin-Email"))) {
						writeJSON(w, 401, map[string]string{"error": "login required"})
						return
					}
				} else {
					claims, err := verifier.Verify(token)
					if err != nil {
						writeJSON(w, 401, map[string]string{"error": "invalid token"})
						return
					}
					if !claims.EmailVerified || !IsMasterAdmin(claims.Email) {
						writeJSON(w, 403, map[string]string{"error": "master admin only"})
						return
					}
				}
			} else if !(cfg.AllowHeaderAdmin && IsMasterAdmin(r.Header.Get("X-Admin-Email"))) {
				writeJSON(w, 403, map[string]string{"error": "master admin only"})
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /api/v1/admin/overview", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		overview, err := s.adminOverviewView(ctx)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Admin overview unavailable; retry the refresh"})
			return
		}
		writeJSON(w, http.StatusOK, overview)
	}))
	mux.HandleFunc("GET /api/v1/admin/demo-requests", admin(s.handleAdminDemoPage))
	mux.HandleFunc("POST /api/v1/admin/billing/run", admin(func(w http.ResponseWriter, r *http.Request) {
		result := s.RunBilling(time.Now().UTC())
		if result.Failed > 0 {
			writeJSON(w, http.StatusServiceUnavailable, struct {
				BillingResult
				Error string `json:"error"`
			}{result, "Billing run incomplete; retry or review the database. Successful account changes are retained."})
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	mux.HandleFunc("GET /api/v1/admin/auth-audit", admin(auth.handleAuthAudit))
	registerAdminRoutes(mux, s, admin)
	registerPlanReviewRoutes(mux, s, admin)
	registerReminderDeliveryRoutes(mux, s, admin, cfg.AuthMailer != nil)
	registerBillingDiagnosticRoutes(mux, s, admin)
	mux.HandleFunc("POST /api/v1/admin/invoices/{id}/mark-paid", admin(func(w http.ResponseWriter, r *http.Request) {
		inv, err := s.MarkInvoicePaid(r.PathValue("id"), time.Now().UTC())
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"invoice": inv})
	}))
	// Tenant resolution for <slug>.zillbill.com (ZB-4). Public and
	// minimal: slug/status/branch only. Unknown or reserved slug: 404.
	mux.HandleFunc("GET /api/v1/tenant/resolve", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		slug := r.URL.Query().Get("slug")
		if slug == "" {
			slug = TenantSlugFromHost(r.Host)
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		ten, err := s.TenantBySlug(ctx, slug)
		if errors.Is(err, ErrTenantNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant lookup unavailable; retry the request"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenant": tenantPublicView(ten)})
	})
	// Caddy on-demand TLS gate (ZB-4): approve a certificate only for a
	// real tenant hostname. Loopback only — Caddy's ask proxy is the
	// sole caller; public callers get 403 even for real tenants.
	mux.HandleFunc("GET /internal/tls-ask", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		domain := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
		slug := TenantSlugFromHost(domain)
		if slug == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "not a tenant hostname"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		_, err := s.TenantBySlug(ctx, slug)
		if errors.Is(err, ErrTenantNotFound) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "not a tenant hostname"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant lookup unavailable; retry the certificate check"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "slug": slug})
	})
	// Caddy forward_auth gate for the POS surfaces served on tenant
	// hosts. Owner ruling 2026-12-14: POS par bhi Zill Bill ka apna
	// login chalega, Rektrs/Keycloak login nahi. Surface sirf tab
	// khule jab tenant allowed ho AUR (tenant owner/master admin ka
	// zillbill_session ho YA is tenant ka staff PIN session ho).
	// Baghair login browser hosted Zill Bill login/launcher PIN par
	// jata hai. POS API calls jin par POS ka apna Bearer token hai wo
	// POS khud validate karta hai, gate unhen nahi rokta; public
	// customer-ordering paths bhi khule rehte hain. Loopback only.
	mux.HandleFunc("GET /internal/tenant-gate", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			writeJSON(w, 403, map[string]string{"error": "forbidden"})
			return
		}
		domain := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
		slug := TenantSlugFromHost(domain)
		if slug == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "tenant access not allowed"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		allowed, _, _, err := s.TenantAccess(ctx, slug, time.Now().UTC())
		if errors.Is(err, ErrTenantNotFound) || (err == nil && !allowed) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "tenant access not allowed"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant access lookup unavailable; retry the request"})
			return
		}
		uri := r.Header.Get("X-Forwarded-Uri")
		if uri == "" {
			uri = r.URL.Query().Get("uri")
		}
		path := uri
		if i := strings.Index(path, "?"); i >= 0 {
			path = path[:i]
		}
		// Public customer ordering + POS's own PIN login endpoint:
		// POS API validates those itself.
		if strings.HasPrefix(path, "/api/v1/public/") || path == "/api/v1/auth/pin" {
			writeJSON(w, 200, map[string]string{"status": "ok", "slug": slug})
			return
		}
		surfaceAllowed, surfaceErr := tenantSurfaceAccess(ctx, s, auth, slug, r)
		if surfaceErr != nil {
			if errors.Is(surfaceErr, ErrTenantNotFound) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "tenant access not allowed"})
			} else {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tenant identity lookup unavailable; retry the request"})
			}
			return
		}
		if surfaceAllowed {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "slug": slug})
			return
		}
		// POS API call carrying the POS's own bearer session: let the
		// POS API validate it (staff already PIN-logged-in inside POS).
		if strings.HasPrefix(path, "/api/") && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			writeJSON(w, 200, map[string]string{"status": "ok", "slug": slug})
			return
		}
		if strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/bridge/") {
			writeJSON(w, 401, map[string]string{"error": "sign in with your Zill Bill account or staff PIN"})
			return
		}
		// Browser surface: hosted Zill Bill login/launcher on the
		// tenant address itself, never Rektrs/Keycloak.
		w.Header().Set("Location", "https://"+slug+"."+TenantDomain+"/?returnTo="+path)
		w.WriteHeader(http.StatusFound)
	})
	// Tenant host root: the role launcher (Cashier/Chef/Waiter/Payments/
	// Owner cards). Unknown tenant hosts 404.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if TenantSlugFromHost(r.Host) != "" {
			serveTenantPage(w, r, s, auth, nil)
			return
		}
		writeJSON(w, 200, map[string]string{"service": "zillbill-engine", "status": "ok"})
	})
	return corsMiddleware(authRequestSafety(mux))
}

// corsMiddleware allows the public website/app origins to call the API
// cross-origin (api.zillbill.com from zillbill.com / app / tenant hosts).
// Admin auth is Bearer-token based; the login session cookie is
// same-origin via the app host proxy, credentials allowed for the
// zillbill origins so api.zillbill.com can serve it too.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && allowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Max-Age", "86400")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func allowedOrigin(origin string) bool {
	host := strings.TrimPrefix(origin, "https://")
	if host == origin { // not https (loopback dev preview is same-origin anyway)
		return false
	}
	host = strings.Split(host, "/")[0]
	return host == TenantDomain || strings.HasSuffix(host, "."+TenantDomain)
}
