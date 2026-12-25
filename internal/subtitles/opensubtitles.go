package subtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/store"
)

// OpenSubtitlesClient implements OpenSubtitles REST API v1 (sole v1 subtitle provider per RULING-03).
// Supports both application Api-Key and optional user login (POST /login) for full account/VIP quota.
type OpenSubtitlesClient struct {
	BaseURL    string
	APIKey     string
	Username   string
	Password   string
	HTTPClient *http.Client
	Store      *store.Store

	mu          sync.Mutex
	userToken   string
	tokenExpiry time.Time
	apiBaseURL  string
}

func NewOpenSubtitlesClient(baseURL, apiKey string, httpClient *http.Client, st *store.Store) *OpenSubtitlesClient {
	if baseURL == "" {
		baseURL = "https://api.opensubtitles.com/api/v1"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &OpenSubtitlesClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		HTTPClient: httpClient,
		Store:      st,
	}
}

type FetchRequest struct {
	MediaFile domain.MediaFile
	TMDBID    int
	TVDBID    int
	Season    int
	Episode   int
	Languages []string
}

func (c *OpenSubtitlesClient) SearchAndDownload(ctx context.Context, req FetchRequest) ([]domain.Subtitle, error) {
	langs := req.Languages
	if len(langs) == 0 {
		langs = []string{"en"}
	}
	var downloaded []domain.Subtitle
	for _, lang := range langs {
		sub, err := c.fetchOneLanguage(ctx, req, lang)
		if err != nil {
			return downloaded, err
		}
		if sub != nil {
			downloaded = append(downloaded, *sub)
		}
	}
	return downloaded, nil
}

func (c *OpenSubtitlesClient) effectiveBaseURL() string {
	c.mu.Lock()
	b := c.apiBaseURL
	c.mu.Unlock()
	if b != "" {
		return b
	}
	return c.BaseURL
}

func (c *OpenSubtitlesClient) ensureUserToken(ctx context.Context) string {
	if c.Username == "" || c.Password == "" {
		return ""
	}
	c.mu.Lock()
	if c.userToken != "" && time.Now().Before(c.tokenExpiry) {
		tok := c.userToken
		c.mu.Unlock()
		return tok
	}
	c.mu.Unlock()

	body, _ := json.Marshal(map[string]string{"username": c.Username, "password": c.Password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/login", bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Yarrr v0.5")
	if c.APIKey != "" {
		req.Header.Set("Api-Key", c.APIKey)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return ""
	}
	var loginRes struct {
		Token   string `json:"token"`
		BaseURL string `json:"base_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&loginRes); err != nil {
		return ""
	}
	c.mu.Lock()
	c.userToken = loginRes.Token
	c.tokenExpiry = time.Now().Add(20 * time.Hour)
	if loginRes.BaseURL != "" && strings.HasPrefix(c.BaseURL, "https://") {
		host := strings.TrimPrefix(strings.TrimPrefix(loginRes.BaseURL, "https://"), "http://")
		host = strings.TrimRight(host, "/")
		if !strings.Contains(host, "/") {
			c.apiBaseURL = "https://" + host + "/api/v1"
		}
	}
	c.mu.Unlock()
	return loginRes.Token
}

func (c *OpenSubtitlesClient) applyAuth(ctx context.Context, req *http.Request) {
	req.Header.Set("User-Agent", "Yarrr v0.5")
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Api-Key", c.APIKey)
	}
	if tok := c.ensureUserToken(ctx); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

func (c *OpenSubtitlesClient) fetchOneLanguage(ctx context.Context, req FetchRequest, lang string) (*domain.Subtitle, error) {
	q := url.Values{"languages": {lang}}
	if req.TMDBID > 0 {
		q.Set("tmdb_id", strconv.Itoa(req.TMDBID))
	}
	if req.TVDBID > 0 {
		q.Set("parent_tvdb_id", strconv.Itoa(req.TVDBID))
		if req.Season > 0 {
			q.Set("season_number", strconv.Itoa(req.Season))
		}
		if req.Episode > 0 {
			q.Set("episode_number", strconv.Itoa(req.Episode))
		}
	}
	// Ensure user token & effective base_url are loaded before building request URLs.
	_ = c.ensureUserToken(ctx)
	base := c.effectiveBaseURL()
	searchReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/subtitles?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	c.applyAuth(ctx, searchReq)
	resp, err := c.HTTPClient.Do(searchReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("opensubtitles search HTTP %d", resp.StatusCode)
	}

	var searchDoc struct {
		Data []struct {
			Attributes struct {
				Language        string `json:"language"`
				ForeignPartsOnly bool  `json:"foreign_parts_only"`
				HearingImpaired bool   `json:"hearing_impaired"`
				Files           []struct {
					FileID int `json:"file_id"`
				} `json:"files"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&searchDoc); err != nil {
		return nil, err
	}
	if len(searchDoc.Data) == 0 || len(searchDoc.Data[0].Attributes.Files) == 0 {
		return nil, nil
	}

	best := searchDoc.Data[0].Attributes
	fileID := best.Files[0].FileID

	dlBody, _ := json.Marshal(map[string]int{"file_id": fileID})
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/download", bytes.NewReader(dlBody))
	if err != nil {
		return nil, err
	}
	dlReq.Header.Set("Content-Type", "application/json")
	c.applyAuth(ctx, dlReq)
	dlResp, err := c.HTTPClient.Do(dlReq)
	if err != nil {
		return nil, err
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode >= 400 {
		return nil, fmt.Errorf("opensubtitles download HTTP %d", dlResp.StatusCode)
	}
	var dlInfo struct {
		Link string `json:"link"`
	}
	if err := json.NewDecoder(dlResp.Body).Decode(&dlInfo); err != nil {
		return nil, err
	}

	fileReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlInfo.Link, nil)
	if err != nil {
		return nil, err
	}
	fileResp, err := c.HTTPClient.Do(fileReq)
	if err != nil {
		return nil, err
	}
	defer fileResp.Body.Close()
	srtBytes, err := io.ReadAll(fileResp.Body)
	if err != nil {
		return nil, err
	}

	// Build Jellyfin-compliant subtitle sidecar path: <stem>.<lang>[.forced][.sdh].srt
	stem := strings.TrimSuffix(req.MediaFile.AbsolutePath, filepath.Ext(req.MediaFile.AbsolutePath))
	suffix := "." + strings.ToLower(lang)
	if best.ForeignPartsOnly {
		suffix += ".forced"
	}
	if best.HearingImpaired {
		suffix += ".sdh"
	}
	sidecarPath := stem + suffix + ".srt"
	tmp := sidecarPath + ".tmp"
	if err := os.WriteFile(tmp, srtBytes, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, sidecarPath); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}

	sub := domain.Subtitle{
		MediaFileID:     req.MediaFile.ID,
		Provider:        "opensubtitles",
		Language:        strings.ToLower(lang),
		Forced:          best.ForeignPartsOnly,
		HearingImpaired: best.HearingImpaired,
		FilePath:        sidecarPath,
	}
	if c.Store != nil {
		saved, err := c.Store.AddSubtitle(ctx, sub)
		if err != nil {
			return nil, err
		}
		sub = saved
		_, _ = c.Store.EmitEvent(ctx, "subtitle.downloaded", "subtitle", sub.ID, map[string]any{
			"provider": "opensubtitles", "language": sub.Language, "path": sub.FilePath,
		})
	}
	return &sub, nil
}
