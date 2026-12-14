package engine

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Fake Keycloak: JWKS + token endpoint enforcing code, PKCE verifier,
// redirect_uri and client-secret Basic auth, single-use codes.
func TestAuthCallbackExchange(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "test-kid-auth"
	issuer := "https://login.example.test/realms/zillbill"
	sign := func(nonce string) string {
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"})
		pay, _ := json.Marshal(map[string]any{
			"iss": issuer, "sub": "u-42", "aud": "zillbill-engine",
			"exp":   time.Now().Add(5 * time.Minute).Unix(),
			"email": "owner@restaurant.example", "email_verified": true, "name": "Test Owner", "nonce": nonce,
		})
		unsigned := b64(hdr) + "." + b64(pay)
		sum := sha256.Sum256([]byte(unsigned))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return unsigned + "." + b64(sig)
	}
	verifier := "test-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	_ = challenge                 // fake IdP recomputes from the presented verifier
	issued := map[string]string{} // code -> expected verifier
	nonceFor := map[string]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("/certs", func(w http.ResponseWriter, r *http.Request) {
		e := big.NewInt(int64(key.PublicKey.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": kid, "n": b64(key.PublicKey.N.Bytes()), "e": b64(e),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if !ok || id != "zillbill-engine" || secret != "test-secret" {
			w.WriteHeader(401)
			return
		}
		_ = r.ParseForm()
		code := r.Form.Get("code")
		wantVerifier, known := issued[code]
		if !known || r.Form.Get("grant_type") != "authorization_code" ||
			r.Form.Get("code_verifier") != wantVerifier ||
			r.Form.Get("redirect_uri") != "https://app.zillbill.com/" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		delete(issued, code) // single-use
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": sign(""), "id_token": sign(nonceFor[code]),
			"token_type": "Bearer", "expires_in": 300,
		})
	})
	idp := httptest.NewServer(mux)
	defer idp.Close()

	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	h := HandlerWithConfig(store, OIDCConfig{
		Issuer: issuer, Audience: "zillbill-engine",
		ClientID: "zillbill-engine", ClientSecret: "test-secret",
		JWKSURL: idp.URL + "/certs", TokenURL: idp.URL + "/token",
		LoginRateLimit: -1,
	})
	call := func(path string, body any, cookie string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		method := "POST"
		if body == nil {
			method = "GET"
		}
		req := httptest.NewRequest(method, path, &buf)
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	cb := func(code, ver, nonce string) *httptest.ResponseRecorder {
		return call("/api/v1/auth/callback", map[string]string{
			"code": code, "code_verifier": ver,
			"redirect_uri": "https://app.zillbill.com/", "nonce": nonce,
		}, "")
	}

	// Happy path: session cookie httpOnly+Secure, user view, /me, logout.
	issued["code-good"] = verifier
	nonceFor["code-good"] = "nonce-1"
	rec := cb("code-good", verifier, "nonce-1")
	if rec.Code != 200 {
		t.Fatalf("callback want 200 got %d body %s", rec.Code, rec.Body)
	}
	setCookie := strings.Join(rec.Header().Values("Set-Cookie"), "\n")
	for _, want := range []string{"zillbill_session=", "HttpOnly", "Secure", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(setCookie, want) {
			t.Fatalf("cookie missing %q in %q", want, setCookie)
		}
	}
	if strings.Contains(rec.Body.String(), "test-secret") || strings.Contains(rec.Body.String(), "access_token") {
		t.Fatal("secret/token leaked in callback response")
	}
	var view map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &view)
	if view["authenticated"] != true || view["email"] != "owner@restaurant.example" || view["name"] != "Test Owner" {
		t.Fatalf("bad session view %v", view)
	}
	cookie := "zillbill_session=" + sessionCookieValue(t, rec)
	if rec := call("/api/v1/auth/me", nil, cookie); rec.Code != 200 {
		t.Fatalf("me want 200 got %d", rec.Code)
	}
	if rec := call("/api/v1/auth/me", nil, ""); rec.Code != 401 {
		t.Fatalf("me without cookie want 401 got %d", rec.Code)
	}
	if rec := call("/api/v1/auth/logout", map[string]string{}, cookie); rec.Code != 200 {
		t.Fatalf("logout want 200 got %d", rec.Code)
	}
	if rec := call("/api/v1/auth/me", nil, cookie); rec.Code != 401 {
		t.Fatalf("me after logout want 401 got %d", rec.Code)
	}

	// Replay of the same code: rejected by engine guard before exchange.
	if rec := cb("code-good", verifier, "nonce-1"); rec.Code != 401 {
		t.Fatalf("replay want 401 got %d", rec.Code)
	}
	// Wrong code.
	if rec := cb("code-nope", verifier, "nonce-1"); rec.Code != 401 {
		t.Fatalf("wrong code want 401 got %d", rec.Code)
	}
	// Wrong verifier.
	issued["code-verifier"] = verifier
	nonceFor["code-verifier"] = "nonce-2"
	if rec := cb("code-verifier", "wrong-verifier-value-0123456789-abcdefghij", "nonce-2"); rec.Code != 401 {
		t.Fatalf("wrong verifier want 401 got %d", rec.Code)
	}
	// Nonce mismatch (IdP issued for a different nonce).
	issued["code-nonce"] = verifier
	nonceFor["code-nonce"] = "nonce-real"
	if rec := cb("code-nonce", verifier, "nonce-forged"); rec.Code != 401 {
		t.Fatalf("nonce mismatch want 401 got %d", rec.Code)
	}
	// Redirect URI outside the allowlist never reaches the IdP.
	rec = call("/api/v1/auth/callback", map[string]string{
		"code": "code-x", "code_verifier": verifier,
		"redirect_uri": "https://evil.example/", "nonce": "n",
	}, "")
	if rec.Code != 400 {
		t.Fatalf("bad redirect want 400 got %d", rec.Code)
	}
	// Missing fields.
	if rec := cb("", "", ""); rec.Code != 400 {
		t.Fatalf("empty callback want 400 got %d", rec.Code)
	}
}
