package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/bittorrent"
	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/indexers"
	"github.com/navanchauhan/yarrr/internal/jellyfin"
	"github.com/navanchauhan/yarrr/internal/nfo"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/profiles"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/release"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/subtitles"
	"github.com/navanchauhan/yarrr/internal/unpack"
	"github.com/navanchauhan/yarrr/internal/usenet"
)

var (
	videoExts = map[string]bool{".mkv": true, ".mp4": true, ".avi": true, ".m4v": true, ".mov": true, ".ts": true}
	skipExts  = map[string]bool{".par2": true, ".sfv": true, ".nzb": true, ".nfo": true, ".txt": true, ".jpg": true, ".jpeg": true, ".png": true, ".srr": true, ".srs": true, ".md5": true, ".sha1": true}
)

var (
	ErrUpgradeNotApproved = errors.New("existing media file present and auto_upgrade is disabled")
	ErrNoEligibleReleases = errors.New("no eligible releases found")
)

type Deps struct {
	Store               *store.Store
	Catalog             *catalog.Service
	Indexers            *indexers.Aggregator
	AirVPN              *airvpn.Manager
	Usenet              *usenet.Client
	Swarm               *bittorrent.SwarmClient
	Organizer           *organizer.Service
	Recycle             *recycle.Manager
	Subtitles           *subtitles.OpenSubtitlesClient
	Jellyfin            *jellyfin.Client
	HTTPClient          *http.Client
	ResolveSecret       func(ref string) string
	StagingDir          string
	PartfileDir         string
	DisableDHT          bool
	AutoFailover        bool
	MaxFailoverAttempts int
}

// Worker drives queued Usenet and BitTorrent downloads asynchronously all the way through
// verification, safe unpack / zero-duplication move-and-seed, automatic candidate failover,
// NFO, OpenSubtitles, and Jellyfin notification.
type Worker struct {
	deps   Deps
	wakeCh chan struct{}

	mu               sync.Mutex
	inFlight         map[string]bool
	failoverAttempts map[string]int
	swarmMu          sync.Mutex
	swarm            *bittorrent.SwarmClient
}

func New(deps Deps) *Worker {
	if deps.HTTPClient == nil {
		deps.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if deps.StagingDir == "" {
		deps.StagingDir = "./data/staging"
	}
	if deps.PartfileDir == "" {
		deps.PartfileDir = "./data/partfiles"
	}
	if deps.MaxFailoverAttempts <= 0 {
		deps.MaxFailoverAttempts = 5
	}
	return &Worker{
		deps:             deps,
		wakeCh:           make(chan struct{}, 1),
		inFlight:         make(map[string]bool),
		failoverAttempts: make(map[string]int),
		swarm:            deps.Swarm,
	}
}

func (w *Worker) Notify() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// ResumePausedVPN transitions paused_vpn_down BitTorrent jobs back to queued once AirVPN comes up.
func (w *Worker) ResumePausedVPN() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dls, err := w.deps.Store.ListDownloads(ctx)
	if err != nil {
		return
	}
	for _, dl := range dls {
		if dl.Protocol == domain.ProtocolBitTorrent && dl.Status == domain.DownloadPausedVPNDown {
			if dl.MetaInfoPath != "" {
				dl.Status = domain.DownloadSeeding
			} else {
				dl.Status = domain.DownloadQueued
			}
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
		}
	}
	w.RestoreSeedingTorrents(ctx)
	w.Notify()
}

func (w *Worker) PauseForVPNDown() {
	w.swarmMu.Lock()
	if w.swarm != nil {
		w.swarm.Close()
		w.swarm = nil
	}
	w.swarmMu.Unlock()
}

func (w *Worker) ensureSwarm(ctx context.Context) (*bittorrent.SwarmClient, error) {
	if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
		return nil, airvpn.ErrVPNFailClosed
	}
	w.swarmMu.Lock()
	defer w.swarmMu.Unlock()
	if w.swarm != nil {
		return w.swarm, nil
	}
	sc, err := bittorrent.NewSwarmClient(ctx, w.deps.AirVPN, bittorrent.SwarmOptions{
		StagingDir: w.deps.StagingDir,
		DisableDHT: w.deps.DisableDHT,
	})
	if err != nil {
		return nil, err
	}
	w.swarm = sc
	return sc, nil
}

// RecoverOrphanedDownloads implements ADV-22: on daemon startup, any non-seeding job left in
// a mid-flight execution state by a prior crash/restart has no owning goroutine and must be
// requeued so download slots are never permanently stranded.
func (w *Worker) RecoverOrphanedDownloads(ctx context.Context) int {
	if w.deps.Store == nil {
		return 0
	}
	dls, err := w.deps.Store.ListDownloads(ctx)
	if err != nil {
		return 0
	}
	recovered := 0
	for _, dl := range dls {
		switch dl.Status {
		case domain.DownloadFetchingMetadata,
			domain.DownloadDownloading,
			domain.DownloadVerifying,
			domain.DownloadUnpacking,
			domain.DownloadImporting:
			prev := dl.Status
			dl.Status = domain.DownloadQueued
			dl.ProgressPct = 0
			dl.BytesDone = 0
			dl.ErrorCode = ""
			dl.ErrorMessage = ""
			if _, err := w.deps.Store.UpsertDownload(ctx, dl); err == nil {
				recovered++
				_, _ = w.deps.Store.EmitEvent(ctx, "download.recovered_orphan", "download", dl.ID, map[string]any{
					"previous_status": prev,
					"protocol":        dl.Protocol,
				})
			}
		}
	}
	return recovered
}

func (w *Worker) Start(ctx context.Context) {
	w.RecoverOrphanedDownloads(ctx)
	w.RestoreSeedingTorrents(ctx)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	defer w.PauseForVPNDown()

	for {
		w.pollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
		case <-ticker.C:
		}
	}
}

func (w *Worker) pollOnce(ctx context.Context) {
	dls, err := w.deps.Store.ListDownloads(ctx)
	if err != nil {
		return
	}
	for _, dl := range dls {
		if dl.Status != domain.DownloadQueued {
			continue
		}
		if dl.DownloadURL == "" {
			continue
		}
		w.mu.Lock()
		if w.inFlight[dl.ID] {
			w.mu.Unlock()
			continue
		}
		w.inFlight[dl.ID] = true
		w.mu.Unlock()

		go func(job domain.Download) {
			defer func() {
				w.mu.Lock()
				delete(w.inFlight, job.ID)
				w.mu.Unlock()
			}()
			if job.Protocol == domain.ProtocolUsenet {
				w.processUsenet(ctx, job)
			} else if job.Protocol == domain.ProtocolBitTorrent {
				w.processBitTorrent(ctx, job)
			}
		}(dl)
	}
}

func failoverKey(mediaItemID, episodeID string) string {
	return mediaItemID + "|" + episodeID
}

func (w *Worker) resetFailover(mediaItemID, episodeID string) {
	if mediaItemID == "" {
		return
	}
	w.mu.Lock()
	delete(w.failoverAttempts, failoverKey(mediaItemID, episodeID))
	w.mu.Unlock()
}

func (w *Worker) blocklistJob(ctx context.Context, dl domain.Download, reason, msg string) {
	dl.Status = domain.DownloadBlocklisted
	dl.ErrorCode = reason
	dl.ErrorMessage = msg
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)
	_ = w.deps.Store.AddBlocklist(ctx, domain.BlocklistEntry{
		MediaItemID:  dl.MediaItemID,
		EpisodeID:    dl.EpisodeID,
		Protocol:     dl.Protocol,
		ReleaseID:    dl.ReleaseID,
		InfoHash:     dl.InfoHash,
		ReleaseTitle: dl.ReleaseTitle,
		Reason:       reason,
	})
	_, _ = w.deps.Store.EmitEvent(ctx, "download.blocklisted_fallthrough", "download", dl.ID, map[string]any{
		"protocol": dl.Protocol, "release_id": dl.ReleaseID, "reason": reason,
	})
	w.tryFailover(ctx, dl, reason)
}

func (w *Worker) tryFailover(ctx context.Context, failed domain.Download, reason string) {
	if !w.deps.AutoFailover || w.deps.Indexers == nil || failed.MediaItemID == "" {
		return
	}
	key := failoverKey(failed.MediaItemID, failed.EpisodeID)
	w.mu.Lock()
	attempts := w.failoverAttempts[key]
	if attempts >= w.deps.MaxFailoverAttempts {
		w.mu.Unlock()
		return
	}
	w.failoverAttempts[key] = attempts + 1
	w.mu.Unlock()

	nextDL, _, err := w.SearchAndGrabBest(ctx, failed.MediaItemID, failed.EpisodeID, false)
	if err != nil {
		return
	}
	_, _ = w.deps.Store.EmitEvent(ctx, "download.failover_enqueued", "download", nextDL.ID, map[string]any{
		"previous_download_id": failed.ID,
		"previous_release_id":  failed.ReleaseID,
		"previous_reason":      reason,
		"next_release_id":      nextDL.ReleaseID,
		"attempt":              attempts + 1,
	})
}

// SearchAndGrabBest searches enabled indexers for a media item (or episode), filters out blocklisted
// releases, enforces upgrade gates, and enqueues the highest-ranked eligible candidate.
func (w *Worker) SearchAndGrabBest(ctx context.Context, mediaItemID, episodeID string, approveUpgrade bool) (domain.Download, []profiles.RankedRelease, error) {
	if w.deps.Indexers == nil {
		return domain.Download{}, nil, errors.New("indexer aggregator not configured")
	}
	item, err := w.deps.Store.GetMediaItem(ctx, mediaItemID)
	if err != nil {
		return domain.Download{}, nil, err
	}
	prof, err := w.deps.Store.GetMediaProfile(ctx, item.ProfileID)
	if err != nil {
		prof = domain.DefaultHD2GBHrProfile()
	}
	if active, _ := w.deps.Store.HasActiveDownload(ctx, mediaItemID, episodeID); active {
		return domain.Download{}, nil, errors.New("download already active for this item")
	}

	existingRes := ""
	existingFiles, _ := w.deps.Store.ListMediaFiles(ctx, item.ID)
	for _, mf := range existingFiles {
		if episodeID == "" || mf.EpisodeID == episodeID {
			existingRes = mf.Resolution
			if existingRes == "" {
				existingRes = "unknown"
			}
			break
		}
	}
	if existingRes != "" && !prof.AutoUpgrade && !approveUpgrade {
		return domain.Download{}, nil, ErrUpgradeNotApproved
	}

	var season, episode, epRuntime int
	if episodeID != "" {
		if eps, eerr := w.deps.Store.ListEpisodes(ctx, item.ID); eerr == nil {
			for _, ep := range eps {
				if ep.ID == episodeID {
					season, episode, epRuntime = ep.SeasonNumber, ep.EpisodeNumber, ep.RuntimeMinutes
					break
				}
			}
		}
	}
	runtimeMins := item.RuntimeMinutes
	if epRuntime > 0 {
		runtimeMins = epRuntime
	}

	idxs, err := w.deps.Store.ListIndexers(ctx)
	if err != nil {
		return domain.Download{}, nil, err
	}
	qStr := item.Title
	if item.MediaType == domain.MediaTypeMovie && item.Year > 0 && item.TMDBID == 0 {
		qStr = fmt.Sprintf("%s %d", item.Title, item.Year)
	}
	raw, _ := w.deps.Indexers.SearchAll(ctx, idxs, indexers.SearchQuery{
		Query:     qStr,
		MediaType: item.MediaType,
		TMDBID:    item.TMDBID,
		TVDBID:    item.TVDBID,
		Season:    season,
		Episode:   episode,
	})
	for i := range raw {
		raw[i].DownloadURL = domain.SanitizeDownloadURL(raw[i].DownloadURL)
	}
	_ = w.deps.Store.TouchMediaLastSearched(ctx, item.ID, time.Now().UTC())

	blKeys, _ := w.deps.Store.ListBlocklistedKeys(ctx, item.ID)
	ranked, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType:          item.MediaType,
		Title:              item.Title,
		AlternateTitles:    domain.ExtractAliases(item.MetadataJSON),
		OriginalLanguage:   domain.ExtractOriginalLanguage(item.MetadataJSON),
		Year:               item.Year,
		Season:             season,
		Episode:            episode,
		RuntimeMinutes:     runtimeMins,
		ExistingResolution: existingRes,
		ManualApproval:     approveUpgrade,
		BlocklistedIDs:     blKeys,
	}, raw)
	if len(ranked) == 0 {
		return domain.Download{}, ranked, ErrNoEligibleReleases
	}

	best := ranked[0]
	status := domain.DownloadQueued
	if best.Protocol == domain.ProtocolBitTorrent && w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
		status = domain.DownloadPausedVPNDown
	}
	dl, err := w.deps.Store.UpsertDownload(ctx, domain.Download{
		MediaItemID:  item.ID,
		EpisodeID:    episodeID,
		IndexerID:    best.IndexerID,
		Protocol:     best.Protocol,
		ReleaseID:    best.ReleaseID,
		ReleaseTitle: best.Title,
		DownloadURL:  best.DownloadURL,
		InfoHash:     best.InfoHash,
		Status:       status,
	})
	if err != nil {
		return domain.Download{}, ranked, err
	}
	w.Notify()
	return dl, ranked, nil
}

func (w *Worker) failJob(ctx context.Context, dl domain.Download, code, msg string) {
	dl.Status = domain.DownloadFailed
	dl.ErrorCode = code
	dl.ErrorMessage = msg
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)
}

func (w *Worker) processUsenet(ctx context.Context, dl domain.Download) {
	if w.deps.Usenet == nil {
		w.failJob(ctx, dl, "usenet_unconfigured", "no usenet server configured")
		return
	}
	now := time.Now().UTC()
	dl.Status = domain.DownloadDownloading
	dl.LastProgressAt = &now
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	fetchURL := w.injectIndexerAuth(ctx, dl.IndexerID, dl.DownloadURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		w.failJob(ctx, dl, "nzb_fetch_error", domain.RedactSecrets(err.Error()))
		return
	}
	resp, err := w.deps.HTTPClient.Do(req)
	if err != nil {
		w.failJob(ctx, dl, "nzb_fetch_error", domain.RedactSecrets(err.Error()))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		w.blocklistJob(ctx, dl, "par2_unrepairable", fmt.Sprintf("nzb HTTP %d", resp.StatusCode))
		return
	}
	if resp.StatusCode >= 400 {
		w.failJob(ctx, dl, "nzb_http_error", fmt.Sprintf("nzb HTTP %d", resp.StatusCode))
		return
	}
	nzb, err := usenet.ParseNZB(resp.Body)
	if err != nil {
		w.blocklistJob(ctx, dl, "par2_unrepairable", err.Error())
		return
	}

	jobStaging := filepath.Join(w.deps.StagingDir, "usenet-"+dl.ID)
	defer os.RemoveAll(jobStaging)

	files, err := w.deps.Usenet.DownloadNZB(ctx, nzb, jobStaging)
	if err != nil {
		if isNNTPMissingArticle(err) {
			w.blocklistJob(ctx, dl, "nntp_missing_article", domain.RedactSecrets(err.Error()))
			return
		}
		if isCorruptUsenetRelease(err) {
			w.blocklistJob(ctx, dl, "par2_unrepairable", domain.RedactSecrets(err.Error()))
			return
		}
		w.failJob(ctx, dl, "nntp_download_error", domain.RedactSecrets(err.Error()))
		return
	}

	dl.Status = domain.DownloadUnpacking
	dl.ProgressPct = 80
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	var candidateMedia []string
	for _, f := range files {
		low := strings.ToLower(f)
		ext := strings.ToLower(filepath.Ext(low))
		switch {
		case strings.HasSuffix(low, ".zip"):
			extracted, err := unpack.SafeExtractZIP(f, filepath.Join(jobStaging, "extracted"), 0)
			if err != nil {
				reason := "unpack_failed"
				if errors.Is(err, unpack.ErrPasswordProtected) {
					reason = "password_protected"
				} else if errors.Is(err, unpack.ErrPathTraversal) || errors.Is(err, unpack.ErrPoisonFile) {
					reason = "poison_file"
				}
				w.blocklistJob(ctx, dl, reason, err.Error())
				return
			}
			candidateMedia = append(candidateMedia, extracted...)
		case unpack.IsFirstRARVolume(f):
			extracted, err := unpack.SafeExtractRAR(f, filepath.Join(jobStaging, "extracted"), 0)
			if err != nil {
				reason := "unpack_failed"
				if errors.Is(err, unpack.ErrPasswordProtected) {
					reason = "password_protected"
				} else if errors.Is(err, unpack.ErrPathTraversal) || errors.Is(err, unpack.ErrPoisonFile) {
					reason = "poison_file"
				}
				w.blocklistJob(ctx, dl, reason, err.Error())
				return
			}
			candidateMedia = append(candidateMedia, extracted...)
		case unpack.IsSecondaryRARVolume(f):
			// Handled automatically by rardecode when opening the first volume.
			continue
		case skipExts[ext]:
			continue
		default:
			if poisoned, reason := release.CheckPoison([]string{f}, false, nil); poisoned {
				w.blocklistJob(ctx, dl, reason, "poison file in usenet payload")
				return
			}
			candidateMedia = append(candidateMedia, f)
		}
	}

	bestVideo := pickLargestVideo(candidateMedia)
	if bestVideo == "" {
		w.blocklistJob(ctx, dl, "unpack_failed", "no valid video file found in usenet download")
		return
	}

	dl.Status = domain.DownloadImporting
	dl.ProgressPct = 90
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	parsed := release.ParseTitle(dl.ReleaseTitle)
	imp, err := w.deps.Organizer.ImportVerifiedMedia(ctx, organizer.ImportRequest{
		MediaItemID:    dl.MediaItemID,
		EpisodeID:      dl.EpisodeID,
		SourcePath:     bestVideo,
		Quality:        parsed.Quality,
		Resolution:     parsed.Resolution,
		Protocol:       domain.ProtocolUsenet,
		ManualApproval: true,
	})
	if err != nil {
		w.failJob(ctx, dl, "import_error", err.Error())
		return
	}

	w.postImportHooks(ctx, dl.MediaItemID, dl.EpisodeID, imp.MediaFile)
	w.resetFailover(dl.MediaItemID, dl.EpisodeID)

	dl.Status = domain.DownloadCompleted
	dl.ProgressPct = 100
	dl.BytesTotal = imp.MediaFile.SizeBytes
	dl.BytesDone = imp.MediaFile.SizeBytes
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)
	_, _ = w.deps.Store.EmitEvent(ctx, "download.completed", "download", dl.ID, map[string]any{
		"protocol": "usenet", "path": imp.MediaFile.AbsolutePath,
	})
}

func (w *Worker) processBitTorrent(ctx context.Context, dl domain.Download) {
	if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
		dl.Status = domain.DownloadPausedVPNDown
		_, _ = w.deps.Store.UpsertDownload(ctx, dl)
		_, _ = w.deps.Store.EmitEvent(ctx, "download.paused_vpn_down", "download", dl.ID, map[string]any{
			"release_id": dl.ReleaseID,
		})
		return
	}

	sc, err := w.ensureSwarm(ctx)
	if err != nil {
		if errors.Is(err, airvpn.ErrVPNFailClosed) {
			dl.Status = domain.DownloadPausedVPNDown
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
			return
		}
		w.failJob(ctx, dl, "swarm_init_error", err.Error())
		return
	}

	metaStart := time.Now().UTC()
	dl.Status = domain.DownloadFetchingMetadata
	dl.MetadataStartedAt = &metaStart
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	t, err := sc.AddSource(ctx, dl.DownloadURL)
	if err != nil {
		w.failJob(ctx, dl, "torrent_add_error", err.Error())
		return
	}
	ihHex := strings.ToLower(t.InfoHash().HexString())
	dl.InfoHash = ihHex
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	prof := domain.DefaultHD2GBHrProfile()
	if dl.MediaItemID != "" {
		if item, err := w.deps.Store.GetMediaItem(ctx, dl.MediaItemID); err == nil {
			if p, err := w.deps.Store.GetMediaProfile(ctx, item.ProfileID); err == nil {
				prof = p
			}
		}
	}

	metaTimeout := time.Duration(prof.TorrentHygiene.MetadataStuckTimeoutSeconds) * time.Second
	select {
	case <-t.GotInfo():
	case <-time.After(metaTimeout):
		sc.Drop(ihHex)
		w.blocklistJob(ctx, dl, "metadata_stuck", "torrent metadata resolution timed out")
		return
	case <-ctx.Done():
		return
	}

	// Pre-flight poison check across all files in torrent BEFORE downloading payload!
	info := t.Info()
	tFiles := info.UpvertedFiles()
	names := make([]string, len(tFiles))
	for i, f := range tFiles {
		names[i] = f.DisplayPath(info)
	}
	if poisoned, reason := release.CheckPoison(names, false, prof.TorrentHygiene.PoisonExtensions); poisoned {
		sc.Drop(ihHex)
		w.blocklistJob(ctx, dl, reason, "poison file detected in torrent manifest")
		return
	}

	t.DownloadAll()
	now := time.Now().UTC()
	dl.Status = domain.DownloadDownloading
	dl.BytesTotal = t.Length()
	dl.LastProgressAt = &now
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	stallTimeout := time.Duration(prof.TorrentHygiene.NoProgressStallTimeoutSecond) * time.Second
	lastBytes := t.BytesCompleted()
	lastProgTime := time.Now()

	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
			dl.Status = domain.DownloadPausedVPNDown
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
			return
		}
		done := t.BytesCompleted()
		if done > lastBytes {
			lastBytes = done
			lastProgTime = time.Now()
		}
		if dl.BytesTotal > 0 {
			dl.BytesDone = done
			dl.ProgressPct = (float64(done) / float64(dl.BytesTotal)) * 100.0
		}
		if done >= t.Length() && t.Length() > 0 {
			break
		}
		if time.Since(lastProgTime) >= stallTimeout {
			sc.Drop(ihHex)
			w.blocklistJob(ctx, dl, "no_progress_stall", "torrent stalled with zero progress")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}

	// Pick largest video file in the torrent to relocate directly into Jellyfin library!
	videoIdx := -1
	var maxVidLen int64
	for i, f := range tFiles {
		rel := f.DisplayPath(info)
		ext := strings.ToLower(filepath.Ext(rel))
		if videoExts[ext] && f.Length > maxVidLen {
			maxVidLen = f.Length
			videoIdx = i
		}
	}
	if videoIdx < 0 {
		sc.Drop(ihHex)
		w.blocklistJob(ctx, dl, "unpack_failed", "torrent contains no video file")
		return
	}

	item, err := w.deps.Store.GetMediaItem(ctx, dl.MediaItemID)
	if err != nil {
		w.failJob(ctx, dl, "media_item_missing", err.Error())
		return
	}
	rf, err := w.deps.Store.GetRootFolder(ctx, item.RootFolderID)
	if err != nil {
		w.failJob(ctx, dl, "root_folder_missing", err.Error())
		return
	}

	videoRel := tFiles[videoIdx].DisplayPath(info)
	ext := filepath.Ext(videoRel)
	var targetPath, nfoPath string
	var ep domain.Episode
	if item.MediaType == domain.MediaTypeMovie {
		_, targetPath, nfoPath, err = organizer.TargetMoviePaths(rf.Path, item.Title, item.Year, item.TMDBID, ext)
	} else {
		eps, _ := w.deps.Store.ListEpisodes(ctx, item.ID)
		for _, cand := range eps {
			if cand.ID == dl.EpisodeID {
				ep = cand
				break
			}
		}
		_, targetPath, nfoPath, err = organizer.TargetEpisodePaths(rf.Path, item.Title, item.Year, item.TVDBID, ep.SeasonNumber, ep.EpisodeNumber, ep.Title, ext)
	}
	if err != nil {
		w.failJob(ctx, dl, "target_path_error", err.Error())
		return
	}

	dl.Status = domain.DownloadImporting
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	// Zero-duplication move-and-seed: move ONLY the media file directly into Jellyfin library
	// and compact skipped files into partfile so seeding continues seamlessly!
	partfilePath := filepath.Join(w.deps.PartfileDir, ihHex+".parts")
	fileMaps, err := sc.RelocateAndKeepSeeding(ihHex, dl.ID, map[int]string{videoIdx: targetPath}, partfilePath)
	if err != nil {
		w.failJob(ctx, dl, "relocate_error", err.Error())
		return
	}

	writtenNFO := ""
	if item.WriteNFO {
		if item.MediaType == domain.MediaTypeMovie {
			doc := nfo.MovieNFO{Title: item.Title, Year: item.Year, Runtime: item.RuntimeMinutes}
			if item.TMDBID > 0 {
				doc.UniqueIDs = append(doc.UniqueIDs, nfo.UniqueID{Type: "tmdb", Default: true, Value: strconv.Itoa(item.TMDBID)})
			}
			if err := nfo.WriteMovieNFO(nfoPath, doc); err == nil {
				writtenNFO = nfoPath
			}
		} else {
			doc := nfo.EpisodeNFO{Title: ep.Title, Season: ep.SeasonNumber, Episode: ep.EpisodeNumber, Aired: ep.AirDate}
			if err := nfo.WriteEpisodeNFO(nfoPath, doc); err == nil {
				writtenNFO = nfoPath
			}
		}
	}

	parsed := release.ParseTitle(dl.ReleaseTitle)
	sha, _ := bittorrent.FileSHA256(targetPath)
	rel, _ := filepath.Rel(rf.Path, targetPath)
	mf, err := w.deps.Store.UpsertMediaFile(ctx, domain.MediaFile{
		MediaItemID:    item.ID,
		EpisodeID:      dl.EpisodeID,
		RelativePath:   filepath.ToSlash(rel),
		AbsolutePath:   targetPath,
		SizeBytes:      maxVidLen,
		SHA256:         sha,
		Quality:        parsed.Quality,
		Resolution:     parsed.Resolution,
		SourceProtocol: domain.ProtocolBitTorrent,
		AdoptedInPlace: false,
		NFOPath:        writtenNFO,
	})
	if err != nil {
		w.failJob(ctx, dl, "store_media_file_error", err.Error())
		return
	}

	for _, fm := range fileMaps {
		if fm.TorrentFileIndex == videoIdx {
			fm.MediaFileID = mf.ID
		}
		_ = w.deps.Store.UpsertTorrentFileMap(ctx, fm)
	}

	w.postImportHooks(ctx, dl.MediaItemID, dl.EpisodeID, mf)
	w.resetFailover(dl.MediaItemID, dl.EpisodeID)

	dl.Status = domain.DownloadSeeding
	dl.ProgressPct = 100
	dl.BytesDone = dl.BytesTotal
	dl.PartfilePath = partfilePath
	dl.MetaInfoPath = persistMetaInfo(w.deps.PartfileDir, ihHex, func(buf *bytes.Buffer) error {
		mi := t.Metainfo()
		return mi.Write(buf)
	})
	dl.ZeroDuplicationRelocated = true
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)
	_, _ = w.deps.Store.EmitEvent(ctx, "download.relocated_seeding", "download", dl.ID, map[string]any{
		"info_hash": ihHex, "library_path": targetPath, "zero_duplication": true,
	})
}

func (w *Worker) postImportHooks(ctx context.Context, mediaItemID, episodeID string, mf domain.MediaFile) {
	item, err := w.deps.Store.GetMediaItem(ctx, mediaItemID)
	if err == nil && w.deps.Subtitles != nil {
		langs := []string{"en"}
		if prof, perr := w.deps.Store.GetMediaProfile(ctx, item.ProfileID); perr == nil && len(prof.SubtitleLanguages) > 0 {
			langs = prof.SubtitleLanguages
		}
		var season, episode int
		if episodeID != "" {
			if eps, eerr := w.deps.Store.ListEpisodes(ctx, item.ID); eerr == nil {
				for _, ep := range eps {
					if ep.ID == episodeID {
						season, episode = ep.SeasonNumber, ep.EpisodeNumber
						break
					}
				}
			}
		}
		_, _ = w.deps.Subtitles.SearchAndDownload(ctx, subtitles.FetchRequest{
			MediaFile: mf, TMDBID: item.TMDBID, TVDBID: item.TVDBID,
			Season: season, Episode: episode, Languages: langs,
		})
	}
	if w.deps.Jellyfin != nil {
		_ = w.deps.Jellyfin.NotifyMediaUpdated(ctx, mf.AbsolutePath, "Created")
	}
}

// injectIndexerAuth attaches an indexer's SecretRef (e.g. NZBgeek apikey) strictly in-memory
// at outbound fetch time so raw secrets are never persisted in downloads.download_url or API/MCP responses.
func (w *Worker) injectIndexerAuth(ctx context.Context, indexerID, rawURL string) string {
	if indexerID == "" || w.deps.ResolveSecret == nil || rawURL == "" {
		return rawURL
	}
	list, err := w.deps.Store.ListIndexers(ctx)
	if err != nil {
		return rawURL
	}
	for _, idx := range list {
		if idx.ID == indexerID && idx.SecretRef != "" {
			if secret := w.deps.ResolveSecret(idx.SecretRef); secret != "" {
				if u, err := url.Parse(rawURL); err == nil {
					q := u.Query()
					if q.Get("apikey") == "" {
						q.Set("apikey", secret)
						u.RawQuery = q.Encode()
						return u.String()
					}
				}
			}
			break
		}
	}
	return rawURL
}

func isNNTPMissingArticle(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "430") || strings.Contains(s, "no such article")
}

// isCorruptUsenetRelease identifies permanent per-release Usenet defects (yEnc CRC/decode corruption,
// bad filename, unrepairable PAR2) that should be blocklisted and trigger failover (ADV-17),
// while leaving transient NNTP/network errors (502, timeouts, resets) non-blocklisted.
func isCorruptUsenetRelease(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, marker := range []string{
		"yenc pcrc32 mismatch",
		"yenc crc32 mismatch",
		"yenc whole-file crc32 mismatch",
		"missing =ybegin",
		"unsafe yenc filename",
		"par2_unrepairable",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

func pickLargestVideo(paths []string) string {
	best := ""
	var maxSz int64
	for _, p := range paths {
		if !videoExts[strings.ToLower(filepath.Ext(p))] {
			continue
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Size() > maxSz {
			maxSz = info.Size()
			best = p
		}
	}
	return best
}
