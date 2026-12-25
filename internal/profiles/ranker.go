package profiles

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/release"
)

var qualityRank = map[string]int{
	"HDTV-720p":    1,
	"WEBDL-720p":   2,
	"Bluray-720p":  3,
	"HDTV-1080p":   4,
	"WEBRip-1080p": 5,
	"WEBDL-1080p":  6,
	"Bluray-1080p": 7,
	"Remux-1080p":  8,
	"WEBDL-2160p":  9,
	"Bluray-2160p": 10,
}

// QualityRank returns the ordered rank for a quality label (0 if unknown).
func QualityRank(q string) int {
	for k, v := range qualityRank {
		if strings.EqualFold(k, q) {
			return v
		}
	}
	return 0
}

// MeetsCutoff returns true when the given quality meets or exceeds the profile's CutoffQuality.
func MeetsCutoff(profile domain.MediaProfile, quality string) bool {
	cutoff := QualityRank(profile.CutoffQuality)
	if cutoff == 0 {
		return true
	}
	return QualityRank(quality) >= cutoff
}

type Candidate struct {
	ReleaseID         string          `json:"release_id"`
	IndexerID         string          `json:"indexer_id"`
	Protocol          domain.Protocol `json:"protocol"`
	Title             string          `json:"title"`
	Resolution        string          `json:"resolution"`
	Quality           string          `json:"quality"`
	SizeBytes         int64           `json:"size_bytes"`
	Seeders           *int            `json:"seeders,omitempty"`
	InfoHash          string          `json:"info_hash,omitempty"`
	DownloadURL       string          `json:"download_url,omitempty"`
	Files             []string        `json:"files,omitempty"`
	PasswordProtected bool            `json:"password_protected,omitempty"`
}

type RankRequest struct {
	MediaType          domain.MediaType
	Title              string
	AlternateTitles    []string
	OriginalLanguage   string
	Year               int
	Season             int
	Episode            int
	RuntimeMinutes     int
	ExistingResolution string
	ManualApproval     bool
	BlocklistedIDs     map[string]bool
}

type RankedRelease struct {
	Candidate
	Score int `json:"score"`
}

type RejectedRelease struct {
	ReleaseID string `json:"release_id"`
	Title     string `json:"title"`
	Reason    string `json:"reason"`
}

func MaxSizeMB(profile domain.MediaProfile, mediaType domain.MediaType, runtimeMinutes int) float64 {
	if runtimeMinutes <= 0 {
		if mediaType == domain.MediaTypeMovie {
			runtimeMinutes = 120
		} else {
			runtimeMinutes = 45
		}
	}
	rate := profile.SizeCaps.Movie
	if mediaType == domain.MediaTypeSeries {
		rate = profile.SizeCaps.Series
	}
	return rate * float64(runtimeMinutes)
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

// EvaluateAndRank filters and ranks releases strictly per HD 2GB/hr & constitution invariants.
func EvaluateAndRank(profile domain.MediaProfile, req RankRequest, candidates []Candidate) ([]RankedRelease, []RejectedRelease) {
	var rejected []RejectedRelease
	if req.ExistingResolution != "" && !profile.AutoUpgrade && !req.ManualApproval {
		for _, c := range candidates {
			rejected = append(rejected, RejectedRelease{
				ReleaseID: c.ReleaseID,
				Title:     c.Title,
				Reason:    "auto_upgrade_disabled",
			})
		}
		return nil, rejected
	}

	capMB := MaxSizeMB(profile, req.MediaType, req.RuntimeMinutes)
	var valid []Candidate

	for _, c := range candidates {
		if req.BlocklistedIDs != nil && (req.BlocklistedIDs[c.ReleaseID] || (c.InfoHash != "" && req.BlocklistedIDs[c.InfoHash])) {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "blocklisted"})
			continue
		}

		// Parse release metadata for resolution/quality/TV-episode/year/title validation.
		parsed := release.ParseTitle(c.Title)
		if c.Resolution == "" || c.Resolution == "unknown" {
			c.Resolution = parsed.Resolution
		}
		if c.Quality == "" || c.Quality == "unknown" {
			c.Quality = parsed.Quality
		}

		// ADV-07: Enforce Movie vs TV separation, title prefix match, and movie year match.
		if req.MediaType == domain.MediaTypeMovie && parsed.IsTVRelease {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "media_type_mismatch"})
			continue
		}
		if req.MediaType == domain.MediaTypeSeries && req.Season > 0 {
			if parsed.Season != req.Season || (req.Episode > 0 && parsed.Episode != req.Episode) {
				rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "episode_mismatch"})
				continue
			}
		}
		if req.Title != "" {
			allTitles := make([]string, 0, 1+len(req.AlternateTitles))
			allTitles = append(allTitles, req.Title)
			allTitles = append(allTitles, req.AlternateTitles...)
			if !release.TitleMatchesAny(allTitles, c.Title) {
				rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "title_mismatch"})
				continue
			}
		}
		if req.MediaType == domain.MediaTypeMovie && req.Year > 0 && parsed.Year > 0 {
			diff := parsed.Year - req.Year
			if diff < -1 || diff > 1 {
				rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "year_mismatch"})
				continue
			}
		}
		if req.MediaType == domain.MediaTypeSeries && req.Year > 0 && parsed.Year > 0 && parsed.Year < req.Year-1 {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "year_mismatch"})
			continue
		}
		// ADV-19 / RULING-09 / ADV-21: Reject foreign-only dubs unless matching native original_language or Multi/Dual/English.
		if release.IsForeignOnlyRelease(c.Title, req.Title, req.OriginalLanguage) {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "foreign_language"})
			continue
		}

		// Poison & password check on sight.
		if profile.TorrentHygiene.RejectPoisonFiles {
			if poisoned, reason := release.CheckPoison(c.Files, c.PasswordProtected, profile.TorrentHygiene.PoisonExtensions); poisoned {
				rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: reason})
				continue
			}
			if poisoned, reason := release.CheckPoison([]string{c.Title}, false, profile.TorrentHygiene.PoisonExtensions); poisoned {
				rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: reason})
				continue
			}
		}

		// Dead torrent filtering (0 or unknown seeders).
		if c.Protocol == domain.ProtocolBitTorrent {
			if c.Seeders == nil || *c.Seeders < profile.TorrentHygiene.MinSeeders {
				rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "zero_seeders"})
				continue
			}
		}

		// Size cap check (33.3 MB/min movies, 25.0 MB/min TV) with float64 tolerance so exact 33.3*120=3996.0 passes.
		sizeMB := float64(c.SizeBytes) / (1024.0 * 1024.0)
		if sizeMB > capMB+1e-6 {
			rejected = append(rejected, RejectedRelease{
				ReleaseID: c.ReleaseID,
				Title:     c.Title,
				Reason:    fmt.Sprintf("exceeds_size_cap_%.1fMB", capMB),
			})
			continue
		}
		if profile.Extensions.PreferSmallest && c.SizeBytes > 0 && sizeMB < 40.0 {
			rejected = append(rejected, RejectedRelease{
				ReleaseID: c.ReleaseID,
				Title:     c.Title,
				Reason:    "below_min_size",
			})
			continue
		}

		// Resolution eligibility: primary or fallback only.
		isPrimary := strings.EqualFold(c.Resolution, profile.PrimaryResolution)
		isFallback := containsString(profile.FallbackResolutions, c.Resolution)
		if !isPrimary && !isFallback {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "resolution_not_allowed"})
			continue
		}

		// Never auto-upgrade existing primary (e.g. 1080p) to fallback (4K) unless manually approved.
		if isFallback && strings.EqualFold(req.ExistingResolution, profile.PrimaryResolution) && !profile.AllowAutoUpgradeToFallbck && !req.ManualApproval {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "no_auto_upgrade_to_fallback"})
			continue
		}

		valid = append(valid, c)
	}

	// 4K (fallback) ONLY when zero valid primary (1080p) releases exist — unless prefer_smallest
	// is enabled to let compact 720p and 1080p releases compete directly on size (ADV-20).
	hasPrimary := false
	for _, c := range valid {
		if strings.EqualFold(c.Resolution, profile.PrimaryResolution) {
			hasPrimary = true
			break
		}
	}
	var eligible []Candidate
	for _, c := range valid {
		if !profile.Extensions.PreferSmallest && hasPrimary && !strings.EqualFold(c.Resolution, profile.PrimaryResolution) {
			rejected = append(rejected, RejectedRelease{ReleaseID: c.ReleaseID, Title: c.Title, Reason: "primary_resolution_available"})
			continue
		}
		eligible = append(eligible, c)
	}

	ranked := make([]RankedRelease, 0, len(eligible))
	for _, c := range eligible {
		score := computeScore(profile, c)
		ranked = append(ranked, RankedRelease{Candidate: c, Score: score})
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if profile.Extensions.PreferSmallest {
			// ADV-20: Usenet strictly first, then smallest known size_bytes (unknown 0 sorted last).
			ui := profile.SourcePriority.PreferUsenetOverBitTorrent && ranked[i].Protocol == domain.ProtocolUsenet
			uj := profile.SourcePriority.PreferUsenetOverBitTorrent && ranked[j].Protocol == domain.ProtocolUsenet
			if ui != uj {
				return ui
			}
			siBytes, sjBytes := ranked[i].SizeBytes, ranked[j].SizeBytes
			if siBytes == 0 {
				siBytes = 1 << 62
			}
			if sjBytes == 0 {
				sjBytes = 1 << 62
			}
			if siBytes != sjBytes {
				return siBytes < sjBytes
			}
		}
		if ranked[i].Score != ranked[j].Score {
			return ranked[i].Score > ranked[j].Score
		}
		// Tie-break: higher seeders for torrents, then smaller size within cap.
		si, sj := 0, 0
		if ranked[i].Seeders != nil {
			si = *ranked[i].Seeders
		}
		if ranked[j].Seeders != nil {
			sj = *ranked[j].Seeders
		}
		if si != sj {
			return si > sj
		}
		return ranked[i].SizeBytes < ranked[j].SizeBytes
	})

	return ranked, rejected
}

func computeScore(profile domain.MediaProfile, c Candidate) int {
	score := 0
	// Hard priority: Usenet strictly outranks BitTorrent whenever both satisfy the profile.
	if profile.SourcePriority.PreferUsenetOverBitTorrent && c.Protocol == domain.ProtocolUsenet {
		score += 100000
	}
	// Quality rank capped at cutoff quality preference.
	qRank := qualityRank[c.Quality]
	cutoffRank := qualityRank[profile.CutoffQuality]
	if cutoffRank > 0 && qRank > cutoffRank {
		qRank = cutoffRank
	}
	score += qRank * 1000

	// Extensible v1-empty codec/HDR/audio scoring hooks.
	low := strings.ToLower(c.Title)
	for token, pts := range profile.Extensions.CodecScores {
		if strings.Contains(low, strings.ToLower(token)) {
			score += pts
		}
	}
	for token, pts := range profile.Extensions.HDRScores {
		if strings.Contains(low, strings.ToLower(token)) {
			score += pts
		}
	}
	for token, pts := range profile.Extensions.AudioScores {
		if strings.Contains(low, strings.ToLower(token)) {
			score += pts
		}
	}
	return score
}

// CheckStall enforces metadata-stuck (~1h) and no-progress (~24h) torrent blocklist timeouts.
func CheckStall(dl domain.Download, profile domain.MediaProfile, now time.Time) (bool, string) {
	if dl.Protocol != domain.ProtocolBitTorrent {
		return false, ""
	}
	if dl.Status == domain.DownloadFetchingMetadata && dl.MetadataStartedAt != nil {
		if now.Sub(*dl.MetadataStartedAt) >= time.Duration(profile.TorrentHygiene.MetadataStuckTimeoutSeconds)*time.Second {
			return true, "metadata_stuck"
		}
	}
	if dl.Status == domain.DownloadDownloading && dl.LastProgressAt != nil {
		if now.Sub(*dl.LastProgressAt) >= time.Duration(profile.TorrentHygiene.NoProgressStallTimeoutSecond)*time.Second {
			return true, "no_progress_stall"
		}
	}
	return false, ""
}
