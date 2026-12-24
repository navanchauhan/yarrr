package auth_test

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

	"github.com/navanchauhan/yarrr/internal/auth"
	"github.com/navanchauhan/yarrr/internal/config"
)

func signRS256(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	clmJSON, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(clmJSON)
	h := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestPocketIDOIDCAndAPIKeyScopes(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var issuerURL string
	oidcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":   issuerURL,
				"jwks_uri": issuerURL + "/.well-known/jwks.json",
			})
		case "/.well-known/jwks.json":
			eBytes := big.NewInt(int64(priv.PublicKey.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA", "kid": "pocket-k1", "alg": "RS256",
					"n": base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(eBytes),
				}},
			})
		}
	}))
	defer oidcSrv.Close()
	issuerURL = oidcSrv.URL

	authenticator := auth.NewAuthenticator("owner-key-123", config.OIDCConfig{
		Enabled: true, ProviderKind: "pocket_id", IssuerURL: issuerURL, Audience: "yarrr",
	}, oidcSrv.Client())

	readHandler := authenticator.Middleware("yarrr:read", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	writeHandler := authenticator.Middleware("yarrr:write", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))

	// AUTH-01: unauthenticated -> 401
	rec := httptest.NewRecorder()
	readHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/media", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("AUTH-01 expected 401, got %d", rec.Code)
	}

	// AUTH-02: Pocket ID readonly JWT -> 200 on read, 403 on write
	roJWT := signRS256(t, priv, "pocket-k1", map[string]any{
		"iss": issuerURL, "sub": "agent-readonly-002", "aud": "yarrr",
		"exp": time.Now().Add(time.Hour).Unix(), "scope": "yarrr:read",
	})
	reqGet := httptest.NewRequest(http.MethodGet, "/api/v1/media", nil)
	reqGet.Header.Set("Authorization", "Bearer "+roJWT)
	recGet := httptest.NewRecorder()
	readHandler.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("AUTH-02 expected 200 on read, got %d", recGet.Code)
	}

	reqPost := httptest.NewRequest(http.MethodPost, "/api/v1/media", nil)
	reqPost.Header.Set("Authorization", "Bearer "+roJWT)
	recPost := httptest.NewRecorder()
	writeHandler.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusForbidden {
		t.Fatalf("AUTH-02 expected 403 on write with readonly JWT, got %d", recPost.Code)
	}

	// API key grants full owner access
	reqKey := httptest.NewRequest(http.MethodPost, "/api/v1/media", nil)
	reqKey.Header.Set("X-Api-Key", "owner-key-123")
	recKey := httptest.NewRecorder()
	writeHandler.ServeHTTP(recKey, reqKey)
	if recKey.Code != http.StatusCreated {
		t.Fatalf("expected 201 with valid X-Api-Key, got %d", recKey.Code)
	}
}
