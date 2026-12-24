package jellyfin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/navanchauhan/yarrr/internal/jellyfin"
	"github.com/navanchauhan/yarrr/internal/store"
)

func TestJellyfinNotifyAndSync(t *testing.T) {
	var (
		mu      sync.Mutex
		notified []string
		refreshed bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "fixture-jf-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/Library/Media/Updated":
			var body struct {
				Updates []struct {
					Path string `json:"Path"`
				} `json:"Updates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, u := range body.Updates {
				notified = append(notified, u.Path)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/Library/Refresh":
			refreshed = true
			w.WriteHeader(http.StatusNoContent)
		case "/Items":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"jf-1","Name":"Inception","Type":"Movie","Path":"/media/movies/Inception (2010)/Inception.mkv","ProviderIds":{"Tmdb":"27205"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "yarrr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cli := jellyfin.NewClient(srv.URL, "fixture-jf-key", srv.Client(), st)
	if err := cli.NotifyMediaUpdated(context.Background(), "/media/movies/Dune - Part Two (2024) [tmdbid-693134]/Dune - Part Two (2024).mkv", "Created"); err != nil {
		t.Fatalf("JF-01 notify failed: %v", err)
	}
	sum, err := cli.SyncAndRefresh(context.Background())
	if err != nil || sum.JellyfinItemsSeen != 1 || !sum.RefreshTriggered || !refreshed || len(notified) != 1 {
		t.Fatalf("JF-01 sync failed: sum=%+v err=%v notified=%v", sum, err, notified)
	}
}
