package organizer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/store"
)

func TestNamingAdoptionDryRunRenameAndVerifiedRecycleUpgrade(t *testing.T) {
	tmp := t.TempDir()
	moviesRoot := filepath.Join(tmp, "movies")
	tvRoot := filepath.Join(tmp, "tv")

	// NAME-01 & NAME-02 & NAME-03
	_, movFile, movNFO, err := organizer.TargetMoviePaths(moviesRoot, "Dune: Part Two", 2024, 693134, ".mkv")
	if err != nil {
		t.Fatal(err)
	}
	wantMov := filepath.Join(moviesRoot, "Dune - Part Two (2024) [tmdbid-693134]", "Dune - Part Two (2024).mkv")
	if movFile != wantMov || !strings.HasSuffix(movNFO, "Dune - Part Two (2024).nfo") {
		t.Fatalf("NAME-01 failed: file=%s nfo=%s", movFile, movNFO)
	}

	_, epFile, _, err := organizer.TargetEpisodePaths(tvRoot, "Severance", 2022, 371980, 1, 1, "Good News About Hell", ".mkv")
	if err != nil {
		t.Fatal(err)
	}
	wantEp := filepath.Join(tvRoot, "Severance (2022) [tvdbid-371980]", "Season 01", "Severance - S01E01 - Good News About Hell.mkv")
	if epFile != wantEp {
		t.Fatalf("NAME-02 failed: got %s want %s", epFile, wantEp)
	}

	_, evilFile, _, err := organizer.TargetMoviePaths(moviesRoot, "../../Evil: Movie / Name?*", 2025, 999999, ".mkv")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(evilFile, moviesRoot) || strings.Contains(evilFile, "..") {
		t.Fatalf("NAME-03 path traversal sanitization failed: %s", evilFile)
	}

	// ADOPT-01 & RENAME-01
	st, err := store.Open(filepath.Join(tmp, "yarrr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	rf, err := st.CreateRootFolder(ctx, domain.RootFolder{
		ID: "rf-movies", MediaType: domain.MediaTypeMovie, Path: moviesRoot,
	})
	if err != nil {
		t.Fatal(err)
	}

	existingDir := filepath.Join(moviesRoot, "Inception (2010)")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingVid := filepath.Join(existingDir, "Inception.2010.1080p.mkv")
	existingSub := filepath.Join(existingDir, "Inception.2010.1080p.en.srt")
	_ = os.WriteFile(existingVid, []byte("old-movie-video"), 0o644)
	_ = os.WriteFile(existingSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o644)

	// ADV-06: Trailer-only movie folder + trailers/ subdir + sample must NEVER be adopted as movie media_files!
	junoDir := filepath.Join(moviesRoot, "Juno (2007)")
	_ = os.MkdirAll(filepath.Join(junoDir, "trailers"), 0o755)
	_ = os.WriteFile(filepath.Join(junoDir, "Juno (2007)-trailer.mp4"), []byte("15mb-trailer"), 0o644)
	_ = os.WriteFile(filepath.Join(junoDir, "trailers", "official.mkv"), []byte("trailer2"), 0o644)
	_ = os.WriteFile(filepath.Join(junoDir, "Sample.mkv"), []byte("sample"), 0o644)

	recMgr := recycle.NewManager(st)
	org := organizer.NewService(st, recMgr)

	sum, err := org.AdoptInPlace(ctx, rf.ID)
	if err != nil || sum.AdoptedFiles != 1 || sum.FilesRenamed != 0 {
		t.Fatalf("ADOPT-01 failed: sum=%+v err=%v", sum, err)
	}
	if _, err := os.Stat(existingVid); err != nil {
		t.Fatalf("adopted file must remain untouched in place")
	}

	items, _ := st.ListMediaItems(ctx)
	item := items[0]

	// Refuses ApplyRename without valid preview token
	if _, err := org.ApplyRename(ctx, []string{item.ID}, "bad-token"); !errors.Is(err, organizer.ErrPreviewTokenRequired) {
		t.Fatalf("RENAME-01 expected ErrPreviewTokenRequired, got %v", err)
	}

	// UPG-02: Auto-upgrade off by default -> refuses replacement without manual approval
	replacement := filepath.Join(tmp, "incoming-better.mkv")
	_ = os.WriteFile(replacement, []byte("new-better-bluray-video"), 0o644)
	if _, err := org.ImportVerifiedMedia(ctx, organizer.ImportRequest{
		MediaItemID: item.ID, SourcePath: replacement, Quality: "Bluray-1080p", Resolution: "1080p",
		Protocol: domain.ProtocolUsenet, ManualApproval: false,
	}); !errors.Is(err, organizer.ErrUpgradeNotApproved) {
		t.Fatalf("UPG-02 expected ErrUpgradeNotApproved, got %v", err)
	}

	// UPG-01: Manual approval moves old video + companion .srt together into per-root recycle (30d retention)
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	res, err := org.ImportVerifiedMedia(ctx, organizer.ImportRequest{
		MediaItemID: item.ID, SourcePath: replacement, Quality: "Bluray-1080p", Resolution: "1080p",
		Protocol: domain.ProtocolUsenet, ManualApproval: true, Now: now,
	})
	if err != nil {
		t.Fatalf("UPG-01 failed: %v", err)
	}
	if res.RecycledOld == nil || len(res.RecycledOld.CompanionPaths) != 1 || !res.NeedsFreshSubtitles {
		t.Fatalf("UPG-01 expected recycled video + 1 companion subtitle, got %+v", res)
	}
	if !strings.HasPrefix(res.RecycledOld.RecycledPath, rf.RecyclePath) {
		t.Fatalf("recycled file must live inside per-root recycle path %s, got %s", rf.RecyclePath, res.RecycledOld.RecycledPath)
	}
	// ADV-02: Restoring onto an occupied path MUST fail with ErrRestoreCollision and preserve active file!
	_ = os.WriteFile(res.RecycledOld.OriginalPath, []byte("active-live-file"), 0o644)
	if _, err := recMgr.Restore(ctx, res.RecycledOld.ID); !errors.Is(err, recycle.ErrRestoreCollision) {
		t.Fatalf("ADV-02 expected ErrRestoreCollision, got %v", err)
	}
	_ = os.Remove(res.RecycledOld.OriginalPath)

	// Verify NOT pruned at day 29, pruned at day 31!
	if n, _ := recMgr.PruneExpired(ctx, now.Add(29*24*time.Hour)); n != 0 {
		t.Fatalf("recycle entry must NOT be pruned before 30 days")
	}
	if n, _ := recMgr.PruneExpired(ctx, now.Add(31*24*time.Hour)); n != 1 {
		t.Fatalf("expected 1 recycle entry pruned after 30 days, got %d", n)
	}
}

func TestAdoptInPlacePreservesAndLinksTVEpisodeID_ADV15(t *testing.T) {
	tmp := t.TempDir()
	tvRoot := filepath.Join(tmp, "tv")
	showDir := filepath.Join(tvRoot, "Percy Jackson (2023)")
	seasonDir := filepath.Join(showDir, "Season 3")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ep7Path := filepath.Join(seasonDir, "Percy.Jackson.S03E07.720p.HEVC.x265-MeGusta.mkv")
	customPath := filepath.Join(seasonDir, "custom-unparsed-episode-file.mkv")
	_ = os.WriteFile(ep7Path, []byte("ep7-video-bytes"), 0o644)
	_ = os.WriteFile(customPath, []byte("ep8-custom-video-bytes"), 0o644)

	st, err := store.Open(filepath.Join(tmp, "yarrr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	rf, err := st.CreateRootFolder(ctx, domain.RootFolder{
		ID: "rf-tv", MediaType: domain.MediaTypeSeries, Path: tvRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	show, err := st.CreateMediaItem(ctx, domain.MediaItem{
		MediaType: domain.MediaTypeSeries, Title: "Percy Jackson", Year: 2023,
		RootFolderID: rf.ID, FolderPath: showDir, ProfileID: "prof-hd-2gb-hr", Monitored: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertEpisode(ctx, domain.Episode{
		ID: "ep-s3e7", SeriesID: show.ID, SeasonNumber: 3, EpisodeNumber: 7, Title: "Ep 7", Monitored: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertEpisode(ctx, domain.Episode{
		ID: "ep-s3e8", SeriesID: show.ID, SeasonNumber: 3, EpisodeNumber: 8, Title: "Ep 8", Monitored: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Pre-link customPath to ep-s3e8 (no SxxExx in filename) to verify re-adopt NEVER clobbers existing episode_id!
	if _, err := st.UpsertMediaFile(ctx, domain.MediaFile{
		MediaItemID: show.ID, EpisodeID: "ep-s3e8", RelativePath: "Percy Jackson (2023)/Season 3/custom-unparsed-episode-file.mkv",
		AbsolutePath: customPath, SizeBytes: 22, Quality: "WEBDL-720p", Resolution: "720p", SourceProtocol: domain.ProtocolAdopted,
	}); err != nil {
		t.Fatal(err)
	}

	org := organizer.NewService(st, recycle.NewManager(st))
	if _, err := org.AdoptInPlace(ctx, rf.ID); err != nil {
		t.Fatalf("AdoptInPlace failed: %v", err)
	}
	// Re-run AdoptInPlace a second time to verify idempotency.
	if _, err := org.AdoptInPlace(ctx, rf.ID); err != nil {
		t.Fatalf("second AdoptInPlace failed: %v", err)
	}

	files, err := st.ListMediaFiles(ctx, show.ID)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]string{}
	for _, f := range files {
		byPath[f.AbsolutePath] = f.EpisodeID
	}
	if byPath[ep7Path] != "ep-s3e7" {
		t.Fatalf("ADV-15 expected auto-linked ep-s3e7 for S03E07, got %q", byPath[ep7Path])
	}
	if byPath[customPath] != "ep-s3e8" {
		t.Fatalf("ADV-15 expected preserved ep-s3e8 on re-adopt, got %q", byPath[customPath])
	}
}
