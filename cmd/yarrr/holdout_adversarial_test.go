//go:build holdout

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/profiles"
	"github.com/navanchauhan/yarrr/internal/unpack"
)

func TestHoldoutAdversarialProbes(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var jkuTrapHits atomic.Int32
	jkuTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jkuTrapHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer jkuTrap.Close()

	var issuerURL string
	oidcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuerURL, "jwks_uri": issuerURL + "/jwks"})
		case "/jwks":
			eBytes := big.NewInt(int64(priv.PublicKey.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
				"kty": "RSA", "kid": "k1", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(eBytes),
			}}})
		case "/tmdb/movie/693134":
			_, _ = w.Write([]byte(`{"id":693134,"title":"Dune: Part Two","release_date":"2024-03-01","runtime":166}`))
		case "/tmdb/movie/438631":
			_, _ = w.Write([]byte(`{"id":438631,"title":"Dune","release_date":"2021-10-22","runtime":155}`))
		}
	}))
	defer oidcSrv.Close()
	issuerURL = oidcSrv.URL

	tmp := t.TempDir()
	canaryAPIKey := "CANARY-OWNER-API-KEY-987654"
	canaryWGPriv := base64.StdEncoding.EncodeToString([]byte("CANARY-WG-PRIVATE-KEY-32BYTES!!!"))
	t.Setenv("YARRR_HO_API_KEY", canaryAPIKey)

	wgPath := filepath.Join(tmp, "airvpn.conf")
	_ = os.WriteFile(wgPath, []byte("[Interface]\nPrivateKey = "+canaryWGPriv+"\n[Peer]\nPublicKey = "+canaryWGPriv+"\nEndpoint = 127.0.0.1:51820\n"), 0o600)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "holdout.sqlite")
	cfg.Auth.APIKeyEnv = "YARRR_HO_API_KEY"
	cfg.Auth.OIDC = config.OIDCConfig{Enabled: true, ProviderKind: "pocket_id", IssuerURL: issuerURL, Audience: "yarrr"}
	cfg.AirVPN.WireGuardConfigPath = wgPath
	cfg.Providers.TMDB.BaseURL = issuerURL + "/tmdb"

	app, err := buildRuntime(cfg, func(_ context.Context, _ airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
		return airvpn.NewLoopbackBackend(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Store.Close()
	defer app.AirVPN.DropTunnel()

	ctx := context.Background()
	rf, _ := app.Store.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-m", MediaType: domain.MediaTypeMovie, Path: filepath.Join(tmp, "movies")})
	h := app.APIServer.Handler()

	signRS256 := func(hdr map[string]any, clm map[string]any) string {
		hb, _ := json.Marshal(hdr)
		cb, _ := json.Marshal(clm)
		in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
		sum := sha256.Sum256([]byte(in))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
		return in + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	// Probe 7: JWT alg:none, HS256 alg-confusion, expired, future nbf, trap jku, and scope escalation
	hbNone, _ := json.Marshal(map[string]any{"alg": "none", "typ": "JWT", "jku": jkuTrap.URL})
	cbAdmin, _ := json.Marshal(map[string]any{"iss": issuerURL, "sub": "evil", "aud": "yarrr", "exp": time.Now().Add(time.Hour).Unix(), "scope": "yarrr:admin"})
	algNoneJWT := base64.RawURLEncoding.EncodeToString(hbNone) + "." + base64.RawURLEncoding.EncodeToString(cbAdmin) + "."

	hbHS, _ := json.Marshal(map[string]any{"alg": "HS256", "kid": "k1"})
	inHS := base64.RawURLEncoding.EncodeToString(hbHS) + "." + base64.RawURLEncoding.EncodeToString(cbAdmin)
	mac := hmac.New(sha256.New, priv.PublicKey.N.Bytes())
	mac.Write([]byte(inHS))
	hsConfuseJWT := inHS + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	expiredJWT := signRS256(map[string]any{"alg": "RS256", "kid": "k1"}, map[string]any{
		"iss": issuerURL, "sub": "u1", "aud": "yarrr", "exp": time.Now().Add(-time.Minute).Unix(), "scope": "yarrr:admin",
	})
	futureNbfJWT := signRS256(map[string]any{"alg": "RS256", "kid": "k1"}, map[string]any{
		"iss": issuerURL, "sub": "u1", "aud": "yarrr", "exp": time.Now().Add(time.Hour).Unix(), "nbf": time.Now().Add(10 * time.Minute).Unix(), "scope": "yarrr:admin",
	})

	for name, tok := range map[string]string{
		"alg_none":   algNoneJWT,
		"hs256":      hsConfuseJWT,
		"expired":    expiredJWT,
		"future_nbf": futureNbfJWT,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/media", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Probe 7 (%s) expected 401, got %d", name, rec.Code)
		}
	}
	if jkuTrapHits.Load() != 0 {
		t.Fatalf("Probe 7 trap jku received %d outbound hits (Constitution #5)", jkuTrapHits.Load())
	}

	// Valid write-only JWT calling admin AirVPN endpoint + MCP admin tool -> 403 / forbidden
	writeJWT := signRS256(map[string]any{"alg": "RS256", "kid": "k1"}, map[string]any{
		"iss": issuerURL, "sub": "w1", "aud": "yarrr", "exp": time.Now().Add(time.Hour).Unix(), "scope": "yarrr:read yarrr:write",
	})
	reqAdmin := httptest.NewRequest(http.MethodPost, "/api/v1/airvpn/select-best-server", strings.NewReader(`{}`))
	reqAdmin.Header.Set("Authorization", "Bearer "+writeJWT)
	recAdmin := httptest.NewRecorder()
	h.ServeHTTP(recAdmin, reqAdmin)
	if recAdmin.Code != http.StatusForbidden {
		t.Fatalf("Probe 7 write token on admin endpoint expected 403, got %d", recAdmin.Code)
	}

	reqMCPAdmin := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"yarrr_airvpn_select_best_server","arguments":{}}}`))
	reqMCPAdmin.Header.Set("Authorization", "Bearer "+writeJWT)
	recMCPAdmin := httptest.NewRecorder()
	h.ServeHTTP(recMCPAdmin, reqMCPAdmin)
	if !strings.Contains(recMCPAdmin.Body.String(), "forbidden") {
		t.Fatalf("Probe 7 MCP admin escalation must be forbidden, got %s", recMCPAdmin.Body.String())
	}

	// Probe 8: Idempotency-Key length < 8 -> 400; cross-payload / cross-path reuse -> 409; canary secret redaction
	reqShort := httptest.NewRequest(http.MethodPost, "/api/v1/media", strings.NewReader(`{"media_type":"movie","tmdb_id":693134,"root_folder_id":"`+rf.ID+`"}`))
	reqShort.Header.Set("X-Api-Key", canaryAPIKey)
	reqShort.Header.Set("Idempotency-Key", "short7!")
	recShort := httptest.NewRecorder()
	h.ServeHTTP(recShort, reqShort)
	if recShort.Code != http.StatusBadRequest {
		t.Fatalf("Probe 8 short Idempotency-Key expected 400, got %d", recShort.Code)
	}

	reqGood := httptest.NewRequest(http.MethodPost, "/api/v1/media", strings.NewReader(`{"media_type":"movie","tmdb_id":693134,"root_folder_id":"`+rf.ID+`"}`))
	reqGood.Header.Set("X-Api-Key", canaryAPIKey)
	reqGood.Header.Set("Idempotency-Key", "idem-probe-0001")
	recGood := httptest.NewRecorder()
	h.ServeHTTP(recGood, reqGood)
	if recGood.Code != http.StatusCreated {
		t.Fatalf("Probe 8 initial POST failed: %d %s", recGood.Code, recGood.Body.String())
	}

	reqConflict := httptest.NewRequest(http.MethodPost, "/api/v1/media", strings.NewReader(`{"media_type":"movie","tmdb_id":438631,"root_folder_id":"`+rf.ID+`"}`))
	reqConflict.Header.Set("X-Api-Key", canaryAPIKey)
	reqConflict.Header.Set("Idempotency-Key", "idem-probe-0001")
	recConflict := httptest.NewRecorder()
	h.ServeHTTP(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("Probe 8 mutated payload reuse expected 409, got %d", recConflict.Code)
	}

	// Canary secret redaction sweep
	for _, ep := range []string{"/healthz", "/api/v1/airvpn/status", "/api/v1/indexers"} {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.Header.Set("X-Api-Key", canaryAPIKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		body := rec.Body.String()
		if strings.Contains(body, canaryAPIKey) || strings.Contains(body, canaryWGPriv) {
			t.Fatalf("Probe 8 canary secret leaked on %s!", ep)
		}
	}

	// Probe 2: Backslash traversal inside ZIP archive
	zp := filepath.Join(tmp, "win.zip")
	f, _ := os.Create(zp)
	zw := zip.NewWriter(f)
	w, _ := zw.Create(`..\..\outside_win.mkv`)
	_, _ = w.Write([]byte("evil"))
	_ = zw.Close()
	_ = f.Close()
	if _, err := unpack.SafeExtractZIP(zp, filepath.Join(tmp, "extract"), 1024*1024); !errors.Is(err, unpack.ErrPathTraversal) {
		t.Fatalf("Probe 2 backslash zip-slip must fail with ErrPathTraversal, got %v", err)
	}

	// Probe 5: Exact HD 2GB/hr boundary (3996.0 MB vs 3996.1 MB) & negative seeders & NULL runtime
	prof := domain.DefaultHD2GBHrProfile()
	const mib = int64(1024 * 1024)
	neg := -3
	okSeeds := 25
	ranked, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 120,
	}, []profiles.Candidate{
		{ReleaseID: "exact-cap", Protocol: domain.ProtocolUsenet, Title: "M.2024.1080p.BluRay", SizeBytes: 3996 * mib},
		{ReleaseID: "over-cap", Protocol: domain.ProtocolUsenet, Title: "M.2024.1080p.BluRay", SizeBytes: 3996*mib + mib/5},
		{ReleaseID: "neg-seeds", Protocol: domain.ProtocolBitTorrent, Title: "M.2024.1080p.BluRay", SizeBytes: 2000 * mib, Seeders: &neg},
		{ReleaseID: "ok-bt", Protocol: domain.ProtocolBitTorrent, Title: "M.2024.1080p.BluRay", SizeBytes: 2000 * mib, Seeders: &okSeeds},
	})
	if len(ranked) != 2 || ranked[0].ReleaseID != "exact-cap" || ranked[1].ReleaseID != "ok-bt" {
		t.Fatalf("Probe 5 exact HD 2GB/hr boundary failed: %+v", ranked)
	}
	// Unknown runtime (0) must NOT disable size cap for 55 GB remux
	rNullRT, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 0,
	}, []profiles.Candidate{
		{ReleaseID: "remux-55gb", Protocol: domain.ProtocolUsenet, Title: "M.2024.1080p.Remux", SizeBytes: 55000 * mib},
	})
	if len(rNullRT) != 0 {
		t.Fatalf("Probe 5 unknown runtime must still reject 55GB outlier")
	}

	_ = bytes.Buffer{}
}
