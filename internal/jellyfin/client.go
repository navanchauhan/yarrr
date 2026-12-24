package jellyfin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/navanchauhan/yarrr/internal/store"
)

type LibraryItem struct {
	ID          string            `json:"Id"`
	Name        string            `json:"Name"`
	Type        string            `json:"Type"`
	Path        string            `json:"Path"`
	ProviderIDs map[string]string `json:"ProviderIds"`
}

type Client struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	Store      *store.Store
}

func NewClient(baseURL, apiKey string, httpClient *http.Client, st *store.Store) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		HTTPClient: httpClient,
		Store:      st,
	}
}

func (c *Client) setAuth(req *http.Request) {
	if c.APIKey != "" {
		req.Header.Set("X-Emby-Token", c.APIKey)
	}
}

// NotifyMediaUpdated informs Jellyfin immediately when a media file or subtitle is added/upgraded/removed.
func (c *Client) NotifyMediaUpdated(ctx context.Context, path, updateType string) error {
	if c.BaseURL == "" {
		return nil
	}
	if updateType == "" {
		updateType = "Created"
	}
	payload := map[string]any{
		"Updates": []map[string]string{
			{"Path": path, "UpdateType": updateType},
		},
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/Library/Media/Updated", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAuth(req)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("jellyfin notify HTTP %d", resp.StatusCode)
	}
	if c.Store != nil {
		_, _ = c.Store.EmitEvent(ctx, "jellyfin.notified", "jellyfin", path, map[string]any{
			"path": path, "update_type": updateType,
		})
	}
	return nil
}

func (c *Client) TriggerLibraryRefresh(ctx context.Context) error {
	if c.BaseURL == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/Library/Refresh", nil)
	if err != nil {
		return err
	}
	c.setAuth(req)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("jellyfin refresh HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) ListItems(ctx context.Context) ([]LibraryItem, error) {
	if c.BaseURL == "" {
		return nil, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/Items?Recursive=true&IncludeItemTypes=Movie,Series&Fields=ProviderIds,Path", nil)
	if err != nil {
		return nil, err
	}
	c.setAuth(req)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("jellyfin list items HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Items []LibraryItem `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, err
	}
	return doc.Items, nil
}

type SyncSummary struct {
	JellyfinItemsSeen int `json:"jellyfin_items_seen"`
	RefreshTriggered  bool `json:"refresh_triggered"`
}

func (c *Client) SyncAndRefresh(ctx context.Context) (SyncSummary, error) {
	items, err := c.ListItems(ctx)
	if err != nil {
		return SyncSummary{}, err
	}
	if err := c.TriggerLibraryRefresh(ctx); err != nil {
		return SyncSummary{}, err
	}
	return SyncSummary{JellyfinItemsSeen: len(items), RefreshTriggered: true}, nil
}
