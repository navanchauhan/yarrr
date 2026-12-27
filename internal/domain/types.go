package domain

import (
	"net/url"
	"regexp"
	"strings"
	"time"
)

type MediaType string

const (
	MediaTypeMovie  MediaType = "movie"
	MediaTypeSeries MediaType = "series"
	MediaTypeBook   MediaType = "book"  // Reserved extension seam
	MediaTypeMusic  MediaType = "music" // Reserved extension seam
)

type Protocol string

const (
	ProtocolUsenet     Protocol = "usenet"
	ProtocolBitTorrent Protocol = "bittorrent"
	ProtocolAdopted    Protocol = "adopted"
)

type DownloadStatus string

const (
	DownloadQueued           DownloadStatus = "queued"
	DownloadFetchingMetadata DownloadStatus = "fetching_metadata"
	DownloadDownloading      DownloadStatus = "downloading"
	DownloadVerifying        DownloadStatus = "verifying"
	DownloadUnpacking        DownloadStatus = "unpacking"
	DownloadImporting        DownloadStatus = "importing"
	DownloadSeeding          DownloadStatus = "seeding"
	DownloadCompleted        DownloadStatus = "completed"
	DownloadPausedVPNDown    DownloadStatus = "paused_vpn_down"
	DownloadBlocklisted      DownloadStatus = "blocklisted"
	DownloadFailed           DownloadStatus = "failed"
)

type AirVPNState string

const (
	AirVPNDisabled     AirVPNState = "disabled"
	AirVPNDisconnected AirVPNState = "disconnected"
	AirVPNConnecting   AirVPNState = "connecting"
	AirVPNUp           AirVPNState = "up"
	AirVPNRotating     AirVPNState = "rotating"
)

type AvailabilityStatus string

const (
	AvailabilityAnnounced AvailabilityStatus = "announced"
	AvailabilityInCinemas AvailabilityStatus = "in_cinemas"
	AvailabilityReleased  AvailabilityStatus = "released"
)

type LibraryStatus string

const (
	LibraryStatusUnreleased  LibraryStatus = "unreleased"
	LibraryStatusMissing     LibraryStatus = "missing"
	LibraryStatusDownloading LibraryStatus = "downloading"
	LibraryStatusAvailable   LibraryStatus = "available"
)

func NormalizeAvailability(a AvailabilityStatus) AvailabilityStatus {
	switch a {
	case AvailabilityAnnounced, AvailabilityInCinemas, AvailabilityReleased:
		return a
	default:
		return AvailabilityReleased
	}
}

func parseISODate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if len(s) >= 10 {
		s = s[:10]
	}
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// ComputeMovieAvailability derives a movie's current availability state from TMDB release dates.
func ComputeMovieAvailability(m MediaItem, now time.Time) AvailabilityStatus {
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	hasAnyDate := false
	if d, ok := parseISODate(m.DigitalReleaseDate); ok {
		hasAnyDate = true
		if !d.After(today) {
			return AvailabilityReleased
		}
	}
	if d, ok := parseISODate(m.PhysicalReleaseDate); ok {
		hasAnyDate = true
		if !d.After(today) {
			return AvailabilityReleased
		}
	}
	if d, ok := parseISODate(m.InCinemasDate); ok {
		hasAnyDate = true
		if !d.After(today) {
			return AvailabilityInCinemas
		}
	}
	if hasAnyDate {
		return AvailabilityAnnounced
	}
	if m.Year > 0 && m.Year > today.Year() {
		return AvailabilityAnnounced
	}
	return AvailabilityReleased
}

func availabilityRank(a AvailabilityStatus) int {
	switch NormalizeAvailability(a) {
	case AvailabilityAnnounced:
		return 1
	case AvailabilityInCinemas:
		return 2
	default:
		return 3
	}
}

// IsMovieAvailableForDownload returns true when the movie's current availability meets its minimum_availability threshold.
func IsMovieAvailableForDownload(m MediaItem, now time.Time) bool {
	cur := ComputeMovieAvailability(m, now)
	req := NormalizeAvailability(m.MinimumAvailability)
	return availabilityRank(cur) >= availabilityRank(req)
}

// IsEpisodeAired returns true when an episode has aired on or before today.
func IsEpisodeAired(ep Episode, now time.Time) bool {
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	if d, ok := parseISODate(ep.AirDate); ok {
		return !d.After(today)
	}
	return ep.SeasonNumber > 0
}

type RootFolder struct {
	ID                   string    `json:"id"`
	MediaType            MediaType `json:"media_type"`
	Path                 string    `json:"path"`
	RecyclePath          string    `json:"recycle_path"`
	RecycleRetentionDays int       `json:"recycle_retention_days"`
	AdoptedInPlace       bool      `json:"adopted_in_place"`
	CreatedAt            time.Time `json:"created_at"`
}

type SizeCapsMBPerMin struct {
	Movie  float64 `json:"movie"`
	Series float64 `json:"series"`
}

type SourcePriority struct {
	PreferUsenetOverBitTorrent bool `json:"prefer_usenet_over_bittorrent"`
}

type TorrentHygiene struct {
	MinSeeders                   int      `json:"min_seeders"`
	MetadataStuckTimeoutSeconds  int      `json:"metadata_stuck_timeout_seconds"`
	NoProgressStallTimeoutSecond int      `json:"no_progress_stall_timeout_seconds"`
	RejectPoisonFiles            bool     `json:"reject_poison_files"`
	PoisonExtensions             []string `json:"poison_extensions"`
}

type ProfileExtensions struct {
	CodecScores    map[string]int `json:"codec_scores"`
	HDRScores      map[string]int `json:"hdr_scores"`
	AudioScores    map[string]int `json:"audio_scores"`
	PreferSmallest bool           `json:"prefer_smallest,omitempty"`
}

type MediaProfile struct {
	ID                        string            `json:"id"`
	Name                      string            `json:"name"`
	IsDefault                 bool              `json:"is_default"`
	AutoUpgrade               bool              `json:"auto_upgrade"`
	PrimaryResolution         string            `json:"primary_resolution"`
	CutoffQuality             string            `json:"cutoff_quality"`
	FallbackResolutions       []string          `json:"fallback_resolutions"`
	AllowAutoUpgradeToFallbck bool              `json:"allow_auto_upgrade_to_fallback"`
	SizeCaps                  SizeCapsMBPerMin  `json:"size_caps_mb_per_min"`
	SourcePriority            SourcePriority    `json:"source_priority"`
	TorrentHygiene            TorrentHygiene    `json:"torrent_hygiene"`
	SubtitleLanguages         []string          `json:"subtitle_languages"`
	Extensions                ProfileExtensions `json:"extensions"`
}

func DefaultHD2GBHrProfile() MediaProfile {
	return MediaProfile{
		ID:                        "prof-hd-2gb-hr",
		Name:                      "HD 2GB/hr",
		IsDefault:                 true,
		AutoUpgrade:               false,
		PrimaryResolution:         "1080p",
		CutoffQuality:             "Bluray-1080p",
		FallbackResolutions:       []string{"2160p"},
		AllowAutoUpgradeToFallbck: false,
		SizeCaps: SizeCapsMBPerMin{
			Movie:  33.3,
			Series: 25.0,
		},
		SourcePriority: SourcePriority{
			PreferUsenetOverBitTorrent: true,
		},
		TorrentHygiene: TorrentHygiene{
			MinSeeders:                   1,
			MetadataStuckTimeoutSeconds:  3600,
			NoProgressStallTimeoutSecond: 86400,
			RejectPoisonFiles:            true,
			PoisonExtensions:             []string{".exe", ".bat", ".cmd", ".scr", ".msi", ".lnk", ".vbs", ".ps1", ".sh"},
		},
		SubtitleLanguages: []string{"en"},
		Extensions: ProfileExtensions{
			CodecScores: map[string]int{},
			HDRScores:   map[string]int{},
			AudioScores: map[string]int{},
		},
	}
}

type Collection struct {
	ID           string `json:"id"`
	TMDBID       int    `json:"tmdb_id"`
	Title        string `json:"title"`
	Overview     string `json:"overview"`
	PosterURL    string `json:"poster_url"`
	Monitored    bool   `json:"monitored"`
	RootFolderID string `json:"root_folder_id,omitempty"`
	ProfileID    string `json:"profile_id,omitempty"`
}

type MediaItem struct {
	ID                  string             `json:"id"`
	MediaType           MediaType          `json:"media_type"`
	Title               string             `json:"title"`
	SortTitle           string             `json:"sort_title"`
	Year                int                `json:"year,omitempty"`
	RuntimeMinutes      int                `json:"runtime_minutes,omitempty"`
	TMDBID              int                `json:"tmdb_id,omitempty"`
	TVDBID              int                `json:"tvdb_id,omitempty"`
	IMDBID              string             `json:"imdb_id,omitempty"`
	CollectionID        string             `json:"collection_id,omitempty"`
	RootFolderID        string             `json:"root_folder_id"`
	FolderPath          string             `json:"folder_path"`
	ProfileID           string             `json:"profile_id"`
	Monitored           bool               `json:"monitored"`
	MinimumAvailability AvailabilityStatus `json:"minimum_availability,omitempty"`
	InCinemasDate       string             `json:"in_cinemas_date,omitempty"`
	DigitalReleaseDate  string             `json:"digital_release_date,omitempty"`
	PhysicalReleaseDate string             `json:"physical_release_date,omitempty"`
	LastSearchedAt      *time.Time         `json:"last_searched_at,omitempty"`
	AvailabilityStatus  AvailabilityStatus `json:"availability_status,omitempty"`
	LibraryStatus       LibraryStatus      `json:"library_status,omitempty"`
	HasFile             bool               `json:"has_file"`
	AdoptedInPlace      bool               `json:"adopted_in_place"`
	WriteNFO            bool               `json:"write_nfo"`
	MetadataJSON        string             `json:"metadata_json,omitempty"`
}

type Episode struct {
	ID             string `json:"id"`
	SeriesID       string `json:"series_id"`
	TVDBEpisodeID  int    `json:"tvdb_episode_id,omitempty"`
	SeasonNumber   int    `json:"season_number"`
	EpisodeNumber  int    `json:"episode_number"`
	Title          string `json:"title"`
	AirDate        string `json:"air_date,omitempty"`
	RuntimeMinutes int    `json:"runtime_minutes,omitempty"`
	Monitored      bool   `json:"monitored"`
	MetadataJSON   string `json:"metadata_json,omitempty"`
}

type MediaFile struct {
	ID             string   `json:"id"`
	MediaItemID    string   `json:"media_item_id"`
	EpisodeID      string   `json:"episode_id,omitempty"`
	RelativePath   string   `json:"relative_path"`
	AbsolutePath   string   `json:"absolute_path"`
	SizeBytes      int64    `json:"size_bytes"`
	SHA256         string   `json:"sha256,omitempty"`
	Quality        string   `json:"quality"`
	Resolution     string   `json:"resolution"`
	SourceProtocol Protocol `json:"source_protocol"`
	AdoptedInPlace bool     `json:"adopted_in_place"`
	NFOPath        string   `json:"nfo_path,omitempty"`
}

type Subtitle struct {
	ID              string `json:"id"`
	MediaFileID     string `json:"media_file_id"`
	Provider        string `json:"provider"`
	Language        string `json:"language"`
	Forced          bool   `json:"forced"`
	HearingImpaired bool   `json:"hearing_impaired"`
	FilePath        string `json:"file_path"`
}

type Indexer struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Protocol   Protocol `json:"protocol"`
	Enabled    bool     `json:"enabled"`
	BaseURL    string   `json:"base_url"`
	Priority   int      `json:"priority"`
	TimeoutMS  int      `json:"timeout_ms"`
	ConfigJSON string   `json:"config_json,omitempty"`
	SecretRef  string   `json:"secret_ref,omitempty"`
}

type Download struct {
	ID                        string         `json:"id"`
	MediaItemID               string         `json:"media_item_id,omitempty"`
	EpisodeID                 string         `json:"episode_id,omitempty"`
	IndexerID                 string         `json:"indexer_id,omitempty"`
	Protocol                  Protocol       `json:"protocol"`
	ReleaseID                 string         `json:"release_id"`
	ReleaseTitle              string         `json:"release_title"`
	DownloadURL               string         `json:"download_url,omitempty"`
	InfoHash                  string         `json:"info_hash,omitempty"`
	Status                    DownloadStatus `json:"status"`
	ProgressPct               float64        `json:"progress_pct"`
	BytesTotal                int64          `json:"bytes_total"`
	BytesDone                 int64          `json:"bytes_done"`
	BytesUploaded             int64          `json:"bytes_uploaded"`
	SeedRatio                 float64        `json:"seed_ratio"`
	StagingPath              string         `json:"staging_path,omitempty"`
	PartfilePath             string         `json:"partfile_path,omitempty"`
	MetaInfoPath             string         `json:"metainfo_path,omitempty"`
	ZeroDuplicationRelocated bool           `json:"zero_duplication_relocated"`
	LastProgressAt            *time.Time     `json:"last_progress_at,omitempty"`
	MetadataStartedAt         *time.Time     `json:"metadata_started_at,omitempty"`
	HeartbeatAt               *time.Time     `json:"heartbeat_at,omitempty"`
	WorkerLeaseID             string         `json:"worker_lease_id,omitempty"`
	RecoveryAttempts          int            `json:"recovery_attempts"`
	NextRetryAt               *time.Time     `json:"next_retry_at,omitempty"`
	UpdatedAt                 *time.Time     `json:"updated_at,omitempty"`
	ErrorCode                 string         `json:"error_code,omitempty"`
	ErrorMessage              string         `json:"error_message,omitempty"`
}

type TorrentFileMap struct {
	ID                string `json:"id"`
	DownloadID        string `json:"download_id"`
	TorrentFileIndex  int    `json:"torrent_file_index"`
	TorrentRelPath    string `json:"torrent_rel_path"`
	TorrentByteOffset int64  `json:"torrent_byte_offset"`
	TorrentByteLength int64  `json:"torrent_byte_length"`
	StorageKind       string `json:"storage_kind"`
	DiskPath          string `json:"disk_path,omitempty"`
	PartfileOffset    int64  `json:"partfile_offset,omitempty"`
	MediaFileID       string `json:"media_file_id,omitempty"`
}

type BlocklistEntry struct {
	ID           string   `json:"id"`
	MediaItemID  string   `json:"media_item_id,omitempty"`
	EpisodeID    string   `json:"episode_id,omitempty"`
	Protocol     Protocol `json:"protocol"`
	ReleaseID    string   `json:"release_id"`
	InfoHash     string   `json:"info_hash,omitempty"`
	ReleaseTitle string   `json:"release_title"`
	Reason       string   `json:"reason"`
}

type RecycleEntry struct {
	ID             string     `json:"id"`
	RootFolderID   string     `json:"root_folder_id"`
	MediaItemID    string     `json:"media_item_id,omitempty"`
	EpisodeID      string     `json:"episode_id,omitempty"`
	OriginalPath   string     `json:"original_path"`
	RecycledPath   string     `json:"recycled_path"`
	CompanionPaths []string   `json:"companion_paths"`
	Reason         string     `json:"reason"`
	RecycledAt     time.Time  `json:"recycled_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	PrunedAt       *time.Time `json:"pruned_at,omitempty"`
}

type SyncTarget struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	Name           string     `json:"name"`
	Enabled        bool       `json:"enabled"`
	BaseURL        string     `json:"base_url"`
	ConfigJSON     string     `json:"config_json,omitempty"`
	LastSyncAt     *time.Time `json:"last_sync_at,omitempty"`
	LastSyncStatus string     `json:"last_sync_status,omitempty"`
}

type DomainEvent struct {
	Seq        int64          `json:"seq,omitempty"`
	EventID    string         `json:"event_id"`
	EventType  string         `json:"event_type"`
	EntityType string         `json:"entity_type"`
	EntityID   string         `json:"entity_id"`
	Timestamp  time.Time      `json:"timestamp"`
	Payload    map[string]any `json:"payload"`
}

type ErrorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

type AirVPNHealth struct {
	Enabled           bool        `json:"enabled"`
	State             AirVPNState `json:"state"`
	BitTorrentAllowed bool        `json:"bittorrent_allowed"`
	Server            string      `json:"server,omitempty"`
	ForwardedPort     int         `json:"forwarded_port,omitempty"`
	AutoHealEnabled   bool        `json:"auto_heal_enabled"`
	AutoHealRotations int         `json:"auto_heal_rotations"`
	LastHealthCheckAt *time.Time  `json:"last_health_check_at,omitempty"`
}

type UsenetHealth struct {
	Configured        bool `json:"configured"`
	TLS               bool `json:"tls"`
	RouteViaVPN       bool `json:"route_via_vpn"`
	ActiveConnections int  `json:"active_connections"`
}

type WorkerRecoveryHealth struct {
	WorkerID                  string `json:"worker_id"`
	ActiveLeases              int    `json:"active_leases"`
	StaleReconciled           int64  `json:"stale_reconciled"`
	GhostBlocklistsReconciled int64  `json:"ghost_blocklists_reconciled"`
	UsenetNoProgressRetries   int64  `json:"usenet_no_progress_retries"`
	BTStallBlocklists         int64  `json:"bt_stall_blocklists"`
	EscalatedTerminal         int64  `json:"escalated_terminal"`
}

type HealthStatus struct {
	Status    string                `json:"status"`
	Version   string                `json:"version"`
	Commit    string                `json:"commit,omitempty"`
	SQLiteWAL bool                  `json:"sqlite_wal"`
	AirVPN    AirVPNHealth          `json:"airvpn"`
	Usenet    UsenetHealth          `json:"usenet"`
	Recovery  *WorkerRecoveryHealth `json:"recovery,omitempty"`
}

type RenameOperation struct {
	MediaFileID        string   `json:"media_file_id"`
	FromPath           string   `json:"from_path"`
	ToPath             string   `json:"to_path"`
	CompanionSubtitles []string `json:"companion_subtitles"`
}

type RenamePlan struct {
	DryRun       bool              `json:"dry_run"`
	Applied      bool              `json:"applied"`
	PreviewToken string            `json:"preview_token,omitempty"`
	Operations   []RenameOperation `json:"operations"`
}

var secretKVRegex = regexp.MustCompile(`(?i)(api[_-]?key|password|private[_-]?key|preshared[_-]?key|token|secret|authorization)\s*([=:]\s*)([^\s,"'&;]+)`)

// RedactSecrets masks credential values in logs, diagnostics, and error strings (Hard Invariant #4).
func RedactSecrets(s string, knownSecrets ...string) string {
	out := secretKVRegex.ReplaceAllString(s, `${1}${2}[REDACTED]`)
	for _, sec := range knownSecrets {
		if len(sec) >= 4 {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	return out
}

var secretQueryKeys = map[string]bool{
	"apikey":        true,
	"api_key":       true,
	"api-key":       true,
	"key":           true,
	"passkey":       true,
	"token":         true,
	"access_token":  true,
	"auth":          true,
	"secret":        true,
	"password":      true,
}

// SanitizeDownloadURL strips sensitive credential query parameters (e.g. NZBgeek apikey)
// before a URL is stored, returned via HTTP API, or returned via MCP (Hard Invariant #4).
func SanitizeDownloadURL(rawURL string) string {
	if rawURL == "" || strings.HasPrefix(strings.ToLower(rawURL), "magnet:") {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return RedactSecrets(rawURL)
	}
	if u.User != nil {
		u.User = nil
	}
	q := u.Query()
	changed := false
	for k := range q {
		if secretQueryKeys[strings.ToLower(k)] {
			q.Del(k)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return u.String()
}
