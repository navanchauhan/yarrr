package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/metadata"
	"github.com/navanchauhan/yarrr/internal/store"
)

var (
	reColon    = regexp.MustCompile(`\s*:\s*`)
	reUnsafe   = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
	reSpaces   = regexp.MustCompile(`\s+`)
)

// SanitizeFilename produces filesystem-safe Jellyfin names without path traversal sequences.
func SanitizeFilename(name string) string {
	s := strings.ReplaceAll(name, "..", "")
	s = reColon.ReplaceAllString(s, " - ")
	s = reUnsafe.ReplaceAllString(s, " ")
	s = reSpaces.ReplaceAllString(strings.TrimSpace(s), " ")
	s = strings.Trim(s, ". ")
	if s == "" {
		return "Untitled"
	}
	return s
}

func MovieFolderName(title string, year, tmdbID int) string {
	safe := SanitizeFilename(title)
	if year > 0 && tmdbID > 0 {
		return fmt.Sprintf("%s (%d) [tmdbid-%d]", safe, year, tmdbID)
	}
	if year > 0 {
		return fmt.Sprintf("%s (%d)", safe, year)
	}
	return safe
}

func SeriesFolderName(title string, year, tvdbID int) string {
	safe := SanitizeFilename(title)
	if year > 0 && tvdbID > 0 {
		return fmt.Sprintf("%s (%d) [tvdbid-%d]", safe, year, tvdbID)
	}
	if year > 0 {
		return fmt.Sprintf("%s (%d)", safe, year)
	}
	return safe
}

type SearchResult struct {
	Type           string `json:"type"`
	ExternalID     int    `json:"external_id"`
	Provider       string `json:"provider"`
	Title          string `json:"title"`
	Year           int    `json:"year,omitempty"`
	Overview       string `json:"overview,omitempty"`
}

type Service struct {
	Store *store.Store
	TMDB  *metadata.TMDBClient
	TVDB  *metadata.TVDBClient
}

func NewService(st *store.Store, tmdb *metadata.TMDBClient, tvdb *metadata.TVDBClient) *Service {
	return &Service{Store: st, TMDB: tmdb, TVDB: tvdb}
}

func (s *Service) Search(ctx context.Context, query, kind string) ([]SearchResult, error) {
	switch kind {
	case "movie":
		res, err := s.TMDB.SearchMovies(ctx, query)
		if err != nil {
			return nil, err
		}
		out := make([]SearchResult, 0, len(res))
		for _, m := range res {
			out = append(out, SearchResult{Type: "movie", ExternalID: m.TMDBID, Provider: "tmdb", Title: m.Title, Year: m.Year, Overview: m.Overview})
		}
		return out, nil
	case "collection":
		res, err := s.TMDB.SearchCollections(ctx, query)
		if err != nil {
			return nil, err
		}
		out := make([]SearchResult, 0, len(res))
		for _, c := range res {
			out = append(out, SearchResult{Type: "collection", ExternalID: c.TMDBID, Provider: "tmdb", Title: c.Title, Overview: c.Overview})
		}
		return out, nil
	case "series":
		res, err := s.TVDB.SearchSeries(ctx, query)
		if err != nil {
			return nil, err
		}
		out := make([]SearchResult, 0, len(res))
		for _, tv := range res {
			out = append(out, SearchResult{Type: "series", ExternalID: tv.TVDBID, Provider: "tvdb", Title: tv.Title, Year: tv.Year, Overview: tv.Overview})
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported search type %q", kind)
	}
}

func (s *Service) AddMovie(ctx context.Context, tmdbID int, rootFolderID, profileID string, monitored bool) (domain.MediaItem, error) {
	return s.AddMovieWithAvailability(ctx, tmdbID, rootFolderID, profileID, monitored, domain.AvailabilityReleased)
}

func (s *Service) AddMovieWithAvailability(ctx context.Context, tmdbID int, rootFolderID, profileID string, monitored bool, minAvail domain.AvailabilityStatus) (domain.MediaItem, error) {
	if existing, err := s.Store.FindMediaItemByExternalID(ctx, domain.MediaTypeMovie, tmdbID, 0); err == nil {
		return existing, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return domain.MediaItem{}, err
	}

	rf, err := s.Store.GetRootFolder(ctx, rootFolderID)
	if err != nil {
		return domain.MediaItem{}, fmt.Errorf("root folder %s: %w", rootFolderID, err)
	}
	meta, err := s.TMDB.GetMovie(ctx, tmdbID)
	if err != nil {
		return domain.MediaItem{}, err
	}
	metaRaw, _ := json.Marshal(meta)

	// Flat movie folder under rootFolder (never nested inside a collection folder).
	folderPath := filepath.Join(rf.Path, MovieFolderName(meta.Title, meta.Year, meta.TMDBID))
	item, err := s.Store.CreateMediaItem(ctx, domain.MediaItem{
		MediaType:           domain.MediaTypeMovie,
		Title:               meta.Title,
		Year:                meta.Year,
		RuntimeMinutes:      meta.RuntimeMinutes,
		TMDBID:              meta.TMDBID,
		IMDBID:              meta.IMDBID,
		RootFolderID:        rf.ID,
		FolderPath:          folderPath,
		ProfileID:           profileID,
		Monitored:           monitored,
		MinimumAvailability: domain.NormalizeAvailability(minAvail),
		InCinemasDate:       meta.InCinemasDate,
		DigitalReleaseDate:  meta.DigitalReleaseDate,
		PhysicalReleaseDate: meta.PhysicalReleaseDate,
		AdoptedInPlace:      false,
		WriteNFO:            true,
		MetadataJSON:        string(metaRaw),
	})
	if err != nil {
		return domain.MediaItem{}, err
	}
	_, _ = s.Store.EmitEvent(ctx, "media.added", "media_item", item.ID, map[string]any{
		"media_type": "movie", "tmdb_id": item.TMDBID, "title": item.Title,
		"minimum_availability": item.MinimumAvailability,
		"digital_release_date": item.DigitalReleaseDate,
	})
	return item, nil
}

// RefreshMovieReleaseDates queries TMDB for updated theatrical/digital/physical dates on a tracked movie.
func (s *Service) RefreshMovieReleaseDates(ctx context.Context, item domain.MediaItem) (domain.MediaItem, error) {
	if s.TMDB == nil || item.MediaType != domain.MediaTypeMovie || item.TMDBID <= 0 {
		return item, nil
	}
	meta, err := s.TMDB.GetMovie(ctx, item.TMDBID)
	if err != nil {
		return item, err
	}
	changed := false
	if meta.InCinemasDate != "" && meta.InCinemasDate != item.InCinemasDate {
		item.InCinemasDate = meta.InCinemasDate
		changed = true
	}
	if meta.DigitalReleaseDate != "" && meta.DigitalReleaseDate != item.DigitalReleaseDate {
		item.DigitalReleaseDate = meta.DigitalReleaseDate
		changed = true
	}
	if meta.PhysicalReleaseDate != "" && meta.PhysicalReleaseDate != item.PhysicalReleaseDate {
		item.PhysicalReleaseDate = meta.PhysicalReleaseDate
		changed = true
	}
	if meta.RuntimeMinutes > 0 && item.RuntimeMinutes == 0 {
		item.RuntimeMinutes = meta.RuntimeMinutes
		changed = true
	}
	if changed {
		return s.Store.UpdateMediaItem(ctx, item)
	}
	return item, nil
}

// AddCollection tracks a TMDB collection and places every movie part in FLAT folders under rootFolder.
func (s *Service) AddCollection(ctx context.Context, tmdbCollectionID int, rootFolderID, profileID string, monitored bool) (domain.Collection, []domain.MediaItem, error) {
	rf, err := s.Store.GetRootFolder(ctx, rootFolderID)
	if err != nil {
		return domain.Collection{}, nil, err
	}
	colMeta, err := s.TMDB.GetCollection(ctx, tmdbCollectionID)
	if err != nil {
		return domain.Collection{}, nil, err
	}
	col, err := s.Store.UpsertCollection(ctx, domain.Collection{
		TMDBID:       colMeta.TMDBID,
		Title:        colMeta.Title,
		Overview:     colMeta.Overview,
		PosterURL:    colMeta.PosterURL,
		Monitored:    monitored,
		RootFolderID: rf.ID,
		ProfileID:    profileID,
	})
	if err != nil {
		return domain.Collection{}, nil, err
	}

	var items []domain.MediaItem
	for _, part := range colMeta.Parts {
		existing, err := s.Store.FindMediaItemByExternalID(ctx, domain.MediaTypeMovie, part.TMDBID, 0)
		if err == nil {
			items = append(items, existing)
			continue
		}
		if full, ferr := s.TMDB.GetMovie(ctx, part.TMDBID); ferr == nil {
			part = full
		}
		metaRaw, _ := json.Marshal(part)
		folderPath := filepath.Join(rf.Path, MovieFolderName(part.Title, part.Year, part.TMDBID))
		it, err := s.Store.CreateMediaItem(ctx, domain.MediaItem{
			MediaType:           domain.MediaTypeMovie,
			Title:               part.Title,
			Year:                part.Year,
			RuntimeMinutes:      part.RuntimeMinutes,
			TMDBID:              part.TMDBID,
			CollectionID:        col.ID,
			RootFolderID:        rf.ID,
			FolderPath:          folderPath,
			ProfileID:           profileID,
			Monitored:           monitored,
			MinimumAvailability: domain.AvailabilityReleased,
			InCinemasDate:       part.InCinemasDate,
			DigitalReleaseDate:  part.DigitalReleaseDate,
			PhysicalReleaseDate: part.PhysicalReleaseDate,
			AdoptedInPlace:      false,
			WriteNFO:            true,
			MetadataJSON:        string(metaRaw),
		})
		if err != nil {
			return col, items, err
		}
		items = append(items, it)
	}
	return col, items, nil
}

func (s *Service) AddSeries(ctx context.Context, tvdbID int, rootFolderID, profileID string, monitored bool) (domain.MediaItem, []domain.Episode, error) {
	if existing, err := s.Store.FindMediaItemByExternalID(ctx, domain.MediaTypeSeries, 0, tvdbID); err == nil {
		eps, _ := s.Store.ListEpisodes(ctx, existing.ID)
		return existing, eps, nil
	}
	rf, err := s.Store.GetRootFolder(ctx, rootFolderID)
	if err != nil {
		return domain.MediaItem{}, nil, err
	}
	seriesMeta, err := s.TVDB.GetSeriesWithEpisodes(ctx, tvdbID)
	if err != nil {
		return domain.MediaItem{}, nil, err
	}
	metaRaw, _ := json.Marshal(seriesMeta)
	folderPath := filepath.Join(rf.Path, SeriesFolderName(seriesMeta.Title, seriesMeta.Year, seriesMeta.TVDBID))
	item, err := s.Store.CreateMediaItem(ctx, domain.MediaItem{
		MediaType:      domain.MediaTypeSeries,
		Title:          seriesMeta.Title,
		Year:           seriesMeta.Year,
		RuntimeMinutes: seriesMeta.RuntimeMinutes,
		TVDBID:         seriesMeta.TVDBID,
		IMDBID:         seriesMeta.IMDBID,
		RootFolderID:   rf.ID,
		FolderPath:     folderPath,
		ProfileID:      profileID,
		Monitored:      monitored,
		AdoptedInPlace: false,
		WriteNFO:       true,
		MetadataJSON:   string(metaRaw),
	})
	if err != nil {
		return domain.MediaItem{}, nil, err
	}
	var eps []domain.Episode
	for _, ep := range seriesMeta.Episodes {
		// Season 0 (Specials) defaults to unmonitored (matching Sonarr); regular seasons inherit monitored.
		epMon := monitored && ep.SeasonNumber > 0
		saved, err := s.Store.UpsertEpisode(ctx, domain.Episode{
			SeriesID:       item.ID,
			TVDBEpisodeID:  ep.TVDBEpisodeID,
			SeasonNumber:   ep.SeasonNumber,
			EpisodeNumber:  ep.EpisodeNumber,
			Title:          ep.Title,
			AirDate:        ep.AirDate,
			RuntimeMinutes: ep.RuntimeMinutes,
			Monitored:      epMon,
		})
		if err != nil {
			return item, eps, err
		}
		eps = append(eps, saved)
	}
	_, _ = s.Store.EmitEvent(ctx, "media.added", "media_item", item.ID, map[string]any{
		"media_type": "series", "tvdb_id": item.TVDBID, "title": item.Title, "episodes": len(eps),
	})
	return item, eps, nil
}

// RefreshSeriesEpisodes refreshes TVDB episode schedules for a monitored series without overwriting existing monitored flags.
func (s *Service) RefreshSeriesEpisodes(ctx context.Context, item domain.MediaItem) (int, error) {
	if s.TVDB == nil || item.MediaType != domain.MediaTypeSeries || item.TVDBID <= 0 {
		return 0, nil
	}
	seriesMeta, err := s.TVDB.GetSeriesWithEpisodes(ctx, item.TVDBID)
	if err != nil {
		return 0, err
	}
	existing, _ := s.Store.ListEpisodes(ctx, item.ID)
	existingMon := make(map[string]bool, len(existing))
	for _, e := range existing {
		existingMon[fmt.Sprintf("%d:%d", e.SeasonNumber, e.EpisodeNumber)] = e.Monitored
	}
	updated := 0
	for _, ep := range seriesMeta.Episodes {
		key := fmt.Sprintf("%d:%d", ep.SeasonNumber, ep.EpisodeNumber)
		mon, exists := existingMon[key]
		if !exists {
			mon = item.Monitored && ep.SeasonNumber > 0
		}
		if _, err := s.Store.UpsertEpisode(ctx, domain.Episode{
			SeriesID:       item.ID,
			TVDBEpisodeID:  ep.TVDBEpisodeID,
			SeasonNumber:   ep.SeasonNumber,
			EpisodeNumber:  ep.EpisodeNumber,
			Title:          ep.Title,
			AirDate:        ep.AirDate,
			RuntimeMinutes: ep.RuntimeMinutes,
			Monitored:      mon,
		}); err == nil {
			updated++
		}
	}
	return updated, nil
}
