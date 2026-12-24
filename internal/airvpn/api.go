package airvpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

type ServerInfo struct {
	PublicName  string `json:"public_name"`
	CountryCode string `json:"country_code"`
	Location    string `json:"location"`
	Health      string `json:"health"`
	CurrentLoad int    `json:"currentload"`
	BWMax       int    `json:"bw_max"`
	LatencyMS   int    `json:"latency_ms"`
	WGEndpoint  string `json:"wg_endpoint"`
	IPv4In1     string `json:"ip_v4_in1,omitempty"`
	IPv4In3     string `json:"ip_v4_in3,omitempty"`
}

type ForwardedPort struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	Active   bool   `json:"active"`
}

type APIDiscoveryResult struct {
	BestServer    ServerInfo `json:"best_server"`
	ForwardedPort int        `json:"forwarded_port"`
}

type APIClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

func NewAPIClient(baseURL, apiKey string, httpClient *http.Client) *APIClient {
	if baseURL == "" {
		baseURL = "https://airvpn.org/api"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &APIClient{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		HTTPClient: httpClient,
	}
}

// DiscoverBestServerAndPort queries AirVPN API to pick the lowest-load/lowest-latency healthy server
// and discover an active forwarded port for BitTorrent.
func (c *APIClient) DiscoverBestServerAndPort(ctx context.Context, preferredCountries []string) (APIDiscoveryResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/status", nil)
	if err != nil {
		return APIDiscoveryResult{}, err
	}
	if c.APIKey != "" {
		req.Header.Set("API-KEY", c.APIKey)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return APIDiscoveryResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return APIDiscoveryResult{}, fmt.Errorf("airvpn api returned HTTP %d", resp.StatusCode)
	}

	var raw struct {
		Servers        []ServerInfo    `json:"servers"`
		ForwardedPorts []ForwardedPort `json:"forwarded_ports"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return APIDiscoveryResult{}, fmt.Errorf("decode airvpn api: %w", err)
	}

	prefSet := make(map[string]bool, len(preferredCountries))
	for _, cc := range preferredCountries {
		prefSet[strings.ToUpper(strings.TrimSpace(cc))] = true
	}

	var healthy []ServerInfo
	for _, s := range raw.Servers {
		if !strings.EqualFold(s.Health, "ok") {
			continue
		}
		if len(prefSet) > 0 && !prefSet[strings.ToUpper(s.CountryCode)] {
			continue
		}
		healthy = append(healthy, s)
	}
	if len(healthy) == 0 && len(prefSet) > 0 {
		// Fall back to any healthy AirVPN server if preferred country has none online.
		for _, s := range raw.Servers {
			if strings.EqualFold(s.Health, "ok") {
				healthy = append(healthy, s)
			}
		}
	}
	if len(healthy) == 0 {
		return APIDiscoveryResult{}, errors.New("airvpn api returned no healthy servers")
	}

	sort.Slice(healthy, func(i, j int) bool {
		// Lower score is better: prioritize low load and low latency.
		si := healthy[i].CurrentLoad*3 + healthy[i].LatencyMS
		sj := healthy[j].CurrentLoad*3 + healthy[j].LatencyMS
		if si != sj {
			return si < sj
		}
		return healthy[i].BWMax > healthy[j].BWMax
	})

	port := 0
	for _, fp := range raw.ForwardedPorts {
		if fp.Active && fp.Port > 0 {
			port = fp.Port
			break
		}
	}

	best := healthy[0]
	if best.WGEndpoint == "" {
		if best.IPv4In1 != "" {
			best.WGEndpoint = best.IPv4In1 + ":1637"
		} else if best.IPv4In3 != "" {
			best.WGEndpoint = best.IPv4In3 + ":1637"
		}
	}

	return APIDiscoveryResult{
		BestServer:    best,
		ForwardedPort: port,
	}, nil
}
