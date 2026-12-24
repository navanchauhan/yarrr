package unpack

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/navanchauhan/yarrr/internal/release"
)

var (
	ErrPathTraversal     = errors.New("archive entry escapes destination root")
	ErrPasswordProtected = errors.New("password_protected archive rejected")
	ErrPoisonFile        = errors.New("poison_file rejected")
	ErrSizeLimitExceeded = errors.New("archive extraction size limit exceeded")
)

const DefaultMaxExtractBytes = 64 * 1024 * 1024 * 1024 // 64 GiB

// SafeExtractZIP extracts a ZIP archive strictly within destDir, rejecting:
//   - Zip-slip / path traversal (../ or absolute paths)
//   - Symlinks
//   - Password-protected entries
//   - Poison files (executables, fake double extensions)
func SafeExtractZIP(zipPath, destDir string, maxBytes int64) ([]string, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxExtractBytes
	}
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDest, 0o755); err != nil {
		return nil, err
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()

	// Pre-flight inspection BEFORE writing a single byte to disk.
	var names []string
	for _, f := range zr.File {
		if f.Flags&0x1 != 0 {
			return nil, fmt.Errorf("%w: %s", ErrPasswordProtected, f.Name)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: symlink %s", ErrPathTraversal, f.Name)
		}
		if _, err := SafeJoin(absDest, f.Name); err != nil {
			return nil, err
		}
		names = append(names, f.Name)
	}
	if poisoned, reason := release.CheckPoison(names, false, nil); poisoned {
		return nil, fmt.Errorf("%w (%s)", ErrPoisonFile, reason)
	}

	var extracted []string
	var totalWritten int64

	for _, f := range zr.File {
		target, err := SafeJoin(absDest, f.Name)
		if err != nil {
			return nil, err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		tmp := target + ".tmp"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = rc.Close()
			return nil, err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, maxBytes-totalWritten+1))
		_ = rc.Close()
		closeErr := out.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return nil, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return nil, closeErr
		}
		totalWritten += n
		if totalWritten > maxBytes {
			_ = os.Remove(tmp)
			return nil, ErrSizeLimitExceeded
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
			return nil, err
		}
		extracted = append(extracted, target)
	}
	return extracted, nil
}

// InspectRARHeader detects RAR4/RAR5 encrypted (password-protected) archives without external binaries.
func InspectRARHeader(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := make([]byte, 64)
	n, _ := f.Read(buf)
	buf = buf[:n]
	// RAR5 magic: Rar!\x1a\x07\x01\x00 ; RAR4 magic: Rar!\x1a\x07\x00
	if bytes.HasPrefix(buf, []byte("Rar!\x1a\x07\x01\x00")) {
		// In RAR5, header type 4 after magic denotes encryption header.
		if len(buf) > 14 && bytes.Contains(buf[8:], []byte{0x04}) {
			return true, nil
		}
		return false, nil
	}
	if bytes.HasPrefix(buf, []byte("Rar!\x1a\x07\x00")) {
		// RAR4 main header flags at offset 10..11, bit 0x0080 = encrypted headers.
		if len(buf) >= 12 && (buf[10]&0x80) != 0 {
			return true, nil
		}
		return false, nil
	}
	return false, nil
}

// SafeJoin resolves rel inside absRoot and fails if the result escapes absRoot.
// Rejects absolute paths, POSIX ../ traversal, and Windows backslash traversal on all OSes.
func SafeJoin(absRoot, rel string) (string, error) {
	if strings.Contains(rel, "\\") {
		return "", fmt.Errorf("%w: backslash path %q", ErrPathTraversal, rel)
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrPathTraversal, rel)
	}
	cleaned := filepath.Clean(filepath.Join(absRoot, rel))
	rootWithSep := absRoot
	if !strings.HasSuffix(rootWithSep, string(os.PathSeparator)) {
		rootWithSep += string(os.PathSeparator)
	}
	if cleaned != absRoot && !strings.HasPrefix(cleaned, rootWithSep) {
		return "", fmt.Errorf("%w: %q", ErrPathTraversal, rel)
	}
	return cleaned, nil
}
