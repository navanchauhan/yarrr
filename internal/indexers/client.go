package indexers

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/profiles"
)

type SearchQuery struct {
	Query     string
	MediaType domain.MediaType
	TMDBID    int
	TVDBID    int
	Season    int
	Episode   int
}

type Aggregator struct {
	HTTPClient     *http.Client
	ResolveSecret  func(ref string) string
}

func NewAggregator(httpClient *http.Client, resolveSecret func(string) string) *Aggregator {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	if resolveSecret == nil {
		resolveSecret = func(string) string { return "" }
	}
	return &Aggregator{HTTPClient: httpClient, ResolveSecret: resolveSecret}
}

// SearchAll fans out concurrently across ENABLED indexers only (skipping disabled LimeTorrents, etc.).
func (a *Aggregator) SearchAll(ctx context.Context, list []domain.Indexer, q SearchQuery) ([]profiles.Candidate, map[string]error) {
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results []profiles.Candidate
		errs    = make(map[string]error)
	)

	for _, idx := range list {
		if !idx.Enabled {
			continue
		}
		wg.Add(1)
		go func(idx domain.Indexer) {
			defer wg.Done()
			timeout := time.Duration(idx.TimeoutMS) * time.Millisecond
			if timeout <= 0 {
				timeout = 15 * time.Second
			}
			ictx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			cands, err := a.searchOne(ictx, idx, q)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[idx.ID] = err
				return
			}
			results = append(results, cands...)
		}(idx)
	}
	wg.Wait()
	return results, errs
}

func (a *Aggregator) searchOne(ctx context.Context, idx domain.Indexer, q SearchQuery) ([]profiles.Candidate, error) {
	switch idx.Kind {
	case "newznab", "torznab", "rss":
		return a.searchXMLFeed(ctx, idx, q)
	case "native_tpb":
		return a.searchNativeTPB(ctx, idx, q)
	case "native_yts":
		return a.searchNativeYTS(ctx, idx, q)
	case "native_limetorrents":
		// LimeTorrents is disabled by default; if explicitly enabled by owner, parse its RSS/XML feed.
		return a.searchXMLFeed(ctx, idx, q)
	default:
		return nil, fmt.Errorf("unsupported indexer kind %q", idx.Kind)
	}
}

type rssDocument struct {
	Channel struct {
		Items []struct {
			Title     string `xml:"title"`
			GUID      string `xml:"guid"`
			Link      string `xml:"link"`
			Enclosure struct {
				URL    string `xml:"url,attr"`
				Length int64  `xml:"length,attr"`
			} `xml:"enclosure"`
			Attrs []struct {
				Name  string `xml:"name,attr"`
				Value string `xml:"value,attr"`
			} `xml:"attr"`
		} `xml:"item"`
	} `xml:"channel"`
}

func (a *Aggregator) searchXMLFeed(ctx context.Context, idx domain.Indexer, q SearchQuery) ([]profiles.Candidate, error) {
	u, err := url.Parse(idx.BaseURL)
	if err != nil {
		return nil, err
	}
	if idx.Kind == "newznab" || idx.Kind == "torznab" {
		params := u.Query()
		if q.MediaType == domain.MediaTypeSeries {
			params.Set("t", "tvsearch")
			if q.TVDBID > 0 {
				params.Set("tvdbid", strconv.Itoa(q.TVDBID))
			}
			if q.Season > 0 {
				params.Set("season", strconv.Itoa(q.Season))
			}
			if q.Episode > 0 {
				params.Set("ep", strconv.Itoa(q.Episode))
			}
			if q.TVDBID == 0 && q.Query != "" {
				params.Set("q", q.Query)
			}
		} else {
			if q.TMDBID > 0 {
				params.Set("t", "movie")
				params.Set("tmdbid", strconv.Itoa(q.TMDBID))
			} else {
				params.Set("t", "search")
			}
			if q.Query != "" {
				params.Set("q", q.Query)
			}
		}
		if key := a.ResolveSecret(idx.SecretRef); key != "" {
			params.Set("apikey", key)
		}
		u.RawQuery = params.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("indexer %s returned HTTP %d", idx.Name, resp.StatusCode)
	}

	var doc rssDocument
	if err := xml.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode xml %s: %w", idx.Name, err)
	}

	out := make([]profiles.Candidate, 0, len(doc.Channel.Items))
	for i, it := range doc.Channel.Items {
		relID := it.GUID
		if relID == "" {
			relID = fmt.Sprintf("%s-%d", idx.ID, i)
		}
		dlURL := it.Enclosure.URL
		if dlURL == "" {
			dlURL = it.Link
		}
		c := profiles.Candidate{
			ReleaseID:   relID,
			IndexerID:   idx.ID,
			Protocol:    idx.Protocol,
			Title:       strings.TrimSpace(it.Title),
			SizeBytes:   it.Enclosure.Length,
			DownloadURL: domain.SanitizeDownloadURL(dlURL),
		}
		for _, attr := range it.Attrs {
			switch strings.ToLower(attr.Name) {
			case "size":
				if v, err := strconv.ParseInt(attr.Value, 10, 64); err == nil && v > 0 {
					c.SizeBytes = v
				}
			case "seeders":
				if v, err := strconv.Atoi(attr.Value); err == nil {
					c.Seeders = &v
				}
			case "infohash":
				c.InfoHash = strings.ToLower(attr.Value)
			case "password":
				c.PasswordProtected = attr.Value == "1" || strings.EqualFold(attr.Value, "true")
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// Native The Pirate Bay (apibay JSON contract) — replaces Prowlarr native definition.
type tpbItem struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	InfoHash string   `json:"info_hash"`
	Seeders  string   `json:"seeders"`
	Size     string   `json:"size"`
	Files    []string `json:"files,omitempty"`
}

func (a *Aggregator) searchNativeTPB(ctx context.Context, idx domain.Indexer, q SearchQuery) ([]profiles.Candidate, error) {
	base := strings.TrimRight(idx.BaseURL, "/")
	term := q.Query
	if q.MediaType == domain.MediaTypeSeries && q.Season > 0 && q.Episode > 0 {
		term = fmt.Sprintf("%s S%02dE%02d", strings.TrimSpace(term), q.Season, q.Episode)
	}
	endpoint := fmt.Sprintf("%s/q.php?q=%s", base, url.QueryEscape(term))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("native_tpb HTTP %d", resp.StatusCode)
	}
	var items []tpbItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("decode native_tpb: %w", err)
	}

	out := make([]profiles.Candidate, 0, len(items))
	for _, it := range items {
		// apibay returns a sentinel item with id="0" when no results exist.
		if it.ID == "0" || it.InfoHash == "" || strings.Trim(it.InfoHash, "0") == "" {
			continue
		}
		sizeBytes, _ := strconv.ParseInt(it.Size, 10, 64)
		var seedersPtr *int
		if it.Seeders != "" {
			if s, err := strconv.Atoi(it.Seeders); err == nil {
				seedersPtr = &s
			}
		}
		ih := strings.ToLower(it.InfoHash)
		out = append(out, profiles.Candidate{
			ReleaseID:   "tpb-" + it.ID,
			IndexerID:   idx.ID,
			Protocol:    domain.ProtocolBitTorrent,
			Title:       it.Name,
			SizeBytes:   sizeBytes,
			Seeders:     seedersPtr,
			InfoHash:    ih,
			DownloadURL: fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s", ih, url.QueryEscape(it.Name)),
			Files:       it.Files,
		})
	}
	return out, nil
}

// Native YTS (yts.mx/api/v2/list_movies.json contract) — replaces Prowlarr native definition.
type ytsResponse struct {
	Status string `json:"status"`
	Data   struct {
		Movies []struct {
			Title    string `json:"title"`
			Year     int    `json:"year"`
			Torrents []struct {
				URL       string   `json:"url"`
				Hash      string   `json:"hash"`
				Quality   string   `json:"quality"`
				Type      string   `json:"type"`
				Seeds     int      `json:"seeds"`
				SizeBytes int64    `json:"size_bytes"`
				Files     []string `json:"files,omitempty"`
			} `json:"torrents"`
		} `json:"movies"`
	} `json:"data"`
}

func (a *Aggregator) searchNativeYTS(ctx context.Context, idx domain.Indexer, q SearchQuery) ([]profiles.Candidate, error) {
	if q.MediaType == domain.MediaTypeSeries {
		return nil, nil // YTS is movies only
	}
	base := strings.TrimRight(idx.BaseURL, "/")
	endpoint := fmt.Sprintf("%s/list_movies.json?query_term=%s", base, url.QueryEscape(q.Query))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("native_yts HTTP %d", resp.StatusCode)
	}
	var doc ytsResponse
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode native_yts: %w", err)
	}

	var out []profiles.Candidate
	for _, m := range doc.Data.Movies {
		for _, t := range m.Torrents {
			seeds := t.Seeds
			ih := strings.ToLower(t.Hash)
			typeLabel := t.Type
			if len(typeLabel) > 0 {
				typeLabel = strings.ToUpper(typeLabel[:1]) + strings.ToLower(typeLabel[1:])
			}
			title := fmt.Sprintf("%s.%d.%s.%s.YTS", strings.ReplaceAll(m.Title, " ", "."), m.Year, t.Quality, typeLabel)
			dlURL := t.URL
			if dlURL == "" && ih != "" {
				dlURL = fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s", ih, url.QueryEscape(title))
			}
			out = append(out, profiles.Candidate{
				ReleaseID:   "yts-" + ih,
				IndexerID:   idx.ID,
				Protocol:    domain.ProtocolBitTorrent,
				Title:       title,
				Resolution:  t.Quality,
				SizeBytes:   t.SizeBytes,
				Seeders:     &seeds,
				InfoHash:    ih,
				DownloadURL: domain.SanitizeDownloadURL(dlURL),
				Files:       t.Files,
			})
		}
	}
	return out, nil
}
