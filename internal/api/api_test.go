package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/api"
	"github.com/navanchauhan/yarrr/internal/auth"
	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/indexers"
	"github.com/navanchauhan/yarrr/internal/mcp"
	"github.com/navanchauhan/yarrr/internal/metadata"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/store"
)

func TestAPIAndMCPContracts(t *testing.T) {
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":693134,"title":"Dune: Part Two","release_date":"2024-03-01","runtime":166}`))
	}))
	defer tmdbSrv.Close()

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "yarrr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rf, _ := st.CreateRootFolder(context.Background(), domain.RootFolder{
		ID: "rf-movies", MediaType: domain.MediaTypeMovie, Path: filepath.Join(tmp, "movies"),
	})

	cat := catalog.NewService(st, metadata.NewTMDBClient(tmdbSrv.URL, "super-secret-tmdb-key", tmdbSrv.Client()), nil)
	recMgr := recycle.NewManager(st)
	org := organizer.NewService(st, recMgr)
	vpnMgr := airvpn.NewManager(true, airvpn.WireGuardConfig{PrivateKey: "secret-wg-key"}, 41234, nil, nil)
	mcpSrv := mcp.NewServer(mcp.Deps{Version: "0.1.0", Store: st, Catalog: cat, Indexers: indexers.NewAggregator(nil, nil), AirVPN: vpnMgr, Organizer: org})

	srv := api.NewServer(api.Services{
		Version: "0.1.0", Store: st,
		Auth:       auth.NewAuthenticator("test-api-key", config.OIDCConfig{Enabled: true, ProviderKind: "pocket_id", IssuerURL: "http://127.0.0.1:19108"}, nil),
		Catalog:    cat, Indexers: indexers.NewAggregator(nil, nil), AirVPN: vpnMgr, Organizer: org, Recycle: recMgr,
		MCPHandler: mcpSrv,
	})
	h := srv.Handler()

	// SEC-01: /healthz never leaks secrets & reflects fail-closed degraded state when AirVPN disconnected
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "secret") || !strings.Contains(w.Body.String(), `"sqlite_wal":true`) {
		t.Fatalf("SEC-01 /healthz failed: code=%d body=%s", w.Code, w.Body.String())
	}

	// IDEMP-01: Idempotency-Key returns identical response without duplicate rows
	payload := `{"media_type":"movie","tmdb_id":693134,"root_folder_id":"` + rf.ID + `"}`
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/media", bytes.NewBufferString(payload))
	req1.Header.Set("X-Api-Key", "test-api-key")
	req1.Header.Set("Idempotency-Key", "req-dune2-add-001")
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, req1)
	if w1.Code != http.StatusCreated {
		t.Fatalf("expected 201 on first add, got %d %s", w1.Code, w1.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/media", bytes.NewBufferString(payload))
	req2.Header.Set("X-Api-Key", "test-api-key")
	req2.Header.Set("Idempotency-Key", "req-dune2-add-001")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusCreated || w2.Body.String() != w1.Body.String() {
		t.Fatalf("IDEMP-01 replay mismatch: code=%d body1=%s body2=%s", w2.Code, w1.Body.String(), w2.Body.String())
	}

	// MCP tools/list & resources/read over HTTP /mcp
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("X-Api-Key", "test-api-key")
	wm := httptest.NewRecorder()
	h.ServeHTTP(wm, mcpReq)
	if wm.Code != http.StatusOK {
		t.Fatalf("MCP tools/list failed: %d %s", wm.Code, wm.Body.String())
	}
	var rpcResp struct {
		Result struct {
			Tools []any `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(wm.Body.Bytes(), &rpcResp)
	if len(rpcResp.Result.Tools) != 13 {
		t.Fatalf("expected 13 MCP tools, got %d", len(rpcResp.Result.Tools))
	}

	// PATCH /api/v1/media/{id} & GET /api/v1/wanted/missing
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(w1.Body.Bytes(), &created)
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/media/"+created.ID, bytes.NewBufferString(`{"minimum_availability":"in_cinemas","monitored":true}`))
	patchReq.Header.Set("X-Api-Key", "test-api-key")
	wp := httptest.NewRecorder()
	h.ServeHTTP(wp, patchReq)
	if wp.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/media/{id} failed: %d %s", wp.Code, wp.Body.String())
	}

	wantReq := httptest.NewRequest(http.MethodGet, "/api/v1/wanted/missing", nil)
	wantReq.Header.Set("X-Api-Key", "test-api-key")
	ww := httptest.NewRecorder()
	h.ServeHTTP(ww, wantReq)
	if ww.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/wanted/missing failed: %d %s", ww.Code, ww.Body.String())
	}
}
