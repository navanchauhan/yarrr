package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/api"
	"github.com/navanchauhan/yarrr/internal/auth"
	"github.com/navanchauhan/yarrr/internal/bittorrent"
	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/cli"
	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/indexers"
	"github.com/navanchauhan/yarrr/internal/jellyfin"
	"github.com/navanchauhan/yarrr/internal/mcp"
	"github.com/navanchauhan/yarrr/internal/metadata"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/subtitles"
	"github.com/navanchauhan/yarrr/internal/trakt"
	"github.com/navanchauhan/yarrr/internal/usenet"
	"github.com/navanchauhan/yarrr/internal/worker"
)

const Version = "0.5.0"

// Commit is injected at build time via -ldflags="-X main.Commit=<sha>" for live provenance.
var Commit = "dev"

type runtimeOpts struct {
	TwinMode bool // Localhost-only offline twin mode (loopback VPN backend + insecure localhost NNTP TLS + no external DHT)
}

type runtimeApp struct {
	Store     *store.Store
	AirVPN    *airvpn.Manager
	BT        *bittorrent.Engine
	Worker    *worker.Worker
	Watcher   *worker.Watcher
	APIServer *api.Server
	MCPServer *mcp.Server
}

func buildRuntime(cfg config.Config, tunnelFactory airvpn.TunnelFactory, opts ...runtimeOpts) (*runtimeApp, error) {
	var opt runtimeOpts
	if len(opts) > 0 {
		opt = opts[0]
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		return nil, err
	}

	var wgCfg airvpn.WireGuardConfig
	if cfg.AirVPN.WireGuardConfigPath != "" {
		wgCfg, err = airvpn.ParseWireGuardConfigFile(cfg.AirVPN.WireGuardConfigPath)
		if err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("load wireguard config: %w", err)
		}
	}
	if tunnelFactory == nil {
		if opt.TwinMode {
			tunnelFactory = func(_ context.Context, _ airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
				return airvpn.NewLoopbackBackend(), nil
			}
		} else {
			tunnelFactory = newWireGuardNetstackBackend
		}
	}
	var vpnAPI *airvpn.APIClient
	if key := config.ResolveSecret(cfg.AirVPN.APIKeyEnv); key != "" || cfg.AirVPN.APIBaseURL != "" {
		vpnAPI = airvpn.NewAPIClient(cfg.AirVPN.APIBaseURL, key, nil)
	}
	vpnMgr := airvpn.NewManager(cfg.AirVPN.Enabled, wgCfg, cfg.AirVPN.ForwardedPort, vpnAPI, tunnelFactory)
	vpnMgr.ConfigureAutoHeal(cfg.AirVPN.AutoHeal, cfg.AirVPN.PreferredCountries)
	btEngine := bittorrent.NewEngine(vpnMgr)

	var usenetCli *usenet.Client
	if len(cfg.Usenet.Servers) > 0 {
		s0 := cfg.Usenet.Servers[0]
		var tlsCfg *tls.Config
		if opt.TwinMode && (s0.Host == "127.0.0.1" || s0.Host == "localhost") {
			tlsCfg = &tls.Config{InsecureSkipVerify: true, ServerName: s0.Host} // Local self-signed NNTP twin only
		}
		usenetCli = usenet.NewClient(usenet.ServerSpec{
			Name:           s0.Name,
			Host:           s0.Host,
			Port:           s0.Port,
			TLS:            s0.TLS,
			TLSConfig:      tlsCfg,
			MaxConnections: s0.MaxConnections,
			Username:       config.ResolveSecret(s0.UsernameEnv),
			Password:       config.ResolveSecret(s0.PasswordEnv),
		}, cfg.Usenet.RouteUsenetViaVPN, vpnMgr.DialContext)
	}

	tmdbCli := metadata.NewTMDBClient(cfg.Providers.TMDB.BaseURL, config.ResolveSecret(cfg.Providers.TMDB.APIKeyEnv), nil)
	tvdbCli := metadata.NewTVDBClient(cfg.Providers.TVDB.BaseURL, config.ResolveSecret(cfg.Providers.TVDB.APIKeyEnv), nil)
	catSvc := catalog.NewService(st, tmdbCli, tvdbCli)
	idxAgg := indexers.NewAggregator(nil, config.ResolveSecret)
	recMgr := recycle.NewManager(st)
	orgSvc := organizer.NewService(st, recMgr)
	subCli := subtitles.NewOpenSubtitlesClient(cfg.Providers.OpenSubtitles.BaseURL, config.ResolveSecret(cfg.Providers.OpenSubtitles.APIKeyEnv), nil, st)
	subCli.Username = config.ResolveSecret(cfg.Providers.OpenSubtitles.UsernameEnv)
	subCli.Password = config.ResolveSecret(cfg.Providers.OpenSubtitles.PasswordEnv)
	jfCli := jellyfin.NewClient(cfg.Providers.Jellyfin.BaseURL, config.ResolveSecret(cfg.Providers.Jellyfin.APIKeyEnv), nil, st)
	trkCli := trakt.NewClient(
		cfg.Providers.Trakt.BaseURL,
		config.ResolveSecret(cfg.Providers.Trakt.ClientIDEnv),
		config.ResolveSecret(cfg.Providers.Trakt.ClientSecretEnv),
		config.ResolveSecret(cfg.Providers.Trakt.AccessTokenEnv),
		nil, st,
	)

	dlWorker := worker.New(worker.Deps{
		Store:               st,
		Catalog:             catSvc,
		Indexers:            idxAgg,
		AirVPN:              vpnMgr,
		Usenet:              usenetCli,
		Organizer:           orgSvc,
		Recycle:             recMgr,
		Subtitles:           subCli,
		Jellyfin:            jfCli,
		ResolveSecret:       config.ResolveSecret,
		StagingDir:          cfg.BitTorrent.StagingDir,
		PartfileDir:         cfg.BitTorrent.PartfileDir,
		DisableDHT:          opt.TwinMode,
		AutoFailover:        cfg.Watcher.AutoFailover,
		MaxFailoverAttempts: cfg.Watcher.MaxFailoverAttempts,
	})
	relWatcher := worker.NewWatcher(st, catSvc, dlWorker, worker.WatcherConfig{
		Enabled:                 cfg.Watcher.Enabled && !opt.TwinMode,
		RSSSyncEnabled:          cfg.Watcher.RSSSyncEnabled,
		MissingPollInterval:     time.Duration(cfg.Watcher.MissingPollIntervalSeconds) * time.Second,
		MetadataRefreshInterval: time.Duration(cfg.Watcher.MetadataRefreshIntervalSeconds) * time.Second,
		StartupDelay:            15 * time.Second,
	})
	vpnMgr.SetOnTunnelDown(func() {
		btEngine.PauseForVPNDown()
		dlWorker.PauseForVPNDown()
	})
	vpnMgr.SetOnTunnelUp(dlWorker.ResumePausedVPN)

	mcpSrv := mcp.NewServer(mcp.Deps{
		Version: Version, Store: st, Catalog: catSvc, Indexers: idxAgg,
		AirVPN: vpnMgr, Organizer: orgSvc, Subtitles: subCli, Jellyfin: jfCli, Trakt: trkCli,
		Worker: dlWorker, Watcher: relWatcher,
		OnDownloadQueued: dlWorker.Notify,
	})
	authenticator := auth.NewAuthenticator(config.ResolveSecret(cfg.Auth.APIKeyEnv), cfg.Auth.OIDC, nil)
	var mcpHTTP http.Handler
	if cfg.Server.EnableMCPHTTP {
		mcpHTTP = mcpSrv
	}
	apiSrv := api.NewServer(api.Services{
		Version: Version, Commit: Commit, Store: st, Auth: authenticator, Catalog: catSvc,
		Indexers: idxAgg, AirVPN: vpnMgr, Usenet: usenetCli, Organizer: orgSvc,
		Recycle: recMgr, Subtitles: subCli, Jellyfin: jfCli, Trakt: trkCli,
		Worker: dlWorker, Watcher: relWatcher,
		MCPHandler:       mcpHTTP,
		OnDownloadQueued: dlWorker.Notify,
	})

	return &runtimeApp{
		Store:     st,
		AirVPN:    vpnMgr,
		BT:        btEngine,
		Worker:    dlWorker,
		Watcher:   relWatcher,
		APIServer: apiSrv,
		MCPServer: mcpSrv,
	}, nil
}

func loadConfigFlag(args []string) (config.Config, runtimeOpts, error) {
	fs := flag.NewFlagSet("yarrr", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to yarrr config JSON")
	twinMode := fs.Bool("twin-mode", false, "localhost-only offline twin mode for black-box conformance")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, runtimeOpts{}, err
	}
	opt := runtimeOpts{TwinMode: *twinMode}
	if *cfgPath != "" {
		cfg, err := config.LoadFile(*cfgPath)
		return cfg, opt, err
	}
	return config.Default(), opt, nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: yarrr <serve|mcp stdio|health|discover|media|profiles|indexers|airvpn|sync|version>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Printf("yarrr %s (%s)\n", Version, Commit)
	case "serve":
		cfg, opt, err := loadConfigFlag(os.Args[2:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "config error: %s\n", domain.RedactSecrets(err.Error()))
			os.Exit(1)
		}
		app, err := buildRuntime(cfg, nil, opt)
		if err != nil {
			fmt.Fprintf(os.Stderr, "init error: %s\n", domain.RedactSecrets(err.Error()))
			os.Exit(1)
		}
		defer app.Store.Close()
		defer app.AirVPN.DropTunnel()

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if cfg.AirVPN.Enabled && (cfg.AirVPN.WireGuardConfigPath != "" || opt.TwinMode) {
			if err := app.AirVPN.Connect(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "airvpn fail-closed warning: %s\n", domain.RedactSecrets(err.Error()))
			}
		}

		// Launch asynchronous background download, release-watcher, and AirVPN auto-heal workers
		go app.Worker.Start(ctx)
		go app.Watcher.Start(ctx)
		if cfg.AirVPN.Enabled && cfg.AirVPN.AutoHeal && !opt.TwinMode {
			go app.AirVPN.StartHealthLoop(ctx, time.Duration(cfg.AirVPN.HealthCheckIntervalSeconds)*time.Second)
		}

		srv := &http.Server{
			Addr:              cfg.Server.ListenAddr,
			Handler:           app.APIServer.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
		fmt.Printf("yarrr %s (%s) listening on %s (sqlite_wal=%v airvpn=%s)\n",
			Version, Commit, cfg.Server.ListenAddr, app.Store.IsWAL(), app.AirVPN.Status().State)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}
	case "mcp":
		if len(os.Args) < 3 || os.Args[2] != "stdio" {
			fmt.Fprintln(os.Stderr, "usage: yarrr mcp stdio [--config path]")
			os.Exit(2)
		}
		cfg, opt, err := loadConfigFlag(os.Args[3:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "config error: %v\n", err)
			os.Exit(1)
		}
		app, err := buildRuntime(cfg, nil, opt)
		if err != nil {
			fmt.Fprintf(os.Stderr, "init error: %v\n", err)
			os.Exit(1)
		}
		defer app.Store.Close()
		if err := app.MCPServer.ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "mcp stdio error: %v\n", err)
			os.Exit(1)
		}
	default:
		os.Exit(cli.RunClientCommand(os.Args[1:], cli.Options{
			BaseURL:     os.Getenv("YARRR_URL"),
			APIKey:      os.Getenv("YARRR_API_KEY"),
			BearerToken: os.Getenv("YARRR_BEARER_TOKEN"),
		}))
	}
}
