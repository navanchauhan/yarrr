package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type MovieMetadata struct {
	TMDBID              int    `json:"tmdb_id"`
	IMDBID              string `json:"imdb_id,omitempty"`
	Title               string `json:"title"`
	OriginalLanguage    string `json:"original_language,omitempty"`
	Year                int    `json:"year"`
	RuntimeMinutes      int    `json:"runtime_minutes"`
	Overview            string `json:"overview"`
	PosterURL           string `json:"poster_url,omitempty"`
	CollectionID        int    `json:"collection_id,omitempty"`
	CollectionName      string `json:"collection_name,omitempty"`
	InCinemasDate       string `json:"in_cinemas_date,omitempty"`
	DigitalReleaseDate  string `json:"digital_release_date,omitempty"`
	PhysicalReleaseDate string `json:"physical_release_date,omitempty"`
}

type CollectionMetadata struct {
	TMDBID    int             `json:"tmdb_id"`
	Title     string          `json:"title"`
	Overview  string          `json:"overview"`
	PosterURL string          `json:"poster_url,omitempty"`
	Parts     []MovieMetadata `json:"parts"`
}

type TMDBClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

func NewTMDBClient(baseURL, apiKey string, httpClient *http.Client) *TMDBClient {
	if baseURL == "" {
		baseURL = "https://api.themoviedb.org/3"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &TMDBClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		HTTPClient: httpClient,
	}
}

func parseYear(dateStr string) int {
	if len(dateStr) >= 4 {
		y, _ := strconv.Atoi(dateStr[:4])
		return y
	}
	return 0
}

func (c *TMDBClient) doGet(ctx context.Context, path string, q url.Values, dest any) error {
	if q == nil {
		q = url.Values{}
	}
	if c.APIKey != "" {
		q.Set("api_key", c.APIKey)
	}
	u := fmt.Sprintf("%s%s?%s", c.BaseURL, path, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("tmdb %s HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dest)
}

func (c *TMDBClient) SearchMovies(ctx context.Context, query string) ([]MovieMetadata, error) {
	var raw struct {
		Results []struct {
			ID          int    `json:"id"`
			Title       string `json:"title"`
			ReleaseDate string `json:"release_date"`
			Overview    string `json:"overview"`
			PosterPath  string `json:"poster_path"`
		} `json:"results"`
	}
	q := url.Values{"query": {query}}
	if err := c.doGet(ctx, "/search/movie", q, &raw); err != nil {
		return nil, err
	}
	out := make([]MovieMetadata, 0, len(raw.Results))
	for _, r := range raw.Results {
		out = append(out, MovieMetadata{
			TMDBID:    r.ID,
			Title:     r.Title,
			Year:      parseYear(r.ReleaseDate),
			Overview:  r.Overview,
			PosterURL: r.PosterPath,
		})
	}
	return out, nil
}

func (c *TMDBClient) SearchCollections(ctx context.Context, query string) ([]CollectionMetadata, error) {
	var raw struct {
		Results []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			Overview   string `json:"overview"`
			PosterPath string `json:"poster_path"`
		} `json:"results"`
	}
	q := url.Values{"query": {query}}
	if err := c.doGet(ctx, "/search/collection", q, &raw); err != nil {
		return nil, err
	}
	out := make([]CollectionMetadata, 0, len(raw.Results))
	for _, r := range raw.Results {
		out = append(out, CollectionMetadata{
			TMDBID:    r.ID,
			Title:     r.Name,
			Overview:  r.Overview,
			PosterURL: r.PosterPath,
		})
	}
	return out, nil
}

func trimDatePrefix(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 {
		return s[:10]
	}
	return ""
}

func earliestDate(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if b < a {
		return b
	}
	return a
}

func (c *TMDBClient) GetMovie(ctx context.Context, tmdbID int) (MovieMetadata, error) {
	var raw struct {
		ID                  int    `json:"id"`
		IMDBID              string `json:"imdb_id"`
		Title               string `json:"title"`
		OriginalLanguage    string `json:"original_language"`
		ReleaseDate         string `json:"release_date"`
		InCinemasDate       string `json:"in_cinemas_date"`
		DigitalReleaseDate  string `json:"digital_release_date"`
		PhysicalReleaseDate string `json:"physical_release_date"`
		Runtime             int    `json:"runtime"`
		Overview            string `json:"overview"`
		PosterPath          string `json:"poster_path"`
		BelongsToCollection *struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"belongs_to_collection"`
		ReleaseDates *struct {
			Results []struct {
				ISO3166_1    string `json:"iso_3166_1"`
				ReleaseDates []struct {
					Type        int    `json:"type"` // 2/3=theatrical, 4=digital, 5=physical
					ReleaseDate string `json:"release_date"`
				} `json:"release_dates"`
			} `json:"results"`
		} `json:"release_dates"`
	}
	q := url.Values{"append_to_response": {"release_dates"}}
	if err := c.doGet(ctx, fmt.Sprintf("/movie/%d", tmdbID), q, &raw); err != nil {
		return MovieMetadata{}, err
	}
	m := MovieMetadata{
		TMDBID:              raw.ID,
		IMDBID:              raw.IMDBID,
		Title:               raw.Title,
		OriginalLanguage:    strings.ToLower(strings.TrimSpace(raw.OriginalLanguage)),
		Year:                parseYear(raw.ReleaseDate),
		RuntimeMinutes:      raw.Runtime,
		Overview:            raw.Overview,
		PosterURL:           raw.PosterPath,
		InCinemasDate:       trimDatePrefix(raw.InCinemasDate),
		DigitalReleaseDate:  trimDatePrefix(raw.DigitalReleaseDate),
		PhysicalReleaseDate: trimDatePrefix(raw.PhysicalReleaseDate),
	}
	if raw.BelongsToCollection != nil {
		m.CollectionID = raw.BelongsToCollection.ID
		m.CollectionName = raw.BelongsToCollection.Name
	}
	if raw.ReleaseDates != nil {
		var usCin, usDig, usPhys string
		var anyCin, anyDig, anyPhys string
		for _, country := range raw.ReleaseDates.Results {
			isUS := strings.EqualFold(country.ISO3166_1, "US")
			for _, rd := range country.ReleaseDates {
				d := trimDatePrefix(rd.ReleaseDate)
				if d == "" {
					continue
				}
				switch rd.Type {
				case 2, 3:
					anyCin = earliestDate(anyCin, d)
					if isUS {
						usCin = earliestDate(usCin, d)
					}
				case 4:
					anyDig = earliestDate(anyDig, d)
					if isUS {
						usDig = earliestDate(usDig, d)
					}
				case 5:
					anyPhys = earliestDate(anyPhys, d)
					if isUS {
						usPhys = earliestDate(usPhys, d)
					}
				}
			}
		}
		if m.InCinemasDate == "" {
			if usCin != "" {
				m.InCinemasDate = usCin
			} else {
				m.InCinemasDate = anyCin
			}
		}
		if m.DigitalReleaseDate == "" {
			if usDig != "" {
				m.DigitalReleaseDate = usDig
			} else {
				m.DigitalReleaseDate = anyDig
			}
		}
		if m.PhysicalReleaseDate == "" {
			if usPhys != "" {
				m.PhysicalReleaseDate = usPhys
			} else {
				m.PhysicalReleaseDate = anyPhys
			}
		}
	}
	if m.InCinemasDate == "" {
		m.InCinemasDate = trimDatePrefix(raw.ReleaseDate)
	}
	return m, nil
}

func (c *TMDBClient) GetCollection(ctx context.Context, collectionID int) (CollectionMetadata, error) {
	var raw struct {
		ID         int    `json:"id"`
		Name       string `json:"name"`
		Overview   string `json:"overview"`
		PosterPath string `json:"poster_path"`
		Parts      []struct {
			ID          int    `json:"id"`
			Title       string `json:"title"`
			ReleaseDate string `json:"release_date"`
			Overview    string `json:"overview"`
			Runtime     int    `json:"runtime"`
		} `json:"parts"`
	}
	if err := c.doGet(ctx, fmt.Sprintf("/collection/%d", collectionID), nil, &raw); err != nil {
		return CollectionMetadata{}, err
	}
	col := CollectionMetadata{
		TMDBID:    raw.ID,
		Title:     raw.Name,
		Overview:  raw.Overview,
		PosterURL: raw.PosterPath,
	}
	for _, p := range raw.Parts {
		col.Parts = append(col.Parts, MovieMetadata{
			TMDBID:         p.ID,
			Title:          p.Title,
			Year:           parseYear(p.ReleaseDate),
			RuntimeMinutes: p.Runtime,
			Overview:       p.Overview,
			CollectionID:   raw.ID,
			CollectionName: raw.Name,
		})
	}
	return col, nil
}
