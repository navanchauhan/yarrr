package subtitles_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/subtitles"
)

func TestOpenSubtitlesSearchAndDownloadSidecar(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"language":"en","foreign_parts_only":false,"hearing_impaired":false,"files":[{"file_id":90001}]}}]}`))
		case "/download":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"link":"` + srvURL + `/files/90001.srt"}`))
		case "/files/90001.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:03,500\nPower over spice.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "yarrr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	rf, _ := st.CreateRootFolder(ctx, domain.RootFolder{ID: "rf-m", MediaType: domain.MediaTypeMovie, Path: filepath.Join(tmp, "movies")})
	vidPath := filepath.Join(rf.Path, "Dune - Part Two (2024) [tmdbid-693134]", "Dune - Part Two (2024).mkv")
	_ = os.MkdirAll(filepath.Dir(vidPath), 0o755)
	_ = os.WriteFile(vidPath, []byte("vid"), 0o644)
	item, _ := st.CreateMediaItem(ctx, domain.MediaItem{
		MediaType: domain.MediaTypeMovie, Title: "Dune: Part Two", Year: 2024, TMDBID: 693134,
		RootFolderID: rf.ID, FolderPath: filepath.Dir(vidPath), ProfileID: "prof-hd-2gb-hr",
	})
	mf, _ := st.UpsertMediaFile(ctx, domain.MediaFile{
		MediaItemID: item.ID, RelativePath: "Dune.mkv", AbsolutePath: vidPath, SizeBytes: 3, SourceProtocol: domain.ProtocolUsenet,
	})

	cli := subtitles.NewOpenSubtitlesClient(srv.URL, "fixture-os-key", srv.Client(), st)
	subs, err := cli.SearchAndDownload(ctx, subtitles.FetchRequest{
		MediaFile: mf, TMDBID: 693134, Languages: []string{"en"},
	})
	if err != nil || len(subs) != 1 {
		t.Fatalf("SUB-01 failed: subs=%+v err=%v", subs, err)
	}
	wantSidecar := filepath.Join(filepath.Dir(vidPath), "Dune - Part Two (2024).en.srt")
	if subs[0].FilePath != wantSidecar || subs[0].Provider != "opensubtitles" {
		t.Fatalf("unexpected subtitle: %+v", subs[0])
	}
	if _, err := os.Stat(wantSidecar); err != nil {
		t.Fatalf("subtitle sidecar not written: %v", err)
	}
}
