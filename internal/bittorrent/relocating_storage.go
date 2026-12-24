package bittorrent

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/release"
)

type SpanKind string

const (
	SpanStaging          SpanKind = "staging"
	SpanLibraryRelocated SpanKind = "library_relocated"
	SpanBoundaryPartfile SpanKind = "boundary_partfile"
)

type mappedSpan struct {
	Spec           TorrentFileSpec
	Kind           SpanKind
	DiskPath       string
	PartfileOffset int64
}

// RelocatingStorage implements Yarrr's zero-duplication good-citizen move-and-seed engine:
// downloads initially land in staging; on completion, media files move directly to their
// final Jellyfin library paths (zero video duplication) while non-media files needed to keep
// piece SHA-1 boundaries valid are compacted into a small .partfile and removed from staging.
type RelocatingStorage struct {
	mu           sync.RWMutex
	meta         MetaInfo
	stagingDir   string
	partfilePath string
	spans        []mappedSpan
}

func NewRelocatingStorage(meta MetaInfo, stagingDir string) (*RelocatingStorage, error) {
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, err
	}
	spans := make([]mappedSpan, len(meta.Files))
	for i, f := range meta.Files {
		spans[i] = mappedSpan{
			Spec:     f,
			Kind:     SpanStaging,
			DiskPath: filepath.Join(stagingDir, filepath.FromSlash(f.Path)),
		}
	}
	return &RelocatingStorage{
		meta:       meta,
		stagingDir: stagingDir,
		spans:      spans,
	}, nil
}

func (s *RelocatingStorage) Meta() MetaInfo {
	return s.meta
}

func (s *RelocatingStorage) pieceBounds(pieceIdx int) (int64, int64, error) {
	if pieceIdx < 0 || pieceIdx >= len(s.meta.Pieces) {
		return 0, 0, fmt.Errorf("piece index %d out of range", pieceIdx)
	}
	start := int64(pieceIdx) * s.meta.PieceLength
	end := start + s.meta.PieceLength
	if end > s.meta.TotalLength {
		end = s.meta.TotalLength
	}
	return start, end, nil
}

// WritePiece writes a verified piece across its underlying staging file spans.
func (s *RelocatingStorage) WritePiece(pieceIdx int, data []byte) error {
	start, end, err := s.pieceBounds(pieceIdx)
	if err != nil {
		return err
	}
	if int64(len(data)) != end-start {
		return fmt.Errorf("piece %d length mismatch: got %d want %d", pieceIdx, len(data), end-start)
	}
	if sha1.Sum(data) != s.meta.Pieces[pieceIdx] {
		return fmt.Errorf("piece %d SHA-1 hash verification failed", pieceIdx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cursor := start
	for cursor < end {
		for _, sp := range s.spans {
			spEnd := sp.Spec.Offset + sp.Spec.Length
			if sp.Spec.Offset <= cursor && cursor < spEnd {
				take := end - cursor
				if spEnd-cursor < take {
					take = spEnd - cursor
				}
				if err := os.MkdirAll(filepath.Dir(sp.DiskPath), 0o755); err != nil {
					return err
				}
				f, err := os.OpenFile(sp.DiskPath, os.O_CREATE|os.O_RDWR, 0o644)
				if err != nil {
					return err
				}
				relOff := cursor - sp.Spec.Offset
				_, werr := f.WriteAt(data[cursor-start:cursor-start+take], relOff)
				cerr := f.Close()
				if werr != nil {
					return werr
				}
				if cerr != nil {
					return cerr
				}
				cursor += take
				break
			}
		}
	}
	return nil
}

// ReadPiece reads a complete piece seamlessly from whichever backing store currently holds each span
// (staging, relocated Jellyfin library files, or compact .partfile).
func (s *RelocatingStorage) ReadPiece(pieceIdx int) ([]byte, error) {
	start, end, err := s.pieceBounds(pieceIdx)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, end-start)

	s.mu.RLock()
	defer s.mu.RUnlock()

	cursor := start
	for cursor < end {
		matched := false
		for _, sp := range s.spans {
			spEnd := sp.Spec.Offset + sp.Spec.Length
			if sp.Spec.Offset <= cursor && cursor < spEnd {
				take := end - cursor
				if spEnd-cursor < take {
					take = spEnd - cursor
				}
				relOff := cursor - sp.Spec.Offset
				diskPath := sp.DiskPath
				readOff := relOff
				if sp.Kind == SpanBoundaryPartfile {
					diskPath = s.partfilePath
					readOff = sp.PartfileOffset + relOff
				}
				f, err := os.Open(diskPath)
				if err != nil {
					return nil, fmt.Errorf("read piece %d span %s (%s): %w", pieceIdx, sp.Spec.Path, sp.Kind, err)
				}
				_, rerr := f.ReadAt(buf[cursor-start:cursor-start+take], readOff)
				_ = f.Close()
				if rerr != nil {
					return nil, rerr
				}
				cursor += take
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("no mapped span covering offset %d", cursor)
		}
	}
	return buf, nil
}

// VerifyAllPieces checks 100% of torrent piece SHA-1 hashes against the active storage mapping.
func (s *RelocatingStorage) VerifyAllPieces() error {
	for i := range s.meta.Pieces {
		data, err := s.ReadPiece(i)
		if err != nil {
			return err
		}
		if sha1.Sum(data) != s.meta.Pieces[i] {
			return fmt.Errorf("piece %d failed SHA-1 verification after relocation", i)
		}
	}
	return nil
}

// RelocateMediaAndKeepSeeding moves target media files directly into their final Jellyfin library paths
// with ZERO video duplication, compacts skipped non-media files into partfilePath to preserve piece
// hashes, cleans up staging, and returns DB-ready TorrentFileMap records.
func (s *RelocatingStorage) RelocateMediaAndKeepSeeding(downloadID string, mediaTargets map[int]string, partfilePath string) ([]domain.TorrentFileMap, error) {
	// Pre-flight poison check across all torrent files before touching the library.
	allNames := make([]string, len(s.meta.Files))
	for i, f := range s.meta.Files {
		allNames[i] = f.Path
	}
	if poisoned, reason := release.CheckPoison(allNames, false, nil); poisoned {
		return nil, fmt.Errorf("poison torrent rejected during relocation: %s", reason)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// 1. Compact all non-media files into the boundary .partfile first (atomic temp write).
	hasSkipped := false
	for idx := range s.spans {
		if _, isMedia := mediaTargets[idx]; !isMedia {
			hasSkipped = true
			break
		}
	}
	var pfTmp *os.File
	var pfOffset int64
	if hasSkipped {
		if err := os.MkdirAll(filepath.Dir(partfilePath), 0o755); err != nil {
			return nil, err
		}
		var err error
		pfTmp, err = os.Create(partfilePath + ".tmp")
		if err != nil {
			return nil, err
		}
	}

	newSpans := make([]mappedSpan, len(s.spans))
	copy(newSpans, s.spans)
	var stagingToRemove []string

	for idx, sp := range s.spans {
		if _, isMedia := mediaTargets[idx]; !isMedia {
			src, err := os.Open(sp.DiskPath)
			if err != nil {
				if pfTmp != nil {
					_ = pfTmp.Close()
					_ = os.Remove(partfilePath + ".tmp")
				}
				return nil, fmt.Errorf("open skipped torrent file %s: %w", sp.DiskPath, err)
			}
			n, copyErr := io.Copy(pfTmp, src)
			_ = src.Close()
			if copyErr != nil || n != sp.Spec.Length {
				_ = pfTmp.Close()
				_ = os.Remove(partfilePath + ".tmp")
				return nil, fmt.Errorf("compact partfile for %s: %v", sp.Spec.Path, copyErr)
			}
			newSpans[idx].Kind = SpanBoundaryPartfile
			newSpans[idx].DiskPath = partfilePath
			newSpans[idx].PartfileOffset = pfOffset
			pfOffset += n
			stagingToRemove = append(stagingToRemove, sp.DiskPath)
		}
	}
	if pfTmp != nil {
		if err := pfTmp.Sync(); err != nil {
			_ = pfTmp.Close()
			return nil, err
		}
		if err := pfTmp.Close(); err != nil {
			return nil, err
		}
		if err := os.Rename(partfilePath+".tmp", partfilePath); err != nil {
			return nil, err
		}
		s.partfilePath = partfilePath
	}

	// 2. Relocate every target media file to its final Jellyfin path (same-device atomic rename;
	// cross-device copy + SHA-256 verify + unlink staging -> ZERO duplicate video at rest).
	for idx, destPath := range mediaTargets {
		if idx < 0 || idx >= len(s.spans) {
			return nil, fmt.Errorf("invalid media file index %d", idx)
		}
		srcPath := s.spans[idx].DiskPath
		if err := MoveZeroDuplication(srcPath, destPath); err != nil {
			return nil, fmt.Errorf("relocate media file %s -> %s: %w", srcPath, destPath, err)
		}
		newSpans[idx].Kind = SpanLibraryRelocated
		newSpans[idx].DiskPath = destPath
	}

	// 3. Commit new mapping in memory & delete skipped staging files (video files already moved!).
	s.spans = newSpans
	for _, p := range stagingToRemove {
		_ = os.Remove(p)
	}

	maps := make([]domain.TorrentFileMap, len(s.spans))
	for i, sp := range s.spans {
		maps[i] = domain.TorrentFileMap{
			DownloadID:        downloadID,
			TorrentFileIndex:  sp.Spec.Index,
			TorrentRelPath:    sp.Spec.Path,
			TorrentByteOffset: sp.Spec.Offset,
			TorrentByteLength: sp.Spec.Length,
			StorageKind:       string(sp.Kind),
			DiskPath:          sp.DiskPath,
		}
	}
	return maps, nil
}

// MoveZeroDuplication performs atomic os.Rename on the same filesystem, or verified
// copy -> SHA-256 verify -> atomic rename -> unlink source on cross-device mounts.
func MoveZeroDuplication(srcPath, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	if err := os.Rename(srcPath, dstPath); err == nil {
		return nil
	}
	// Cross-device fallback: copy to temp in destination dir, verify SHA-256, rename, then remove source.
	srcHash, err := FileSHA256(srcPath)
	if err != nil {
		return err
	}
	tmpDst := dstPath + ".yarrr.tmp"
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	out, err := os.Create(tmpDst)
	if err != nil {
		_ = in.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	_ = in.Close()
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmpDst)
		return errors.Join(copyErr, syncErr, closeErr)
	}
	dstHash, err := FileSHA256(tmpDst)
	if err != nil || dstHash != srcHash {
		_ = os.Remove(tmpDst)
		return fmt.Errorf("cross-device relocation verification failed: src=%s dst=%s err=%v", srcHash, dstHash, err)
	}
	if err := os.Rename(tmpDst, dstPath); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	return os.Remove(srcPath)
}

func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
