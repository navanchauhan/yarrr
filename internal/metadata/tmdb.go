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
	TMDBID         int    `json:"tmdb_id"`
	IMDBID         string `json:"imdb_id,omitempty"`
	Title          string `json:"title"`
	Year           int    `json:"year"`
	RuntimeMinutes int    `json:"runtime_minutes"`
	Overview       string `json:"overview"`
	PosterURL      string `json:"poster_url,omitempty"`
	CollectionID   int    `json:"collection_id,omitempty"`
	CollectionName string `json:"collection_name,omitempty"`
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

func (c *TMDBClient) GetMovie(ctx context.Context, tmdbID int) (MovieMetadata, error) {
	var raw struct {
		ID                  int    `json:"id"`
		IMDBID              string `json:"imdb_id"`
		Title               string `json:"title"`
		ReleaseDate         string `json:"release_date"`
		Runtime             int    `json:"runtime"`
		Overview            string `json:"overview"`
		PosterPath          string `json:"poster_path"`
		BelongsToCollection *struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"belongs_to_collection"`
	}
	if err := c.doGet(ctx, fmt.Sprintf("/movie/%d", tmdbID), nil, &raw); err != nil {
		return MovieMetadata{}, err
	}
	m := MovieMetadata{
		TMDBID:         raw.ID,
		IMDBID:         raw.IMDBID,
		Title:          raw.Title,
		Year:           parseYear(raw.ReleaseDate),
		RuntimeMinutes: raw.Runtime,
		Overview:       raw.Overview,
		PosterURL:      raw.PosterPath,
	}
	if raw.BelongsToCollection != nil {
		m.CollectionID = raw.BelongsToCollection.ID
		m.CollectionName = raw.BelongsToCollection.Name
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
