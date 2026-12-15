package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type AuthToken struct {
	Email     string    `json:"email"`
	Purpose   string    `json:"purpose"`
	Hash      string    `json:"hash"`
	ExpiresAt time.Time `json:"expires_at"`
}

type AuthAuditEvent struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Action    string    `json:"action"`
	Outcome   string    `json:"outcome"`
	CreatedAt time.Time `json:"created_at"`
}

var errInvalidAuthToken = errors.New("invalid or expired link")

// A single current token per purpose; only its SHA-256 is stored.
func (s *Store) issueAuthToken(email, purpose string, now time.Time) (string, error) {
	email = normalizeEmail(email)
	if purpose != "reset" && purpose != "verify" {
		return "", errInvalidAuthToken
	}
	if !validEmail(email) {
		return "", errInvalidAuthToken
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", errAuthStoreUnavailable
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	lifetime := time.Hour
	if purpose == "verify" {
		lifetime = 24 * time.Hour
	}
	t := &AuthToken{Email: email, Purpose: purpose, Hash: sessionIDHash(token), ExpiresAt: now.Add(lifetime)}
	if s.pg != nil {
		tag, err := s.pg.Exec(context.Background(), `INSERT INTO auth_tokens(email,purpose,token_hash,expires_at)
			SELECT email,$2,$3,$4 FROM auth_users WHERE email=$1 AND ($2='reset' OR NOT email_verified)
			ON CONFLICT(email,purpose) DO UPDATE SET token_hash=EXCLUDED.token_hash, expires_at=EXCLUDED.expires_at`,
			email, purpose, t.Hash, t.ExpiresAt)
		if err != nil {
			return "", errAuthStoreUnavailable
		}
		if tag.RowsAffected() != 1 {
			return "", errInvalidAuthToken
		}
		return token, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, u := range s.AuthUsers {
		if u.Email == email && (purpose == "reset" || !u.EmailVerified) {
			found = true
			break
		}
	}
	if !found {
		return "", errInvalidAuthToken
	}
	if s.AuthTokens == nil {
		s.AuthTokens = map[string]*AuthToken{}
	}
	key := purpose + ":" + email
	old := s.AuthTokens[key]
	s.AuthTokens[key] = t
	if err := s.save(); err != nil {
		if old == nil {
			delete(s.AuthTokens, key)
		} else {
			s.AuthTokens[key] = old
		}
		return "", errAuthStoreUnavailable
	}
	return token, nil
}

// Consume and mutate credentials in one transaction; reset invalidates all
// durable sessions for that email, including Rektrs ID sessions.
func (s *Store) consumeAuthToken(ctx context.Context, token, purpose, password string, now time.Time) (string, error) {
	if ctx == nil || ctx.Err() != nil {
		return "", errAuthStoreUnavailable
	}
	if purpose != "reset" && purpose != "verify" {
		return "", errInvalidAuthToken
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(b) != 32 {
		return "", errInvalidAuthToken
	}
	hash := ""
	if purpose == "reset" {
		if !validOwnPassword(password) {
			return "", errWeakPassword
		}
		hash, err = hashPassword(password)
		if err != nil {
			return "", err
		}
	}
	if s.pg != nil {
		tx, err := s.pg.Begin(ctx)
		if err != nil {
			return "", errAuthStoreUnavailable
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var email string
		err = tx.QueryRow(ctx, `DELETE FROM auth_tokens WHERE token_hash=$1 AND purpose=$2 AND expires_at>$3 RETURNING email`,
			sessionIDHash(token), purpose, now).Scan(&email)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errInvalidAuthToken
		}
		if err != nil {
			return "", errAuthStoreUnavailable
		}
		if purpose == "reset" {
			tag, err := tx.Exec(ctx, `UPDATE auth_users SET password_hash=$1,failed_attempts=0,locked_until=NULL,email_verified=TRUE WHERE email=$2`, hash, email)
			if err != nil || tag.RowsAffected() != 1 {
				return "", errAuthStoreUnavailable
			}
			if _, err = tx.Exec(ctx, `DELETE FROM auth_sessions WHERE email=$1`, email); err != nil {
				return "", errAuthStoreUnavailable
			}
			if _, err = tx.Exec(ctx, `DELETE FROM auth_tokens WHERE email=$1`, email); err != nil {
				return "", errAuthStoreUnavailable
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE auth_users SET email_verified=TRUE WHERE email=$1`, email)
			if err != nil || tag.RowsAffected() != 1 {
				return "", errAuthStoreUnavailable
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return "", errAuthStoreUnavailable
		}
		return email, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return "", errAuthStoreUnavailable
	}
	var key string
	var tokenRecord *AuthToken
	for k, candidate := range s.AuthTokens {
		if candidate == nil {
			return "", errAuthStoreUnavailable
		}
		if candidate.Hash == sessionIDHash(token) && candidate.Purpose == purpose && now.Before(candidate.ExpiresAt) {
			if tokenRecord != nil {
				return "", errAuthStoreUnavailable
			}
			key, tokenRecord = k, candidate
		}
	}
	if tokenRecord == nil {
		return "", errInvalidAuthToken
	}
	var user *AuthUser
	for _, candidate := range s.AuthUsers {
		if candidate == nil {
			return "", errAuthStoreUnavailable
		}
		if normalizeEmail(candidate.Email) != normalizeEmail(tokenRecord.Email) {
			continue
		}
		if user != nil {
			return "", errAuthStoreUnavailable
		}
		user = candidate
	}
	if user == nil {
		return "", errInvalidAuthToken
	}
	for _, candidate := range s.Sessions {
		if candidate == nil {
			return "", errAuthStoreUnavailable
		}
	}
	before := *user
	removed := map[string]*StoredSession{}
	removedTokens := map[string]*AuthToken{key: tokenRecord}
	if purpose == "reset" {
		for k, candidate := range s.AuthTokens {
			if candidate == nil {
				return "", errAuthStoreUnavailable
			}
			if normalizeEmail(candidate.Email) == normalizeEmail(tokenRecord.Email) {
				removedTokens[k] = candidate
			}
		}
	}
	if ctx.Err() != nil {
		return "", errAuthStoreUnavailable
	}
	user.EmailVerified = true
	delete(s.AuthTokens, key)
	if purpose == "reset" {
		user.PasswordHash = hash
		user.FailedAttempts = 0
		user.LockedUntil = nil
		for k, candidate := range s.Sessions {
			if normalizeEmail(candidate.Email) == normalizeEmail(tokenRecord.Email) {
				removed[k] = candidate
				delete(s.Sessions, k)
			}
		}
		for k, candidate := range s.AuthTokens {
			if normalizeEmail(candidate.Email) == normalizeEmail(tokenRecord.Email) {
				delete(s.AuthTokens, k)
			}
		}
	}
	if err := s.save(); err != nil {
		*user = before
		for k, candidate := range removed {
			s.Sessions[k] = candidate
		}
		for k, candidate := range removedTokens {
			s.AuthTokens[k] = candidate
		}
		return "", errAuthStoreUnavailable
	}
	return tokenRecord.Email, nil
}
type authIdentityQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func authIdentityQuery(ctx context.Context, q authIdentityQueryer, email string) (hasPassword, verified bool, err error) {
	email = normalizeEmail(email)
	if ctx == nil || ctx.Err() != nil || email == "" {
		return false, false, errAuthStoreUnavailable
	}
	rows, err := q.Query(ctx, `SELECT password_hash<>'',email_verified FROM auth_users WHERE lower(email)=$1 ORDER BY id LIMIT 2`, email)
	if err != nil {
		return false, false, errAuthStoreUnavailable
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return false, false, errAuthStoreUnavailable
		}
		return false, false, nil
	}
	if err := rows.Scan(&hasPassword, &verified); err != nil {
		return false, false, errAuthStoreUnavailable
	}
	if rows.Next() || rows.Err() != nil || ctx.Err() != nil {
		return false, false, errAuthStoreUnavailable
	}
	return hasPassword, verified, nil
}

func (s *Store) authIdentity(ctx context.Context, email string) (hasPassword, verified bool, err error) {
	email = normalizeEmail(email)
	if ctx == nil || ctx.Err() != nil || email == "" {
		return false, false, errAuthStoreUnavailable
	}
	if s.pg != nil {
		return authIdentityQuery(ctx, s.pg, email)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *AuthUser
	for _, user := range s.AuthUsers {
		if user == nil {
			return false, false, errAuthStoreUnavailable
		}
		if normalizeEmail(user.Email) != email {
			continue
		}
		if found != nil {
			return false, false, errAuthStoreUnavailable
		}
		found = user
	}
	if found == nil {
		return false, false, nil
	}
	return found.PasswordHash != "", found.EmailVerified, nil
}

func (a *authService) authSessionView(ctx context.Context, sess *session) map[string]any {
	view := sessionView(sess)
	has, verified, err := a.store.authIdentity(ctx, sess.Email)
	if err != nil {
		view["identity_status_unavailable"] = true
		return view
	}
	view["has_password"] = has
	// The OIDC callback only accepts verified email claims.
	view["email_verified"] = verified || !strings.HasPrefix(sess.Subject, "own:")
	return view
}

// auditAuthBestEffort is reserved for post-transition telemetry. Authentication,
// credential and session state is already committed at these call sites, so an
// audit outage must not misreport a successful reset/logout/login as failed.
// Callers that require durable audit confirmation use recordAuthAudit directly.
func (s *Store) auditAuthBestEffort(email, action, outcome string, now time.Time) {
	if err := s.recordAuthAudit(email, action, outcome, now); err != nil {
		log.Printf("auth audit persistence unavailable")
	}
}

func (s *Store) recordAuthAudit(email, action, outcome string, now time.Time) error {
	email = normalizeEmail(email)
	if !validEmail(email) || len(email) > 320 {
		email = ""
	}
	event := AuthAuditEvent{ID: newID(), Email: email, Action: action, Outcome: outcome, CreatedAt: now.UTC()}
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := s.pg.Exec(ctx, `INSERT INTO auth_audit(id,email,action,outcome,created_at) VALUES($1,$2,$3,$4,$5)`, event.ID, event.Email, event.Action, event.Outcome, event.CreatedAt); err != nil {
			return errAuthStoreUnavailable
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	before := append([]AuthAuditEvent(nil), s.AuthAudit...)
	s.AuthAudit = append(s.AuthAudit, event)
	if len(s.AuthAudit) > 10000 {
		s.AuthAudit = s.AuthAudit[len(s.AuthAudit)-10000:]
	}
	if err := s.save(); err != nil {
		s.AuthAudit = before
		return errAuthStoreUnavailable
	}
	return nil
}

func (a *authService) handleAuthAudit(w http.ResponseWriter, r *http.Request) {
	events := []AuthAuditEvent{}
	s := a.store
	if s.pg != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		rows, err := s.pg.Query(ctx, `SELECT id,email,action,outcome,created_at FROM auth_audit ORDER BY created_at DESC,id DESC LIMIT 100`)
		if err != nil {
			writeJSON(w, 503, map[string]string{"error": "Audit unavailable"})
			return
		}
		defer rows.Close()
		for rows.Next() {
			var e AuthAuditEvent
			if err := rows.Scan(&e.ID, &e.Email, &e.Action, &e.Outcome, &e.CreatedAt); err != nil {
				writeJSON(w, 503, map[string]string{"error": "Audit unavailable"})
				return
			}
			events = append(events, e)
		}
		if rows.Err() != nil {
			writeJSON(w, 503, map[string]string{"error": "Audit unavailable"})
			return
		}
	} else {
		s.mu.Lock()
		events = append(events, s.AuthAudit...)
		s.mu.Unlock()
		sort.SliceStable(events, func(i, j int) bool {
			if events[i].CreatedAt.Equal(events[j].CreatedAt) {
				return events[i].ID > events[j].ID
			}
			return events[i].CreatedAt.After(events[j].CreatedAt)
		})
		if len(events) > 100 {
			events = events[:100]
		}
	}
	writeJSON(w, 200, map[string]any{"events": events})
}

func (a *authService) issueAndSend(email, purpose string) bool {
	token, err := a.store.issueAuthToken(email, purpose, a.now().UTC())
	if err != nil {
		return false
	}
	return a.sendAuthToken(email, purpose, token)
}

func (a *authService) sendAuthToken(email, purpose, token string) bool {
	path, subject := "/verify-email", "Verify your Zill Bill email"
	if purpose == "reset" {
		path, subject = "/reset-password", "Reset your Zill Bill password"
	}
	link := "https://zillbill.com" + path + "#token=" + url.QueryEscape(token)
	body := "Open this secure Zill Bill link. If you did not request it, ignore this email."
	ok := a.cfg.AuthMailer != nil && a.cfg.AuthMailer.Send(normalizeEmail(email), subject,
		`<div style="font-family:Arial;color:#101820"><h1>`+html.EscapeString(subject)+`</h1><p>`+body+`</p><p><a href="`+html.EscapeString(link)+`">Continue securely</a></p><p>Every Order. One System.</p></div>`,
		subject+"\n\n"+body+"\n"+link) == nil
	outcome := "sent"
	if !ok {
		outcome = "unavailable"
	}
	a.store.auditAuthBestEffort(email, purpose+"_email", outcome, a.now())
	return ok
}

func registerAuthRecoveryRoutes(mux *http.ServeMux, a *authService, ownEnabled func(http.ResponseWriter) bool) {
	resetIP := newRateLimiter(10, time.Hour)
	resetEmail := newRateLimiter(3, time.Hour)
	resend := newRateLimiter(3, time.Hour)
	confirm := newRateLimiter(20, time.Hour)
	// Bounded asynchronous relay work avoids an account-existence timing
	// signal from SMTP and never claims that an email was delivered.
	mailSlots := make(chan struct{}, 4)
	mux.HandleFunc("POST /api/v1/auth/reset/request", func(w http.ResponseWriter, r *http.Request) {
		defer writeJSON(w, 200, map[string]string{"message": "If an account exists and email service is available, a reset link may arrive. If not, contact support."})
		if a.authMode() == "keycloak" || !resetIP.allow(clientIP(r)) {
			return
		}
		var in struct {
			Email          string `json:"email"`
			TurnstileToken string `json:"turnstile_token"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
			return
		}
		email := normalizeEmail(in.Email)
		if !validEmail(email) || !resetEmail.allow(email) || !a.verifyTurnstile(r, in.TurnstileToken) {
			return
		}
		token, err := a.store.issueAuthToken(email, "reset", a.now().UTC())
		a.store.auditAuthBestEffort(email, "reset_request", "accepted", a.now())
		if err != nil {
			return
		}
		select {
		case mailSlots <- struct{}{}:
			go func() { defer func() { <-mailSlots }(); a.sendAuthToken(email, "reset", token) }()
		default:
			a.store.auditAuthBestEffort(email, "reset_email", "unavailable", a.now())
		}
	})
	mux.HandleFunc("POST /api/v1/auth/reset/confirm", rateLimited(confirm, func(w http.ResponseWriter, r *http.Request) {
		if !ownEnabled(w) {
			return
		}
		var in struct {
			Token    string `json:"token"`
			Password string `json:"password"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid request"})
			return
		}
		email, err := a.store.consumeAuthToken(r.Context(), in.Token, "reset", in.Password, a.now().UTC())
		if err != nil {
			writeAuthTokenError(w, err)
			return
		}
		a.store.auditAuthBestEffort(email, "reset", "success", a.now())
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", Domain: "." + TenantDomain, MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
		writeJSON(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/v1/auth/verify/confirm", rateLimited(confirm, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string `json:"token"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "Invalid request"})
			return
		}
		email, err := a.store.consumeAuthToken(r.Context(), in.Token, "verify", "", a.now().UTC())
		if err != nil {
			writeAuthTokenError(w, err)
			return
		}
		a.store.auditAuthBestEffort(email, "verify", "success", a.now())
		writeJSON(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/v1/auth/verify/resend", rateLimited(confirm, func(w http.ResponseWriter, r *http.Request) {
		sess, lookupErr := a.sessionFromRequestResult(r)
		if errors.Is(lookupErr, errAuthStoreUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
			return
		}
		if sess == nil {
			writeJSON(w, 401, map[string]string{"error": "Login required"})
			return
		}
		if !resend.allow(sess.Email) {
			writeJSON(w, 429, map[string]string{"error": "Please wait before requesting another link."})
			return
		}
		has, verified, err := a.store.authIdentity(r.Context(), sess.Email)
		if err != nil {
			writeJSON(w, 503, map[string]string{"error": "Email verification unavailable."})
			return
		}
		if verified || (!has && !strings.HasPrefix(sess.Subject, "own:")) {
			writeJSON(w, 200, map[string]bool{"verified": true})
			return
		}
		if !a.issueAndSend(sess.Email, "verify") {
			writeJSON(w, 503, map[string]string{"error": "Email delivery is unavailable. Please try later or contact support."})
			return
		}
		writeJSON(w, 200, map[string]bool{"sent": true})
	}))
}

func writeAuthTokenError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errInvalidAuthToken), errors.Is(err, errWeakPassword):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 503, map[string]string{"error": "Unable to complete request. Please retry."})
	}
}

func (a *authService) turnstileEnabled() bool {
	return a.cfg.TurnstileSiteKey != "" && a.cfg.TurnstileSecretKey != ""
}
func (a *authService) verifyTurnstile(r *http.Request, token string) bool {
	if a.cfg.TurnstileSiteKey == "" && a.cfg.TurnstileSecretKey == "" {
		return true
	}
	if !a.turnstileEnabled() || token == "" || len(token) > 2048 {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	endpoint := "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	if a.cfg.TurnstileVerifyURL != "" {
		endpoint = a.cfg.TurnstileVerifyURL
	}
	form := url.Values{"secret": {a.cfg.TurnstileSecretKey}, "response": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		Success  bool   `json:"success"`
		Hostname string `json:"hostname"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&result) != nil || !result.Success {
		return false
	}
	return result.Hostname == "zillbill.com" || result.Hostname == "www.zillbill.com" || result.Hostname == "app.zillbill.com"
}
func (a *authService) checkTurnstile(w http.ResponseWriter, r *http.Request, token string) bool {
	if a.verifyTurnstile(r, token) {
		return true
	}
	writeJSON(w, 400, map[string]string{"error": "Security check failed. Please try again."})
	return false
}

// Explicitly deny browser writes from untrusted origins; CORS alone is
// not a CSRF guard. Non-browser clients and same-origin app calls remain.
func authRequestSafety(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/") || strings.HasPrefix(r.URL.Path, "/api/v1/admin/") || strings.HasPrefix(r.URL.Path, "/api/v1/customer/") {
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
				origin := r.Header.Get("Origin")
				if origin != "" && origin != "https://zillbill.com" && origin != "https://www.zillbill.com" && origin != "https://app.zillbill.com" {
					writeJSON(w, 403, map[string]string{"error": "Origin not allowed"})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
