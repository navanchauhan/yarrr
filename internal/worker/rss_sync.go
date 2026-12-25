package worker

import (
	"context"
	"errors"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/profiles"
)

type RSSSyncSummary struct {
	CheckedAt          time.Time `json:"checked_at"`
	IndexersPolled     int       `json:"indexers_polled"`
	ItemsFetched       int       `json:"items_fetched"`
	MatchedItems       int       `json:"matched_items"`
	DownloadsEnqueued  int       `json:"downloads_enqueued"`
	EnqueuedReleaseIDs []string  `json:"enqueued_release_ids,omitempty"`
}

// RunRSSSync executes True RSS Sync (RULING-08): pulls recent feeds in O(indexers) requests
// (no per-item queries), matches locally in memory against ALL monitored missing movies,
// aired TV episodes, and opt-in auto-upgrade cutoffs, and enqueues top eligible candidates.
func (wa *Watcher) RunRSSSync(ctx context.Context) (RSSSyncSummary, error) {
	wa.runMu.Lock()
	defer wa.runMu.Unlock()

	now := time.Now().UTC()
	sum := RSSSyncSummary{CheckedAt: now}
	if wa.worker == nil || wa.worker.deps.Indexers == nil {
		return sum, errors.New("indexer aggregator not configured")
	}

	idxs, err := wa.store.ListIndexers(ctx)
	if err != nil {
		return sum, err
	}
	feed, polled, _ := wa.worker.deps.Indexers.FetchRecentRSS(ctx, idxs)
	sum.IndexersPolled = polled
	sum.ItemsFetched = len(feed)
	if len(feed) == 0 {
		return sum, nil
	}

	// Deduplicate feed items by (protocol, release_id)
	seen := make(map[string]bool, len(feed))
	dedupFeed := make([]profiles.Candidate, 0, len(feed))
	for _, c := range feed {
		k := string(c.Protocol) + "|" + c.ReleaseID
		if seen[k] {
			continue
		}
		seen[k] = true
		c.DownloadURL = domain.SanitizeDownloadURL(c.DownloadURL)
		dedupFeed = append(dedupFeed, c)
	}

	items, err := wa.store.ListMediaItems(ctx)
	if err != nil {
		return sum, err
	}
	items, _ = wa.store.EnrichMediaItems(ctx, items)
	blKeys, _ := wa.store.ListBlocklistedKeys(ctx, "")

	enqueueBest := func(item domain.MediaItem, episodeID string, top profiles.RankedRelease) bool {
		if active, _ := wa.store.HasActiveDownload(ctx, item.ID, episodeID); active {
			return false
		}
		status := domain.DownloadQueued
		if top.Protocol == domain.ProtocolBitTorrent && wa.worker.deps.AirVPN != nil && !wa.worker.deps.AirVPN.IsAllowed() {
			status = domain.DownloadPausedVPNDown
		}
		dl, derr := wa.store.UpsertDownload(ctx, domain.Download{
			MediaItemID:  item.ID,
			EpisodeID:    episodeID,
			IndexerID:    top.IndexerID,
			Protocol:     top.Protocol,
			ReleaseID:    top.ReleaseID,
			ReleaseTitle: top.Title,
			DownloadURL:  domain.SanitizeDownloadURL(top.DownloadURL),
			InfoHash:     top.InfoHash,
			Status:       status,
		})
		if derr != nil {
			return false
		}
		wa.worker.Notify()
		sum.DownloadsEnqueued++
		sum.EnqueuedReleaseIDs = append(sum.EnqueuedReleaseIDs, dl.ReleaseID)
		return true
	}

	for _, item := range items {
		if !item.Monitored || ctx.Err() != nil {
			continue
		}
		prof, perr := wa.store.GetMediaProfile(ctx, item.ProfileID)
		if perr != nil {
			prof = domain.DefaultHD2GBHrProfile()
		}

		if item.MediaType == domain.MediaTypeMovie {
			if !item.HasFile {
				if !domain.IsMovieAvailableForDownload(item, now) {
					continue
				}
				ranked, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
					MediaType:        domain.MediaTypeMovie,
					Title:            item.Title,
					OriginalLanguage: domain.ExtractOriginalLanguage(item.MetadataJSON),
					Year:             item.Year,
					RuntimeMinutes: item.RuntimeMinutes,
					BlocklistedIDs: blKeys,
				}, dedupFeed)
				if len(ranked) > 0 {
					sum.MatchedItems++
					enqueueBest(item, "", ranked[0])
				}
				continue
			}
			if prof.AutoUpgrade {
				files, _ := wa.store.ListMediaFiles(ctx, item.ID)
				if len(files) > 0 && !profiles.MeetsCutoff(prof, files[0].Quality) {
					ranked, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
						MediaType:          domain.MediaTypeMovie,
						Title:              item.Title,
						OriginalLanguage:   domain.ExtractOriginalLanguage(item.MetadataJSON),
						Year:               item.Year,
						RuntimeMinutes:     item.RuntimeMinutes,
						ExistingResolution: files[0].Resolution,
						BlocklistedIDs:     blKeys,
					}, dedupFeed)
					if len(ranked) > 0 {
						sum.MatchedItems++
						enqueueBest(item, "", ranked[0])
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
				if !ep.Monitored || ep.SeasonNumber <= 0 || !domain.IsEpisodeAired(ep, now) {
					continue
				}
				mf, hasFile := fileByEp[ep.ID]
				if hasFile && (!prof.AutoUpgrade || profiles.MeetsCutoff(prof, mf.Quality)) {
					continue
				}
				existingRes := ""
				if hasFile {
					existingRes = mf.Resolution
				}
				rt := item.RuntimeMinutes
				if ep.RuntimeMinutes > 0 {
					rt = ep.RuntimeMinutes
				}
				ranked, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
					MediaType:          domain.MediaTypeSeries,
					Title:              item.Title,
					AlternateTitles:    domain.ExtractAliases(item.MetadataJSON),
					OriginalLanguage:   domain.ExtractOriginalLanguage(item.MetadataJSON),
					Year:               item.Year,
					Season:             ep.SeasonNumber,
					Episode:            ep.EpisodeNumber,
					RuntimeMinutes:     rt,
					ExistingResolution: existingRes,
					BlocklistedIDs:     blKeys,
				}, dedupFeed)
				if len(ranked) > 0 {
					sum.MatchedItems++
					enqueueBest(item, ep.ID, ranked[0])
				}
			}
		}
	}

	_, _ = wa.store.EmitEvent(ctx, "watcher.rss_sync_completed", "watcher", "release-watcher", map[string]any{
		"indexers_polled":    sum.IndexersPolled,
		"items_fetched":      sum.ItemsFetched,
		"matched_items":      sum.MatchedItems,
		"downloads_enqueued": sum.DownloadsEnqueued,
	})
	return sum, nil
}
