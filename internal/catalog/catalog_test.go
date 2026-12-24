package catalog_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/metadata"
	"github.com/navanchauhan/yarrr/internal/nfo"
	"github.com/navanchauhan/yarrr/internal/store"
)

func TestCatalogTMDBCollectionAndTVDBSeriesAndNFO(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tmdb/collection/726871":
			_, _ = w.Write([]byte(`{"id":726871,"name":"Dune Collection","overview":"Arrakis","parts":[{"id":438631,"title":"Dune","release_date":"2021-10-22","runtime":155},{"id":693134,"title":"Dune: Part Two","release_date":"2024-03-01","runtime":166}]}`))
		case "/tvdb/login":
			_, _ = w.Write([]byte(`{"data":{"token":"tvdb-tok"}}`))
		case "/tvdb/series/371980/episodes/default":
			_, _ = w.Write([]byte(`{"data":{"id":371980,"name":"Severance","firstAired":"2022-02-18","averageRuntime":50,"episodes":[{"id":8901001,"seasonNumber":1,"number":1,"name":"Good News About Hell","aired":"2022-02-18","runtime":57},{"id":8901002,"seasonNumber":1,"number":2,"name":"Half Loop","aired":"2022-02-18","runtime":55}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "yarrr.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	moviesRoot, err := st.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-movies", MediaType: domain.MediaTypeMovie, Path: filepath.Join(tmp, "movies")})
	if err != nil {
		t.Fatalf("create movies root: %v", err)
	}
	tvRoot, err := st.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-tv", MediaType: domain.MediaTypeSeries, Path: filepath.Join(tmp, "tv")})
	if err != nil {
		t.Fatalf("create tv root: %v", err)
	}

	svc := catalog.NewService(st,
		metadata.NewTMDBClient(srv.URL+"/tmdb", "k1", srv.Client()),
		metadata.NewTVDBClient(srv.URL+"/tvdb", "k2", srv.Client()),
	)

	col, parts, err := svc.AddCollection(ctx, 726871, moviesRoot.ID, "prof-hd-2gb-hr", true)
	if err != nil {
		t.Fatalf("add collection: %v", err)
	}
	if col.Title != "Dune Collection" || len(parts) != 2 {
		t.Fatalf("unexpected collection result: col=%+v parts=%d", col, len(parts))
	}
	// Verify FLAT folders (not nested under Dune Collection/) and safe sanitization of ':'
	for _, p := range parts {
		if filepath.Dir(p.FolderPath) != moviesRoot.Path {
			t.Fatalf("movie folder must be flat directly under movies root, got %s", p.FolderPath)
		}
		if strings.Contains(filepath.Base(p.FolderPath), ":") {
			t.Fatalf("colon must be sanitized from folder path: %s", p.FolderPath)
		}
	}

	series, eps, err := svc.AddSeries(ctx, 371980, tvRoot.ID, "prof-hd-2gb-hr", true)
	if err != nil {
		t.Fatalf("add series: %v", err)
	}
	if series.TVDBID != 371980 || len(eps) != 2 {
		t.Fatalf("unexpected series=%+v eps=%d", series, len(eps))
	}
	if filepath.Base(series.FolderPath) != "Severance (2022) [tvdbid-371980]" {
		t.Fatalf("unexpected series folder: %s", series.FolderPath)
	}

	// Verify NFO atomic write with collection set block
	nfoPath := filepath.Join(tmp, "movies", "Dune - Part Two (2024) [tmdbid-693134]", "Dune - Part Two (2024).nfo")
	if err := nfo.WriteMovieNFO(nfoPath, nfo.MovieNFO{
		Title: "Dune: Part Two",
		Year:  2024,
		Set:   &nfo.SetBlock{Name: "Dune Collection"},
		UniqueIDs: []nfo.UniqueID{
			{Type: "tmdb", Default: true, Value: "693134"},
		},
	}); err != nil {
		t.Fatalf("write movie nfo: %v", err)
	}
}
