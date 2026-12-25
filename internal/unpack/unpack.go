package unpack

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/nwaples/rardecode/v2"

	"github.com/navanchauhan/yarrr/internal/release"
)

var (
	ErrPathTraversal     = errors.New("archive entry escapes destination root")
	ErrPasswordProtected = errors.New("password_protected archive rejected")
	ErrPoisonFile        = errors.New("poison_file rejected")
	ErrSizeLimitExceeded = errors.New("archive extraction size limit exceeded")
)

const DefaultMaxExtractBytes = 64 * 1024 * 1024 * 1024 // 64 GiB

var rePartRAR = regexp.MustCompile(`(?i)\.part(\d+)\.rar$`)

// IsFirstRARVolume returns true for standalone .rar files and .part01.rar / .part1.rar first volumes,
// and false for secondary volumes (.part02.rar, .r00, etc.) that rardecode opens automatically.
func IsFirstRARVolume(path string) bool {
	low := strings.ToLower(filepath.Base(path))
	if !strings.HasSuffix(low, ".rar") {
		return false
	}
	if m := rePartRAR.FindStringSubmatch(low); len(m) == 2 {
		n, err := strconv.Atoi(m[1])
		return err == nil && n == 1
	}
	return true
}

// IsSecondaryRARVolume returns true for .part02.rar+ or legacy .r00/.r01/... volume segments.
func IsSecondaryRARVolume(path string) bool {
	low := strings.ToLower(filepath.Base(path))
	if m := rePartRAR.FindStringSubmatch(low); len(m) == 2 {
		n, err := strconv.Atoi(m[1])
		return err == nil && n > 1
	}
	if len(low) >= 4 && low[len(low)-4] == '.' && (low[len(low)-3] == 'r' || low[len(low)-3] == 's') {
		d1, d2 := low[len(low)-2], low[len(low)-1]
		if d1 >= '0' && d1 <= '9' && d2 >= '0' && d2 <= '9' {
			return true
		}
	}
	return false
}

func isRAREncryptedErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, rardecode.ErrBadPassword) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "password") || strings.Contains(low, "encrypt")
}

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

// normalizeRARVolumeNames fixes inconsistent poster zero-padding such as part01.rar..part09.rar
// followed by part010.rar..part014.rar so rardecode/v2 finds every volume seamlessly.
func normalizeRARVolumeNames(firstRarPath string) {
	base := filepath.Base(firstRarPath)
	m := rePartRAR.FindStringSubmatchIndex(base)
	if len(m) != 4 {
		return
	}
	prefix := base[:m[0]]
	firstDigits := base[m[2]:m[3]]
	width := len(firstDigits)
	dir := filepath.Dir(firstRarPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		sm := rePartRAR.FindStringSubmatchIndex(name)
		if len(sm) != 4 || !strings.EqualFold(name[:sm[0]], prefix) {
			continue
		}
		digits := name[sm[2]:sm[3]]
		n, err := strconv.Atoi(digits)
		if err != nil || n <= 1 {
			continue
		}
		wantDigits := fmt.Sprintf("%0*d", width, n)
		if digits != wantDigits {
			oldP := filepath.Join(dir, name)
			newP := filepath.Join(dir, name[:sm[2]]+wantDigits+name[sm[3]:])
			if _, statErr := os.Stat(newP); os.IsNotExist(statErr) {
				_ = os.Rename(oldP, newP)
			}
		}
	}
}

// SafeExtractRAR extracts single- or multi-volume RAR4/RAR5 archives strictly within destDir using pure Go.
// Rejects encrypted headers/files, symlinks, path traversal, poison files, and size limit abuse.
func SafeExtractRAR(rarPath, destDir string, maxBytes int64) ([]string, error) {
	normalizeRARVolumeNames(rarPath)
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

	// Pass 1: pre-flight header inspection before writing any file to disk.
	pre, err := rardecode.OpenReader(rarPath)
	if err != nil {
		if isRAREncryptedErr(err) {
			return nil, fmt.Errorf("%w: %v", ErrPasswordProtected, err)
		}
		return nil, fmt.Errorf("open rar: %w", err)
	}
	var names []string
	for {
		hdr, err := pre.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = pre.Close()
			if isRAREncryptedErr(err) {
				return nil, fmt.Errorf("%w: %v", ErrPasswordProtected, err)
			}
			return nil, fmt.Errorf("inspect rar: %w", err)
		}
		if hdr.Encrypted || hdr.HeaderEncrypted {
			_ = pre.Close()
			return nil, fmt.Errorf("%w: %s", ErrPasswordProtected, hdr.Name)
		}
		if hdr.LinkType != 0 || hdr.Mode()&os.ModeSymlink != 0 {
			_ = pre.Close()
			return nil, fmt.Errorf("%w: symlink %s", ErrPathTraversal, hdr.Name)
		}
		if _, err := SafeJoin(absDest, hdr.Name); err != nil {
			_ = pre.Close()
			return nil, err
		}
		names = append(names, hdr.Name)
	}
	_ = pre.Close()
	if poisoned, reason := release.CheckPoison(names, false, nil); poisoned {
		return nil, fmt.Errorf("%w (%s)", ErrPoisonFile, reason)
	}

	// Pass 2: safe extraction into absDest.
	rc, err := rardecode.OpenReader(rarPath)
	if err != nil {
		if isRAREncryptedErr(err) {
			return nil, fmt.Errorf("%w: %v", ErrPasswordProtected, err)
		}
		return nil, fmt.Errorf("open rar extract: %w", err)
	}
	defer rc.Close()

	var extracted []string
	var totalWritten int64
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isRAREncryptedErr(err) {
				return nil, fmt.Errorf("%w: %v", ErrPasswordProtected, err)
			}
			return nil, fmt.Errorf("read rar entry: %w", err)
		}
		if hdr.Encrypted || hdr.HeaderEncrypted {
			return nil, fmt.Errorf("%w: %s", ErrPasswordProtected, hdr.Name)
		}
		target, err := SafeJoin(absDest, hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.IsDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		tmp := target + ".tmp"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, maxBytes-totalWritten+1))
		closeErr := out.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			if isRAREncryptedErr(copyErr) {
				return nil, fmt.Errorf("%w: %v", ErrPasswordProtected, copyErr)
			}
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

// InspectRARHeader accurately detects encrypted (password-protected) RAR4/RAR5 archives using rardecode.
func InspectRARHeader(path string) (bool, error) {
	rc, err := rardecode.OpenReader(path)
	if err != nil {
		if isRAREncryptedErr(err) {
			return true, nil
		}
		return false, err
	}
	defer rc.Close()
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			if isRAREncryptedErr(err) {
				return true, nil
			}
			return false, err
		}
		if hdr.Encrypted || hdr.HeaderEncrypted {
			return true, nil
		}
	}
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
