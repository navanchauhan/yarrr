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
	"sync/atomic"
	"time"

	"github.com/google/uuid"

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
	DisableDHT            bool
	AutoFailover          bool
	MaxFailoverAttempts   int
	WorkerID              string
	LeaseTTL              time.Duration
	ReconcileInterval     time.Duration
	ProgressFlushInterval time.Duration
	MaxRecoveryAttempts   int
	BaseRetryBackoff      time.Duration
	MaxRetryBackoff       time.Duration
}

// Worker drives queued Usenet and BitTorrent downloads asynchronously all the way through
// verification, safe unpack / zero-duplication move-and-seed, automatic candidate failover,
// NFO, OpenSubtitles, and Jellyfin notification.
type Worker struct {
	deps    Deps
	leaseID string
	wakeCh  chan struct{}

	mu               sync.Mutex
	inFlight         map[string]bool
	failoverAttempts map[string]int
	swarmMu          sync.Mutex
	swarm            *bittorrent.SwarmClient

	// Test-only override (zero in production, which always uses profile.TorrentHygiene).
	btStallTimeoutOverride time.Duration

	staleReconciled           atomic.Int64
	ghostBlocklistsReconciled atomic.Int64
	usenetNoProgressRetries   atomic.Int64
	btStallBlocklists         atomic.Int64
	escalatedTerminal         atomic.Int64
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
	if deps.WorkerID == "" {
		deps.WorkerID = "wrk-" + uuid.NewString()[:8]
	}
	if deps.LeaseTTL <= 0 {
		deps.LeaseTTL = 3 * time.Minute
	}
	if deps.ReconcileInterval <= 0 {
		deps.ReconcileInterval = 30 * time.Second
	}
	if deps.ProgressFlushInterval <= 0 {
		deps.ProgressFlushInterval = 15 * time.Second
	}
	if deps.MaxRecoveryAttempts <= 0 {
		deps.MaxRecoveryAttempts = 3
	}
	if deps.BaseRetryBackoff <= 0 {
		deps.BaseRetryBackoff = 30 * time.Second
	}
	if deps.MaxRetryBackoff <= 0 {
		deps.MaxRetryBackoff = 10 * time.Minute
	}
	return &Worker{
		deps:             deps,
		leaseID:          deps.WorkerID,
		wakeCh:           make(chan struct{}, 1),
		inFlight:         make(map[string]bool),
		failoverAttempts: make(map[string]int),
		swarm:            deps.Swarm,
	}
}

// RecoveryHealth returns aggregate non-sensitive recovery and lease counters for /healthz (ADV-23).
func (w *Worker) RecoveryHealth() domain.WorkerRecoveryHealth {
	w.mu.Lock()
	active := len(w.inFlight)
	w.mu.Unlock()
	return domain.WorkerRecoveryHealth{
		WorkerID:                  w.leaseID,
		ActiveLeases:              active,
		StaleReconciled:           w.staleReconciled.Load(),
		GhostBlocklistsReconciled: w.ghostBlocklistsReconciled.Load(),
		UsenetNoProgressRetries:   w.usenetNoProgressRetries.Load(),
		BTStallBlocklists:         w.btStallBlocklists.Load(),
		EscalatedTerminal:         w.escalatedTerminal.Load(),
	}
}

func (w *Worker) backoffForAttempt(attempt int) time.Duration {
	if attempt <= 1 {
		return w.deps.BaseRetryBackoff
	}
	d := w.deps.BaseRetryBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= w.deps.MaxRetryBackoff {
			return w.deps.MaxRetryBackoff
		}
	}
	return d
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
			dl.WorkerLeaseID = ""
			dl.NextRetryAt = nil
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

// RecoverOrphanedDownloads implements ADV-22 & ADV-23 startup reconciliation.
func (w *Worker) RecoverOrphanedDownloads(ctx context.Context) int {
	return w.ReconcileStaleDownloads(ctx, true)
}

// ReconcileStaleDownloads implements ADV-23: idempotently heals ghost active rows whose release is
// already blocklisted, and recovers unowned/stale active leases using bounded recovery attempts
// without disturbing actively heartbeating foreign workers, paused_vpn_down, or terminal jobs.
func (w *Worker) ReconcileStaleDownloads(ctx context.Context, startup bool) int {
	if w.deps.Store == nil {
		return 0
	}
	dls, err := w.deps.Store.ListDownloads(ctx)
	if err != nil {
		return 0
	}
	now := time.Now().UTC()
	reconciled := 0
	for _, dl := range dls {
		switch dl.Status {
		case domain.DownloadFetchingMetadata,
			domain.DownloadDownloading,
			domain.DownloadVerifying,
			domain.DownloadUnpacking,
			domain.DownloadImporting:
		default:
			continue
		}

		// Never touch a job actively executing inside this worker.
		w.mu.Lock()
		ownedHere := w.inFlight[dl.ID]
		w.mu.Unlock()
		if ownedHere {
			continue
		}

		// 1. Heal pre-existing ghost downloading rows whose release was already blocklisted.
		if reason, isBL, berr := w.deps.Store.FindBlocklistReason(ctx, dl.Protocol, dl.ReleaseID); berr == nil && isBL {
			prev := dl.Status
			dl.Status = domain.DownloadBlocklisted
			dl.WorkerLeaseID = ""
			dl.NextRetryAt = nil
			dl.ErrorCode = reason
			dl.ErrorMessage = "reconciled ghost active row matching existing blocklist entry"
			if _, uerr := w.deps.Store.UpsertDownload(ctx, dl); uerr == nil {
				reconciled++
				w.ghostBlocklistsReconciled.Add(1)
				_, _ = w.deps.Store.EmitEvent(ctx, "download.reconciled_ghost_blocklist", "download", dl.ID, map[string]any{
					"previous_status": prev,
					"protocol":        dl.Protocol,
					"reason":          reason,
				})
			}
			continue
		}

		// 2. Outside startup, respect live leases whose heartbeat/update is still within LeaseTTL.
		if !startup {
			ref := dl.HeartbeatAt
			if ref == nil {
				ref = dl.UpdatedAt
			}
			if ref == nil {
				ref = dl.LastProgressAt
			}
			if ref != nil && now.Sub(*ref) < w.deps.LeaseTTL {
				continue
			}
		}

		// 3. Enforce bounded recovery attempts to prevent infinite retry storms.
		prev := dl.Status
		if dl.RecoveryAttempts >= w.deps.MaxRecoveryAttempts {
			dl.Status = domain.DownloadFailed
			dl.WorkerLeaseID = ""
			dl.NextRetryAt = nil
			dl.ErrorCode = "recovery_budget_exhausted"
			dl.ErrorMessage = fmt.Sprintf("exceeded max recovery attempts (%d) from status %s", w.deps.MaxRecoveryAttempts, prev)
			if _, uerr := w.deps.Store.UpsertDownload(ctx, dl); uerr == nil {
				reconciled++
				w.escalatedTerminal.Add(1)
				_, _ = w.deps.Store.EmitEvent(ctx, "download.recovery_escalated", "download", dl.ID, map[string]any{
					"previous_status":   prev,
					"protocol":          dl.Protocol,
					"recovery_attempts": dl.RecoveryAttempts,
					"reason":            "recovery_budget_exhausted",
				})
			}
			continue
		}

		dl.Status = domain.DownloadQueued
		dl.WorkerLeaseID = ""
		dl.ProgressPct = 0
		dl.BytesDone = 0
		dl.ErrorCode = ""
		dl.ErrorMessage = ""
		dl.RecoveryAttempts++
		if startup {
			dl.NextRetryAt = nil
		} else {
			next := now.Add(w.backoffForAttempt(dl.RecoveryAttempts))
			dl.NextRetryAt = &next
		}
		if _, uerr := w.deps.Store.UpsertDownload(ctx, dl); uerr == nil {
			reconciled++
			w.staleReconciled.Add(1)
			_, _ = w.deps.Store.EmitEvent(ctx, "download.recovered_orphan", "download", dl.ID, map[string]any{
				"previous_status":   prev,
				"protocol":          dl.Protocol,
				"recovery_attempts": dl.RecoveryAttempts,
				"startup":           startup,
			})
		}
	}
	return reconciled
}

func (w *Worker) Start(ctx context.Context) {
	w.RecoverOrphanedDownloads(ctx)
	w.RestoreSeedingTorrents(ctx)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	reconcileTicker := time.NewTicker(w.deps.ReconcileInterval)
	defer reconcileTicker.Stop()
	defer w.PauseForVPNDown()

	for {
		w.pollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
		case <-reconcileTicker.C:
			if w.ReconcileStaleDownloads(ctx, false) > 0 {
				w.Notify()
			}
		case <-ticker.C:
		}
	}
}

func (w *Worker) pollOnce(ctx context.Context) {
	dls, err := w.deps.Store.ListDownloads(ctx)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, dl := range dls {
		if dl.Status != domain.DownloadQueued {
			continue
		}
		if dl.DownloadURL == "" {
			continue
		}
		if dl.NextRetryAt != nil && now.Before(*dl.NextRetryAt) {
			continue
		}
		if dl.Protocol == domain.ProtocolBitTorrent && w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
			dl.Status = domain.DownloadPausedVPNDown
			dl.WorkerLeaseID = ""
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
			continue
		}

		w.mu.Lock()
		if w.inFlight[dl.ID] {
			w.mu.Unlock()
			continue
		}
		w.inFlight[dl.ID] = true
		w.mu.Unlock()

		claimed, cerr := w.deps.Store.ClaimDownload(ctx, dl.ID, w.leaseID, now)
		if cerr != nil || !claimed {
			w.mu.Lock()
			delete(w.inFlight, dl.ID)
			w.mu.Unlock()
			continue
		}
		dl.WorkerLeaseID = w.leaseID
		hb := now
		dl.HeartbeatAt = &hb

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
	dl.WorkerLeaseID = ""
	dl.NextRetryAt = nil
	dl.ErrorCode = reason
	dl.ErrorMessage = msg
	entry := domain.BlocklistEntry{
		MediaItemID:  dl.MediaItemID,
		EpisodeID:    dl.EpisodeID,
		Protocol:     dl.Protocol,
		ReleaseID:    dl.ReleaseID,
		InfoHash:     dl.InfoHash,
		ReleaseTitle: dl.ReleaseTitle,
		Reason:       reason,
	}
	payload := map[string]any{
		"protocol": dl.Protocol, "release_id": dl.ReleaseID, "reason": reason,
	}
	var txErr error
	for attempt := 0; attempt < 3; attempt++ {
		if txErr = w.deps.Store.BlocklistDownloadTx(ctx, dl, entry, payload); txErr == nil {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
	}
	if txErr != nil {
		return
	}
	if reason == "no_progress_stall" || reason == "metadata_stuck" {
		w.btStallBlocklists.Add(1)
	}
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
	dl.WorkerLeaseID = ""
	dl.NextRetryAt = nil
	dl.ErrorCode = code
	dl.ErrorMessage = msg
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)
}

func isTransientUsenetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, usenet.ErrUsenetNoProgress) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, marker := range []string{
		"code 502",
		"timeout",
		"i/o timeout",
		"deadline exceeded",
		"connection reset",
		"broken pipe",
		"eof",
		"temporary",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// scheduleRetryableRecovery applies bounded exponential backoff for retryable Usenet/network
// stalls and escalates to terminal failed (recovery_budget_exhausted) once MaxRecoveryAttempts
// is exhausted, preventing infinite retry storms (ADV-23).
func (w *Worker) scheduleRetryableRecovery(ctx context.Context, dl domain.Download, code string, cause error) {
	now := time.Now().UTC()
	redacted := domain.RedactSecrets(cause.Error())
	if errors.Is(cause, usenet.ErrUsenetNoProgress) {
		w.usenetNoProgressRetries.Add(1)
	}
	if dl.RecoveryAttempts >= w.deps.MaxRecoveryAttempts {
		dl.Status = domain.DownloadFailed
		dl.WorkerLeaseID = ""
		dl.NextRetryAt = nil
		dl.ErrorCode = "recovery_budget_exhausted"
		dl.ErrorMessage = fmt.Sprintf("%s after %d recovery attempts: %s", code, dl.RecoveryAttempts, redacted)
		_, _ = w.deps.Store.UpsertDownload(ctx, dl)
		w.escalatedTerminal.Add(1)
		_, _ = w.deps.Store.EmitEvent(ctx, "download.recovery_escalated", "download", dl.ID, map[string]any{
			"protocol":          dl.Protocol,
			"reason":            "recovery_budget_exhausted",
			"last_error_code":   code,
			"recovery_attempts": dl.RecoveryAttempts,
		})
		return
	}
	dl.RecoveryAttempts++
	backoff := w.backoffForAttempt(dl.RecoveryAttempts)
	next := now.Add(backoff)
	dl.Status = domain.DownloadQueued
	dl.WorkerLeaseID = ""
	dl.NextRetryAt = &next
	dl.HeartbeatAt = &now
	dl.ErrorCode = code
	dl.ErrorMessage = redacted
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)
	_, _ = w.deps.Store.EmitEvent(ctx, "download.recovery_scheduled", "download", dl.ID, map[string]any{
		"protocol":          dl.Protocol,
		"reason":            code,
		"recovery_attempts": dl.RecoveryAttempts,
		"backoff_ms":        backoff.Milliseconds(),
		"next_retry_at":     next.Format(time.RFC3339Nano),
	})
}

func (w *Worker) processUsenet(ctx context.Context, dl domain.Download) {
	if w.deps.Usenet == nil {
		w.failJob(ctx, dl, "usenet_unconfigured", "no usenet server configured")
		return
	}
	now := time.Now().UTC()
	dl.Status = domain.DownloadDownloading
	dl.WorkerLeaseID = w.leaseID
	dl.LastProgressAt = &now
	dl.HeartbeatAt = &now
	dl.NextRetryAt = nil
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	fetchURL := w.injectIndexerAuth(ctx, dl.IndexerID, dl.DownloadURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		w.failJob(ctx, dl, "nzb_fetch_error", domain.RedactSecrets(err.Error()))
		return
	}
	resp, err := w.deps.HTTPClient.Do(req)
	if err != nil {
		if isTransientUsenetError(err) {
			w.scheduleRetryableRecovery(ctx, dl, "nzb_fetch_retry", err)
			return
		}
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

	lastFlushMono := time.Now()
	flushInterval := w.deps.ProgressFlushInterval
	files, err := w.deps.Usenet.DownloadNZBWithProgress(ctx, nzb, jobStaging, func(doneBytes, totalBytes int64) {
		if time.Since(lastFlushMono) < flushInterval && (totalBytes <= 0 || doneBytes < totalBytes) {
			return
		}
		lastFlushMono = time.Now()
		ts := time.Now().UTC()
		pct := 0.0
		if totalBytes > 0 {
			pct = (float64(doneBytes) / float64(totalBytes)) * 80.0
			if pct > 80.0 {
				pct = 80.0
			}
		}
		_ = w.deps.Store.UpdateDownloadProgress(ctx, dl.ID, w.leaseID, doneBytes, totalBytes, pct, &ts, ts)
	})
	if err != nil {
		if isNNTPMissingArticle(err) {
			w.blocklistJob(ctx, dl, "nntp_missing_article", domain.RedactSecrets(err.Error()))
			return
		}
		if isCorruptUsenetRelease(err) {
			w.blocklistJob(ctx, dl, "par2_unrepairable", domain.RedactSecrets(err.Error()))
			return
		}
		if isTransientUsenetError(err) {
			code := "usenet_transient_retry"
			if errors.Is(err, usenet.ErrUsenetNoProgress) {
				code = "usenet_no_progress"
			}
			w.scheduleRetryableRecovery(ctx, dl, code, err)
			return
		}
		w.failJob(ctx, dl, "nntp_download_error", domain.RedactSecrets(err.Error()))
		return
	}

	hbUnpack := time.Now().UTC()
	dl.Status = domain.DownloadUnpacking
	dl.ProgressPct = 80
	dl.HeartbeatAt = &hbUnpack
	dl.LastProgressAt = &hbUnpack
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

	doneNow := time.Now().UTC()
	dl.Status = domain.DownloadCompleted
	dl.WorkerLeaseID = ""
	dl.NextRetryAt = nil
	dl.HeartbeatAt = &doneNow
	dl.LastProgressAt = &doneNow
	dl.ErrorCode = ""
	dl.ErrorMessage = ""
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
		dl.WorkerLeaseID = ""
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
			dl.WorkerLeaseID = ""
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
			return
		}
		w.failJob(ctx, dl, "swarm_init_error", err.Error())
		return
	}

	metaStart := time.Now().UTC()
	dl.Status = domain.DownloadFetchingMetadata
	dl.WorkerLeaseID = w.leaseID
	dl.MetadataStartedAt = &metaStart
	dl.HeartbeatAt = &metaStart
	dl.NextRetryAt = nil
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
	metaMonoStart := time.Now()
	metaHB := time.NewTicker(w.deps.ProgressFlushInterval)
	metaDone := false
	for !metaDone {
		if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
			metaHB.Stop()
			dl.Status = domain.DownloadPausedVPNDown
			dl.WorkerLeaseID = ""
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
			return
		}
		if time.Since(metaMonoStart) >= metaTimeout {
			metaHB.Stop()
			sc.Drop(ihHex)
			w.blocklistJob(ctx, dl, "metadata_stuck", "torrent metadata resolution timed out")
			return
		}
		remaining := metaTimeout - time.Since(metaMonoStart)
		timer := time.NewTimer(remaining)
		select {
		case <-t.GotInfo():
			timer.Stop()
			metaDone = true
		case <-metaHB.C:
			timer.Stop()
			_ = w.deps.Store.UpdateDownloadProgress(ctx, dl.ID, w.leaseID, 0, 0, 0, nil, time.Now().UTC())
		case <-timer.C:
			metaHB.Stop()
			sc.Drop(ihHex)
			w.blocklistJob(ctx, dl, "metadata_stuck", "torrent metadata resolution timed out")
			return
		case <-ctx.Done():
			timer.Stop()
			metaHB.Stop()
			return
		}
	}
	metaHB.Stop()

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
	dl.WorkerLeaseID = w.leaseID
	dl.BytesTotal = t.Length()
	dl.LastProgressAt = &now
	dl.HeartbeatAt = &now
	_, _ = w.deps.Store.UpsertDownload(ctx, dl)

	stallTimeout := time.Duration(prof.TorrentHygiene.NoProgressStallTimeoutSecond) * time.Second
	if w.btStallTimeoutOverride > 0 {
		stallTimeout = w.btStallTimeoutOverride
	}
	lastBytes := t.BytesCompleted()
	lastFlushedBytes := lastBytes
	lastProgMono := time.Now()
	lastFlushMono := time.Now()
	flushInterval := w.deps.ProgressFlushInterval

	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
			dl.Status = domain.DownloadPausedVPNDown
			dl.WorkerLeaseID = ""
			_, _ = w.deps.Store.UpsertDownload(ctx, dl)
			return
		}
		done := t.BytesCompleted()
		progressed := false
		if done > lastBytes {
			lastBytes = done
			lastProgMono = time.Now()
			progressed = true
		}
		if dl.BytesTotal > 0 {
			dl.BytesDone = done
			dl.ProgressPct = (float64(done) / float64(dl.BytesTotal)) * 100.0
		}
		if done >= t.Length() && t.Length() > 0 {
			ts := time.Now().UTC()
			_ = w.deps.Store.UpdateDownloadProgress(ctx, dl.ID, w.leaseID, done, dl.BytesTotal, 100.0, &ts, ts)
			break
		}
		if time.Since(lastFlushMono) >= flushInterval || (progressed && done-lastFlushedBytes >= 1<<20) {
			ts := time.Now().UTC()
			var lp *time.Time
			if done > lastFlushedBytes {
				lp = &ts
				lastFlushedBytes = done
			}
			_ = w.deps.Store.UpdateDownloadProgress(ctx, dl.ID, w.leaseID, done, dl.BytesTotal, dl.ProgressPct, lp, ts)
			lastFlushMono = time.Now()
		}
		if time.Since(lastProgMono) >= stallTimeout {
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

	seedNow := time.Now().UTC()
	dl.Status = domain.DownloadSeeding
	dl.WorkerLeaseID = ""
	dl.NextRetryAt = nil
	dl.HeartbeatAt = &seedNow
	dl.LastProgressAt = &seedNow
	dl.ErrorCode = ""
	dl.ErrorMessage = ""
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
