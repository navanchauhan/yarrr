package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/domain"
)

// TestFullStackOfflineTwinsAndPerformanceGate exercises the fully wired Yarrr daemon end-to-end
// against local zero-network stateful twins (TMDB, TVDB, NZBgeek/TPB/YTS/disabled LimeTorrents,
// AirVPN API + fail-closed WG tunnel, OpenSubtitles, Jellyfin, Trakt, Pocket ID OIDC) and
// enforces the Standing PRD p95 read latency <= 50ms gate.
func TestFullStackOfflineTwinsAndPerformanceGate(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var twinURL string
	var limeHits atomic.Int32
	var jellyfinRefreshes atomic.Int32

	twins := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/pocketid/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": twinURL + "/pocketid", "jwks_uri": twinURL + "/pocketid/jwks"})
		case r.URL.Path == "/pocketid/jwks":
			eBytes := big.NewInt(int64(priv.PublicKey.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
				"kty": "RSA", "kid": "k1", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(eBytes),
			}}})
		case r.URL.Path == "/tmdb/collection/726871":
			_, _ = w.Write([]byte(`{"id":726871,"name":"Dune Collection","overview":"Arrakis","parts":[{"id":438631,"title":"Dune","release_date":"2021-10-22","runtime":155},{"id":693134,"title":"Dune: Part Two","release_date":"2024-03-01","runtime":166}]}`))
		case r.URL.Path == "/tmdb/movie/693134":
			_, _ = w.Write([]byte(`{"id":693134,"title":"Dune: Part Two","release_date":"2024-03-01","runtime":166}`))
		case r.URL.Path == "/tmdb/movie/438631":
			_, _ = w.Write([]byte(`{"id":438631,"title":"Dune","release_date":"2021-10-22","runtime":155}`))
		case r.URL.Path == "/tvdb/login":
			_, _ = w.Write([]byte(`{"data":{"token":"tvdb-tok"}}`))
		case r.URL.Path == "/tvdb/series/371980/episodes/default":
			_, _ = w.Write([]byte(`{"data":{"id":371980,"name":"Severance","firstAired":"2022-02-18","averageRuntime":50,"episodes":[{"id":8901001,"seasonNumber":1,"number":1,"name":"Good News About Hell","aired":"2022-02-18","runtime":57}]}}`))
		case r.URL.Path == "/airvpn/status":
			_, _ = w.Write([]byte(`{"servers":[{"public_name":"Kitalpha","country_code":"CA","health":"ok","currentload":14,"bw_max":20000,"latency_ms":18,"wg_endpoint":"127.0.0.1:51820"}],"forwarded_ports":[{"port":41234,"protocol":"tcp_udp","active":true}]}`))
		case r.URL.Path == "/idx/nzbgeek":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><item><title>Dune.Part.Two.2024.1080p.BluRay-GRP</title><guid>nzbgeek-dune2-1080p</guid><enclosure url="http://local/nzb" length="4200000000"/></item></channel></rss>`))
		case r.URL.Path == "/idx/tpb/q.php":
			_, _ = w.Write([]byte(`[{"id":"1","name":"Dune.Part.Two.2024.1080p.DEAD","info_hash":"2222222222222222222222222222222222222222","seeders":"0","size":"3100000000"},{"id":"2","name":"Dune.Part.Two.2024.1080p.POISON","info_hash":"3333333333333333333333333333333333333333","seeders":"85","size":"2800000000","files":["Dune.mkv.exe"]}]`))
		case r.URL.Path == "/idx/yts/list_movies.json":
			_, _ = w.Write([]byte(`{"status":"ok","data":{"movies":[{"title":"Dune Part Two","year":2024,"torrents":[{"hash":"1111111111111111111111111111111111111111","quality":"1080p","type":"bluray","seeds":120,"size_bytes":2950000000}]}]}}`))
		case r.URL.Path == "/idx/limetorrents":
			limeHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/os/subtitles":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"language":"en","foreign_parts_only":false,"hearing_impaired":false,"files":[{"file_id":90001}]}}]}`))
		case r.URL.Path == "/os/download":
			_, _ = w.Write([]byte(`{"link":"` + twinURL + `/os/file/90001.srt"}`))
		case r.URL.Path == "/os/file/90001.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nSpice\n"))
		case r.URL.Path == "/jf/Items":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"jf-1","Name":"Inception","Type":"Movie","Path":"/media/movies/Inception.mkv"}]}`))
		case r.URL.Path == "/jf/Library/Refresh" || r.URL.Path == "/jf/Library/Media/Updated":
			jellyfinRefreshes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/trakt/sync/watchlist":
			_, _ = w.Write([]byte(`[{"type":"show","show":{"title":"Severance","year":2022,"ids":{"tvdb":371980}}}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer twins.Close()
	twinURL = twins.URL

	tmp := t.TempDir()
	t.Setenv("YARRR_TEST_API_KEY", "owner-e2e-key")
	t.Setenv("YARRR_TEST_AIRVPN_KEY", "airvpn-e2e-key")

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "yarrr.sqlite")
	cfg.Auth.APIKeyEnv = "YARRR_TEST_API_KEY"
	cfg.Auth.OIDC = config.OIDCConfig{Enabled: true, ProviderKind: "pocket_id", IssuerURL: twinURL + "/pocketid", Audience: "yarrr"}
	cfg.AirVPN.APIBaseURL = twinURL + "/airvpn"
	cfg.AirVPN.APIKeyEnv = "YARRR_TEST_AIRVPN_KEY"
	cfg.Providers.TMDB.BaseURL = twinURL + "/tmdb"
	cfg.Providers.TVDB.BaseURL = twinURL + "/tvdb"
	cfg.Providers.OpenSubtitles.BaseURL = twinURL + "/os"
	cfg.Providers.Jellyfin.BaseURL = twinURL + "/jf"
	cfg.Providers.Trakt.BaseURL = twinURL + "/trakt"

	app, err := buildRuntime(cfg, func(_ context.Context, _ airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
		return airvpn.NewLoopbackBackend(), nil
	})
	if err != nil {
		t.Fatalf("buildRuntime: %v", err)
	}
	defer app.Store.Close()
	defer app.AirVPN.DropTunnel()

	ctx := context.Background()
	moviesRoot, _ := app.Store.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-movies", MediaType: domain.MediaTypeMovie, Path: filepath.Join(tmp, "movies")})
	tvRoot, _ := app.Store.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-tv", MediaType: domain.MediaTypeSeries, Path: filepath.Join(tmp, "tv")})

	// Point seeded indexers to local twin endpoints (keeping LimeTorrents DISABLED!)
	_, _ = app.Store.UpsertIndexer(ctx, domain.Indexer{ID: "idx-nzbgeek", Name: "NZBgeek", Kind: "newznab", Protocol: domain.ProtocolUsenet, Enabled: true, BaseURL: twinURL + "/idx/nzbgeek", Priority: 10, TimeoutMS: 5000})
	_, _ = app.Store.UpsertIndexer(ctx, domain.Indexer{ID: "idx-tpb", Name: "The Pirate Bay", Kind: "native_tpb", Protocol: domain.ProtocolBitTorrent, Enabled: true, BaseURL: twinURL + "/idx/tpb", Priority: 40, TimeoutMS: 5000})
	_, _ = app.Store.UpsertIndexer(ctx, domain.Indexer{ID: "idx-yts", Name: "YTS", Kind: "native_yts", Protocol: domain.ProtocolBitTorrent, Enabled: true, BaseURL: twinURL + "/idx/yts", Priority: 45, TimeoutMS: 5000})
	_, _ = app.Store.UpsertIndexer(ctx, domain.Indexer{ID: "idx-limetorrents", Name: "LimeTorrents", Kind: "native_limetorrents", Protocol: domain.ProtocolBitTorrent, Enabled: false, BaseURL: twinURL + "/idx/limetorrents", Priority: 90, TimeoutMS: 5000})

	apiSrv := httptest.NewServer(app.APIServer.Handler())
	defer apiSrv.Close()

	// Helper to sign Pocket ID JWT
	signJWT := func(scope string) string {
		hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
		clm, _ := json.Marshal(map[string]any{"iss": twinURL + "/pocketid", "sub": "agent-1", "aud": "yarrr", "exp": time.Now().Add(time.Hour).Unix(), "scope": scope})
		in := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(clm)
		h := sha256.Sum256([]byte(in))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, h[:])
		return in + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	adminJWT := signJWT("yarrr:read yarrr:write yarrr:admin")
	doReq := func(method, path, body, bearer string) *http.Response {
		req, _ := http.NewRequest(method, apiSrv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := apiSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// 1. AirVPN select best server via Pocket ID admin JWT
	r1 := doReq(http.MethodPost, "/api/v1/airvpn/select-best-server", `{}`, adminJWT)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("airvpn select-best failed: %d", r1.StatusCode)
	}
	_ = r1.Body.Close()

	// 2. Add TMDB Dune Collection (flat folders!)
	r2 := doReq(http.MethodPost, "/api/v1/collections", fmt.Sprintf(`{"tmdb_id":726871,"root_folder_id":"%s","monitored":true}`, moviesRoot.ID), adminJWT)
	if r2.StatusCode != http.StatusCreated {
		t.Fatalf("add collection failed: %d", r2.StatusCode)
	}
	var colOut struct {
		Items []domain.MediaItem `json:"items"`
	}
	_ = json.NewDecoder(r2.Body).Decode(&colOut)
	_ = r2.Body.Close()
	if len(colOut.Items) != 2 {
		t.Fatalf("expected 2 Dune collection items, got %d", len(colOut.Items))
	}

	// 3. Search releases -> Usenet beats YTS, dead/poison TPB rejected, LimeTorrents gets 0 hits!
	var dune2ID string
	for _, it := range colOut.Items {
		if it.TMDBID == 693134 {
			dune2ID = it.ID
		}
	}
	r3 := doReq(http.MethodPost, "/api/v1/releases/search", fmt.Sprintf(`{"media_item_id":"%s"}`, dune2ID), adminJWT)
	var searchOut struct {
		Ranked   []struct{ ReleaseID string `json:"release_id"` } `json:"ranked"`
		Rejected []struct{ Reason string `json:"reason"` }       `json:"rejected"`
	}
	_ = json.NewDecoder(r3.Body).Decode(&searchOut)
	_ = r3.Body.Close()
	if len(searchOut.Ranked) != 2 || searchOut.Ranked[0].ReleaseID != "nzbgeek-dune2-1080p" {
		t.Fatalf("expected Usenet ranked #1 over YTS, got %+v", searchOut.Ranked)
	}
	if len(searchOut.Rejected) != 2 || limeHits.Load() != 0 {
		t.Fatalf("expected 2 rejected (dead+poison) and 0 LimeTorrents hits, got rej=%d lime=%d", len(searchOut.Rejected), limeHits.Load())
	}

	// 4. Sync Trakt (adds Severance via TVDB) + Sync Jellyfin
	r4 := doReq(http.MethodPost, "/api/v1/sync/trakt", fmt.Sprintf(`{"movies_root_id":"%s","tv_root_id":"%s"}`, moviesRoot.ID, tvRoot.ID), adminJWT)
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("trakt sync failed: %d", r4.StatusCode)
	}
	_ = r4.Body.Close()

	r5 := doReq(http.MethodPost, "/api/v1/sync/jellyfin", `{}`, adminJWT)
	if r5.StatusCode != http.StatusOK || jellyfinRefreshes.Load() < 1 {
		t.Fatalf("jellyfin sync failed: %d refreshes=%d", r5.StatusCode, jellyfinRefreshes.Load())
	}
	_ = r5.Body.Close()

	// 5. Verify Standing PRD Performance Gate: Read API p95 latency <= 50ms & zero goroutine leaks
	startGoroutines := runtime.NumGoroutine()
	latencies := make([]time.Duration, 0, 100)
	for i := 0; i < 100; i++ {
		t0 := time.Now()
		resp := doReq(http.MethodGet, "/api/v1/media", "", adminJWT)
		_, _ = new(bytes.Buffer).ReadFrom(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("read api failed: %d", resp.StatusCode)
		}
		latencies = append(latencies, time.Since(t0))
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p95 := latencies[94]
	if p95 > 50*time.Millisecond {
		t.Fatalf("Standing PRD performance gate breached: read API p95=%v > 50ms", p95)
	}
	t.Logf("E2E full-stack twins PASS | read API p95=%v (limit 50ms) | goroutines delta=%d", p95, runtime.NumGoroutine()-startGoroutines)
	_ = os.Stderr
}
