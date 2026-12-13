package engine

import (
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
	auth := newAuthService(cfg, verifier)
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
	mux.HandleFunc("POST /api/v1/signup", rateLimited(signupRL, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email      string     `json:"email"`
			Password   string     `json:"password"`
			Restaurant string     `json:"restaurant_name"`
			Plan       string     `json:"plan"`
			PlanID     string     `json:"plan_id"`
			Sendqon    bool       `json:"sendqon_addon"`
			Onboarding Onboarding `json:"onboarding"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		planID := in.Plan
		if planID == "" {
			planID = in.PlanID
		}
		acc, sub, ten, inv, err := s.SignupPlan(in.Email, in.Password, in.Restaurant, planID, in.Sendqon, in.Onboarding, time.Now().UTC())
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 201, map[string]any{"account": acc.Public(), "subscription": sub, "tenant": ten.Public(), "invoice": inv})
	}))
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
	mux.HandleFunc("POST /api/v1/login", rateLimited(loginRL, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in)
		acc, err := s.Authenticate(in.Email, in.Password)
		if err != nil {
			writeJSON(w, 401, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"account": acc.Public(), "master_admin": IsMasterAdmin(acc.Email)})
	}))
	// Login callback (BFF): browser posts code+verifier, engine exchanges
	// server-side with the confidential client secret and sets an
	// httpOnly session cookie. Tokens never reach browser JS (auth.go).
	mux.HandleFunc("POST /api/v1/auth/callback", rateLimited(loginRL, auth.handleCallback))
	mux.HandleFunc("GET /api/v1/auth/me", auth.handleMe)
	mux.HandleFunc("POST /api/v1/auth/logout", auth.handleLogout)
	// Tenant access gate for subdomain routing (ZB-4): allowed only while
	// the tenant is provisioned and its subscription is in period.
	mux.HandleFunc("GET /api/v1/tenant/{slug}/access", func(w http.ResponseWriter, r *http.Request) {
		allowed, tenantStatus, subStatus, found := s.TenantAccess(r.PathValue("slug"), time.Now().UTC())
		if !found {
			writeJSON(w, 404, map[string]string{"error": "tenant not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"slug": r.PathValue("slug"), "allowed": allowed,
			"tenant_status": tenantStatus, "subscription_status": subStatus})
	})
	// Super admin only. With an OIDC issuer configured, a Keycloak JWT
	// (Bearer) whose email claim is the master admin is required; the
	// X-Admin-Email header is honoured only in dev/header mode (oidc.go).
	admin := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if cfg.Issuer != "" {
				auth := r.Header.Get("Authorization")
				token, ok := strings.CutPrefix(auth, "Bearer ")
				if !ok || token == "" {
					if !(cfg.AllowHeaderAdmin && IsMasterAdmin(r.Header.Get("X-Admin-Email"))) {
						writeJSON(w, 401, map[string]string{"error": "bearer token required"})
						return
					}
				} else {
					claims, err := verifier.Verify(token)
					if err != nil {
						writeJSON(w, 401, map[string]string{"error": "invalid token"})
						return
					}
					if !IsMasterAdmin(claims.Email) {
						writeJSON(w, 403, map[string]string{"error": "master admin only"})
						return
					}
				}
			} else if !IsMasterAdmin(r.Header.Get("X-Admin-Email")) {
				writeJSON(w, 403, map[string]string{"error": "master admin only"})
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /api/v1/admin/overview", admin(func(w http.ResponseWriter, r *http.Request) {
		a, sub, t, inv := s.AdminList()
		views := make([]AccountView, 0, len(a))
		for _, acc := range a {
			views = append(views, acc.Public())
		}
		tenantViews := make([]TenantView, 0, len(t))
		for _, ten := range t {
			tenantViews = append(tenantViews, ten.Public())
		}
		writeJSON(w, 200, map[string]any{"accounts": views, "subscriptions": sub, "tenants": tenantViews, "invoices": inv, "demo_requests": s.DemoRequestCount()})
	}))
	mux.HandleFunc("GET /api/v1/admin/demo-requests", admin(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		list := s.DemoRequestList(limit)
		if list == nil {
			list = []*DemoRequest{}
		}
		writeJSON(w, 200, map[string]any{"demo_requests": list, "count": len(list)})
	}))
	mux.HandleFunc("POST /api/v1/admin/billing/run", admin(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.RunBilling(time.Now().UTC()))
	}))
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
		slug := r.URL.Query().Get("slug")
		if slug == "" {
			slug = TenantSlugFromHost(r.Host)
		}
		ten := s.TenantBySlug(slug)
		if ten == nil {
			writeJSON(w, 404, map[string]string{"error": "tenant not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"tenant": tenantPublicView(ten)})
	})
	// Caddy on-demand TLS gate (ZB-4): approve a certificate only for a
	// real tenant hostname. Loopback only — Caddy's ask proxy is the
	// sole caller; public callers get 403 even for real tenants.
	mux.HandleFunc("GET /internal/tls-ask", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			writeJSON(w, 403, map[string]string{"error": "forbidden"})
			return
		}
		domain := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
		slug := TenantSlugFromHost(domain)
		if slug == "" || s.TenantBySlug(slug) == nil {
			writeJSON(w, 403, map[string]string{"error": "not a tenant hostname"})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok", "slug": slug})
	})
	// Tenant host root: identifies the tenant workspace. The POS app
	// shell lands here in a later slice; unknown tenant hosts 404.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if slug := TenantSlugFromHost(r.Host); slug != "" {
			ten := s.TenantBySlug(slug)
			if ten == nil {
				writeJSON(w, 404, map[string]string{"error": "tenant not found"})
				return
			}
			writeJSON(w, 200, map[string]any{
				"service": "zillbill-tenant",
				"tenant":  tenantPublicView(ten),
				"app":     "https://app." + TenantDomain,
				"login":   "https://login.rektrs.com/realms/zillbill",
			})
			return
		}
		writeJSON(w, 200, map[string]string{"service": "zillbill-engine", "status": "ok"})
	})
	return corsMiddleware(mux)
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
