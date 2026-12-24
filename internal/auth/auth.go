package auth

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/domain"
)

type Principal struct {
	Subject string
	Method  string // api_key | oidc
	Scopes  map[string]bool
}

func (p Principal) HasScope(scope string) bool {
	if scope == "" {
		return true
	}
	return p.Scopes[scope] || p.Scopes["yarrr:admin"]
}

type ctxKey struct{}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

type jwkKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
}

type Authenticator struct {
	APIKey     string
	OIDC       config.OIDCConfig
	HTTPClient *http.Client

	mu       sync.RWMutex
	jwks     map[string]crypto.PublicKey
	jwksAt   time.Time
	jwksURI  string
}

func NewAuthenticator(apiKey string, oidc config.OIDCConfig, httpClient *http.Client) *Authenticator {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &Authenticator{
		APIKey:     apiKey,
		OIDC:       oidc,
		HTTPClient: httpClient,
		jwks:       make(map[string]crypto.PublicKey),
	}
}

// ProtectedResourceMetadata serves RFC 9728 metadata so MCP & HTTP clients discover Pocket ID OAuth.
func (a *Authenticator) ProtectedResourceMetadata(resourceURL string) map[string]any {
	authServers := []string{}
	if a.OIDC.Enabled && a.OIDC.IssuerURL != "" {
		authServers = append(authServers, strings.TrimRight(a.OIDC.IssuerURL, "/"))
	}
	return map[string]any{
		"resource":                 resourceURL,
		"authorization_servers":    authServers,
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"yarrr:read", "yarrr:write", "yarrr:admin"},
		"provider_kind":            a.OIDC.ProviderKind,
	}
}

func (a *Authenticator) AuthenticateRequest(r *http.Request) (Principal, error) {
	// 1. Constant-time API key auth
	if key := r.Header.Get("X-Api-Key"); key != "" && a.APIKey != "" {
		if subtle.ConstantTimeCompare([]byte(key), []byte(a.APIKey)) == 1 {
			return Principal{
				Subject: "owner:api-key",
				Method:  "api_key",
				Scopes:  map[string]bool{"yarrr:read": true, "yarrr:write": true, "yarrr:admin": true},
			}, nil
		}
		return Principal{}, errors.New("invalid api key")
	}

	// 2. Pocket ID / OIDC Bearer JWT auth
	authz := r.Header.Get("Authorization")
	if strings.HasPrefix(authz, "Bearer ") {
		if !a.OIDC.Enabled {
			return Principal{}, errors.New("oidc bearer auth not enabled")
		}
		tok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		return a.verifyJWT(r.Context(), tok)
	}

	return Principal{}, errors.New("missing authentication credentials")
}

func (a *Authenticator) Middleware(requiredScope string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := a.AuthenticateRequest(r)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			if a.OIDC.Enabled {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="/.well-known/oauth-protected-resource"`)
			}
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(domain.ErrorEnvelope{
				Error: domain.ErrorBody{Code: "unauthorized", Message: "authentication required", Retryable: false},
			})
			return
		}
		if requiredScope != "" && !p.HasScope(requiredScope) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(domain.ErrorEnvelope{
				Error: domain.ErrorBody{Code: "forbidden", Message: fmt.Sprintf("missing required scope %s", requiredScope), Retryable: false},
			})
			return
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, p)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *Authenticator) verifyJWT(ctx context.Context, token string) (Principal, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Principal{}, errors.New("malformed jwt")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Principal{}, err
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return Principal{}, err
	}

	if hdr.Alg != "RS256" && hdr.Alg != "EdDSA" {
		return Principal{}, fmt.Errorf("unsupported jwt alg %q", hdr.Alg)
	}
	pub, err := a.getPublicKey(ctx, hdr.Kid)
	if err != nil {
		return Principal{}, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Principal{}, err
	}
	signingInput := []byte(parts[0] + "." + parts[1])

	switch hdr.Alg {
	case "RS256":
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return Principal{}, errors.New("jwk is not RSA public key")
		}
		h := sha256.Sum256(signingInput)
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, h[:], sig); err != nil {
			return Principal{}, errors.New("invalid RS256 signature")
		}
	case "EdDSA":
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok {
			return Principal{}, errors.New("jwk is not Ed25519 public key")
		}
		if !ed25519.Verify(edPub, signingInput, sig) {
			return Principal{}, errors.New("invalid EdDSA signature")
		}
	default:
		return Principal{}, fmt.Errorf("unsupported jwt alg %q", hdr.Alg)
	}

	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Principal{}, err
	}
	var claims struct {
		Iss   string   `json:"iss"`
		Sub   string   `json:"sub"`
		Exp   int64    `json:"exp"`
		Nbf   int64    `json:"nbf"`
		Aud   any      `json:"aud"`
		Scope string   `json:"scope"`
		Scp   []string `json:"scp"`
	}
	if err := json.Unmarshal(claimBytes, &claims); err != nil {
		return Principal{}, err
	}
	if strings.TrimRight(claims.Iss, "/") != strings.TrimRight(a.OIDC.IssuerURL, "/") {
		return Principal{}, errors.New("jwt issuer mismatch")
	}
	nowUnix := time.Now().Unix()
	if claims.Exp <= nowUnix {
		return Principal{}, errors.New("jwt expired")
	}
	if claims.Nbf > 0 && claims.Nbf > nowUnix {
		return Principal{}, errors.New("jwt not yet valid (nbf)")
	}
	if a.OIDC.Audience != "" && !matchesAud(claims.Aud, a.OIDC.Audience) {
		return Principal{}, errors.New("jwt audience mismatch")
	}

	scopes := make(map[string]bool)
	for _, s := range strings.Fields(claims.Scope) {
		scopes[s] = true
	}
	for _, s := range claims.Scp {
		scopes[s] = true
	}
	return Principal{Subject: claims.Sub, Method: "oidc", Scopes: scopes}, nil
}

func matchesAud(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func (a *Authenticator) getPublicKey(ctx context.Context, kid string) (crypto.PublicKey, error) {
	a.mu.RLock()
	if time.Since(a.jwksAt) < 5*time.Minute {
		if k, ok := a.jwks[kid]; ok {
			a.mu.RUnlock()
			return k, nil
		}
		if kid == "" && len(a.jwks) == 1 {
			for _, k := range a.jwks {
				a.mu.RUnlock()
				return k, nil
			}
		}
	}
	a.mu.RUnlock()

	if err := a.refreshJWKS(ctx); err != nil {
		return nil, err
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if k, ok := a.jwks[kid]; ok {
		return k, nil
	}
	if kid == "" && len(a.jwks) == 1 {
		for _, k := range a.jwks {
			return k, nil
		}
	}
	return nil, fmt.Errorf("jwk kid %q not found", kid)
}

func (a *Authenticator) refreshJWKS(ctx context.Context) error {
	issuer := strings.TrimRight(a.OIDC.IssuerURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return err
	}
	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("oidc discovery HTTP %d", resp.StatusCode)
	}
	var disc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&disc); err != nil {
		return err
	}
	if disc.JWKSURI == "" {
		return errors.New("oidc discovery missing jwks_uri")
	}

	jReq, err := http.NewRequestWithContext(ctx, http.MethodGet, disc.JWKSURI, nil)
	if err != nil {
		return err
	}
	jResp, err := a.HTTPClient.Do(jReq)
	if err != nil {
		return err
	}
	defer jResp.Body.Close()
	var jwksDoc struct {
		Keys []jwkKey `json:"keys"`
	}
	if err := json.NewDecoder(jResp.Body).Decode(&jwksDoc); err != nil {
		return err
	}

	parsed := make(map[string]crypto.PublicKey)
	for _, k := range jwksDoc.Keys {
		switch k.Kty {
		case "RSA":
			nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
			eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
			if err1 != nil || err2 != nil {
				continue
			}
			eInt := 0
			for _, b := range eb {
				eInt = (eInt << 8) | int(b)
			}
			parsed[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eInt}
		case "OKP":
			if k.Crv == "Ed25519" {
				xb, err := base64.RawURLEncoding.DecodeString(k.X)
				if err == nil && len(xb) == ed25519.PublicKeySize {
					parsed[k.Kid] = ed25519.PublicKey(xb)
				}
			}
		}
	}

	a.mu.Lock()
	a.jwks = parsed
	a.jwksURI = disc.JWKSURI
	a.jwksAt = time.Now()
	a.mu.Unlock()
	return nil
}
