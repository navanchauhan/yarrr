package organizer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/navanchauhan/yarrr/internal/bittorrent"
	"github.com/navanchauhan/yarrr/internal/catalog"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/nfo"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/release"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/unpack"
)

var (
	ErrUpgradeNotApproved   = errors.New("existing media file present and auto_upgrade is disabled (manual approval required)")
	ErrPreviewTokenRequired = errors.New("explicit rename apply requires valid dry-run preview_token")
	ErrInvalidReplacement   = errors.New("replacement media file failed pre-import verification")
)

var (
	videoExts    = map[string]bool{".mkv": true, ".mp4": true, ".avi": true, ".m4v": true, ".mov": true, ".ts": true}
	subtitleExts = map[string]bool{".srt": true, ".ass": true, ".vtt": true, ".sub": true}
	reYearParen  = regexp.MustCompile(`\((\d{4})\)`)
	reTMDBTag    = regexp.MustCompile(`(?i)\[tmdbid-(\d+)\]`)
	reTVDBTag    = regexp.MustCompile(`(?i)\[tvdbid-(\d+)\]`)
	extraDirNames = map[string]bool{
		"trailers": true, "trailer": true, "extras": true, "featurettes": true,
		"behind the scenes": true, "deleted scenes": true, "interviews": true,
		"scenes": true, "shorts": true, "other": true, "backdrops": true,
		"extrafanart": true, "extrathumbs": true, "sample": true, "samples": true,
	}
	extraSuffixes = []string{
		"-trailer", ".trailer", " trailer", "(trailer)", "[trailer]",
		"-sample", ".sample", " sample", "(sample)", "[sample]",
		"-behindthescenes", "-deleted", "-featurette", "-interview",
		"-scene", "-short", "-other", "-extra",
	}
)

// IsExtraOrSample returns true for Jellyfin trailers, Trailarr trailers, extras, and samples
// that must NEVER be adopted as a main movie or episode media file (ADV-06).
func IsExtraOrSample(path string) bool {
	base := filepath.Base(path)
	stem := strings.ToLower(strings.TrimSuffix(base, filepath.Ext(base)))
	if stem == "trailer" || stem == "sample" {
		return true
	}
	for _, suf := range extraSuffixes {
		if strings.HasSuffix(stem, suf) || strings.Contains(stem, suf+".") || strings.Contains(stem, suf+" ") {
			return true
		}
	}
	for _, seg := range strings.Split(filepath.ToSlash(filepath.Dir(path)), "/") {
		if extraDirNames[strings.ToLower(strings.TrimSpace(seg))] {
			return true
		}
	}
	return false
}

// TargetMoviePaths returns Jellyfin-compliant flat movie directory, video path, and NFO path.
// Example: Movie Title (Year) [tmdbid-123]/Movie Title (Year).ext
func TargetMoviePaths(rootPath, title string, year, tmdbID int, ext string) (string, string, string, error) {
	safeTitle := catalog.SanitizeFilename(title)
	folder := catalog.MovieFolderName(title, year, tmdbID)
	fileStem := safeTitle
	if year > 0 {
		fileStem = fmt.Sprintf("%s (%d)", safeTitle, year)
	}
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return "", "", "", err
	}
	relFile := filepath.Join(folder, fileStem+strings.ToLower(ext))
	absFile, err := unpack.SafeJoin(absRoot, relFile)
	if err != nil {
		return "", "", "", err
	}
	relNFO := filepath.Join(folder, fileStem+".nfo")
	absNFO, err := unpack.SafeJoin(absRoot, relNFO)
	if err != nil {
		return "", "", "", err
	}
	return filepath.Dir(absFile), absFile, absNFO, nil
}

// TargetEpisodePaths returns Jellyfin-compliant TV paths.
// Example: Show Title (Year) [tvdbid-456]/Season 01/Show - S01E01 - Episode Title.ext
func TargetEpisodePaths(rootPath, showTitle string, showYear, tvdbID, season, episode int, epTitle, ext string) (string, string, string, error) {
	safeShow := catalog.SanitizeFilename(showTitle)
	safeEp := catalog.SanitizeFilename(epTitle)
	showDir := catalog.SeriesFolderName(showTitle, showYear, tvdbID)
	seasonDir := fmt.Sprintf("Season %02d", season)
	fileStem := fmt.Sprintf("%s - S%02dE%02d", safeShow, season, episode)
	if safeEp != "" && safeEp != "Untitled" {
		fileStem += " - " + safeEp
	}
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return "", "", "", err
	}
	relFile := filepath.Join(showDir, seasonDir, fileStem+strings.ToLower(ext))
	absFile, err := unpack.SafeJoin(absRoot, relFile)
	if err != nil {
		return "", "", "", err
	}
	relNFO := filepath.Join(showDir, seasonDir, fileStem+".nfo")
	absNFO, err := unpack.SafeJoin(absRoot, relNFO)
	if err != nil {
		return "", "", "", err
	}
	return filepath.Dir(absFile), absFile, absNFO, nil
}

type Service struct {
	Store   *store.Store
	Recycle *recycle.Manager
}

func NewService(st *store.Store, rec *recycle.Manager) *Service {
	return &Service{Store: st, Recycle: rec}
}

type AdoptionSummary struct {
	RootFolderID   string `json:"root_folder_id"`
	AdoptedItems   int    `json:"adopted_items"`
	AdoptedFiles   int    `json:"adopted_files"`
	FilesRenamed   int    `json:"files_renamed"` // ALWAYS 0 (Hard Invariant #2)
}

// AdoptInPlace scans an existing Jellyfin root folder and tracks media files WITHOUT renaming or moving any file.
func (s *Service) AdoptInPlace(ctx context.Context, rootFolderID string) (AdoptionSummary, error) {
	rf, err := s.Store.GetRootFolder(ctx, rootFolderID)
	if err != nil {
		return AdoptionSummary{}, err
	}
	sum := AdoptionSummary{RootFolderID: rf.ID, FilesRenamed: 0}
	absRoot, err := filepath.Abs(rf.Path)
	if err != nil {
		return sum, err
	}
	absRecycle, _ := filepath.Abs(rf.RecyclePath)

	// Build lookup of existing media_items by folder_path so re-running AdoptInPlace is idempotent
	// and never creates duplicate movie/show items or adopts trailers as movies.
	existingByFolder := map[string]domain.MediaItem{}
	if existingItems, err := s.Store.ListMediaItems(ctx); err == nil {
		for _, it := range existingItems {
			if it.RootFolderID == rf.ID {
				existingByFolder[filepath.Clean(it.FolderPath)] = it
			}
		}
	}
	type seKey struct{ season, episode int }
	episodeCache := map[string]map[seKey]string{}
	lookupEpisodeID := func(seriesID string, season, episode int) string {
		if rf.MediaType != domain.MediaTypeSeries || season <= 0 || episode <= 0 {
			return ""
		}
		bySE, loaded := episodeCache[seriesID]
		if !loaded {
			bySE = map[seKey]string{}
			if eps, eerr := s.Store.ListEpisodes(ctx, seriesID); eerr == nil {
				for _, ep := range eps {
					bySE[seKey{ep.SeasonNumber, ep.EpisodeNumber}] = ep.ID
				}
			}
			episodeCache[seriesID] = bySE
		}
		return bySE[seKey{season, episode}]
	}

	err = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			lowDir := strings.ToLower(d.Name())
			if p == absRecycle || strings.HasPrefix(d.Name(), ".") || extraDirNames[lowDir] {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !videoExts[ext] {
			return nil
		}
		if IsExtraOrSample(p) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() <= 0 {
			return nil
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil {
			return err
		}
		// Group by top-level movie/series folder directly under root.
		relParts := strings.Split(filepath.ToSlash(rel), "/")
		topFolder := filepath.Join(absRoot, relParts[0])
		if len(relParts) == 1 {
			topFolder = absRoot
		}

		item, ok := existingByFolder[filepath.Clean(topFolder)]
		if !ok {
			rawFolderName := filepath.Base(topFolder)
			title := rawFolderName
			year := 0
			tmdbID, tvdbID := 0, 0
			if m := reTMDBTag.FindStringSubmatch(title); len(m) == 2 {
				tmdbID, _ = strconv.Atoi(m[1])
				title = strings.TrimSpace(reTMDBTag.ReplaceAllString(title, ""))
			}
			if m := reTVDBTag.FindStringSubmatch(title); len(m) == 2 {
				tvdbID, _ = strconv.Atoi(m[1])
				title = strings.TrimSpace(reTVDBTag.ReplaceAllString(title, ""))
			}
			if m := reYearParen.FindStringSubmatch(title); len(m) == 2 {
				year, _ = strconv.Atoi(m[1])
				title = strings.TrimSpace(reYearParen.ReplaceAllString(title, ""))
			}
			item, err = s.Store.CreateMediaItem(ctx, domain.MediaItem{
				MediaType:      rf.MediaType,
				Title:          title,
				Year:           year,
				TMDBID:         tmdbID,
				TVDBID:         tvdbID,
				RootFolderID:   rf.ID,
				FolderPath:     topFolder,
				ProfileID:      "prof-hd-2gb-hr",
				Monitored:      true,
				AdoptedInPlace: true,
				WriteNFO:       false, // Never clobber adopted library NFOs automatically
			})
			if err != nil {
				return err
			}
			existingByFolder[filepath.Clean(topFolder)] = item
			sum.AdoptedItems++
		}

		parsed := release.ParseTitle(d.Name())
		epID := lookupEpisodeID(item.ID, parsed.Season, parsed.Episode)
		mf, err := s.Store.UpsertMediaFile(ctx, domain.MediaFile{
			MediaItemID:    item.ID,
			EpisodeID:      epID,
			RelativePath:   filepath.ToSlash(rel),
			AbsolutePath:   p,
			SizeBytes:      info.Size(),
			Quality:        parsed.Quality,
			Resolution:     parsed.Resolution,
			SourceProtocol: domain.ProtocolAdopted,
			AdoptedInPlace: true,
		})
		if err != nil {
			return err
		}
		sum.AdoptedFiles++

		// Also discover companion subtitles alongside the adopted media file.
		for _, sub := range FindCompanionSubtitles(p) {
			_, _ = s.Store.AddSubtitle(ctx, domain.Subtitle{
				MediaFileID: mf.ID,
				Provider:    "local",
				Language:    guessSubLanguage(sub),
				FilePath:    sub,
			})
		}
		return nil
	})
	if err != nil {
		return sum, err
	}
	_, _ = s.Store.EmitEvent(ctx, "library.adopted", "root_folder", rf.ID, map[string]any{
		"adopted_items": sum.AdoptedItems, "adopted_files": sum.AdoptedFiles, "files_renamed": 0,
	})
	return sum, nil
}

// PlanRename computes an explicit opt-in dry-run rename plan without modifying any file on disk.
func (s *Service) PlanRename(ctx context.Context, mediaItemIDs []string) (domain.RenamePlan, error) {
	plan := domain.RenamePlan{DryRun: true, Applied: false, Operations: []domain.RenameOperation{}}
	for _, id := range mediaItemIDs {
		item, err := s.Store.GetMediaItem(ctx, id)
		if err != nil {
			return plan, err
		}
		rf, err := s.Store.GetRootFolder(ctx, item.RootFolderID)
		if err != nil {
			return plan, err
		}
		files, err := s.Store.ListMediaFiles(ctx, item.ID)
		if err != nil {
			return plan, err
		}
		epsByID := map[string]domain.Episode{}
		if item.MediaType == domain.MediaTypeSeries {
			eps, _ := s.Store.ListEpisodes(ctx, item.ID)
			for _, ep := range eps {
				epsByID[ep.ID] = ep
			}
		}
		for _, mf := range files {
			ext := filepath.Ext(mf.AbsolutePath)
			var dst string
			if item.MediaType == domain.MediaTypeMovie {
				_, dst, _, err = TargetMoviePaths(rf.Path, item.Title, item.Year, item.TMDBID, ext)
			} else if ep, ok := epsByID[mf.EpisodeID]; ok {
				_, dst, _, err = TargetEpisodePaths(rf.Path, item.Title, item.Year, item.TVDBID, ep.SeasonNumber, ep.EpisodeNumber, ep.Title, ext)
			} else {
				continue
			}
			if err != nil {
				return plan, err
			}
			if filepath.Clean(mf.AbsolutePath) == filepath.Clean(dst) {
				continue
			}
			plan.Operations = append(plan.Operations, domain.RenameOperation{
				MediaFileID:        mf.ID,
				FromPath:           mf.AbsolutePath,
				ToPath:             dst,
				CompanionSubtitles: FindCompanionSubtitles(mf.AbsolutePath),
			})
		}
	}
	plan.PreviewToken = computePreviewToken(plan.Operations)
	return plan, nil
}

// ApplyRename executes an explicit opt-in rename ONLY when given the matching dry-run previewToken.
func (s *Service) ApplyRename(ctx context.Context, mediaItemIDs []string, previewToken string) (domain.RenamePlan, error) {
	plan, err := s.PlanRename(ctx, mediaItemIDs)
	if err != nil {
		return plan, err
	}
	if previewToken == "" || previewToken != plan.PreviewToken {
		return plan, ErrPreviewTokenRequired
	}
	for _, op := range plan.Operations {
		if err := bittorrent.MoveZeroDuplication(op.FromPath, op.ToPath); err != nil {
			return plan, fmt.Errorf("rename %s -> %s: %w", op.FromPath, op.ToPath, err)
		}
		// Move companion subtitles with matching new video stem.
		oldStem := strings.TrimSuffix(op.FromPath, filepath.Ext(op.FromPath))
		newStem := strings.TrimSuffix(op.ToPath, filepath.Ext(op.ToPath))
		for _, sub := range op.CompanionSubtitles {
			suffix := strings.TrimPrefix(sub, oldStem)
			_ = bittorrent.MoveZeroDuplication(sub, newStem+suffix)
		}
		if err := s.Store.UpdateMediaFilePath(ctx, op.MediaFileID, filepath.Base(op.ToPath), op.ToPath); err != nil {
			return plan, err
		}
	}
	plan.DryRun = false
	plan.Applied = true
	_, _ = s.Store.EmitEvent(ctx, "library.renamed", "library", "opt_in", map[string]any{
		"operations": len(plan.Operations),
	})
	return plan, nil
}

type ImportRequest struct {
	MediaItemID    string
	EpisodeID      string
	SourcePath     string
	Quality        string
	Resolution     string
	Protocol       domain.Protocol
	ManualApproval bool
	CollectionName string
	Now            time.Time
}

type ImportResult struct {
	MediaFile             domain.MediaFile
	RecycledOld           *domain.RecycleEntry
	NeedsFreshSubtitles   bool
}

// ImportVerifiedMedia validates a replacement file FIRST, then (if upgrading) moves old video +
// companion subtitles together into per-root recycle bin, places the new file, and writes Jellyfin NFO.
func (s *Service) ImportVerifiedMedia(ctx context.Context, req ImportRequest) (ImportResult, error) {
	info, err := os.Stat(req.SourcePath)
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return ImportResult{}, fmt.Errorf("%w: source unreadable or empty", ErrInvalidReplacement)
	}
	if poisoned, reason := release.CheckPoison([]string{req.SourcePath}, false, nil); poisoned {
		return ImportResult{}, fmt.Errorf("%w: poison file (%s)", ErrInvalidReplacement, reason)
	}
	sha, err := bittorrent.FileSHA256(req.SourcePath)
	if err != nil {
		return ImportResult{}, err
	}

	item, err := s.Store.GetMediaItem(ctx, req.MediaItemID)
	if err != nil {
		return ImportResult{}, err
	}
	rf, err := s.Store.GetRootFolder(ctx, item.RootFolderID)
	if err != nil {
		return ImportResult{}, err
	}
	prof, err := s.Store.GetMediaProfile(ctx, item.ProfileID)
	if err != nil {
		return ImportResult{}, err
	}

	// Check for existing media file for this item/episode.
	existingFiles, err := s.Store.ListMediaFiles(ctx, item.ID)
	if err != nil {
		return ImportResult{}, err
	}
	var existing *domain.MediaFile
	for i := range existingFiles {
		if existingFiles[i].EpisodeID == req.EpisodeID {
			existing = &existingFiles[i]
			break
		}
	}
	if existing != nil && !prof.AutoUpgrade && !req.ManualApproval {
		return ImportResult{}, ErrUpgradeNotApproved
	}

	ext := filepath.Ext(req.SourcePath)
	var targetPath, nfoPath string
	var ep domain.Episode
	if item.MediaType == domain.MediaTypeMovie {
		_, targetPath, nfoPath, err = TargetMoviePaths(rf.Path, item.Title, item.Year, item.TMDBID, ext)
	} else {
		eps, eerr := s.Store.ListEpisodes(ctx, item.ID)
		if eerr != nil {
			return ImportResult{}, eerr
		}
		found := false
		for _, candidate := range eps {
			if candidate.ID == req.EpisodeID {
				ep = candidate
				found = true
				break
			}
		}
		if !found {
			return ImportResult{}, fmt.Errorf("episode %s not found", req.EpisodeID)
		}
		_, targetPath, nfoPath, err = TargetEpisodePaths(rf.Path, item.Title, item.Year, item.TVDBID, ep.SeasonNumber, ep.EpisodeNumber, ep.Title, ext)
	}
	if err != nil {
		return ImportResult{}, err
	}

	var recycled *domain.RecycleEntry
	if existing != nil {
		// Replacement is already verified above -> move old video + companion subtitles to per-root recycle bin!
		subs := FindCompanionSubtitles(existing.AbsolutePath)
		rec, err := s.Recycle.MoveToRecycle(ctx, rf, item.ID, req.EpisodeID, existing.AbsolutePath, subs, "upgrade", req.Now)
		if err != nil {
			return ImportResult{}, err
		}
		recycled = &rec
		_ = s.Store.DeleteMediaFile(ctx, existing.ID)
	}

	if err := bittorrent.MoveZeroDuplication(req.SourcePath, targetPath); err != nil {
		return ImportResult{}, err
	}

	writtenNFO := ""
	if item.WriteNFO {
		if item.MediaType == domain.MediaTypeMovie {
			doc := nfo.MovieNFO{
				Title:   item.Title,
				Year:    item.Year,
				Runtime: item.RuntimeMinutes,
			}
			if req.CollectionName != "" {
				doc.Set = &nfo.SetBlock{Name: req.CollectionName}
			}
			if item.TMDBID > 0 {
				doc.UniqueIDs = append(doc.UniqueIDs, nfo.UniqueID{Type: "tmdb", Default: true, Value: strconv.Itoa(item.TMDBID)})
			}
			if item.IMDBID != "" {
				doc.UniqueIDs = append(doc.UniqueIDs, nfo.UniqueID{Type: "imdb", Value: item.IMDBID})
			}
			if err := nfo.WriteMovieNFO(nfoPath, doc); err == nil {
				writtenNFO = nfoPath
			}
		} else {
			doc := nfo.EpisodeNFO{
				Title:   ep.Title,
				Season:  ep.SeasonNumber,
				Episode: ep.EpisodeNumber,
				Aired:   ep.AirDate,
			}
			if ep.TVDBEpisodeID > 0 {
				doc.UniqueIDs = append(doc.UniqueIDs, nfo.UniqueID{Type: "tvdb", Default: true, Value: strconv.Itoa(ep.TVDBEpisodeID)})
			}
			if err := nfo.WriteEpisodeNFO(nfoPath, doc); err == nil {
				writtenNFO = nfoPath
			}
		}
	}

	rel, _ := filepath.Rel(rf.Path, targetPath)
	mf, err := s.Store.UpsertMediaFile(ctx, domain.MediaFile{
		MediaItemID:    item.ID,
		EpisodeID:      req.EpisodeID,
		RelativePath:   filepath.ToSlash(rel),
		AbsolutePath:   targetPath,
		SizeBytes:      info.Size(),
		SHA256:         sha,
		Quality:        req.Quality,
		Resolution:     req.Resolution,
		SourceProtocol: req.Protocol,
		AdoptedInPlace: false,
		NFOPath:        writtenNFO,
	})
	if err != nil {
		return ImportResult{}, err
	}
	return ImportResult{
		MediaFile:           mf,
		RecycledOld:         recycled,
		NeedsFreshSubtitles: true,
	}, nil
}

func FindCompanionSubtitles(videoPath string) []string {
	dir := filepath.Dir(videoPath)
	stem := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var subs []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if !subtitleExts[ext] {
			continue
		}
		if strings.HasPrefix(name, stem+".") || strings.TrimSuffix(name, ext) == stem {
			subs = append(subs, filepath.Join(dir, name))
		}
	}
	return subs
}

func guessSubLanguage(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	parts := strings.Split(base, ".")
	if len(parts) >= 2 {
		cand := strings.ToLower(parts[len(parts)-1])
		if len(cand) == 2 || len(cand) == 3 {
			return cand
		}
	}
	return "und"
}

func computePreviewToken(ops []domain.RenameOperation) string {
	raw, _ := json.Marshal(ops)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:16])
}
