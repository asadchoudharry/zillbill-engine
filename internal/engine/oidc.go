package engine

// ZB-2 OIDC wiring: admin endpoints accept a Keycloak-issued JWT instead of
// trusting the X-Admin-Email header. Design:
//   - Issuer:   ZILLBILL_OIDC_ISSUER   (e.g. https://login.rektrs.com/realms/zillbill)
//   - Audience: ZILLBILL_OIDC_AUDIENCE (default "zillbill-engine"; the
//     zillbill-engine client carries an audience mapper for this value)
//   - Signature: RS256 only, verified against the issuer JWKS
//     (<issuer>/protocol/openid-connect/certs), kid-selected, cached 10 min.
//   - Claims: iss exact match, aud contains audience, exp/nbf checked,
//     email claim must be the master admin for admin endpoints.
//   - Header fallback: X-Admin-Email is honoured ONLY when no issuer is
//     configured (local dev / tests) or ZILLBILL_ALLOW_HEADER_ADMIN=1 is set
//     explicitly. It must never be enabled once the engine is public.

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type OIDCConfig struct {
	Issuer           string
	Audience         string
	AllowHeaderAdmin bool
	// Confidential client for the server-side code exchange (auth.go).
	// Secret comes from /etc/zillbill-engine/oidc.env, never the browser.
	ClientID     string
	ClientSecret string
	// TokenURL overrides the derived token endpoint (tests).
	TokenURL string
	// SessionTTL for the httpOnly session cookie; zero = 8h.
	SessionTTL time.Duration
	// JWKSURL overrides the derived certs endpoint (tests).
	JWKSURL string
	// HTTPClient overrides the JWKS fetch client (tests).
	HTTPClient *http.Client
	Now        func() time.Time
	// Rate limits per IP for public write endpoints; zero = defaults
	// (signup/demo 10/hour, login 30/10min), negative disables (tests).
	SignupRateLimit int
	DemoRateLimit   int
	LoginRateLimit  int
	// LeadWebhookToken authenticates the public website lead webhook
	// (LEAD_WEBHOOK_AUTH_TOKEN on the website server). Empty = endpoint off.
	LeadWebhookToken string
	// AuthMode: own | both | keycloak (ZILLBILL_AUTH_MODE). Default both:
	// hosted login first, Rektrs ID optional. keycloak = rollback.
	AuthMode           string
	AuthMailer         Mailer
	TurnstileSiteKey   string
	TurnstileSecretKey string
	TurnstileVerifyURL string // test override only; production uses Cloudflare
}

func OIDCConfigFromEnv() OIDCConfig {
	aud := os.Getenv("ZILLBILL_OIDC_AUDIENCE")
	if aud == "" {
		aud = "zillbill-engine"
	}
	return OIDCConfig{
		Issuer:           strings.TrimRight(os.Getenv("ZILLBILL_OIDC_ISSUER"), "/"),
		Audience:         aud,
		ClientID:         os.Getenv("ZILLBILL_OIDC_CLIENT_ID"),
		ClientSecret:     os.Getenv("ZILLBILL_OIDC_CLIENT_SECRET"),
		AllowHeaderAdmin: os.Getenv("ZILLBILL_ALLOW_HEADER_ADMIN") == "1",
		// Internal deployments may fetch JWKS over loopback while the
		// issuer claim stays the public URL (ZB-2: realm not yet public).
		JWKSURL:            os.Getenv("ZILLBILL_OIDC_JWKS_URL"),
		LeadWebhookToken:   os.Getenv("ZILLBILL_LEAD_WEBHOOK_TOKEN"),
		AuthMode:           envOr("ZILLBILL_AUTH_MODE", os.Getenv("AUTH_MODE")),
		TurnstileSiteKey:   os.Getenv("ZILLBILL_TURNSTILE_SITE_KEY"),
		TurnstileSecretKey: os.Getenv("ZILLBILL_TURNSTILE_SECRET_KEY"),
	}
}

type jwtClaims struct {
	Issuer            string          `json:"iss"`
	Subject           string          `json:"sub"`
	Audience          json.RawMessage `json:"aud"`
	ExpiresAt         int64           `json:"exp"`
	NotBefore         int64           `json:"nbf"`
	Email             string          `json:"email"`
	EmailVerified     bool            `json:"email_verified"`
	Name              string          `json:"name"`
	PreferredUsername string          `json:"preferred_username"`
	Nonce             string          `json:"nonce"`
}

func (c *jwtClaims) audiences() []string {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil && one != "" {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(c.Audience, &many)
	return many
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type oidcVerifier struct {
	cfg     OIDCConfig
	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

func newOIDCVerifier(cfg OIDCConfig) *oidcVerifier {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &oidcVerifier{cfg: cfg, keys: map[string]*rsa.PublicKey{}}
}

func (v *oidcVerifier) jwksURL() string {
	if v.cfg.JWKSURL != "" {
		return v.cfg.JWKSURL
	}
	return v.cfg.Issuer + "/protocol/openid-connect/certs"
}

func (v *oidcVerifier) key(kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok && v.cfg.Now().Sub(v.fetched) < 10*time.Minute {
		return k, nil
	}
	client := v.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Get(v.jwksURL())
	if err != nil {
		return nil, fmt.Errorf("jwks fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("jwks fetch: status %d", resp.StatusCode)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("jwks decode: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		e := 0
		for _, b := range eb {
			e = e<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}
	}
	v.keys = keys
	v.fetched = v.cfg.Now()
	k, ok := v.keys[kid]
	if !ok {
		return nil, errors.New("unknown kid")
	}
	return k, nil
}

// Verify checks signature + registered claims and returns the claims.
func (v *oidcVerifier) Verify(token string) (*jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("malformed header")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &hdr) != nil || hdr.Alg != "RS256" || hdr.Kid == "" {
		return nil, errors.New("unsupported alg or missing kid")
	}
	key, err := v.key(hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed signature")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("bad signature")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed payload")
	}
	var claims jwtClaims
	if err := json.Unmarshal(pb, &claims); err != nil {
		return nil, errors.New("malformed claims")
	}
	now := v.cfg.Now().Unix()
	if claims.Issuer != v.cfg.Issuer {
		return nil, errors.New("wrong issuer")
	}
	audOK := false
	for _, a := range claims.audiences() {
		if a == v.cfg.Audience {
			audOK = true
		}
	}
	if !audOK {
		return nil, errors.New("wrong audience")
	}
	if claims.ExpiresAt <= now {
		return nil, errors.New("token expired")
	}
	if claims.NotBefore > now+60 {
		return nil, errors.New("token not yet valid")
	}
	return &claims, nil
}
