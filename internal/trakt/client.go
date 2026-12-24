package trakt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/store"
)

type IDs struct {
	TMDB int    `json:"tmdb"`
	TVDB int    `json:"tvdb"`
	IMDB string `json:"imdb"`
}

type ListItem struct {
	Type  string `json:"type"` // movie | show
	Movie *struct {
		Title string `json:"title"`
		Year  int    `json:"year"`
		IDs   IDs    `json:"ids"`
	} `json:"movie,omitempty"`
	Show *struct {
		Title string `json:"title"`
		Year  int    `json:"year"`
		IDs   IDs    `json:"ids"`
	} `json:"show,omitempty"`
}

type DeviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type Client struct {
	BaseURL      string
	ClientID     string
	ClientSecret string
	AccessToken  string
	HTTPClient   *http.Client
	Store        *store.Store
}

func NewClient(baseURL, clientID, clientSecret, accessToken string, httpClient *http.Client, st *store.Store) *Client {
	if baseURL == "" {
		baseURL = "https://api.trakt.tv"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		ClientID:     clientID,
		ClientSecret: clientSecret,
		AccessToken:  accessToken,
		HTTPClient:   httpClient,
		Store:        st,
	}
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("trakt-api-version", "2")
	if c.ClientID != "" {
		req.Header.Set("trakt-api-key", c.ClientID)
	}
	if c.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	}
}

func (c *Client) RequestDeviceCode(ctx context.Context) (DeviceCodeResponse, error) {
	body, _ := json.Marshal(map[string]string{"client_id": c.ClientID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/oauth/device/code", bytes.NewReader(body))
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	c.setHeaders(req)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return DeviceCodeResponse{}, fmt.Errorf("trakt device code HTTP %d", resp.StatusCode)
	}
	var out DeviceCodeResponse
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

func (c *Client) fetchList(ctx context.Context, path string) ([]ListItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("trakt %s HTTP %d", path, resp.StatusCode)
	}
	var items []ListItem
	return items, json.NewDecoder(resp.Body).Decode(&items)
}

func (c *Client) GetWatchlist(ctx context.Context) ([]ListItem, error) {
	return c.fetchList(ctx, "/sync/watchlist")
}

func (c *Client) GetCustomList(ctx context.Context, username, slug string) ([]ListItem, error) {
	if username == "" {
		username = "me"
	}
	return c.fetchList(ctx, fmt.Sprintf("/users/%s/lists/%s/items", username, slug))
}

type SyncSummary struct {
	MoviesSynced int `json:"movies_synced"`
	ShowsSynced  int `json:"shows_synced"`
	UniqueItems  int `json:"unique_items"`
}

// SyncIntoCatalog idempotently syncs Trakt watchlist + custom lists into Yarrr's catalog.
func (c *Client) SyncIntoCatalog(ctx context.Context, cat *catalog.Service, moviesRootID, tvRootID, profileID string, customSlugs []string) (SyncSummary, error) {
	var all []ListItem
	wl, err := c.GetWatchlist(ctx)
	if err != nil {
		return SyncSummary{}, err
	}
	all = append(all, wl...)
	for _, slug := range customSlugs {
		items, err := c.GetCustomList(ctx, "me", slug)
		if err != nil {
			return SyncSummary{}, err
		}
		all = append(all, items...)
	}

	seenMovies := map[int]bool{}
	seenShows := map[int]bool{}
	var sum SyncSummary

	for _, it := range all {
		if it.Movie != nil && it.Movie.IDs.TMDB > 0 && moviesRootID != "" {
			if seenMovies[it.Movie.IDs.TMDB] {
				continue
			}
			seenMovies[it.Movie.IDs.TMDB] = true
			if _, err := cat.AddMovie(ctx, it.Movie.IDs.TMDB, moviesRootID, profileID, true); err != nil {
				return sum, err
			}
			sum.MoviesSynced++
		}
		if it.Show != nil && it.Show.IDs.TVDB > 0 && tvRootID != "" {
			if seenShows[it.Show.IDs.TVDB] {
				continue
			}
			seenShows[it.Show.IDs.TVDB] = true
			if _, _, err := cat.AddSeries(ctx, it.Show.IDs.TVDB, tvRootID, profileID, true); err != nil {
				return sum, err
			}
			sum.ShowsSynced++
		}
	}
	sum.UniqueItems = sum.MoviesSynced + sum.ShowsSynced
	if c.Store != nil {
		_, _ = c.Store.EmitEvent(ctx, "trakt.synced", "trakt", "sync", map[string]any{
			"movies_synced": sum.MoviesSynced, "shows_synced": sum.ShowsSynced,
		})
	}
	return sum, nil
}
