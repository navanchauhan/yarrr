package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

type Options struct {
	BaseURL     string
	APIKey      string
	BearerToken string
	Out         io.Writer
	Err         io.Writer
	HTTPClient  *http.Client
}

func RunClientCommand(args []string, opts Options) int {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Err == nil {
		opts.Err = os.Stderr
	}
	if opts.BaseURL == "" {
		opts.BaseURL = "http://127.0.0.1:8787"
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	if len(args) == 0 {
		fmt.Fprintln(opts.Err, "usage: yarrr <serve|mcp stdio|health|discover|media|wanted|watcher|profiles|indexers|airvpn|sync|version>")
		return 2
	}

	do := func(method, path string, payload any) int {
		var body io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, strings.TrimRight(opts.BaseURL, "/")+path, body)
		if err != nil {
			fmt.Fprintln(opts.Err, err)
			return 1
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if opts.APIKey != "" {
			req.Header.Set("X-Api-Key", opts.APIKey)
		} else if opts.BearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+opts.BearerToken)
		}
		resp, err := opts.HTTPClient.Do(req)
		if err != nil {
			fmt.Fprintln(opts.Err, err)
			return 1
		}
		defer resp.Body.Close()
		_, _ = io.Copy(opts.Out, resp.Body)
		if resp.StatusCode >= 400 {
			return 1
		}
		return 0
	}

	switch args[0] {
	case "health":
		return do(http.MethodGet, "/healthz", nil)
	case "discover":
		fs := flag.NewFlagSet("discover", flag.ContinueOnError)
		fs.SetOutput(opts.Err)
		q := fs.String("q", "", "query")
		typ := fs.String("type", "movie", "movie|collection|series")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		return do(http.MethodGet, fmt.Sprintf("/api/v1/discover/search?q=%s&type=%s", url.QueryEscape(*q), url.QueryEscape(*typ)), nil)
	case "media":
		return do(http.MethodGet, "/api/v1/media", nil)
	case "wanted":
		if len(args) > 1 && args[1] == "cutoff" {
			return do(http.MethodGet, "/api/v1/wanted/cutoff", nil)
		}
		inc := false
		for _, a := range args[1:] {
			if a == "--include-unreleased" {
				inc = true
			}
		}
		if inc {
			return do(http.MethodGet, "/api/v1/wanted/missing?include_unreleased=true", nil)
		}
		return do(http.MethodGet, "/api/v1/wanted/missing", nil)
	case "watcher":
		return do(http.MethodPost, "/api/v1/watcher/run", map[string]any{"refresh_metadata": true})
	case "profiles":
		return do(http.MethodGet, "/api/v1/profiles", nil)
	case "indexers":
		return do(http.MethodGet, "/api/v1/indexers", nil)
	case "airvpn":
		if len(args) > 1 && args[1] == "select-best" {
			return do(http.MethodPost, "/api/v1/airvpn/select-best-server", map[string]any{})
		}
		return do(http.MethodGet, "/api/v1/airvpn/status", nil)
	case "sync":
		if len(args) > 1 && args[1] == "trakt" {
			return do(http.MethodPost, "/api/v1/sync/trakt", map[string]any{})
		}
		return do(http.MethodPost, "/api/v1/sync/jellyfin", map[string]any{})
	default:
		fmt.Fprintf(opts.Err, "unknown subcommand %q\n", args[0])
		return 2
	}
}
