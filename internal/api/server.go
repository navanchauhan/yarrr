package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/auth"
	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/indexers"
	"github.com/navanchauhan/yarrr/internal/jellyfin"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/profiles"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/subtitles"
	"github.com/navanchauhan/yarrr/internal/trakt"
	"github.com/navanchauhan/yarrr/internal/usenet"
	"github.com/navanchauhan/yarrr/internal/worker"
)

type Services struct {
	Version          string
	Commit           string
	Store            *store.Store
	Auth             *auth.Authenticator
	Catalog          *catalog.Service
	Indexers         *indexers.Aggregator
	AirVPN           *airvpn.Manager
	Usenet           *usenet.Client
	Organizer        *organizer.Service
	Recycle          *recycle.Manager
	Subtitles        *subtitles.OpenSubtitlesClient
	Jellyfin         *jellyfin.Client
	Trakt            *trakt.Client
	Worker           *worker.Worker
	Watcher          *worker.Watcher
	MCPHandler       http.Handler
	OnDownloadQueued func()
}

type Server struct {
	svc Services
	mux *http.ServeMux
}

func NewServer(svc Services) *Server {
	if svc.Version == "" {
		svc.Version = "0.1.0"
	}
	s := &Server{svc: svc, mux: http.NewServeMux()}
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) protect(scope string, fn http.HandlerFunc) http.Handler {
	h := http.Handler(s.withIdempotency(fn))
	if s.svc.Auth != nil {
		return s.svc.Auth.Middleware(scope, h)
	}
	return h
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleOAuthResource)

	s.mux.Handle("GET /api/v1/discover/search", s.protect("yarrr:read", s.handleDiscoverSearch))
	s.mux.Handle("GET /api/v1/root-folders", s.protect("yarrr:read", s.handleListRootFolders))
	s.mux.Handle("POST /api/v1/root-folders", s.protect("yarrr:write", s.handleCreateRootFolder))
	s.mux.Handle("POST /api/v1/library/adopt", s.protect("yarrr:write", s.handleAdoptLibrary))
	s.mux.Handle("POST /api/v1/library/rename", s.protect("yarrr:write", s.handleRenameLibrary))

	s.mux.Handle("GET /api/v1/media", s.protect("yarrr:read", s.handleListMedia))
	s.mux.Handle("POST /api/v1/media", s.protect("yarrr:write", s.handleAddMedia))
	s.mux.Handle("GET /api/v1/media/{id}", s.protect("yarrr:read", s.handleGetMedia))
	s.mux.Handle("PATCH /api/v1/media/{id}", s.protect("yarrr:write", s.handleUpdateMedia))
	s.mux.Handle("DELETE /api/v1/media/{id}", s.protect("yarrr:write", s.handleDeleteMedia))
	s.mux.Handle("POST /api/v1/media/{id}/search", s.protect("yarrr:write", s.handleSearchAndGrabMedia))

	s.mux.Handle("GET /api/v1/wanted/missing", s.protect("yarrr:read", s.handleWantedMissing))
	s.mux.Handle("GET /api/v1/wanted/cutoff", s.protect("yarrr:read", s.handleWantedCutoff))
	s.mux.Handle("POST /api/v1/watcher/run", s.protect("yarrr:write", s.handleWatcherRun))
	s.mux.Handle("POST /api/v1/watcher/rss-sync", s.protect("yarrr:write", s.handleWatcherRSSSync))

	s.mux.Handle("POST /api/v1/collections", s.protect("yarrr:write", s.handleAddCollection))

	s.mux.Handle("GET /api/v1/profiles", s.protect("yarrr:read", s.handleListProfiles))
	s.mux.Handle("POST /api/v1/profiles", s.protect("yarrr:write", s.handleCreateProfile))

	s.mux.Handle("GET /api/v1/indexers", s.protect("yarrr:read", s.handleListIndexers))
	s.mux.Handle("POST /api/v1/indexers", s.protect("yarrr:write", s.handleUpsertIndexer))

	s.mux.Handle("POST /api/v1/releases/search", s.protect("yarrr:read", s.handleSearchReleases))

	s.mux.Handle("GET /api/v1/downloads", s.protect("yarrr:read", s.handleListDownloads))
	s.mux.Handle("POST /api/v1/downloads", s.protect("yarrr:write", s.handleGrabRelease))
	s.mux.Handle("DELETE /api/v1/downloads/{id}", s.protect("yarrr:write", s.handleDeleteDownload))
	s.mux.Handle("POST /api/v1/torrents/adopt", s.protect("yarrr:write", s.handleAdoptForeignTorrent))
	s.mux.Handle("POST /api/v1/torrents/adopt-batch", s.protect("yarrr:write", s.handleAdoptForeignTorrentsBatch))

	s.mux.Handle("GET /api/v1/airvpn/status", s.protect("yarrr:read", s.handleAirVPNStatus))
	s.mux.Handle("POST /api/v1/airvpn/select-best-server", s.protect("yarrr:admin", s.handleAirVPNSelectBest))

	s.mux.Handle("POST /api/v1/subtitles/search", s.protect("yarrr:write", s.handleSearchSubtitles))

	s.mux.Handle("GET /api/v1/recycle", s.protect("yarrr:read", s.handleListRecycle))
	s.mux.Handle("POST /api/v1/recycle/{id}/restore", s.protect("yarrr:write", s.handleRestoreRecycle))

	s.mux.Handle("POST /api/v1/sync/jellyfin", s.protect("yarrr:write", s.handleSyncJellyfin))
	s.mux.Handle("POST /api/v1/sync/trakt", s.protect("yarrr:write", s.handleSyncTrakt))

	s.mux.Handle("GET /api/v1/events", s.protect("yarrr:read", s.handleStreamEvents))

	if s.svc.MCPHandler != nil {
		if s.svc.Auth != nil {
			s.mux.Handle("/mcp", s.svc.Auth.Middleware("yarrr:read", s.svc.MCPHandler))
		} else {
			s.mux.Handle("/mcp", s.svc.MCPHandler)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string, retryable bool) {
	writeJSON(w, status, domain.ErrorEnvelope{
		Error: domain.ErrorBody{
			Code:      code,
			Message:   domain.RedactSecrets(msg),
			Retryable: retryable,
		},
	})
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (rr *responseRecorder) WriteHeader(code int) {
	rr.status = code
	rr.ResponseWriter.WriteHeader(code)
}

func (rr *responseRecorder) Write(p []byte) (int, error) {
	rr.buf.Write(p)
	return rr.ResponseWriter.Write(p)
}

func (s *Server) withIdempotency(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if key == "" || s.svc.Store == nil || (r.Method != http.MethodPost && r.Method != http.MethodPut) {
			next(w, r)
			return
		}
		if len(key) < 8 || len(key) > 128 {
			writeError(w, http.StatusBadRequest, "validation_error", "Idempotency-Key must be between 8 and 128 characters", false)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		sum := sha256.Sum256(body)
		reqHash := hex.EncodeToString(sum[:])

		if cached, ok, err := s.svc.Store.GetIdempotency(r.Context(), key); err == nil && ok {
			if cached.RequestSHA256 != reqHash || cached.Method != r.Method || cached.Path != r.URL.Path {
				writeError(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key reused with different request", false)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Idempotency-Replayed", "true")
			w.WriteHeader(cached.StatusCode)
			_, _ = w.Write(cached.Body)
			return
		}

		rr := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rr, r)
		if rr.status >= 200 && rr.status < 300 {
			_ = s.svc.Store.SaveIdempotency(r.Context(), key, store.CachedResponse{
				Method:        r.Method,
				Path:          r.URL.Path,
				RequestSHA256: reqHash,
				StatusCode:    rr.status,
				Body:          rr.buf.Bytes(),
			})
		}
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	vpn := domain.AirVPNHealth{Enabled: false, State: domain.AirVPNDisabled, BitTorrentAllowed: true}
	if s.svc.AirVPN != nil {
		vpn = s.svc.AirVPN.Status()
	}
	usenetH := domain.UsenetHealth{}
	if s.svc.Usenet != nil {
		usenetH = domain.UsenetHealth{
			Configured:        true,
			TLS:               s.svc.Usenet.Server.TLS,
			RouteViaVPN:       s.svc.Usenet.RouteViaVPN,
			ActiveConnections: s.svc.Usenet.ActiveConnections(),
		}
	}
	status := "ok"
	if vpn.Enabled && !vpn.BitTorrentAllowed {
		status = "degraded"
	}
	var rec *domain.WorkerRecoveryHealth
	if s.svc.Worker != nil {
		h := s.svc.Worker.RecoveryHealth()
		rec = &h
	}
	writeJSON(w, http.StatusOK, domain.HealthStatus{
		Status:    status,
		Version:   s.svc.Version,
		Commit:    s.svc.Commit,
		SQLiteWAL: s.svc.Store != nil && s.svc.Store.IsWAL(),
		AirVPN:    vpn,
		Usenet:    usenetH,
		Recovery:  rec,
	})
}

func (s *Server) handleOAuthResource(w http.ResponseWriter, r *http.Request) {
	if s.svc.Auth == nil {
		writeJSON(w, http.StatusOK, map[string]any{"authorization_servers": []string{}})
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	writeJSON(w, http.StatusOK, s.svc.Auth.ProtectedResourceMetadata(scheme+"://"+r.Host))
}

func (s *Server) handleDiscoverSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	kind := strings.TrimSpace(r.URL.Query().Get("type"))
	if q == "" || kind == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "q and type query parameters are required", false)
		return
	}
	res, err := s.svc.Catalog.Search(r.Context(), q, kind)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": res})
}

func (s *Server) handleListRootFolders(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.Store.ListRootFolders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"root_folders": list})
}

func (s *Server) handleCreateRootFolder(w http.ResponseWriter, r *http.Request) {
	var rf domain.RootFolder
	if err := json.NewDecoder(r.Body).Decode(&rf); err != nil || rf.Path == "" || rf.MediaType == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "media_type and path required", false)
		return
	}
	saved, err := s.svc.Store.CreateRootFolder(r.Context(), rf)
	if err != nil {
		writeError(w, http.StatusBadRequest, "root_folder_error", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func (s *Server) handleAdoptLibrary(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RootFolderID string `json:"root_folder_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RootFolderID == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "root_folder_id required", false)
		return
	}
	sum, err := s.svc.Organizer.AdoptInPlace(r.Context(), body.RootFolderID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "adopt_error", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleRenameLibrary(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MediaItemIDs []string `json:"media_item_ids"`
		DryRun       *bool    `json:"dry_run"`
		PreviewToken string   `json:"preview_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.MediaItemIDs) == 0 {
		writeError(w, http.StatusBadRequest, "validation_error", "media_item_ids required", false)
		return
	}
	dryRun := true
	if body.DryRun != nil {
		dryRun = *body.DryRun
	}
	if dryRun {
		plan, err := s.svc.Organizer.PlanRename(r.Context(), body.MediaItemIDs)
		if err != nil {
			writeError(w, http.StatusBadRequest, "rename_plan_error", err.Error(), false)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	plan, err := s.svc.Organizer.ApplyRename(r.Context(), body.MediaItemIDs, body.PreviewToken)
	if errors.Is(err, organizer.ErrPreviewTokenRequired) {
		writeError(w, http.StatusPreconditionRequired, "preview_required", err.Error(), false)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "rename_error", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleListMedia(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.Store.ListMediaItems(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	items, _ = s.svc.Store.EnrichMediaItems(r.Context(), items)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleAddMedia(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MediaType           string `json:"media_type"`
		TMDBID              int    `json:"tmdb_id"`
		TVDBID              int    `json:"tvdb_id"`
		RootFolderID        string `json:"root_folder_id"`
		ProfileID           string `json:"profile_id"`
		Monitored           *bool  `json:"monitored"`
		MinimumAvailability string `json:"minimum_availability"`
		SearchNow           bool   `json:"search_now"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid json", false)
		return
	}
	monitored := true
	if body.Monitored != nil {
		monitored = *body.Monitored
	}
	if body.ProfileID == "" {
		body.ProfileID = "prof-hd-2gb-hr"
	}
	minAvail := domain.NormalizeAvailability(domain.AvailabilityStatus(body.MinimumAvailability))
	switch body.MediaType {
	case "movie":
		item, err := s.svc.Catalog.AddMovieWithAvailability(r.Context(), body.TMDBID, body.RootFolderID, body.ProfileID, monitored, minAvail)
		if err != nil {
			writeError(w, http.StatusBadRequest, "catalog_error", err.Error(), false)
			return
		}
		if body.SearchNow && s.svc.Worker != nil {
			_, _, _ = s.svc.Worker.SearchAndGrabBest(r.Context(), item.ID, "", false)
		}
		item = s.svc.Store.EnrichMediaItem(r.Context(), item)
		writeJSON(w, http.StatusCreated, item)
	case "series":
		item, _, err := s.svc.Catalog.AddSeries(r.Context(), body.TVDBID, body.RootFolderID, body.ProfileID, monitored)
		if err != nil {
			writeError(w, http.StatusBadRequest, "catalog_error", err.Error(), false)
			return
		}
		item = s.svc.Store.EnrichMediaItem(r.Context(), item)
		writeJSON(w, http.StatusCreated, item)
	default:
		writeError(w, http.StatusBadRequest, "validation_error", "media_type must be movie or series", false)
	}
}

func (s *Server) handleGetMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	item, err := s.svc.Store.GetMediaItem(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "media item not found", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	item = s.svc.Store.EnrichMediaItem(r.Context(), item)
	files, _ := s.svc.Store.ListMediaFiles(r.Context(), item.ID)
	eps, _ := s.svc.Store.ListEpisodes(r.Context(), item.ID)
	writeJSON(w, http.StatusOK, map[string]any{"item": item, "files": files, "episodes": eps})
}

func (s *Server) handleUpdateMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	item, err := s.svc.Store.GetMediaItem(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "media item not found", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	var body struct {
		Monitored           *bool  `json:"monitored"`
		ProfileID           string `json:"profile_id"`
		MinimumAvailability string `json:"minimum_availability"`
		WriteNFO            *bool  `json:"write_nfo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid json", false)
		return
	}
	if body.Monitored != nil {
		item.Monitored = *body.Monitored
	}
	if body.ProfileID != "" {
		item.ProfileID = body.ProfileID
	}
	if body.MinimumAvailability != "" {
		switch domain.AvailabilityStatus(body.MinimumAvailability) {
		case domain.AvailabilityAnnounced, domain.AvailabilityInCinemas, domain.AvailabilityReleased:
			item.MinimumAvailability = domain.AvailabilityStatus(body.MinimumAvailability)
		default:
			writeError(w, http.StatusBadRequest, "validation_error", "minimum_availability must be announced, in_cinemas, or released", false)
			return
		}
	}
	if body.WriteNFO != nil {
		item.WriteNFO = *body.WriteNFO
	}
	updated, err := s.svc.Store.UpdateMediaItem(r.Context(), item)
	if err != nil {
		writeError(w, http.StatusBadRequest, "update_error", err.Error(), false)
		return
	}
	updated = s.svc.Store.EnrichMediaItem(r.Context(), updated)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSearchAndGrabMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.svc.Worker == nil {
		writeError(w, http.StatusServiceUnavailable, "worker_unavailable", "background worker not configured", true)
		return
	}
	var body struct {
		EpisodeID      string `json:"episode_id"`
		ApproveUpgrade bool   `json:"approve_upgrade"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	dl, ranked, err := s.svc.Worker.SearchAndGrabBest(r.Context(), id, body.EpisodeID, body.ApproveUpgrade)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "media item not found", false)
		return
	}
	if errors.Is(err, worker.ErrUpgradeNotApproved) {
		writeError(w, http.StatusConflict, "upgrade_not_approved", err.Error(), false)
		return
	}
	if errors.Is(err, worker.ErrNoEligibleReleases) {
		writeJSON(w, http.StatusOK, map[string]any{"queued": false, "ranked_count": 0, "message": "no eligible releases found"})
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "search_grab_error", domain.RedactSecrets(err.Error()), false)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "ranked_count": len(ranked), "download": dl})
}

func (s *Server) handleWantedMissing(w http.ResponseWriter, r *http.Request) {
	includeUnreleased := strings.EqualFold(r.URL.Query().Get("include_unreleased"), "true") || r.URL.Query().Get("include_unreleased") == "1"
	items, err := s.svc.Store.ListMediaItems(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	items, _ = s.svc.Store.EnrichMediaItems(r.Context(), items)
	now := time.Now().UTC()
	var missingMovies []domain.MediaItem
	var missingEpisodes []map[string]any
	for _, it := range items {
		if !it.Monitored {
			continue
		}
		if it.MediaType == domain.MediaTypeMovie {
			if it.HasFile {
				continue
			}
			if !includeUnreleased && it.LibraryStatus == domain.LibraryStatusUnreleased {
				continue
			}
			missingMovies = append(missingMovies, it)
			continue
		}
		if it.MediaType == domain.MediaTypeSeries {
			eps, _ := s.svc.Store.ListEpisodes(r.Context(), it.ID)
			files, _ := s.svc.Store.ListMediaFiles(r.Context(), it.ID)
			hasEpFile := map[string]bool{}
			for _, f := range files {
				if f.EpisodeID != "" {
					hasEpFile[f.EpisodeID] = true
				}
			}
			for _, ep := range eps {
				if !ep.Monitored || hasEpFile[ep.ID] {
					continue
				}
				aired := domain.IsEpisodeAired(ep, now)
				if !includeUnreleased && !aired {
					continue
				}
				missingEpisodes = append(missingEpisodes, map[string]any{
					"series_id":      it.ID,
					"series_title":   it.Title,
					"episode_id":     ep.ID,
					"season_number":  ep.SeasonNumber,
					"episode_number": ep.EpisodeNumber,
					"title":          ep.Title,
					"air_date":       ep.AirDate,
					"aired":          aired,
				})
			}
		}
	}
	if missingMovies == nil {
		missingMovies = []domain.MediaItem{}
	}
	if missingEpisodes == nil {
		missingEpisodes = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"include_unreleased": includeUnreleased,
		"movies":             missingMovies,
		"episodes":           missingEpisodes,
		"total":              len(missingMovies) + len(missingEpisodes),
	})
}

func (s *Server) handleWantedCutoff(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.Store.ListMediaItems(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	items, _ = s.svc.Store.EnrichMediaItems(r.Context(), items)
	var unmet []map[string]any
	for _, it := range items {
		if !it.Monitored || !it.HasFile {
			continue
		}
		prof, perr := s.svc.Store.GetMediaProfile(r.Context(), it.ProfileID)
		if perr != nil {
			prof = domain.DefaultHD2GBHrProfile()
		}
		files, _ := s.svc.Store.ListMediaFiles(r.Context(), it.ID)
		for _, f := range files {
			if !profiles.MeetsCutoff(prof, f.Quality) {
				unmet = append(unmet, map[string]any{
					"media_item_id":   it.ID,
					"episode_id":      f.EpisodeID,
					"title":           it.Title,
					"media_type":      it.MediaType,
					"current_quality": f.Quality,
					"cutoff_quality":  prof.CutoffQuality,
					"auto_upgrade":    prof.AutoUpgrade,
					"media_file_id":   f.ID,
				})
			}
		}
	}
	if unmet == nil {
		unmet = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": unmet, "total": len(unmet)})
}

func (s *Server) handleWatcherRun(w http.ResponseWriter, r *http.Request) {
	if s.svc.Watcher == nil {
		writeError(w, http.StatusServiceUnavailable, "watcher_unavailable", "release watcher not configured", true)
		return
	}
	var body struct {
		RefreshMetadata bool `json:"refresh_metadata"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	sum, err := s.svc.Watcher.RunOnce(r.Context(), body.RefreshMetadata)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "watcher_error", domain.RedactSecrets(err.Error()), true)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleWatcherRSSSync(w http.ResponseWriter, r *http.Request) {
	if s.svc.Watcher == nil {
		writeError(w, http.StatusServiceUnavailable, "watcher_unavailable", "release watcher not configured", true)
		return
	}
	sum, err := s.svc.Watcher.RunRSSSync(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "rss_sync_error", domain.RedactSecrets(err.Error()), true)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleAdoptForeignTorrent(w http.ResponseWriter, r *http.Request) {
	if s.svc.Worker == nil {
		writeError(w, http.StatusServiceUnavailable, "worker_unavailable", "background worker not configured", true)
		return
	}
	var req worker.AdoptTorrentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid json", false)
		return
	}
	res, err := s.svc.Worker.AdoptForeignTorrent(r.Context(), req)
	if errors.Is(err, worker.ErrVerificationFailed) {
		writeError(w, http.StatusConflict, "sha1_verification_failed", err.Error(), false)
		return
	}
	if errors.Is(err, worker.ErrNotAdoptable) {
		writeJSON(w, http.StatusBadRequest, res)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "adopt_torrent_error", domain.RedactSecrets(err.Error()), false)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAdoptForeignTorrentsBatch(w http.ResponseWriter, r *http.Request) {
	if s.svc.Worker == nil {
		writeError(w, http.StatusServiceUnavailable, "worker_unavailable", "background worker not configured", true)
		return
	}
	var req worker.AdoptBatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid json", false)
		return
	}
	res, err := s.svc.Worker.AdoptForeignTorrentsBatch(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "adopt_batch_error", domain.RedactSecrets(err.Error()), false)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.svc.Store.DeleteMediaItem(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "media item not found", false)
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAddCollection(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TMDBID       int    `json:"tmdb_id"`
		RootFolderID string `json:"root_folder_id"`
		ProfileID    string `json:"profile_id"`
		Monitored    bool   `json:"monitored"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TMDBID <= 0 {
		writeError(w, http.StatusBadRequest, "validation_error", "tmdb_id and root_folder_id required", false)
		return
	}
	if body.ProfileID == "" {
		body.ProfileID = "prof-hd-2gb-hr"
	}
	col, items, err := s.svc.Catalog.AddCollection(r.Context(), body.TMDBID, body.RootFolderID, body.ProfileID, body.Monitored)
	if err != nil {
		writeError(w, http.StatusBadRequest, "collection_error", err.Error(), false)
		return
	}
	items, _ = s.svc.Store.EnrichMediaItems(r.Context(), items)
	writeJSON(w, http.StatusCreated, map[string]any{"collection": col, "items": items})
}

func (s *Server) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.Store.ListMediaProfiles(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": list})
}

func (s *Server) handleCreateProfile(w http.ResponseWriter, r *http.Request) {
	p := domain.DefaultHD2GBHrProfile()
	p.ID = ""
	p.IsDefault = false
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Name == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "valid media profile payload required", false)
		return
	}
	if err := s.svc.Store.UpsertMediaProfile(r.Context(), p, false); err != nil {
		writeError(w, http.StatusBadRequest, "profile_error", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) handleListIndexers(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.Store.ListIndexers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	// Strip secret_ref value leakage; only env ref name is stored, never raw secret.
	writeJSON(w, http.StatusOK, map[string]any{"indexers": list})
}

func (s *Server) handleUpsertIndexer(w http.ResponseWriter, r *http.Request) {
	var idx domain.Indexer
	if err := json.NewDecoder(r.Body).Decode(&idx); err != nil || idx.Name == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid indexer payload", false)
		return
	}
	saved, err := s.svc.Store.UpsertIndexer(r.Context(), idx)
	if err != nil {
		writeError(w, http.StatusBadRequest, "indexer_error", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func (s *Server) handleSearchReleases(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MediaItemID    string `json:"media_item_id"`
		EpisodeID      string `json:"episode_id"`
		Query          string `json:"query"`
		ManualApproval bool   `json:"manual_approval"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "invalid json", false)
		return
	}
	prof := domain.DefaultHD2GBHrProfile()
	req := profiles.RankRequest{MediaType: domain.MediaTypeMovie, RuntimeMinutes: 120, ManualApproval: body.ManualApproval}
	q := indexers.SearchQuery{Query: body.Query, MediaType: domain.MediaTypeMovie}

	if body.MediaItemID != "" {
		item, err := s.svc.Store.GetMediaItem(r.Context(), body.MediaItemID)
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "media item not found", false)
			return
		}
		if p, err := s.svc.Store.GetMediaProfile(r.Context(), item.ProfileID); err == nil {
			prof = p
		}
		req.MediaType = item.MediaType
		req.Title = item.Title
		req.AlternateTitles = domain.ExtractAliases(item.MetadataJSON)
		req.OriginalLanguage = domain.ExtractOriginalLanguage(item.MetadataJSON)
		req.Year = item.Year
		req.RuntimeMinutes = item.RuntimeMinutes
		if files, _ := s.svc.Store.ListMediaFiles(r.Context(), item.ID); len(files) > 0 {
			for _, f := range files {
				if body.EpisodeID == "" || f.EpisodeID == body.EpisodeID {
					req.ExistingResolution = f.Resolution
					break
				}
			}
		}
		q.Query = item.Title
		if item.MediaType == domain.MediaTypeMovie && item.Year > 0 && item.TMDBID == 0 {
			q.Query = fmt.Sprintf("%s %d", item.Title, item.Year)
		}
		q.MediaType = item.MediaType
		q.TMDBID = item.TMDBID
		q.TVDBID = item.TVDBID
		if body.EpisodeID != "" && item.MediaType == domain.MediaTypeSeries {
			if eps, eerr := s.svc.Store.ListEpisodes(r.Context(), item.ID); eerr == nil {
				for _, ep := range eps {
					if ep.ID == body.EpisodeID {
						req.Season = ep.SeasonNumber
						req.Episode = ep.EpisodeNumber
						if ep.RuntimeMinutes > 0 {
							req.RuntimeMinutes = ep.RuntimeMinutes
						}
						q.Season = ep.SeasonNumber
						q.Episode = ep.EpisodeNumber
						break
					}
				}
			}
		}
	}

	idxList, _ := s.svc.Store.ListIndexers(r.Context())
	cands, errs := s.svc.Indexers.SearchAll(r.Context(), idxList, q)
	// Enforce blocklist + defense-in-depth URL sanitization before ranking/returning.
	bl := map[string]bool{}
	for i := range cands {
		cands[i].DownloadURL = domain.SanitizeDownloadURL(cands[i].DownloadURL)
		if ok, _ := s.svc.Store.IsBlocklisted(r.Context(), cands[i].Protocol, cands[i].ReleaseID); ok {
			bl[cands[i].ReleaseID] = true
		}
	}
	req.BlocklistedIDs = bl
	ranked, rejected := profiles.EvaluateAndRank(prof, req, cands)
	errStrings := map[string]string{}
	for k, e := range errs {
		errStrings[k] = domain.RedactSecrets(e.Error())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ranked":         ranked,
		"rejected":       rejected,
		"indexer_errors": errStrings,
	})
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.Store.ListDownloads(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"downloads": list})
}

func (s *Server) handleGrabRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MediaItemID    string          `json:"media_item_id"`
		EpisodeID      string          `json:"episode_id"`
		IndexerID      string          `json:"indexer_id"`
		Protocol       domain.Protocol `json:"protocol"`
		ReleaseID      string          `json:"release_id"`
		ReleaseTitle   string          `json:"release_title"`
		DownloadURL    string          `json:"download_url"`
		InfoHash       string          `json:"info_hash"`
		ApproveUpgrade bool            `json:"approve_upgrade"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ReleaseID == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "release_id and protocol required", false)
		return
	}
	// Enforce UPG-02: if existing media file present and auto_upgrade=false without manual approval -> 409!
	if body.MediaItemID != "" {
		if item, err := s.svc.Store.GetMediaItem(r.Context(), body.MediaItemID); err == nil {
			prof, _ := s.svc.Store.GetMediaProfile(r.Context(), item.ProfileID)
			files, _ := s.svc.Store.ListMediaFiles(r.Context(), item.ID)
			hasExisting := false
			for _, f := range files {
				if f.EpisodeID == body.EpisodeID {
					hasExisting = true
					break
				}
			}
			if hasExisting && !prof.AutoUpgrade && !body.ApproveUpgrade {
				writeError(w, http.StatusConflict, "upgrade_not_approved", "existing media file present and auto_upgrade is disabled", false)
				return
			}
		}
	}

	status := domain.DownloadQueued
	if body.Protocol == domain.ProtocolBitTorrent && s.svc.AirVPN != nil && !s.svc.AirVPN.IsAllowed() {
		status = domain.DownloadPausedVPNDown
	}
	dl, err := s.svc.Store.UpsertDownload(r.Context(), domain.Download{
		MediaItemID:  body.MediaItemID,
		EpisodeID:    body.EpisodeID,
		IndexerID:    body.IndexerID,
		Protocol:     body.Protocol,
		ReleaseID:    body.ReleaseID,
		ReleaseTitle: body.ReleaseTitle,
		DownloadURL:  domain.SanitizeDownloadURL(body.DownloadURL),
		InfoHash:     body.InfoHash,
		Status:       status,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "download_error", err.Error(), false)
		return
	}
	_, _ = s.svc.Store.EmitEvent(r.Context(), "download.queued", "download", dl.ID, map[string]any{
		"protocol": dl.Protocol, "release_id": dl.ReleaseID, "status": dl.Status,
	})
	if s.svc.OnDownloadQueued != nil {
		s.svc.OnDownloadQueued()
	}
	writeJSON(w, http.StatusAccepted, dl)
}

func (s *Server) handleDeleteDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.svc.Store.DeleteDownload(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "download not found", false)
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAirVPNStatus(w http.ResponseWriter, r *http.Request) {
	if s.svc.AirVPN == nil {
		writeJSON(w, http.StatusOK, domain.AirVPNHealth{Enabled: false, State: domain.AirVPNDisabled, BitTorrentAllowed: true})
		return
	}
	writeJSON(w, http.StatusOK, s.svc.AirVPN.Status())
}

func (s *Server) handleAirVPNSelectBest(w http.ResponseWriter, r *http.Request) {
	if s.svc.AirVPN == nil {
		writeError(w, http.StatusBadRequest, "airvpn_unconfigured", "airvpn manager not configured", false)
		return
	}
	var body struct {
		PreferredCountries []string `json:"preferred_countries"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	res, err := s.svc.AirVPN.SelectBestServer(r.Context(), body.PreferredCountries)
	if err != nil {
		writeError(w, http.StatusBadGateway, "airvpn_error", err.Error(), true)
		return
	}
	_, _ = s.svc.Store.EmitEvent(r.Context(), "airvpn.server_selected", "airvpn", res.BestServer.PublicName, map[string]any{
		"server": res.BestServer.PublicName, "forwarded_port": res.ForwardedPort,
	})
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSearchSubtitles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MediaItemID string   `json:"media_item_id"`
		Languages   []string `json:"languages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MediaItemID == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "media_item_id required", false)
		return
	}
	item, err := s.svc.Store.GetMediaItem(r.Context(), body.MediaItemID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "media item not found", false)
		return
	}
	files, _ := s.svc.Store.ListMediaFiles(r.Context(), item.ID)
	var all []domain.Subtitle
	for _, mf := range files {
		subs, err := s.svc.Subtitles.SearchAndDownload(r.Context(), subtitles.FetchRequest{
			MediaFile: mf, TMDBID: item.TMDBID, TVDBID: item.TVDBID, Languages: body.Languages,
		})
		if err != nil {
			writeError(w, http.StatusBadGateway, "subtitle_error", err.Error(), true)
			return
		}
		all = append(all, subs...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"subtitles": all})
}

func (s *Server) handleListRecycle(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.Store.ListRecycleEntries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "store_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": list})
}

func (s *Server) handleRestoreRecycle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry, err := s.svc.Recycle.Restore(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "recycle entry not found", false)
		return
	}
	if errors.Is(err, recycle.ErrRestoreCollision) {
		writeError(w, http.StatusConflict, "restore_collision", err.Error(), false)
		return
	}
	if errors.Is(err, recycle.ErrRestoreOutOfBounds) {
		writeError(w, http.StatusBadRequest, "restore_out_of_bounds", err.Error(), false)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "restore_error", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (s *Server) handleSyncJellyfin(w http.ResponseWriter, r *http.Request) {
	if s.svc.Jellyfin == nil {
		writeError(w, http.StatusBadRequest, "jellyfin_unconfigured", "jellyfin not configured", false)
		return
	}
	sum, err := s.svc.Jellyfin.SyncAndRefresh(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "jellyfin_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleSyncTrakt(w http.ResponseWriter, r *http.Request) {
	if s.svc.Trakt == nil {
		writeError(w, http.StatusBadRequest, "trakt_unconfigured", "trakt not configured", false)
		return
	}
	var body struct {
		MoviesRootID string   `json:"movies_root_id"`
		TVRootID     string   `json:"tv_root_id"`
		ProfileID    string   `json:"profile_id"`
		CustomSlugs  []string `json:"custom_slugs"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.ProfileID == "" {
		body.ProfileID = "prof-hd-2gb-hr"
	}
	sum, err := s.svc.Trakt.SyncIntoCatalog(r.Context(), s.svc.Catalog, body.MoviesRootID, body.TVRootID, body.ProfileID, body.CustomSlugs)
	if err != nil {
		writeError(w, http.StatusBadGateway, "trakt_error", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleStreamEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "sse_unsupported", "streaming unsupported", false)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := s.svc.Store.SubscribeEvents()
	defer unsub()
	ctx := r.Context()
	_, _ = fmt.Fprintf(w, ": connected\n\n")
	flusher.Flush()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			raw, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.EventType, raw)
			flusher.Flush()
		}
	}
}

// Unused helper guard for context import
var _ = context.Background
