package worker

import (
	"context"
	"sync"
	"time"

	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/profiles"
	"github.com/navanchauhan/yarrr/internal/store"
)

type WatcherConfig struct {
	Enabled                 bool
	MissingPollInterval     time.Duration
	MetadataRefreshInterval time.Duration
	StartupDelay            time.Duration
}

type WatcherSummary struct {
	CheckedAt          time.Time `json:"checked_at"`
	MetadataRefreshed  int       `json:"metadata_refreshed"`
	MissingChecked     int       `json:"missing_checked"`
	UnreleasedSkipped  int       `json:"unreleased_skipped"`
	CutoffChecked      int       `json:"cutoff_checked"`
	DownloadsEnqueued  int       `json:"downloads_enqueued"`
	EnqueuedReleaseIDs []string  `json:"enqueued_release_ids,omitempty"`
}

// Watcher periodically monitors tracked movies and TV episodes:
//   - Refreshes TMDB theatrical/digital/physical release dates for upcoming unreleased movies.
//   - Searches indexers and triggers auto-failover downloads for monitored missing items once available/aired.
//   - Checks cutoff-unmet items ONLY when their MediaProfile explicitly enables auto_upgrade.
type Watcher struct {
	store   *store.Store
	catalog *catalog.Service
	worker  *Worker
	cfg     WatcherConfig

	runMu       sync.Mutex
	lastMetaRef time.Time
}

func NewWatcher(st *store.Store, cat *catalog.Service, w *Worker, cfg WatcherConfig) *Watcher {
	if cfg.MissingPollInterval <= 0 {
		cfg.MissingPollInterval = 15 * time.Minute
	}
	if cfg.MetadataRefreshInterval <= 0 {
		cfg.MetadataRefreshInterval = 6 * time.Hour
	}
	return &Watcher{
		store:   st,
		catalog: cat,
		worker:  w,
		cfg:     cfg,
	}
}

func (wa *Watcher) Start(ctx context.Context) {
	if !wa.cfg.Enabled {
		return
	}
	if wa.cfg.StartupDelay > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wa.cfg.StartupDelay):
		}
	}
	ticker := time.NewTicker(wa.cfg.MissingPollInterval)
	defer ticker.Stop()

	for {
		_, _ = wa.RunOnce(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunOnce executes a single deterministic watcher pass.
func (wa *Watcher) RunOnce(ctx context.Context, forceMetadataRefresh bool) (WatcherSummary, error) {
	wa.runMu.Lock()
	defer wa.runMu.Unlock()

	now := time.Now().UTC()
	sum := WatcherSummary{CheckedAt: now}

	items, err := wa.store.ListMediaItems(ctx)
	if err != nil {
		return sum, err
	}
	items, _ = wa.store.EnrichMediaItems(ctx, items)

	refreshMeta := forceMetadataRefresh || wa.lastMetaRef.IsZero() || now.Sub(wa.lastMetaRef) >= wa.cfg.MetadataRefreshInterval

	for _, item := range items {
		if !item.Monitored {
			continue
		}
		if ctx.Err() != nil {
			break
		}

		prof, perr := wa.store.GetMediaProfile(ctx, item.ProfileID)
		if perr != nil {
			prof = domain.DefaultHD2GBHrProfile()
		}

		if item.MediaType == domain.MediaTypeMovie {
			// Refresh TMDB release dates on upcoming or missing movies periodically.
			if !item.HasFile && item.TMDBID > 0 && wa.catalog != nil && refreshMeta {
				if updated, rerr := wa.catalog.RefreshMovieReleaseDates(ctx, item); rerr == nil {
					item = wa.store.EnrichMediaItem(ctx, updated)
					sum.MetadataRefreshed++
				}
			}

			if !item.HasFile {
				if !domain.IsMovieAvailableForDownload(item, now) {
					sum.UnreleasedSkipped++
					continue
				}
				if active, _ := wa.store.HasActiveDownload(ctx, item.ID, ""); active {
					continue
				}
				sum.MissingChecked++
				dl, _, gerr := wa.worker.SearchAndGrabBest(ctx, item.ID, "", false)
				if gerr == nil {
					sum.DownloadsEnqueued++
					sum.EnqueuedReleaseIDs = append(sum.EnqueuedReleaseIDs, dl.ReleaseID)
				}
				continue
			}

			// Existing file: ONLY check cutoff upgrades if profile explicitly has AutoUpgrade=true.
			if prof.AutoUpgrade {
				files, _ := wa.store.ListMediaFiles(ctx, item.ID)
				if len(files) > 0 && !profiles.MeetsCutoff(prof, files[0].Quality) {
					if active, _ := wa.store.HasActiveDownload(ctx, item.ID, ""); active {
						continue
					}
					sum.CutoffChecked++
					dl, _, gerr := wa.worker.SearchAndGrabBest(ctx, item.ID, "", false)
					if gerr == nil {
						sum.DownloadsEnqueued++
						sum.EnqueuedReleaseIDs = append(sum.EnqueuedReleaseIDs, dl.ReleaseID)
					}
				}
			}
			continue
		}

		if item.MediaType == domain.MediaTypeSeries {
			eps, _ := wa.store.ListEpisodes(ctx, item.ID)
			files, _ := wa.store.ListMediaFiles(ctx, item.ID)
			fileByEp := make(map[string]domain.MediaFile, len(files))
			for _, f := range files {
				if f.EpisodeID != "" {
					fileByEp[f.EpisodeID] = f
				}
			}
			for _, ep := range eps {
				if !ep.Monitored {
					continue
				}
				if !domain.IsEpisodeAired(ep, now) {
					sum.UnreleasedSkipped++
					continue
				}
				mf, hasFile := fileByEp[ep.ID]
				if !hasFile {
					if active, _ := wa.store.HasActiveDownload(ctx, item.ID, ep.ID); active {
						continue
					}
					sum.MissingChecked++
					dl, _, gerr := wa.worker.SearchAndGrabBest(ctx, item.ID, ep.ID, false)
					if gerr == nil {
						sum.DownloadsEnqueued++
						sum.EnqueuedReleaseIDs = append(sum.EnqueuedReleaseIDs, dl.ReleaseID)
					}
				} else if prof.AutoUpgrade && !profiles.MeetsCutoff(prof, mf.Quality) {
					if active, _ := wa.store.HasActiveDownload(ctx, item.ID, ep.ID); active {
						continue
					}
					sum.CutoffChecked++
					dl, _, gerr := wa.worker.SearchAndGrabBest(ctx, item.ID, ep.ID, false)
					if gerr == nil {
						sum.DownloadsEnqueued++
						sum.EnqueuedReleaseIDs = append(sum.EnqueuedReleaseIDs, dl.ReleaseID)
					}
				}
			}
		}
	}

	if refreshMeta {
		wa.lastMetaRef = now
	}
	_, _ = wa.store.EmitEvent(ctx, "watcher.pass_completed", "watcher", "release-watcher", map[string]any{
		"missing_checked":    sum.MissingChecked,
		"unreleased_skipped": sum.UnreleasedSkipped,
		"cutoff_checked":     sum.CutoffChecked,
		"downloads_enqueued": sum.DownloadsEnqueued,
	})
	return sum, nil
}
