package trakt_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/metadata"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/trakt"
)

func TestTraktIdempotentWatchlistAndCustomListSync(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/trakt/sync/watchlist":
			_, _ = w.Write([]byte(`[{"type":"movie","movie":{"title":"Dune: Part Two","year":2024,"ids":{"tmdb":693134}}},{"type":"show","show":{"title":"Severance","year":2022,"ids":{"tvdb":371980}}}]`))
		case "/trakt/users/me/lists/sci-fi-must-watch/items":
			_, _ = w.Write([]byte(`[{"type":"movie","movie":{"title":"Dune","year":2021,"ids":{"tmdb":438631}}},{"type":"movie","movie":{"title":"Dune: Part Two","year":2024,"ids":{"tmdb":693134}}}]`))
		case "/tmdb/movie/438631":
			_, _ = w.Write([]byte(`{"id":438631,"title":"Dune","release_date":"2021-10-22","runtime":155}`))
		case "/tmdb/movie/693134":
			_, _ = w.Write([]byte(`{"id":693134,"title":"Dune: Part Two","release_date":"2024-03-01","runtime":166}`))
		case "/tvdb/login":
			_, _ = w.Write([]byte(`{"data":{"token":"tok"}}`))
		case "/tvdb/series/371980/episodes/default":
			_, _ = w.Write([]byte(`{"data":{"id":371980,"name":"Severance","firstAired":"2022-02-18","averageRuntime":50,"episodes":[{"id":1,"seasonNumber":1,"number":1,"name":"Good News About Hell","runtime":57}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "yarrr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	rfM, _ := st.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-m", MediaType: domain.MediaTypeMovie, Path: filepath.Join(tmp, "movies")})
	rfT, _ := st.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-t", MediaType: domain.MediaTypeSeries, Path: filepath.Join(tmp, "tv")})

	cat := catalog.NewService(st,
		metadata.NewTMDBClient(srv.URL+"/tmdb", "k1", srv.Client()),
		metadata.NewTVDBClient(srv.URL+"/tvdb", "k2", srv.Client()),
	)
	trk := trakt.NewClient(srv.URL+"/trakt", "cid", "csec", "tok", srv.Client(), st)

	// First sync imports 2 unique movies + 1 show = 3 items
	sum1, err := trk.SyncIntoCatalog(ctx, cat, rfM.ID, rfT.ID, "prof-hd-2gb-hr", []string{"sci-fi-must-watch"})
	if err != nil || sum1.MoviesSynced != 2 || sum1.ShowsSynced != 1 {
		t.Fatalf("TRK-01 first sync failed: sum=%+v err=%v", sum1, err)
	}
	// Second sync is 100% idempotent (zero duplicate rows!)
	_, err = trk.SyncIntoCatalog(ctx, cat, rfM.ID, rfT.ID, "prof-hd-2gb-hr", []string{"sci-fi-must-watch"})
	if err != nil {
		t.Fatalf("TRK-01 second sync failed: %v", err)
	}
	items, _ := st.ListMediaItems(ctx)
	if len(items) != 3 {
		t.Fatalf("TRK-01 expected exactly 3 unique media items after 2 syncs, got %d", len(items))
	}
}
