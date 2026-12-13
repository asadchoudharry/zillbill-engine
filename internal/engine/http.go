package engine

import (
	"encoding/json"
	"errors"
	"net/http"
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
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok", "service": "zillbill-engine"})
	})
	mux.HandleFunc("GET /api/v1/packages", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"package": map[string]any{"name": "Restaurant", "monthly_paisa": PackagePricePaisa, "branches": 1, "users": "unlimited", "trial_days": TrialDays},
			"addons":  []map[string]any{{"name": "Sendqon", "monthly_paisa": SendqonAddonPaisa}},
		})
	})
	mux.HandleFunc("POST /api/v1/signup", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email      string `json:"email"`
			Password   string `json:"password"`
			Restaurant string `json:"restaurant_name"`
			Sendqon    bool   `json:"sendqon_addon"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		acc, sub, ten, inv, err := s.Signup(in.Email, in.Password, in.Restaurant, in.Sendqon, time.Now().UTC())
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 201, map[string]any{"account": acc.Public(), "subscription": sub, "tenant": ten, "invoice": inv})
	})
	// Public Book-a-Demo lead capture for the landing form. Real storage
	// only: 201 means the row/map entry exists, bad input is a 400.
	mux.HandleFunc("POST /api/v1/demo-requests", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("POST /api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		acc, err := s.Authenticate(in.Email, in.Password)
		if err != nil {
			writeJSON(w, 401, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"account": acc.Public(), "master_admin": IsMasterAdmin(acc.Email)})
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
		writeJSON(w, 200, map[string]any{"accounts": views, "subscriptions": sub, "tenants": t, "invoices": inv, "demo_requests": s.DemoRequestCount()})
	}))
	mux.HandleFunc("POST /api/v1/admin/invoices/{id}/mark-paid", admin(func(w http.ResponseWriter, r *http.Request) {
		inv, err := s.MarkInvoicePaid(r.PathValue("id"), time.Now().UTC())
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"invoice": inv})
	}))
	return mux
}
