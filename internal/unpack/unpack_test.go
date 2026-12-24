package unpack_test

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/navanchauhan/yarrr/internal/unpack"
)

func writeTestZIP(t *testing.T, entries map[string][]byte, encryptFirst bool) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	first := true
	for name, data := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Store}
		if encryptFirst && first {
			hdr.Flags |= 0x1
		}
		first = false
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	_ = zw.Close()
	_ = f.Close()
	return p
}

func TestSafeExtractZIPRejectsTraversalPoisonAndPassword(t *testing.T) {
	// Valid extraction
	okZip := writeTestZIP(t, map[string][]byte{"Dune.Part.Two.2024.1080p.mkv": []byte("video-bytes")}, false)
	files, err := unpack.SafeExtractZIP(okZip, t.TempDir(), 1024*1024)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected valid extraction, got files=%v err=%v", files, err)
	}

	// Zip-slip traversal (POSIX & Windows backslash)
	slipZip := writeTestZIP(t, map[string][]byte{"../../../etc/evil.mkv": []byte("evil")}, false)
	if _, err := unpack.SafeExtractZIP(slipZip, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal, got %v", err)
	}
	winSlipZip := writeTestZIP(t, map[string][]byte{`..\..\outside_win.mkv`: []byte("evil")}, false)
	if _, err := unpack.SafeExtractZIP(winSlipZip, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPathTraversal) {
		t.Fatalf("ADV-01 expected ErrPathTraversal for backslash entry, got %v", err)
	}

	// Poison fake double-extension executable
	poisonZip := writeTestZIP(t, map[string][]byte{"Movie.2024.mkv.exe": []byte("MZ")}, false)
	if _, err := unpack.SafeExtractZIP(poisonZip, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPoisonFile) {
		t.Fatalf("expected ErrPoisonFile, got %v", err)
	}

	// Password-protected zip
	pwZip := writeTestZIP(t, map[string][]byte{"Movie.mkv": []byte("secret")}, true)
	if _, err := unpack.SafeExtractZIP(pwZip, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPasswordProtected) {
		t.Fatalf("expected ErrPasswordProtected, got %v", err)
	}
}
