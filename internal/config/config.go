package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

type ServerConfig struct {
	ListenAddr    string `json:"listen_addr"`
	EnableMCPHTTP bool   `json:"enable_mcp_http"`
}

type DatabaseConfig struct {
	Path    string `json:"path"`
	WALMode bool   `json:"wal_mode"`
}

type OIDCConfig struct {
	Enabled      bool   `json:"enabled"`
	ProviderKind string `json:"provider_kind"` // pocket_id | generic_oidc
	IssuerURL    string `json:"issuer_url"`
	Audience     string `json:"audience"`
	ClientID     string `json:"client_id"`
}

type AuthConfig struct {
	APIKeyEnv string     `json:"api_key_env"`
	OIDC      OIDCConfig `json:"oidc"`
}

type AirVPNConfig struct {
	Enabled                    bool     `json:"enabled"`
	FailClosed                 bool     `json:"fail_closed"`
	WireGuardConfigPath        string   `json:"wireguard_config_path"`
	ForwardedPort              int      `json:"forwarded_port"`
	APIKeyEnv                  string   `json:"api_key_env"`
	APIBaseURL                 string   `json:"api_base_url,omitempty"`
	AutoSelectBestServer       bool     `json:"auto_select_best_server"`
	AutoHeal                   bool     `json:"auto_heal"`
	HealthCheckIntervalSeconds int      `json:"health_check_interval_seconds"`
	PreferredCountries         []string `json:"preferred_countries"`
}

type UsenetServerConfig struct {
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	TLS            bool   `json:"tls"`
	MaxConnections int    `json:"max_connections"`
	UsernameEnv    string `json:"username_env"`
	PasswordEnv    string `json:"password_env"`
}

type UsenetConfig struct {
	RouteUsenetViaVPN bool                 `json:"route_usenet_via_vpn"`
	Servers           []UsenetServerConfig `json:"servers"`
}

type BitTorrentConfig struct {
	StagingDir               string  `json:"staging_dir"`
	PartfileDir              string  `json:"partfile_dir"`
	ZeroDuplicationRelocate  bool    `json:"zero_duplication_relocate"`
	GoodCitizenMinSeedRatio  float64 `json:"good_citizen_min_seed_ratio"`
	GoodCitizenMinSeedHours  int     `json:"good_citizen_min_seed_hours"`
}

type ProviderEndpoint struct {
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env"`
}

type TraktConfig struct {
	BaseURL         string `json:"base_url"`
	ClientIDEnv     string `json:"client_id_env"`
	ClientSecretEnv string `json:"client_secret_env"`
	AccessTokenEnv  string `json:"access_token_env"`
}

type OpenSubtitlesConfig struct {
	BaseURL     string `json:"base_url"`
	APIKeyEnv   string `json:"api_key_env"`
	UsernameEnv string `json:"username_env,omitempty"`
	PasswordEnv string `json:"password_env,omitempty"`
}

type ProvidersConfig struct {
	TMDB          ProviderEndpoint    `json:"tmdb"`
	TVDB          ProviderEndpoint    `json:"tvdb"`
	OpenSubtitles OpenSubtitlesConfig `json:"opensubtitles"`
	Jellyfin      ProviderEndpoint    `json:"jellyfin"`
	Trakt         TraktConfig         `json:"trakt"`
}

type WatcherConfig struct {
	Enabled                        bool `json:"enabled"`
	RSSSyncEnabled                 bool `json:"rss_sync_enabled"`
	RSSPollIntervalSeconds         int  `json:"rss_poll_interval_seconds"`
	MissingPollIntervalSeconds     int  `json:"missing_poll_interval_seconds"`
	MetadataRefreshIntervalSeconds int  `json:"metadata_refresh_interval_seconds"`
	AutoFailover                   bool `json:"auto_failover"`
	MaxFailoverAttempts            int  `json:"max_failover_attempts"`
}

type Config struct {
	Server     ServerConfig     `json:"server"`
	Database   DatabaseConfig   `json:"database"`
	Auth       AuthConfig       `json:"auth"`
	AirVPN     AirVPNConfig     `json:"airvpn"`
	Usenet     UsenetConfig     `json:"usenet"`
	BitTorrent BitTorrentConfig `json:"bittorrent"`
	Providers  ProvidersConfig  `json:"providers"`
	Watcher    WatcherConfig    `json:"watcher"`
}

func Default() Config {
	return Config{
		Server: ServerConfig{
			ListenAddr:    "127.0.0.1:8787",
			EnableMCPHTTP: true,
		},
		Database: DatabaseConfig{
			Path:    "yarrr.sqlite",
			WALMode: true,
		},
		Auth: AuthConfig{
			APIKeyEnv: "YARRR_API_KEY",
			OIDC: OIDCConfig{
				Enabled:      false,
				ProviderKind: "pocket_id",
			},
		},
		AirVPN: AirVPNConfig{
			Enabled:                    true,
			FailClosed:                 true,
			AutoSelectBestServer:       true,
			AutoHeal:                   true,
			HealthCheckIntervalSeconds: 60,
			APIKeyEnv:                  "YARRR_AIRVPN_API_KEY",
		},
		Usenet: UsenetConfig{
			RouteUsenetViaVPN: false,
			Servers:           []UsenetServerConfig{},
		},
		BitTorrent: BitTorrentConfig{
			StagingDir:              "./data/staging",
			PartfileDir:             "./data/partfiles",
			ZeroDuplicationRelocate: true,
			GoodCitizenMinSeedRatio: 2.0,
			GoodCitizenMinSeedHours: 168,
		},
		Providers: ProvidersConfig{
			TMDB:          ProviderEndpoint{BaseURL: "https://api.themoviedb.org/3", APIKeyEnv: "YARRR_TMDB_API_KEY"},
			TVDB:          ProviderEndpoint{BaseURL: "https://api4.thetvdb.com/v4", APIKeyEnv: "YARRR_TVDB_API_KEY"},
			OpenSubtitles: OpenSubtitlesConfig{BaseURL: "https://api.opensubtitles.com/api/v1", APIKeyEnv: "YARRR_OPENSUBTITLES_API_KEY", UsernameEnv: "YARRR_OPENSUBTITLES_USERNAME", PasswordEnv: "YARRR_OPENSUBTITLES_PASSWORD"},
			Jellyfin:      ProviderEndpoint{APIKeyEnv: "YARRR_JELLYFIN_API_KEY"},
			Trakt:         TraktConfig{BaseURL: "https://api.trakt.tv", ClientIDEnv: "YARRR_TRAKT_CLIENT_ID", ClientSecretEnv: "YARRR_TRAKT_CLIENT_SECRET", AccessTokenEnv: "YARRR_TRAKT_ACCESS_TOKEN"},
		},
		Watcher: WatcherConfig{
			Enabled:                        true,
			RSSSyncEnabled:                 true,
			RSSPollIntervalSeconds:         900,
			MissingPollIntervalSeconds:     900,
			MetadataRefreshIntervalSeconds: 21600,
			AutoFailover:                   true,
			MaxFailoverAttempts:            5,
		},
	}
}

func LoadFile(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if c.Server.ListenAddr == "" {
		return errors.New("server.listen_addr must not be empty")
	}
	if c.Database.Path == "" {
		return errors.New("database.path must not be empty")
	}
	if !c.Database.WALMode {
		return errors.New("database.wal_mode must be true (RULING-02)")
	}
	if !c.AirVPN.FailClosed {
		return errors.New("airvpn.fail_closed must be true (Hard Invariant #1)")
	}
	if c.AirVPN.ForwardedPort < 0 || c.AirVPN.ForwardedPort > 65535 {
		return fmt.Errorf("airvpn.forwarded_port out of range: %d", c.AirVPN.ForwardedPort)
	}
	if !c.BitTorrent.ZeroDuplicationRelocate {
		return errors.New("bittorrent.zero_duplication_relocate must be true (Hard Invariant #3)")
	}
	for i, s := range c.Usenet.Servers {
		if s.Host == "" || s.Port < 1 || s.Port > 65535 {
			return fmt.Errorf("usenet.servers[%d] invalid host/port", i)
		}
		if s.MaxConnections < 1 || s.MaxConnections > 200 {
			return fmt.Errorf("usenet.servers[%d] max_connections must be in [1,200]", i)
		}
	}
	if c.Auth.OIDC.Enabled {
		if c.Auth.OIDC.IssuerURL == "" {
			return errors.New("auth.oidc.issuer_url required when OIDC is enabled")
		}
		if c.Auth.OIDC.ProviderKind != "pocket_id" && c.Auth.OIDC.ProviderKind != "generic_oidc" {
			return fmt.Errorf("unsupported auth.oidc.provider_kind: %q", c.Auth.OIDC.ProviderKind)
		}
	}
	if c.Watcher.MissingPollIntervalSeconds > 0 && c.Watcher.MissingPollIntervalSeconds < 10 {
		return fmt.Errorf("watcher.missing_poll_interval_seconds must be >= 10")
	}
	if c.Watcher.MaxFailoverAttempts < 0 || c.Watcher.MaxFailoverAttempts > 20 {
		return fmt.Errorf("watcher.max_failover_attempts must be in [0,20]")
	}
	return nil
}

// ResolveSecret fetches a secret from environment variables; never persists raw values into Config.
func ResolveSecret(envName string) string {
	if envName == "" {
		return ""
	}
	return os.Getenv(envName)
}
