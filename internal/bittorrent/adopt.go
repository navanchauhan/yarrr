package bittorrent

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/release"
)

var adoptVideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".m4v": true, ".mov": true, ".ts": true,
}

type QBitFastResume struct {
	Category string
	SavePath string
	Name     string
}

// ParseQBitFastResume extracts category and save_path from a qBittorrent .fastresume file.
func ParseQBitFastResume(path string) (QBitFastResume, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return QBitFastResume{}, err
	}
	var m map[string]any
	if err := bencode.Unmarshal(raw, &m); err != nil {
		return QBitFastResume{}, err
	}
	str := func(k string) string {
		if v, ok := m[k]; ok {
			switch s := v.(type) {
			case string:
				return s
			case []byte:
				return string(s)
			}
		}
		return ""
	}
	savePath := str("qBt-savePath")
	if savePath == "" {
		savePath = str("save_path")
	}
	return QBitFastResume{
		Category: str("qBt-category"),
		SavePath: savePath,
		Name:     str("qBt-name"),
	}, nil
}

type AdoptFilePlan struct {
	Index           int    `json:"index"`
	TorrentRelPath  string `json:"torrent_rel_path"`
	ByteOffset      int64  `json:"byte_offset"`
	ByteLength      int64  `json:"byte_length"`
	Role            string `json:"role"` // library_relocated | boundary_partfile | pad | unmatched
	DiskPath        string `json:"disk_path,omitempty"`
	MediaFileID     string `json:"media_file_id,omitempty"`
	MediaItemID     string `json:"media_item_id,omitempty"`
	EpisodeID       string `json:"episode_id,omitempty"`
	UnmatchedReason string `json:"unmatched_reason,omitempty"`
}

type AdoptPlan struct {
	InfoHash         string          `json:"info_hash"`
	Name             string          `json:"name"`
	Category         string          `json:"category,omitempty"`
	TotalBytes       int64           `json:"total_bytes"`
	PieceLength      int64           `json:"piece_length"`
	TotalPieces      int             `json:"total_pieces"`
	ReclaimableBytes int64           `json:"reclaimable_bytes"`
	PartfileBytes    int64           `json:"partfile_bytes"`
	Adoptable        bool            `json:"adoptable"`
	UnmatchedReasons []string        `json:"unmatched_reasons,omitempty"`
	Files            []AdoptFilePlan `json:"files"`
	PrimaryMediaID   string          `json:"primary_media_item_id,omitempty"`
	PrimaryEpisodeID string          `json:"primary_episode_id,omitempty"`
}

type AdoptPlanOptions struct {
	SourceDirs       []string
	ExplicitMappings map[int]string
	MediaFilesBySize map[int64][]domain.MediaFile
	Category         string
}

func isPrimaryMediaFile(relPath string, length int64) bool {
	if length <= 0 {
		return false
	}
	ext := strings.ToLower(filepath.Ext(relPath))
	if !adoptVideoExts[ext] {
		return false
	}
	low := strings.ToLower(relPath)
	// Samples, trailers, and featurettes are treated as non-media extras (compacted into .partfile).
	if strings.Contains(low, "sample") || strings.Contains(low, "trailer") || strings.Contains(low, "/extras/") || strings.Contains(low, "/featurettes/") {
		return false
	}
	return true
}

func isPadFile(relPath string) bool {
	low := strings.ToLower(filepath.ToSlash(relPath))
	return strings.Contains(low, "/.pad/") || strings.HasPrefix(low, ".pad/") || strings.HasPrefix(filepath.Base(low), "_____padding_file_")
}

func tokenizeName(s string) map[string]bool {
	s = strings.ToLower(s)
	out := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 2 {
			out[cur.String()] = true
		}
		cur.Reset()
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func tokenOverlapScore(a, b string) int {
	ta := tokenizeName(a)
	tb := tokenizeName(b)
	score := 0
	for k := range ta {
		if tb[k] {
			score++
		}
	}
	return score
}

func findExactSizeFile(candidates []string, wantSize int64) string {
	for _, p := range candidates {
		if p == "" {
			continue
		}
		st, err := os.Stat(p)
		if err == nil && !st.IsDir() && st.Size() == wantSize {
			return p
		}
	}
	return ""
}

// verifySinglePieceOnCandidate hashes the first complete piece strictly contained within a single file
// to disambiguate rare exact-byte-size collisions during planning.
func verifySinglePieceOnCandidate(info *metainfo.Info, fileOff, fileLen int64, diskPath string) bool {
	pl := info.PieceLength
	if pl <= 0 || fileLen < pl {
		return true
	}
	firstFullPiece := int((fileOff + pl - 1) / pl)
	pieceStart := int64(firstFullPiece) * pl
	if pieceStart+pl > fileOff+fileLen || firstFullPiece >= info.NumPieces() {
		return true
	}
	f, err := os.Open(diskPath)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, pl)
	if _, err := f.ReadAt(buf, pieceStart-fileOff); err != nil {
		return false
	}
	sum := sha1.Sum(buf)
	want := info.Piece(firstFullPiece).V1Hash()
	if !want.Ok {
		return true
	}
	return bytes.Equal(sum[:], want.Value[:])
}

// BuildForeignAdoptionPlan inspects a foreign .torrent file and plans a zero-duplication mapping
// to existing library files + optional .partfile compaction (strictly read-only).
func BuildForeignAdoptionPlan(rawMeta []byte, opts AdoptPlanOptions) (AdoptPlan, *metainfo.Info, error) {
	mi, err := metainfo.Load(bytes.NewReader(rawMeta))
	if err != nil {
		return AdoptPlan{}, nil, fmt.Errorf("parse .torrent metainfo: %w", err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return AdoptPlan{}, nil, fmt.Errorf("unmarshal torrent info: %w", err)
	}

	files := info.UpvertedFiles()
	allNames := make([]string, 0, len(files))
	for _, f := range files {
		rel := f.DisplayPath(&info)
		if rel == "" {
			rel = info.BestName()
		}
		allNames = append(allNames, rel)
	}
	if poisoned, reason := release.CheckPoison(allNames, false, nil); poisoned {
		return AdoptPlan{}, nil, fmt.Errorf("poison torrent rejected: %s", reason)
	}

	plan := AdoptPlan{
		InfoHash:    strings.ToLower(mi.HashInfoBytes().HexString()),
		Name:        info.BestName(),
		Category:    opts.Category,
		TotalBytes:  info.TotalLength(),
		PieceLength: info.PieceLength,
		TotalPieces: info.NumPieces(),
		Adoptable:   true,
	}

	var matchedLibraryDirs []string
	var off int64
	matchedVideoCount := 0

	for i, f := range files {
		rel := f.DisplayPath(&info)
		if rel == "" {
			rel = info.BestName()
		}
		fp := AdoptFilePlan{
			Index:          i,
			TorrentRelPath: rel,
			ByteOffset:     off,
			ByteLength:     f.Length,
		}
		off += f.Length

		if f.Length == 0 || isPadFile(rel) {
			fp.Role = "pad"
			plan.Files = append(plan.Files, fp)
			continue
		}

		// 1. Explicit caller mapping takes precedence.
		if expPath, ok := opts.ExplicitMappings[i]; ok && expPath != "" {
			if found := findExactSizeFile([]string{expPath}, f.Length); found != "" {
				fp.Role = string(SpanLibraryRelocated)
				fp.DiskPath = found
				matchedLibraryDirs = append(matchedLibraryDirs, filepath.Dir(found))
				plan.ReclaimableBytes += f.Length
				matchedVideoCount++
			} else {
				fp.Role = "unmatched"
				fp.UnmatchedReason = fmt.Sprintf("explicit mapping %s missing or size mismatch (want %d)", expPath, f.Length)
				plan.Adoptable = false
				plan.UnmatchedReasons = append(plan.UnmatchedReasons, fp.UnmatchedReason)
			}
			plan.Files = append(plan.Files, fp)
			continue
		}

		// 2. Primary video files -> match against indexed library media_files by exact byte size.
		if isPrimaryMediaFile(rel, f.Length) {
			cands := opts.MediaFilesBySize[f.Length]
			var best *domain.MediaFile
			bestScore := -1
			for idx := range cands {
				c := cands[idx]
				st, serr := os.Stat(c.AbsolutePath)
				if serr != nil || st.IsDir() || st.Size() != f.Length {
					continue
				}
				if len(cands) > 1 && !verifySinglePieceOnCandidate(&info, fp.ByteOffset, fp.ByteLength, c.AbsolutePath) {
					continue
				}
				sc := tokenOverlapScore(plan.Name+" "+rel, c.AbsolutePath)
				if sc > bestScore {
					bestScore = sc
					cp := c
					best = &cp
				}
			}
			if best != nil {
				fp.Role = string(SpanLibraryRelocated)
				fp.DiskPath = best.AbsolutePath
				fp.MediaFileID = best.ID
				fp.MediaItemID = best.MediaItemID
				fp.EpisodeID = best.EpisodeID
				if plan.PrimaryMediaID == "" {
					plan.PrimaryMediaID = best.MediaItemID
					plan.PrimaryEpisodeID = best.EpisodeID
				}
				matchedLibraryDirs = append(matchedLibraryDirs, filepath.Dir(best.AbsolutePath))
				plan.ReclaimableBytes += f.Length
				matchedVideoCount++
			} else {
				fp.Role = "unmatched"
				fp.UnmatchedReason = fmt.Sprintf("no library media file matches %s (%d bytes)", rel, f.Length)
				plan.Adoptable = false
				plan.UnmatchedReasons = append(plan.UnmatchedReasons, fp.UnmatchedReason)
			}
			plan.Files = append(plan.Files, fp)
			continue
		}

		// 3. Non-media / companion / sample files -> locate in source_dirs (or matched library dir) for .partfile compaction.
		var searchPaths []string
		for _, sd := range opts.SourceDirs {
			if sd == "" {
				continue
			}
			if info.IsDir() {
				searchPaths = append(searchPaths,
					filepath.Join(sd, info.BestName(), filepath.FromSlash(rel)),
					filepath.Join(sd, filepath.FromSlash(rel)),
				)
			} else {
				searchPaths = append(searchPaths,
					filepath.Join(sd, filepath.FromSlash(rel)),
					filepath.Join(sd, filepath.Base(rel)),
				)
			}
		}
		for _, ld := range matchedLibraryDirs {
			searchPaths = append(searchPaths, filepath.Join(ld, filepath.Base(rel)))
		}
		if src := findExactSizeFile(searchPaths, f.Length); src != "" {
			fp.Role = string(SpanBoundaryPartfile)
			fp.DiskPath = src
			plan.PartfileBytes += f.Length
		} else {
			fp.Role = "unmatched"
			fp.UnmatchedReason = fmt.Sprintf("non-media source file missing for %s (%d bytes)", rel, f.Length)
			plan.Adoptable = false
			plan.UnmatchedReasons = append(plan.UnmatchedReasons, fp.UnmatchedReason)
		}
		plan.Files = append(plan.Files, fp)
	}

	if matchedVideoCount == 0 {
		plan.Adoptable = false
		plan.UnmatchedReasons = append(plan.UnmatchedReasons, "torrent has zero matched library video files")
	}
	return plan, &info, nil
}

// CompactForeignPartfile builds the final TorrentFileMaps and atomically writes non-media files into partfilePath.
// Strictly read-only on both library files and foreign source files (never deletes or modifies sources).
func CompactForeignPartfile(plan AdoptPlan, downloadID, partfilePath string) ([]domain.TorrentFileMap, bool, error) {
	hasPartfile := false
	for _, f := range plan.Files {
		if f.Role == string(SpanBoundaryPartfile) && f.ByteLength > 0 {
			hasPartfile = true
			break
		}
	}

	var (
		pfTmp *os.File
		pfOff int64
	)
	if hasPartfile {
		if err := os.MkdirAll(filepath.Dir(partfilePath), 0o755); err != nil {
			return nil, false, err
		}
		var err error
		pfTmp, err = os.Create(partfilePath + ".tmp")
		if err != nil {
			return nil, false, err
		}
	}

	cleanupTmp := func() {
		if pfTmp != nil {
			_ = pfTmp.Close()
			_ = os.Remove(partfilePath + ".tmp")
		}
	}

	maps := make([]domain.TorrentFileMap, len(plan.Files))
	for i, f := range plan.Files {
		switch f.Role {
		case string(SpanLibraryRelocated):
			maps[i] = domain.TorrentFileMap{
				DownloadID:        downloadID,
				TorrentFileIndex:  f.Index,
				TorrentRelPath:    f.TorrentRelPath,
				TorrentByteOffset: f.ByteOffset,
				TorrentByteLength: f.ByteLength,
				StorageKind:       string(SpanLibraryRelocated),
				DiskPath:          f.DiskPath,
				MediaFileID:       f.MediaFileID,
			}
		case string(SpanBoundaryPartfile):
			src, err := os.Open(f.DiskPath)
			if err != nil {
				cleanupTmp()
				return nil, false, fmt.Errorf("open foreign companion %s: %w", f.DiskPath, err)
			}
			n, cerr := io.Copy(pfTmp, src)
			_ = src.Close()
			if cerr != nil || n != f.ByteLength {
				cleanupTmp()
				return nil, false, fmt.Errorf("compact %s into partfile (wrote %d/%d): %v", f.TorrentRelPath, n, f.ByteLength, cerr)
			}
			maps[i] = domain.TorrentFileMap{
				DownloadID:        downloadID,
				TorrentFileIndex:  f.Index,
				TorrentRelPath:    f.TorrentRelPath,
				TorrentByteOffset: f.ByteOffset,
				TorrentByteLength: f.ByteLength,
				StorageKind:       string(SpanBoundaryPartfile),
				DiskPath:          partfilePath,
				PartfileOffset:    pfOff,
			}
			pfOff += n
		default:
			maps[i] = domain.TorrentFileMap{
				DownloadID:        downloadID,
				TorrentFileIndex:  f.Index,
				TorrentRelPath:    f.TorrentRelPath,
				TorrentByteOffset: f.ByteOffset,
				TorrentByteLength: f.ByteLength,
				StorageKind:       "skipped",
			}
		}
	}

	if pfTmp != nil {
		if err := pfTmp.Sync(); err != nil {
			cleanupTmp()
			return nil, false, err
		}
		if err := pfTmp.Close(); err != nil {
			_ = os.Remove(partfilePath + ".tmp")
			return nil, false, err
		}
		if err := os.Rename(partfilePath+".tmp", partfilePath); err != nil {
			_ = os.Remove(partfilePath + ".tmp")
			return nil, false, err
		}
	}

	return maps, hasPartfile, nil
}

// VerifyMappedPieces performs a full cryptographic SHA-1 check of EVERY piece in info against
// the mapped library files and compacted partfile before permitting seeding.
func VerifyMappedPieces(info *metainfo.Info, maps []domain.TorrentFileMap, partfilePath string) (int, int, error) {
	totalPieces := info.NumPieces()
	totalLen := info.TotalLength()
	if totalPieces == 0 || totalLen == 0 {
		return 0, 0, errors.New("empty torrent info")
	}

	openHandles := make(map[string]*os.File)
	defer func() {
		for _, f := range openHandles {
			_ = f.Close()
		}
	}()
	getHandle := func(path string) (*os.File, error) {
		if f, ok := openHandles[path]; ok {
			return f, nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		openHandles[path] = f
		return f, nil
	}

	readGlobal := func(buf []byte, globalStart int64) error {
		readTotal := 0
		for readTotal < len(buf) {
			cursor := globalStart + int64(readTotal)
			matched := false
			for _, m := range maps {
				spEnd := m.TorrentByteOffset + m.TorrentByteLength
				if m.TorrentByteOffset <= cursor && cursor < spEnd {
					take := len(buf) - readTotal
					if int64(take) > spEnd-cursor {
						take = int(spEnd - cursor)
					}
					if m.StorageKind == "skipped" {
						// Zero-fill BEP-47 pad files.
						for k := 0; k < take; k++ {
							buf[readTotal+k] = 0
						}
						readTotal += take
						matched = true
						break
					}
					diskPath := m.DiskPath
					fileOff := cursor - m.TorrentByteOffset
					if m.StorageKind == string(SpanBoundaryPartfile) {
						diskPath = partfilePath
						fileOff = m.PartfileOffset + (cursor - m.TorrentByteOffset)
					}
					f, err := getHandle(diskPath)
					if err != nil {
						return err
					}
					n, rerr := f.ReadAt(buf[readTotal:readTotal+take], fileOff)
					readTotal += n
					if rerr != nil && !errors.Is(rerr, io.EOF) {
						return rerr
					}
					if n < take {
						return io.ErrUnexpectedEOF
					}
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("unmapped torrent byte offset %d", cursor)
			}
		}
		return nil
	}

	buf := make([]byte, info.PieceLength)
	verified := 0
	for p := 0; p < totalPieces; p++ {
		piece := info.Piece(p)
		plen := piece.Length()
		slice := buf[:plen]
		if err := readGlobal(slice, piece.Offset()); err != nil {
			return verified, totalPieces, fmt.Errorf("read piece %d: %w", p, err)
		}
		got := sha1.Sum(slice)
		want := piece.V1Hash()
		if !want.Ok {
			return verified, totalPieces, fmt.Errorf("piece %d/%d missing v1 SHA-1 hash", p, totalPieces)
		}
		if !bytes.Equal(got[:], want.Value[:]) {
			return verified, totalPieces, fmt.Errorf("piece %d/%d SHA-1 mismatch (library file bytes differ from torrent)", p, totalPieces)
		}
		verified++
	}
	return verified, totalPieces, nil
}
