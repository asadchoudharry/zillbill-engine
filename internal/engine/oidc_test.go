package engine

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func TestOIDCAdminJWT(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "test-kid-1"
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e := big.NewInt(int64(key.PublicKey.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": kid, "n": b64(key.PublicKey.N.Bytes()), "e": b64(e),
		}}})
	}))
	defer jwks.Close()

	issuer := "https://login.example.test/realms/zillbill"
	sign := func(email string, exp time.Time, aud string) string {
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"})
		pay, _ := json.Marshal(map[string]any{
			"iss": issuer, "sub": "u1", "aud": []string{aud, "account"},
			"exp": exp.Unix(), "email": email, "email_verified": true,
		})
		unsigned := b64(hdr) + "." + b64(pay)
		sum := sha256.Sum256([]byte(unsigned))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return unsigned + "." + b64(sig)
	}

	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(store, OIDCConfig{Issuer: issuer, Audience: "zillbill-engine", JWKSURL: jwks.URL})
	call := func(token, headerEmail string) int {
		req := httptest.NewRequest("GET", "/api/v1/admin/overview", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if headerEmail != "" {
			req.Header.Set("X-Admin-Email", headerEmail)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if got := call(sign(MasterAdminEmail, time.Now().Add(time.Hour), "zillbill-engine"), ""); got != 200 {
		t.Fatalf("master JWT want 200 got %d", got)
	}
	if got := call(sign("owner@restaurant.example", time.Now().Add(time.Hour), "zillbill-engine"), ""); got != 403 {
		t.Fatalf("non-master JWT want 403 got %d", got)
	}
	if got := call(sign(MasterAdminEmail, time.Now().Add(-time.Hour), "zillbill-engine"), ""); got != 401 {
		t.Fatalf("expired JWT want 401 got %d", got)
	}
	if got := call(sign(MasterAdminEmail, time.Now().Add(time.Hour), "other-client"), ""); got != 401 {
		t.Fatalf("wrong-aud JWT want 401 got %d", got)
	}
	if got := call("", MasterAdminEmail); got != 401 {
		t.Fatalf("header-only with issuer set want 401 got %d", got)
	}
	if got := call("not.a.jwt", ""); got != 401 {
		t.Fatalf("garbage JWT want 401 got %d", got)
	}
}
