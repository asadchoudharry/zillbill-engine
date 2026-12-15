package engine

// Zill Bill as OIDC issuer for the existing restaurant POS (owner
// ruling 2026-12-14: POS par bhi apna login, Rektrs login nahi).
// POS frontend/API OIDC_ISSUER ko https://api.zillbill.com/oidc par
// set karne se "Manager / Owner" sign-in hosted Zill Bill login se
// hoga: authorize yahan ata hai, session na ho to zillbill.com/login,
// session ho to code wapas POS callback par. Keycloak is flow mein
// kahin nahi. Signing key env file se ati hai
// (ZILLBILL_OIDC_ISSUER_KEY_FILE, PKCS8/PKCS1 PEM, 0600); na ho to
// process-lifetime key banti hai (restart par POS dobara login
// mangega, is liye production mein key file lazmi hai).

import (
	"crypto"
	"errors"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const oidcIssuer = "https://api." + TenantDomain + "/oidc"

type oidcCode struct {
	Email, Name, ClientID, RedirectURI, Challenge, Nonce string
	ExpiresAt                                            time.Time
}

type oidcIssuerService struct {
	auth  *authService
	key   *rsa.PrivateKey
	kid   string
	mu    sync.Mutex
	codes map[string]*oidcCode
}

func loadIssuerKey() *rsa.PrivateKey {
	if path := os.Getenv("ZILLBILL_OIDC_ISSUER_KEY_FILE"); path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if block, _ := pem.Decode(raw); block != nil {
				if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
					return k
				}
				if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
					if k, ok := parsed.(*rsa.PrivateKey); ok {
						return k
					}
				}
			}
		}
	}
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	return k
}

func registerOIDCIssuerRoutes(mux *http.ServeMux, auth *authService) {
	svc := &oidcIssuerService{auth: auth, key: loadIssuerKey(), kid: "zillbill-1", codes: map[string]*oidcCode{}}
	mux.HandleFunc("GET /oidc/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"issuer":                                oidcIssuer,
			"authorization_endpoint":                oidcIssuer + "/authorize",
			"token_endpoint":                        oidcIssuer + "/token",
			"jwks_uri":                              oidcIssuer + "/jwks",
			"userinfo_endpoint":                     oidcIssuer + "/userinfo",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"scopes_supported":                      []string{"openid", "profile", "email"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})
	mux.HandleFunc("GET /oidc/jwks", func(w http.ResponseWriter, r *http.Request) {
		pub := svc.key.PublicKey
		writeJSON(w, 200, map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": svc.kid,
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("GET /oidc/authorize", svc.authorize)
	mux.HandleFunc("POST /oidc/token", svc.token)
	mux.HandleFunc("GET /oidc/userinfo", svc.userinfo)
}

func validPOSRedirect(uri string) bool {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == TenantDomain || strings.HasSuffix(host, "."+TenantDomain)
}

func (svc *oidcIssuerService) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID, redirectURI := q.Get("client_id"), q.Get("redirect_uri")
	if q.Get("response_type") != "code" || clientID == "" || !validPOSRedirect(redirectURI) || q.Get("code_challenge") == "" {
		writeJSON(w, 400, map[string]string{"error": "invalid authorization request"})
		return
	}
	sess, lookupErr := svc.auth.sessionFromRequestResult(r)
	if errors.Is(lookupErr, errAuthStoreUnavailable) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Session service unavailable. Please retry."})
		return
	}
	if sess == nil {
		// Hosted Zill Bill login, phir wapas isi authorize par.
		back := oidcIssuer + "/authorize?" + r.URL.RawQuery
		http.Redirect(w, r, "https://"+TenantDomain+"/login?returnTo="+url.QueryEscape(back), http.StatusFound)
		return
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	code := base64.RawURLEncoding.EncodeToString(raw)
	svc.mu.Lock()
	svc.codes[code] = &oidcCode{Email: sess.Email, Name: sess.Name, ClientID: clientID,
		RedirectURI: redirectURI, Challenge: q.Get("code_challenge"), Nonce: q.Get("nonce"),
		ExpiresAt: time.Now().Add(5 * time.Minute)}
	svc.mu.Unlock()
	u, _ := url.Parse(redirectURI)
	vals := u.Query()
	vals.Set("code", code)
	if state := q.Get("state"); state != "" {
		vals.Set("state", state)
	}
	u.RawQuery = vals.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (svc *oidcIssuerService) signJWT(claims map[string]any) string {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": svc.kid})
	payload, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, svc.key, crypto.SHA256, digest[:])
	if err != nil {
		return ""
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (svc *oidcIssuerService) issueTokens(w http.ResponseWriter, email, name, clientID, nonce string) {
	now := time.Now()
	base := map[string]any{
		"iss": oidcIssuer, "sub": email, "aud": clientID,
		"email": email, "name": name, "preferred_username": email,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	if nonce != "" {
		base["nonce"] = nonce
	}
	idToken := svc.signJWT(base)
	access := svc.signJWT(base)
	refreshClaims := map[string]any{}
	for k, v := range base {
		refreshClaims[k] = v
	}
	refreshClaims["exp"] = now.Add(30 * 24 * time.Hour).Unix()
	delete(refreshClaims, "nonce")
	writeJSON(w, 200, map[string]any{
		"access_token": access, "id_token": idToken, "token_type": "Bearer",
		"refresh_token": svc.signJWT(refreshClaims),
		"expires_in":    3600, "scope": "openid profile email",
	})
}

func (svc *oidcIssuerService) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	grant := r.Form.Get("grant_type")
	if grant == "refresh_token" {
		// Refresh token = signed JWT we issued; verify signature+exp,
		// phir naya token. (POS refresh flow isi par chalta hai.)
		claims, ok := svc.verifyJWT(r.Form.Get("refresh_token"))
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		svc.issueTokens(w, claims["email"].(string), claims["name"].(string), claims["aud"].(string), "")
		return
	}
	if grant != "authorization_code" {
		writeJSON(w, 400, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	code := r.Form.Get("code")
	svc.mu.Lock()
	entry := svc.codes[code]
	delete(svc.codes, code)
	svc.mu.Unlock()
	if entry == nil || time.Now().After(entry.ExpiresAt) ||
		r.Form.Get("client_id") != entry.ClientID ||
		r.Form.Get("redirect_uri") != entry.RedirectURI {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	verifier := r.Form.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if verifier == "" || base64.RawURLEncoding.EncodeToString(sum[:]) != entry.Challenge {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	svc.issueTokens(w, entry.Email, entry.Name, entry.ClientID, entry.Nonce)
}

func (svc *oidcIssuerService) verifyJWT(token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&svc.key.PublicKey, crypto.SHA256, digest[:], sig) != nil {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil, false
	}
	if exp, ok := claims["exp"].(float64); !ok || time.Now().Unix() > int64(exp) {
		return nil, false
	}
	if _, ok := claims["email"].(string); !ok {
		return nil, false
	}
	if _, ok := claims["name"].(string); !ok {
		claims["name"] = ""
	}
	if _, ok := claims["aud"].(string); !ok {
		return nil, false
	}
	return claims, true
}

func (svc *oidcIssuerService) userinfo(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims, ok := svc.verifyJWT(token)
	if !ok {
		writeJSON(w, 401, map[string]string{"error": "invalid_token"})
		return
	}
	writeJSON(w, 200, map[string]any{"sub": claims["email"], "email": claims["email"], "name": claims["name"]})
}
