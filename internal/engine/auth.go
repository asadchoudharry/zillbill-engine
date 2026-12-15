package engine

// Login callback completion (BFF pattern). The Keycloak client
// "zillbill-engine" is confidential, so the browser cannot exchange the
// authorization code itself. The landing page POSTs {code, code_verifier,
// redirect_uri, nonce} here; the engine exchanges the code server-side
// with the client secret, verifies the id_token + access_token with the
// existing JWKS verifier, and sets a secure httpOnly session cookie.
// Tokens never reach browser JavaScript. Owner sessions are durable and
// are checked against the store on every request.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const sessionCookieName = "zillbill_session"
const staffCookieName = "zillbill_staff"

type session struct {
	Subject     string
	Email       string
	Name        string
	MasterAdmin bool
	ExpiresAt   time.Time
	SessionID   string
	IDHash      string
	CreatedAt   time.Time
	LastSeenAt  time.Time
	DeviceLabel string
	// Durable sessions are backed by the store; revocation there
	// (logout/reset) must win over this process's cache.
	Durable bool
}

type staffSession struct {
	Slug      string
	ExpiresAt time.Time
}

type authService struct {
	store    *Store
	cfg      OIDCConfig
	verifier *oidcVerifier
	mu       sync.Mutex
	sessions map[string]*session
	staff    map[string]*staffSession
	// SHA-256 of authorization codes already exchanged (replay guard;
	// Keycloak codes are single-use too, this rejects before exchange).
	usedCodes map[string]time.Time
}

func newAuthService(cfg OIDCConfig, verifier *oidcVerifier) *authService {
	return &authService{cfg: cfg, verifier: verifier,
		sessions: map[string]*session{}, staff: map[string]*staffSession{}, usedCodes: map[string]time.Time{}}
}

func (a *authService) configured() bool {
	return a.cfg.Issuer != "" && a.cfg.ClientID != "" && a.cfg.ClientSecret != ""
}

func (a *authService) tokenURL() string {
	if a.cfg.TokenURL != "" {
		return a.cfg.TokenURL
	}
	return a.cfg.Issuer + "/protocol/openid-connect/token"
}

func (a *authService) now() time.Time {
	if a.cfg.Now != nil {
		return a.cfg.Now()
	}
	return time.Now()
}

// Only the registered app/tenant roots may be redirect targets.
func validRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Host == "app."+TenantDomain || strings.HasSuffix(u.Host, "."+TenantDomain)
}

type callbackRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
	RedirectURI  string `json:"redirect_uri"`
	Nonce        string `json:"nonce"`
}

var errExchangeRejected = errors.New("code exchange rejected")

// exchange swaps the code at Keycloak. Any IdP rejection (bad/expired/
// replayed code, wrong verifier, wrong redirect) is errExchangeRejected;
// transport/config failures are returned as-is for a 502.
func (a *authService) exchange(in callbackRequest) (idToken, accessToken string, err error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {in.Code},
		"redirect_uri":  {in.RedirectURI},
		"code_verifier": {in.CodeVerifier},
		"client_id":     {a.cfg.ClientID},
	}
	req, err := http.NewRequest(http.MethodPost, a.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(a.cfg.ClientID, a.cfg.ClientSecret)
	client := a.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		return "", "", errExchangeRejected
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" || tok.IDToken == "" {
		return "", "", errExchangeRejected
	}
	return tok.IDToken, tok.AccessToken, nil
}

func (a *authService) handleCallback(w http.ResponseWriter, r *http.Request) {
	if !a.configured() {
		writeJSON(w, 503, map[string]string{"error": "login is not configured"})
		return
	}
	var in callbackRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil ||
		in.Code == "" || in.CodeVerifier == "" || !validRedirectURI(in.RedirectURI) {
		writeJSON(w, 400, map[string]string{"error": "invalid callback request"})
		return
	}
	// Replay guard: a code may be presented exactly once.
	sum := sha256.Sum256([]byte(in.Code))
	codeHash := hex.EncodeToString(sum[:])
	a.mu.Lock()
	now := a.now()
	for h, at := range a.usedCodes {
		if now.Sub(at) > 10*time.Minute {
			delete(a.usedCodes, h)
		}
	}
	if _, seen := a.usedCodes[codeHash]; seen {
		a.mu.Unlock()
		writeJSON(w, 401, map[string]string{"error": "authorization code already used"})
		return
	}
	a.usedCodes[codeHash] = now
	a.mu.Unlock()

	idToken, accessToken, err := a.exchange(in)
	if errors.Is(err, errExchangeRejected) {
		writeJSON(w, 401, map[string]string{"error": "login could not be completed, please try again"})
		return
	}
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "identity provider unavailable"})
		return
	}
	idClaims, err := a.verifier.Verify(idToken)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "invalid identity token"})
		return
	}
	if in.Nonce != "" && idClaims.Nonce != in.Nonce {
		writeJSON(w, 401, map[string]string{"error": "nonce mismatch"})
		return
	}
	if !validEmail(normalizeEmail(idClaims.Email)) || !idClaims.EmailVerified {
		writeJSON(w, 401, map[string]string{"error": "Verify your Rektrs ID email before signing in."})
		return
	}
	accessClaims, err := a.verifier.Verify(accessToken)
	if err != nil || accessClaims.Subject != idClaims.Subject {
		writeJSON(w, 401, map[string]string{"error": "invalid access token"})
		return
	}
	name := idClaims.Name
	if name == "" {
		name = idClaims.PreferredUsername
	}
	ttl := a.cfg.SessionTTL
	if ttl <= 0 {
		ttl = 8 * time.Hour
	}
	// Identity is verified once at login; the BFF session then lives for
	// its own TTL (Keycloak id/access tokens are short-lived by design).
	expires := now.Add(ttl)
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not create session"})
		return
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	sess := &session{SessionID: newID(), CreatedAt: now.UTC(), LastSeenAt: now.UTC(), DeviceLabel: requestDeviceLabel(r),
		Subject: idClaims.Subject, Email: normalizeEmail(idClaims.Email), Name: name,
		MasterAdmin: IsMasterAdmin(idClaims.Email), ExpiresAt: expires, Durable: true}
	if err := a.persistSession(id, sess, r); err != nil {
		writeJSON(w, 503, map[string]string{"error": "could not create session"})
		return
	}
	a.store.auditAuthBestEffort(sess.Email, "login", "success", a.now())
	setSessionCookie(w, id, expires, ttl)
	writeJSON(w, 200, a.authSessionView(r.Context(), sess))
}

func sessionView(s *session) map[string]any {
	return map[string]any{"authenticated": true, "email": s.Email, "name": s.Name,
		"master_admin": s.MasterAdmin, "expires_at": s.ExpiresAt.UTC().Format(time.RFC3339)}
}

// setSessionCookie writes the domain-wide session cookie and first expires
// any legacy host-only cookie of the same name. Browsers that visited
// app.zillbill.com before the Domain=.zillbill.com cookie existed carry
// BOTH cookies; the stale host-only one is sent first and shadowed the
// valid session, bouncing signed-in users back to /login forever while
// zillbill.com (which only receives the domain cookie) saw them signed in.
func setSessionCookie(w http.ResponseWriter, id string, expires time.Time, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: id, Path: "/", Domain: "." + TenantDomain,
		Expires: expires, MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookies(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", Domain: "." + TenantDomain, MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

var errSessionNotFound = errors.New("session not found")

// sessionFromRequestResult distinguishes an absent/expired/revoked cookie
// from an unavailable durable store. Callers must not turn storage failures
// into 401 or 403 responses.
func (a *authService) sessionFromRequestResult(r *http.Request) (*session, error) {
	for _, c := range r.Cookies() {
		if c.Name != sessionCookieName || c.Value == "" {
			continue
		}
		a.mu.Lock()
		sess := a.sessions[c.Value]
		a.mu.Unlock()
		if sess != nil && !a.now().After(sess.ExpiresAt) && !sess.Durable {
			return sess, nil
		}
		stored, err := a.loadStoredSessionResult(c.Value)
		if err != nil {
			if errors.Is(err, errSessionNotFound) {
				a.mu.Lock()
				delete(a.sessions, c.Value)
				a.mu.Unlock()
				continue
			}
			return nil, errAuthStoreUnavailable
		}
		return stored, nil
	}
	return nil, errSessionNotFound
}

// Compatibility helper for non-HTTP authorization probes; request handlers
// that emit status codes must use sessionFromRequestResult.
func (a *authService) sessionFromRequest(r *http.Request) *session {
	sess, _ := a.sessionFromRequestResult(r)
	return sess
}

func (a *authService) handleMe(w http.ResponseWriter, r *http.Request) {
	sess, err := a.sessionFromRequestResult(r)
	if errors.Is(err, errAuthStoreUnavailable) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Session service unavailable. Please retry."})
		return
	}
	if sess == nil {
		writeJSON(w, 401, map[string]any{"authenticated": false})
		return
	}
	writeJSON(w, 200, a.authSessionView(r.Context(), sess))
}

func (a *authService) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, lookupErr := a.sessionFromRequestResult(r)
	if errors.Is(lookupErr, errAuthStoreUnavailable) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not log out. Please retry."})
		return
	}
	ids := make([]string, 0, len(r.Cookies()))
	for _, c := range r.Cookies() {
		if c.Name == sessionCookieName && c.Value != "" { ids = append(ids, c.Value) }
	}
	// Revoke every presented host-only/domain duplicate atomically. On any
	// storage failure no cookie headers are emitted and the JSON store rolls
	// back the complete set; PostgreSQL commits all deletes together.
	if a.store == nil || a.store.deleteStoredSessions(ids) != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not log out. Please retry."})
		return
	}
	a.mu.Lock()
	for _, id := range ids { delete(a.sessions, id) }
	a.mu.Unlock()
	if sess != nil {
		a.store.auditAuthBestEffort(sess.Email, "logout", "success", a.now())
	}
	clearSessionCookies(w)
	writeJSON(w, 200, map[string]any{"authenticated": false})
}

// Staff PIN sessions: one tenant-scoped cookie so cashier/chef/waiter
// links open their surface without bouncing back to the dashboard.
func (a *authService) createStaffSession(w http.ResponseWriter, slug string) error {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	expires := a.now().Add(12 * time.Hour)
	a.mu.Lock()
	if a.staff == nil {
		a.staff = map[string]*staffSession{}
	}
	a.staff[id] = &staffSession{Slug: slug, ExpiresAt: expires}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: staffCookieName, Value: id, Path: "/", Domain: "." + TenantDomain,
		Expires: expires, MaxAge: int(time.Until(expires).Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (a *authService) staffSlug(r *http.Request) string {
	c, err := r.Cookie(staffCookieName)
	if err != nil || c.Value == "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ss := a.staff[c.Value]
	if ss == nil || a.now().After(ss.ExpiresAt) {
		delete(a.staff, c.Value)
		return ""
	}
	return ss.Slug
}
