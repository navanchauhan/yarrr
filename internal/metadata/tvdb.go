package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type EpisodeMetadata struct {
	TVDBEpisodeID  int    `json:"tvdb_episode_id"`
	SeasonNumber   int    `json:"season_number"`
	EpisodeNumber  int    `json:"episode_number"`
	Title          string `json:"title"`
	AirDate        string `json:"air_date,omitempty"`
	RuntimeMinutes int    `json:"runtime_minutes"`
	Overview       string `json:"overview,omitempty"`
}

type SeriesMetadata struct {
	TVDBID         int               `json:"tvdb_id"`
	IMDBID         string            `json:"imdb_id,omitempty"`
	Title            string            `json:"title"`
	OriginalLanguage string            `json:"original_language,omitempty"`
	Aliases          []string          `json:"aliases,omitempty"`
	Year           int               `json:"year"`
	RuntimeMinutes int               `json:"runtime_minutes"`
	Overview       string            `json:"overview"`
	Episodes       []EpisodeMetadata `json:"episodes"`
}

type TVDBClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client

	mu    sync.Mutex
	token string
}

func NewTVDBClient(baseURL, apiKey string, httpClient *http.Client) *TVDBClient {
	if baseURL == "" {
		baseURL = "https://api4.thetvdb.com/v4"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &TVDBClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		HTTPClient: httpClient,
	}
}

func (c *TVDBClient) ensureToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.token != "" {
		tok := c.token
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	body, _ := json.Marshal(map[string]string{"apikey": c.APIKey})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/login", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("tvdb login HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.token = out.Data.Token
	c.mu.Unlock()
	return out.Data.Token, nil
}

func (c *TVDBClient) doGet(ctx context.Context, path string, dest any) error {
	tok, err := c.ensureToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("tvdb %s HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dest)
}

func (c *TVDBClient) SearchSeries(ctx context.Context, query string) ([]SeriesMetadata, error) {
	var raw struct {
		Data []struct {
			TVDBID   string `json:"tvdb_id"`
			Name     string `json:"name"`
			Year     string `json:"year"`
			Overview string `json:"overview"`
		} `json:"data"`
	}
	path := fmt.Sprintf("/search?query=%s&type=series", url.QueryEscape(query))
	if err := c.doGet(ctx, path, &raw); err != nil {
		return nil, err
	}
	out := make([]SeriesMetadata, 0, len(raw.Data))
	for _, r := range raw.Data {
		id, _ := strconv.Atoi(r.TVDBID)
		yr, _ := strconv.Atoi(r.Year)
		out = append(out, SeriesMetadata{
			TVDBID:   id,
			Title:    r.Name,
			Year:     yr,
			Overview: r.Overview,
		})
	}
	return out, nil
}

func (c *TVDBClient) GetSeriesWithEpisodes(ctx context.Context, tvdbID int) (SeriesMetadata, error) {
	type tvdbSeriesInfo struct {
		ID             int    `json:"id"`
		Name           string `json:"name"`
		FirstAired     string `json:"firstAired"`
		AverageRuntime int    `json:"averageRuntime"`
		Overview       string `json:"overview"`
		IMDBID         string `json:"imdb_id"`
	}
	var raw struct {
		Data struct {
			ID             int             `json:"id"`
			Name           string          `json:"name"`
			FirstAired     string          `json:"firstAired"`
			AverageRuntime int             `json:"averageRuntime"`
			Overview       string          `json:"overview"`
			IMDBID         string          `json:"imdb_id"`
			Series         *tvdbSeriesInfo `json:"series"`
			Episodes       []struct {
				ID           int    `json:"id"`
				SeasonNumber int    `json:"seasonNumber"`
				Number       int    `json:"number"`
				Name         string `json:"name"`
				Aired        string `json:"aired"`
				Runtime      *int   `json:"runtime"`
				Overview     string `json:"overview"`
			} `json:"episodes"`
		} `json:"data"`
	}
	if err := c.doGet(ctx, fmt.Sprintf("/series/%d/episodes/default", tvdbID), &raw); err != nil {
		return SeriesMetadata{}, err
	}
	info := tvdbSeriesInfo{
		ID:             raw.Data.ID,
		Name:           raw.Data.Name,
		FirstAired:     raw.Data.FirstAired,
		AverageRuntime: raw.Data.AverageRuntime,
		Overview:       raw.Data.Overview,
		IMDBID:         raw.Data.IMDBID,
	}
	if raw.Data.Series != nil {
		if raw.Data.Series.ID > 0 {
			info.ID = raw.Data.Series.ID
		}
		if raw.Data.Series.Name != "" {
			info.Name = raw.Data.Series.Name
		}
		if raw.Data.Series.FirstAired != "" {
			info.FirstAired = raw.Data.Series.FirstAired
		}
		if raw.Data.Series.AverageRuntime > 0 {
			info.AverageRuntime = raw.Data.Series.AverageRuntime
		}
		if raw.Data.Series.Overview != "" {
			info.Overview = raw.Data.Series.Overview
		}
		if raw.Data.Series.IMDBID != "" {
			info.IMDBID = raw.Data.Series.IMDBID
		}
	}
	if info.ID == 0 {
		info.ID = tvdbID
	}
	s := SeriesMetadata{
		TVDBID:         info.ID,
		IMDBID:         info.IMDBID,
		Title:          info.Name,
		Year:           parseYear(info.FirstAired),
		RuntimeMinutes: info.AverageRuntime,
		Overview:       info.Overview,
	}
	// Best-effort fetch of TVDB English aliases & originalLanguage from /series/{id}/extended (ADV-18, RULING-09).
	var ext struct {
		Data struct {
			OriginalLanguage string `json:"originalLanguage"`
			Aliases          []struct {
				Language string `json:"language"`
				Name     string `json:"name"`
			} `json:"aliases"`
		} `json:"data"`
	}
	if err := c.doGet(ctx, fmt.Sprintf("/series/%d/extended", tvdbID), &ext); err == nil {
		if ext.Data.OriginalLanguage != "" {
			s.OriginalLanguage = strings.ToLower(strings.TrimSpace(ext.Data.OriginalLanguage))
		}
		seen := map[string]bool{strings.ToLower(strings.TrimSpace(s.Title)): true}
		for _, al := range ext.Data.Aliases {
			name := strings.TrimSpace(al.Name)
			if len(name) < 4 {
				continue
			}
			if al.Language != "" && !strings.EqualFold(al.Language, "eng") {
				continue
			}
			key := strings.ToLower(name)
			if !seen[key] {
				seen[key] = true
				s.Aliases = append(s.Aliases, name)
			}
		}
	}
	for _, ep := range raw.Data.Episodes {
		rt := 0
		if ep.Runtime != nil {
			rt = *ep.Runtime
		}
		s.Episodes = append(s.Episodes, EpisodeMetadata{
			TVDBEpisodeID:  ep.ID,
			SeasonNumber:   ep.SeasonNumber,
			EpisodeNumber:  ep.Number,
			Title:          ep.Name,
			AirDate:        ep.Aired,
			RuntimeMinutes: rt,
			Overview:       ep.Overview,
		})
	}
	return s, nil
}
