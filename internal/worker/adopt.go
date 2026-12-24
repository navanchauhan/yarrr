package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/bittorrent"
	"github.com/navanchauhan/yarrr/internal/domain"
)

var (
	ErrAlreadyAdopted     = errors.New("torrent info_hash is already tracked")
	ErrNotAdoptable       = errors.New("torrent has unmatched files and cannot be safely adopted")
	ErrVerificationFailed = errors.New("cryptographic SHA-1 piece verification failed")
)

type AdoptTorrentRequest struct {
	TorrentPath      string         `json:"torrent_path,omitempty"`
	TorrentBase64    string         `json:"torrent_base64,omitempty"`
	SourceDir        string         `json:"source_dir,omitempty"`
	SourceDirs       []string       `json:"source_dirs,omitempty"`
	FileMappings     map[int]string `json:"file_mappings,omitempty"`
	Category         string         `json:"category,omitempty"`
	DryRun           *bool          `json:"dry_run,omitempty"`
	VerifyPieces     *bool          `json:"verify_pieces,omitempty"`
}

type AdoptTorrentResult struct {
	DryRun           bool                  `json:"dry_run"`
	Adopted          bool                  `json:"adopted"`
	AlreadySeeding   bool                  `json:"already_seeding,omitempty"`
	DownloadID       string                `json:"download_id,omitempty"`
	Status           domain.DownloadStatus `json:"status,omitempty"`
	VerifiedPieces   int                   `json:"verified_pieces,omitempty"`
	TotalPieces      int                   `json:"total_pieces"`
	PartfilePath     string                `json:"partfile_path,omitempty"`
	MetaInfoPath     string                `json:"metainfo_path,omitempty"`
	Error            string                `json:"error,omitempty"`
	Plan             bittorrent.AdoptPlan  `json:"plan"`
}

type AdoptBatchRequest struct {
	BackupDir    string            `json:"backup_dir"`
	SourceDirs   []string          `json:"source_dirs,omitempty"`
	PathMappings map[string]string `json:"path_mappings,omitempty"`
	Categories   []string          `json:"categories,omitempty"`
	DryRun       *bool             `json:"dry_run,omitempty"`
	VerifyPieces *bool             `json:"verify_pieces,omitempty"`
	Limit        int               `json:"limit,omitempty"`
}

type AdoptBatchItem struct {
	TorrentFile      string   `json:"torrent_file"`
	InfoHash         string   `json:"info_hash"`
	Name             string   `json:"name"`
	Category         string   `json:"category,omitempty"`
	Adoptable        bool     `json:"adoptable"`
	Adopted          bool     `json:"adopted"`
	AlreadySeeding   bool     `json:"already_seeding,omitempty"`
	DownloadID       string   `json:"download_id,omitempty"`
	ReclaimableBytes int64    `json:"reclaimable_bytes"`
	PartfileBytes    int64    `json:"partfile_bytes"`
	VerifiedPieces   int      `json:"verified_pieces,omitempty"`
	TotalPieces      int      `json:"total_pieces"`
	UnmatchedReasons []string `json:"unmatched_reasons,omitempty"`
	Error            string   `json:"error,omitempty"`
}

type AdoptBatchResult struct {
	DryRun           bool             `json:"dry_run"`
	BackupDir        string           `json:"backup_dir"`
	Scanned          int              `json:"scanned"`
	FilteredOut      int              `json:"filtered_out"`
	Adoptable        int              `json:"adoptable"`
	Adopted          int              `json:"adopted"`
	AlreadySeeding   int              `json:"already_seeding"`
	Unmatched        int              `json:"unmatched"`
	Failed           int              `json:"failed"`
	ReclaimableBytes int64            `json:"reclaimable_bytes"`
	PartfileBytes    int64            `json:"partfile_bytes"`
	Results          []AdoptBatchItem `json:"results"`
}

func (w *Worker) buildMediaFileSizeIndex(ctx context.Context) (map[int64][]domain.MediaFile, error) {
	all, err := w.deps.Store.ListAllMediaFiles(ctx)
	if err != nil {
		return nil, err
	}
	bySize := make(map[int64][]domain.MediaFile, len(all))
	for _, mf := range all {
		bySize[mf.SizeBytes] = append(bySize[mf.SizeBytes], mf)
	}
	return bySize, nil
}

// RestoreSeedingTorrents reloads persisted seeding torrents from SQLite + saved .torrent metainfo
// directly into SwarmRelocatingStorage so active seeds survive daemon restarts with zero re-downloading.
func (w *Worker) RestoreSeedingTorrents(ctx context.Context) int {
	if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
		return 0
	}
	dls, err := w.deps.Store.ListDownloads(ctx)
	if err != nil {
		return 0
	}
	var toRestore []domain.Download
	for _, dl := range dls {
		if dl.Protocol == domain.ProtocolBitTorrent && dl.Status == domain.DownloadSeeding && dl.MetaInfoPath != "" && dl.InfoHash != "" {
			toRestore = append(toRestore, dl)
		}
	}
	if len(toRestore) == 0 {
		return 0
	}
	sc, err := w.ensureSwarm(ctx)
	if err != nil {
		return 0
	}
	restored := 0
	for _, dl := range toRestore {
		if sc.HasTorrent(dl.InfoHash) {
			continue
		}
		rawMeta, err := os.ReadFile(dl.MetaInfoPath)
		if err != nil {
			continue
		}
		maps, err := w.deps.Store.ListTorrentFileMaps(ctx, dl.ID)
		if err != nil || len(maps) == 0 {
			continue
		}
		// Verify all mapped backing files still exist before restoring seed.
		ok := true
		for _, m := range maps {
			if m.StorageKind == "library_relocated" && m.DiskPath != "" {
				if st, serr := os.Stat(m.DiskPath); serr != nil || st.IsDir() || st.Size() != m.TorrentByteLength {
					ok = false
					break
				}
			}
			if m.StorageKind == "boundary_partfile" && dl.PartfilePath != "" {
				if _, serr := os.Stat(dl.PartfilePath); serr != nil {
					ok = false
					break
				}
			}
		}
		if !ok {
			continue
		}
		if _, err := sc.AddPreMappedSeedingTorrent(rawMeta, dl.PartfilePath, maps); err == nil {
			restored++
		}
	}
	return restored
}

func (w *Worker) AdoptForeignTorrent(ctx context.Context, req AdoptTorrentRequest) (AdoptTorrentResult, error) {
	bySize, err := w.buildMediaFileSizeIndex(ctx)
	if err != nil {
		return AdoptTorrentResult{}, err
	}
	return w.adoptForeignTorrentWithIndex(ctx, req, bySize)
}

func (w *Worker) adoptForeignTorrentWithIndex(ctx context.Context, req AdoptTorrentRequest, bySize map[int64][]domain.MediaFile) (AdoptTorrentResult, error) {
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	verifyPieces := true
	if req.VerifyPieces != nil {
		verifyPieces = *req.VerifyPieces
	}

	var rawMeta []byte
	var err error
	if req.TorrentBase64 != "" {
		rawMeta, err = base64.StdEncoding.DecodeString(strings.TrimSpace(req.TorrentBase64))
		if err != nil {
			return AdoptTorrentResult{}, fmt.Errorf("decode torrent_base64: %w", err)
		}
	} else if req.TorrentPath != "" {
		rawMeta, err = os.ReadFile(req.TorrentPath)
		if err != nil {
			return AdoptTorrentResult{}, fmt.Errorf("read torrent_path: %w", err)
		}
	} else {
		return AdoptTorrentResult{}, errors.New("torrent_path or torrent_base64 required")
	}

	sourceDirs := append([]string(nil), req.SourceDirs...)
	if req.SourceDir != "" {
		sourceDirs = append([]string{req.SourceDir}, sourceDirs...)
	}

	plan, parsedInfo, err := bittorrent.BuildForeignAdoptionPlan(rawMeta, bittorrent.AdoptPlanOptions{
		SourceDirs:       sourceDirs,
		ExplicitMappings: req.FileMappings,
		MediaFilesBySize: bySize,
		Category:         req.Category,
	})
	if err != nil {
		return AdoptTorrentResult{}, err
	}

	res := AdoptTorrentResult{
		DryRun:      dryRun,
		TotalPieces: plan.TotalPieces,
		Plan:        plan,
	}

	if existing, ferr := w.deps.Store.FindDownloadByInfoHash(ctx, plan.InfoHash); ferr == nil {
		res.AlreadySeeding = existing.Status == domain.DownloadSeeding
		res.DownloadID = existing.ID
		res.Status = existing.Status
		if dryRun || existing.Status == domain.DownloadSeeding {
			return res, nil
		}
	}

	if dryRun {
		return res, nil
	}
	if !plan.Adoptable {
		res.Error = strings.Join(plan.UnmatchedReasons, "; ")
		return res, fmt.Errorf("%w: %s", ErrNotAdoptable, res.Error)
	}

	dlID := "dl-" + uuid.NewString()[:8]
	partfilePath := filepath.Join(w.deps.PartfileDir, plan.InfoHash+".parts")
	maps, hasPF, err := bittorrent.CompactForeignPartfile(plan, dlID, partfilePath)
	if err != nil {
		res.Error = err.Error()
		return res, err
	}
	if !hasPF {
		partfilePath = ""
	}

	cleanupPF := func() {
		if hasPF && partfilePath != "" {
			_ = os.Remove(partfilePath)
		}
	}

	if verifyPieces {
		verified, total, verr := bittorrent.VerifyMappedPieces(parsedInfo, maps, partfilePath)
		res.VerifiedPieces = verified
		res.TotalPieces = total
		if verr != nil || verified != total {
			cleanupPF()
			res.Error = fmt.Sprintf("verified %d/%d pieces: %v", verified, total, verr)
			return res, fmt.Errorf("%w: %s", ErrVerificationFailed, res.Error)
		}
	}

	metaDir := filepath.Join(w.deps.PartfileDir, "metainfo")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		cleanupPF()
		return res, err
	}
	metaPath := filepath.Join(metaDir, plan.InfoHash+".torrent")
	if err := os.WriteFile(metaPath, rawMeta, 0o644); err != nil {
		cleanupPF()
		return res, err
	}

	status := domain.DownloadSeeding
	if w.deps.AirVPN != nil && !w.deps.AirVPN.IsAllowed() {
		status = domain.DownloadPausedVPNDown
	} else {
		sc, serr := w.ensureSwarm(ctx)
		if serr != nil {
			if errors.Is(serr, airvpn.ErrVPNFailClosed) {
				status = domain.DownloadPausedVPNDown
			} else {
				cleanupPF()
				_ = os.Remove(metaPath)
				return res, serr
			}
		} else {
			if _, aerr := sc.AddPreMappedSeedingTorrent(rawMeta, partfilePath, maps); aerr != nil {
				cleanupPF()
				_ = os.Remove(metaPath)
				return res, aerr
			}
		}
	}

	dl, err := w.deps.Store.UpsertDownload(ctx, domain.Download{
		ID:                       dlID,
		MediaItemID:              plan.PrimaryMediaID,
		EpisodeID:                plan.PrimaryEpisodeID,
		Protocol:                 domain.ProtocolBitTorrent,
		ReleaseID:                "adopted-" + plan.InfoHash,
		ReleaseTitle:             plan.Name,
		InfoHash:                 plan.InfoHash,
		Status:                   status,
		ProgressPct:              100,
		BytesTotal:               plan.TotalBytes,
		BytesDone:                plan.TotalBytes,
		PartfilePath:             partfilePath,
		MetaInfoPath:             metaPath,
		ZeroDuplicationRelocated: true,
	})
	if err != nil {
		cleanupPF()
		_ = os.Remove(metaPath)
		return res, err
	}
	for _, fm := range maps {
		if err := w.deps.Store.UpsertTorrentFileMap(ctx, fm); err != nil {
			return res, err
		}
	}
	_, _ = w.deps.Store.EmitEvent(ctx, "download.adopted_seeding", "download", dl.ID, map[string]any{
		"info_hash":         plan.InfoHash,
		"name":              plan.Name,
		"reclaimable_bytes": plan.ReclaimableBytes,
		"partfile_bytes":    plan.PartfileBytes,
		"verified_pieces":   res.VerifiedPieces,
		"total_pieces":      res.TotalPieces,
		"status":            dl.Status,
	})

	res.Adopted = true
	res.DownloadID = dl.ID
	res.Status = dl.Status
	res.PartfilePath = partfilePath
	res.MetaInfoPath = metaPath
	return res, nil
}

func translatePath(rawPath string, mappings map[string]string) string {
	if rawPath == "" {
		return ""
	}
	clean := filepath.Clean(rawPath)
	for from, to := range mappings {
		fromClean := strings.TrimRight(filepath.Clean(from), "/")
		if clean == fromClean || strings.HasPrefix(clean, fromClean+"/") {
			rel := strings.TrimPrefix(clean, fromClean)
			return filepath.Join(to, rel)
		}
	}
	return clean
}

func (w *Worker) AdoptForeignTorrentsBatch(ctx context.Context, req AdoptBatchRequest) (AdoptBatchResult, error) {
	if req.BackupDir == "" {
		return AdoptBatchResult{}, errors.New("backup_dir required")
	}
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	out := AdoptBatchResult{
		DryRun:    dryRun,
		BackupDir: req.BackupDir,
		Results:   []AdoptBatchItem{},
	}

	entries, err := os.ReadDir(req.BackupDir)
	if err != nil {
		return out, fmt.Errorf("read backup_dir: %w", err)
	}
	var torrentFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".torrent") {
			torrentFiles = append(torrentFiles, e.Name())
		}
	}
	sort.Strings(torrentFiles)

	bySize, err := w.buildMediaFileSizeIndex(ctx)
	if err != nil {
		return out, err
	}

	catFilter := map[string]bool{}
	for _, c := range req.Categories {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			catFilter[c] = true
		}
	}

	applied := 0
	for _, name := range torrentFiles {
		if ctx.Err() != nil {
			break
		}
		tPath := filepath.Join(req.BackupDir, name)
		frPath := strings.TrimSuffix(tPath, filepath.Ext(tPath)) + ".fastresume"
		fr, _ := bittorrent.ParseQBitFastResume(frPath)

		if len(catFilter) > 0 && !catFilter[strings.ToLower(strings.TrimSpace(fr.Category))] {
			out.FilteredOut++
			continue
		}
		out.Scanned++

		srcDirs := make([]string, 0, len(req.SourceDirs)+1)
		if mapped := translatePath(fr.SavePath, req.PathMappings); mapped != "" {
			srcDirs = append(srcDirs, mapped)
		}
		srcDirs = append(srcDirs, req.SourceDirs...)

		effectiveDryRun := dryRun
		if !dryRun && req.Limit > 0 && applied >= req.Limit {
			effectiveDryRun = true
		}

		dr := effectiveDryRun
		res, aerr := w.adoptForeignTorrentWithIndex(ctx, AdoptTorrentRequest{
			TorrentPath:  tPath,
			SourceDirs:   srcDirs,
			Category:     fr.Category,
			DryRun:       &dr,
			VerifyPieces: req.VerifyPieces,
		}, bySize)

		item := AdoptBatchItem{
			TorrentFile:      name,
			InfoHash:         res.Plan.InfoHash,
			Name:             res.Plan.Name,
			Category:         fr.Category,
			Adoptable:        res.Plan.Adoptable,
			Adopted:          res.Adopted,
			AlreadySeeding:   res.AlreadySeeding,
			DownloadID:       res.DownloadID,
			ReclaimableBytes: res.Plan.ReclaimableBytes,
			PartfileBytes:    res.Plan.PartfileBytes,
			VerifiedPieces:   res.VerifiedPieces,
			TotalPieces:      res.TotalPieces,
			UnmatchedReasons: res.Plan.UnmatchedReasons,
		}
		if res.AlreadySeeding {
			out.AlreadySeeding++
		} else if aerr != nil && !errors.Is(aerr, ErrNotAdoptable) {
			out.Failed++
			item.Error = aerr.Error()
		} else if !res.Plan.Adoptable {
			out.Unmatched++
		} else {
			out.Adoptable++
			out.ReclaimableBytes += res.Plan.ReclaimableBytes
			out.PartfileBytes += res.Plan.PartfileBytes
			if res.Adopted {
				out.Adopted++
				applied++
			}
		}
		out.Results = append(out.Results, item)
	}
	return out, nil
}

// persistMetaInfo saves an active torrent's metainfo bytes so seeding survives restarts.
func persistMetaInfo(partfileDir, ihHex string, writeFn func(*bytes.Buffer) error) string {
	metaDir := filepath.Join(partfileDir, "metainfo")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return ""
	}
	var buf bytes.Buffer
	if err := writeFn(&buf); err != nil {
		return ""
	}
	p := filepath.Join(metaDir, strings.ToLower(ihHex)+".torrent")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		return ""
	}
	return p
}
