package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/auth"
	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/indexers"
	"github.com/navanchauhan/yarrr/internal/jellyfin"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/profiles"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/subtitles"
	"github.com/navanchauhan/yarrr/internal/trakt"
	"github.com/navanchauhan/yarrr/internal/worker"
)

type Deps struct {
	Version          string
	Store            *store.Store
	Catalog          *catalog.Service
	Indexers         *indexers.Aggregator
	AirVPN           *airvpn.Manager
	Organizer        *organizer.Service
	Subtitles        *subtitles.OpenSubtitlesClient
	Jellyfin         *jellyfin.Client
	Trakt            *trakt.Client
	Worker           *worker.Worker
	Watcher          *worker.Watcher
	OnDownloadQueued func()
}

type Server struct {
	deps Deps
}

func NewServer(deps Deps) *Server {
	if deps.Version == "" {
		deps.Version = "0.1.0"
	}
	return &Server{deps: deps}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type toolDef struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	RequiredScope string         `json:"-"`
	InputSchema   map[string]any `json:"inputSchema"`
}

func (s *Server) toolCatalog() []toolDef {
	return []toolDef{
		{Name: "yarrr_discover_search", Description: "Search TMDB (movies/collections) and TVDB (TV shows).", RequiredScope: "yarrr:read", InputSchema: map[string]any{"type": "object", "required": []string{"query", "type"}}},
		{Name: "yarrr_media_add", Description: "Add a movie, collection (flat folders), or TV show.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"type", "external_id", "root_folder_id"}}},
		{Name: "yarrr_library_adopt", Description: "Adopt an existing Jellyfin root folder in place without renaming.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"root_folder_id"}}},
		{Name: "yarrr_library_rename", Description: "Preview (dry_run=true) or apply explicit opt-in rename.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"media_item_ids", "dry_run"}}},
		{Name: "yarrr_releases_search_and_grab", Description: "Search indexers, rank under active Media Profile, and optionally grab.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"media_item_id"}}},
		{Name: "yarrr_queue_status", Description: "Inspect active downloads, good-citizen seeding, and AirVPN state.", RequiredScope: "yarrr:read", InputSchema: map[string]any{"type": "object"}},
		{Name: "yarrr_airvpn_select_best_server", Description: "Query AirVPN API for best server & forwarded port (fail-closed during switch).", RequiredScope: "yarrr:admin", InputSchema: map[string]any{"type": "object"}},
		{Name: "yarrr_subtitles_fetch", Description: "Search and download OpenSubtitles subtitles for a media item.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"media_item_id"}}},
		{Name: "yarrr_sync_trigger", Description: "Trigger Jellyfin library refresh or Trakt list sync.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"target"}}},
		{Name: "yarrr_media_update", Description: "Update monitoring, profile, or minimum_availability (announced|in_cinemas|released) on a tracked movie or series.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object", "required": []string{"media_item_id"}}},
		{Name: "yarrr_wanted_list", Description: "List monitored missing movies/episodes (optionally including unreleased upcoming titles) or cutoff-unmet items.", RequiredScope: "yarrr:read", InputSchema: map[string]any{"type": "object"}},
		{Name: "yarrr_watcher_trigger", Description: "Trigger a release-watcher pass across monitored missing items, or search-and-grab with failover for one media_item_id.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object"}},
		{Name: "yarrr_torrents_adopt", Description: "Dry-run preview or adopt foreign .torrent files (single or qBittorrent BT_backup batch) into zero-duplication AirVPN seeding with 100% SHA-1 verification.", RequiredScope: "yarrr:write", InputSchema: map[string]any{"type": "object"}},
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	resp := s.HandleRPC(r.Context(), req)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var req rpcRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		_ = enc.Encode(s.HandleRPC(ctx, req))
	}
	return sc.Err()
}

func (s *Server) HandleRPC(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0", ID: req.ID,
			Result: map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]string{"name": "yarrr", "version": s.deps.Version},
				"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
			},
		}
	case "tools/list":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": s.toolCatalog()}}
	case "resources/list":
		return rpcResponse{
			JSONRPC: "2.0", ID: req.ID,
			Result: map[string]any{
				"resources": []map[string]string{
					{"uri": "yarrr://health", "name": "Health", "mimeType": "application/json"},
					{"uri": "yarrr://library/summary", "name": "Library Summary", "mimeType": "application/json"},
					{"uri": "yarrr://profiles", "name": "Media Profiles", "mimeType": "application/json"},
					{"uri": "yarrr://wanted/missing", "name": "Wanted Missing", "mimeType": "application/json"},
				},
			},
		}
	case "resources/read":
		return s.handleResourceRead(ctx, req)
	case "tools/call":
		return s.handleToolCall(ctx, req)
	default:
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found"}}
	}
}

func (s *Server) handleResourceRead(ctx context.Context, req rpcRequest) rpcResponse {
	if principal, ok := auth.PrincipalFromContext(ctx); ok && !principal.HasScope("yarrr:read") {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32003, Message: "forbidden: scope yarrr:read required"}}
	}
	var p struct {
		URI string `json:"uri"`
	}
	_ = json.Unmarshal(req.Params, &p)
	var data any
	switch p.URI {
	case "yarrr://health":
		vpn := domain.AirVPNHealth{Enabled: false, State: domain.AirVPNDisabled, BitTorrentAllowed: true}
		if s.deps.AirVPN != nil {
			vpn = s.deps.AirVPN.Status()
		}
		data = map[string]any{"version": s.deps.Version, "sqlite_wal": s.deps.Store.IsWAL(), "airvpn": vpn}
	case "yarrr://library/summary":
		items, _ := s.deps.Store.ListMediaItems(ctx)
		rec, _ := s.deps.Store.ListRecycleEntries(ctx)
		data = map[string]any{"media_count": len(items), "recycle_count": len(rec)}
	case "yarrr://profiles":
		profs, _ := s.deps.Store.ListMediaProfiles(ctx)
		data = profs
	case "yarrr://wanted/missing":
		items, _ := s.deps.Store.ListMediaItems(ctx)
		items, _ = s.deps.Store.EnrichMediaItems(ctx, items)
		var missing, unreleased []domain.MediaItem
		for _, it := range items {
			if !it.Monitored || it.HasFile {
				continue
			}
			if it.LibraryStatus == domain.LibraryStatusUnreleased {
				unreleased = append(unreleased, it)
			} else {
				missing = append(missing, it)
			}
		}
		data = map[string]any{"missing": missing, "unreleased": unreleased}
	default:
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32002, Message: "resource not found"}}
	}
	raw, _ := json.Marshal(data)
	return rpcResponse{
		JSONRPC: "2.0", ID: req.ID,
		Result: map[string]any{
			"contents": []map[string]string{{"uri": p.URI, "mimeType": "application/json", "text": string(raw)}},
		},
	}
}

func (s *Server) handleToolCall(ctx context.Context, req rpcRequest) rpcResponse {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid params"}}
	}

	// Enforce per-tool OAuth/Pocket ID scope when authenticated principal is present in HTTP context.
	var reqScope string
	for _, t := range s.toolCatalog() {
		if t.Name == p.Name {
			reqScope = t.RequiredScope
			break
		}
	}
	if principal, ok := auth.PrincipalFromContext(ctx); ok && reqScope != "" && !principal.HasScope(reqScope) {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32003, Message: fmt.Sprintf("forbidden: scope %s required", reqScope)}}
	}

	var (
		out any
		err error
	)
	switch p.Name {
	case "yarrr_discover_search":
		var args struct {
			Query string `json:"query"`
			Type  string `json:"type"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		out, err = s.deps.Catalog.Search(ctx, args.Query, args.Type)
	case "yarrr_media_add":
		var args struct {
			Type                string `json:"type"`
			ExternalID          int    `json:"external_id"`
			RootFolderID        string `json:"root_folder_id"`
			ProfileID           string `json:"profile_id"`
			Monitored           *bool  `json:"monitored"`
			MinimumAvailability string `json:"minimum_availability"`
			SearchNow           bool   `json:"search_now"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		mon := true
		if args.Monitored != nil {
			mon = *args.Monitored
		}
		if args.ProfileID == "" {
			args.ProfileID = "prof-hd-2gb-hr"
		}
		minAvail := domain.NormalizeAvailability(domain.AvailabilityStatus(args.MinimumAvailability))
		switch args.Type {
		case "movie":
			it, e := s.deps.Catalog.AddMovieWithAvailability(ctx, args.ExternalID, args.RootFolderID, args.ProfileID, mon, minAvail)
			if e == nil {
				if args.SearchNow && s.deps.Worker != nil {
					_, _, _ = s.deps.Worker.SearchAndGrabBest(ctx, it.ID, "", false)
				}
				it = s.deps.Store.EnrichMediaItem(ctx, it)
			}
			out, err = it, e
		case "collection":
			col, items, e := s.deps.Catalog.AddCollection(ctx, args.ExternalID, args.RootFolderID, args.ProfileID, mon)
			if e == nil {
				items, _ = s.deps.Store.EnrichMediaItems(ctx, items)
			}
			out, err = map[string]any{"collection": col, "items": items}, e
		case "series":
			ser, eps, e := s.deps.Catalog.AddSeries(ctx, args.ExternalID, args.RootFolderID, args.ProfileID, mon)
			if e == nil {
				ser = s.deps.Store.EnrichMediaItem(ctx, ser)
			}
			out, err = map[string]any{"series": ser, "episodes": len(eps)}, e
		default:
			err = fmt.Errorf("unsupported type %q", args.Type)
		}
	case "yarrr_library_adopt":
		var args struct {
			RootFolderID string `json:"root_folder_id"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		out, err = s.deps.Organizer.AdoptInPlace(ctx, args.RootFolderID)
	case "yarrr_library_rename":
		var args struct {
			MediaItemIDs []string `json:"media_item_ids"`
			DryRun       bool     `json:"dry_run"`
			PreviewToken string   `json:"preview_token"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		if args.DryRun {
			out, err = s.deps.Organizer.PlanRename(ctx, args.MediaItemIDs)
		} else {
			out, err = s.deps.Organizer.ApplyRename(ctx, args.MediaItemIDs, args.PreviewToken)
		}
	case "yarrr_releases_search_and_grab":
		var args struct {
			MediaItemID    string `json:"media_item_id"`
			EpisodeID      string `json:"episode_id"`
			GrabBest       bool   `json:"grab_best"`
			ApproveUpgrade bool   `json:"approve_upgrade"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		item, e := s.deps.Store.GetMediaItem(ctx, args.MediaItemID)
		if e != nil {
			err = e
			break
		}
		prof := domain.DefaultHD2GBHrProfile()
		if p2, pe := s.deps.Store.GetMediaProfile(ctx, item.ProfileID); pe == nil {
			prof = p2
		}
		files, _ := s.deps.Store.ListMediaFiles(ctx, item.ID)
		existingRes := ""
		for _, f := range files {
			if f.EpisodeID == args.EpisodeID {
				existingRes = f.Resolution
				if existingRes == "" {
					existingRes = "unknown"
				}
				break
			}
		}
		if existingRes != "" && !prof.AutoUpgrade && !args.ApproveUpgrade {
			err = fmt.Errorf("upgrade_not_approved: existing media file present and auto_upgrade is disabled")
			break
		}
		qStr := item.Title
		if item.MediaType == domain.MediaTypeMovie && item.Year > 0 && item.TMDBID == 0 {
			qStr = fmt.Sprintf("%s %d", item.Title, item.Year)
		}
		idxList, _ := s.deps.Store.ListIndexers(ctx)
		cands, _ := s.deps.Indexers.SearchAll(ctx, idxList, indexers.SearchQuery{
			Query: qStr, MediaType: item.MediaType, TMDBID: item.TMDBID, TVDBID: item.TVDBID,
		})
		bl := map[string]bool{}
		for i := range cands {
			cands[i].DownloadURL = domain.SanitizeDownloadURL(cands[i].DownloadURL)
			if ok, _ := s.deps.Store.IsBlocklisted(ctx, cands[i].Protocol, cands[i].ReleaseID); ok {
				bl[cands[i].ReleaseID] = true
			}
		}
		ranked, rejected := profiles.EvaluateAndRank(prof, profiles.RankRequest{
			MediaType:          item.MediaType,
			Title:              item.Title,
			Year:               item.Year,
			RuntimeMinutes:     item.RuntimeMinutes,
			ExistingResolution: existingRes,
			ManualApproval:     args.ApproveUpgrade,
			BlocklistedIDs:     bl,
		}, cands)
		res := map[string]any{"ranked": ranked, "rejected": rejected}
		if args.GrabBest && len(ranked) > 0 {
			top := ranked[0]
			st := domain.DownloadQueued
			if top.Protocol == domain.ProtocolBitTorrent && s.deps.AirVPN != nil && !s.deps.AirVPN.IsAllowed() {
				st = domain.DownloadPausedVPNDown
			}
			dl, derr := s.deps.Store.UpsertDownload(ctx, domain.Download{
				MediaItemID:  item.ID,
				EpisodeID:    args.EpisodeID,
				IndexerID:    top.IndexerID,
				Protocol:     top.Protocol,
				ReleaseID:    top.ReleaseID,
				ReleaseTitle: top.Title,
				DownloadURL:  domain.SanitizeDownloadURL(top.DownloadURL),
				InfoHash:     top.InfoHash,
				Status:       st,
			})
			if derr != nil {
				err = derr
				break
			}
			_, _ = s.deps.Store.EmitEvent(ctx, "download.queued", "download", dl.ID, map[string]any{
				"protocol": dl.Protocol, "release_id": dl.ReleaseID, "status": dl.Status, "source": "mcp",
			})
			if s.deps.OnDownloadQueued != nil {
				s.deps.OnDownloadQueued()
			}
			res["grabbed"] = dl
		}
		out = res
	case "yarrr_queue_status":
		dls, e := s.deps.Store.ListDownloads(ctx)
		vpn := domain.AirVPNHealth{Enabled: false, State: domain.AirVPNDisabled, BitTorrentAllowed: true}
		if s.deps.AirVPN != nil {
			vpn = s.deps.AirVPN.Status()
		}
		out, err = map[string]any{"downloads": dls, "airvpn": vpn}, e
	case "yarrr_airvpn_select_best_server":
		var args struct {
			PreferredCountries []string `json:"preferred_countries"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		out, err = s.deps.AirVPN.SelectBestServer(ctx, args.PreferredCountries)
	case "yarrr_subtitles_fetch":
		var args struct {
			MediaItemID string   `json:"media_item_id"`
			Languages   []string `json:"languages"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		item, e := s.deps.Store.GetMediaItem(ctx, args.MediaItemID)
		if e != nil {
			err = e
			break
		}
		files, _ := s.deps.Store.ListMediaFiles(ctx, item.ID)
		var fetched []domain.Subtitle
		for _, mf := range files {
			subs, e := s.deps.Subtitles.SearchAndDownload(ctx, subtitles.FetchRequest{MediaFile: mf, TMDBID: item.TMDBID, TVDBID: item.TVDBID, Languages: args.Languages})
			if e != nil {
				err = e
				break
			}
			fetched = append(fetched, subs...)
		}
		out = fetched
	case "yarrr_sync_trigger":
		var args struct {
			Target string `json:"target"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		res := map[string]any{}
		if (args.Target == "jellyfin" || args.Target == "all") && s.deps.Jellyfin != nil {
			jf, e := s.deps.Jellyfin.SyncAndRefresh(ctx)
			if e != nil {
				err = e
			}
			res["jellyfin"] = jf
		}
		out = res
	case "yarrr_media_update":
		var args struct {
			MediaItemID         string `json:"media_item_id"`
			Monitored           *bool  `json:"monitored"`
			ProfileID           string `json:"profile_id"`
			MinimumAvailability string `json:"minimum_availability"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		item, e := s.deps.Store.GetMediaItem(ctx, args.MediaItemID)
		if e != nil {
			err = e
			break
		}
		if args.Monitored != nil {
			item.Monitored = *args.Monitored
		}
		if args.ProfileID != "" {
			item.ProfileID = args.ProfileID
		}
		if args.MinimumAvailability != "" {
			item.MinimumAvailability = domain.NormalizeAvailability(domain.AvailabilityStatus(args.MinimumAvailability))
		}
		updated, e := s.deps.Store.UpdateMediaItem(ctx, item)
		if e == nil {
			updated = s.deps.Store.EnrichMediaItem(ctx, updated)
		}
		out, err = updated, e
	case "yarrr_wanted_list":
		var args struct {
			Kind              string `json:"kind"`
			IncludeUnreleased bool   `json:"include_unreleased"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		if args.Kind == "" {
			args.Kind = "missing"
		}
		items, e := s.deps.Store.ListMediaItems(ctx)
		if e != nil {
			err = e
			break
		}
		items, _ = s.deps.Store.EnrichMediaItems(ctx, items)
		if args.Kind == "cutoff" {
			var unmet []map[string]any
			for _, it := range items {
				if !it.Monitored || !it.HasFile {
					continue
				}
				prof, perr := s.deps.Store.GetMediaProfile(ctx, it.ProfileID)
				if perr != nil {
					prof = domain.DefaultHD2GBHrProfile()
				}
				files, _ := s.deps.Store.ListMediaFiles(ctx, it.ID)
				for _, f := range files {
					if !profiles.MeetsCutoff(prof, f.Quality) {
						unmet = append(unmet, map[string]any{
							"media_item_id": it.ID, "title": it.Title,
							"current_quality": f.Quality, "cutoff_quality": prof.CutoffQuality,
							"auto_upgrade": prof.AutoUpgrade,
						})
					}
				}
			}
			out = map[string]any{"kind": "cutoff", "items": unmet, "total": len(unmet)}
		} else {
			var missing []domain.MediaItem
			for _, it := range items {
				if !it.Monitored || it.HasFile {
					continue
				}
				if !args.IncludeUnreleased && it.LibraryStatus == domain.LibraryStatusUnreleased {
					continue
				}
				missing = append(missing, it)
			}
			out = map[string]any{"kind": "missing", "include_unreleased": args.IncludeUnreleased, "items": missing, "total": len(missing)}
		}
	case "yarrr_watcher_trigger":
		var args struct {
			Mode           string `json:"mode"`
			MediaItemID    string `json:"media_item_id"`
			EpisodeID      string `json:"episode_id"`
			ApproveUpgrade bool   `json:"approve_upgrade"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		if args.MediaItemID != "" {
			if s.deps.Worker == nil {
				err = fmt.Errorf("background worker unavailable")
				break
			}
			dl, ranked, e := s.deps.Worker.SearchAndGrabBest(ctx, args.MediaItemID, args.EpisodeID, args.ApproveUpgrade)
			if e != nil {
				err = e
				break
			}
			out = map[string]any{"queued": true, "ranked_count": len(ranked), "download": dl}
		} else {
			if s.deps.Watcher == nil {
				err = fmt.Errorf("release watcher unavailable")
				break
			}
			if args.Mode == "rss_sync" {
				out, err = s.deps.Watcher.RunRSSSync(ctx)
			} else {
				out, err = s.deps.Watcher.RunOnce(ctx, true)
			}
		}
	case "yarrr_torrents_adopt":
		if s.deps.Worker == nil {
			err = fmt.Errorf("background worker unavailable")
			break
		}
		var args struct {
			TorrentPath  string            `json:"torrent_path"`
			BackupDir    string            `json:"backup_dir"`
			SourceDirs   []string          `json:"source_dirs"`
			PathMappings map[string]string `json:"path_mappings"`
			Categories   []string          `json:"categories"`
			DryRun       *bool             `json:"dry_run"`
			Limit        int               `json:"limit"`
		}
		_ = json.Unmarshal(p.Arguments, &args)
		if args.BackupDir != "" {
			out, err = s.deps.Worker.AdoptForeignTorrentsBatch(ctx, worker.AdoptBatchRequest{
				BackupDir:    args.BackupDir,
				SourceDirs:   args.SourceDirs,
				PathMappings: args.PathMappings,
				Categories:   args.Categories,
				DryRun:       args.DryRun,
				Limit:        args.Limit,
			})
		} else {
			out, err = s.deps.Worker.AdoptForeignTorrent(ctx, worker.AdoptTorrentRequest{
				TorrentPath: args.TorrentPath,
				SourceDirs:  args.SourceDirs,
				DryRun:      args.DryRun,
			})
		}
	default:
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "unknown tool"}}
	}

	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32000, Message: domain.RedactSecrets(err.Error())}}
	}
	raw, _ := json.Marshal(out)
	return rpcResponse{
		JSONRPC: "2.0", ID: req.ID,
		Result: map[string]any{
			"content": []map[string]string{{"type": "text", "text": string(raw)}},
		},
	}
}
