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

func TestSafeExtractRAR5CleanEncryptedTraversalAndPoison(t *testing.T) {
	// 1. Clean unencrypted RAR5 (even if header bytes happen to contain 0x04 — regression for old false positive!)
	payload := []byte("real-juno-1080p-bluray-mkv-stream-bytes")
	cleanRAR := filepath.Join(t.TempDir(), "Juno.2007.1080p.BluRay.rar")
	if err := os.WriteFile(cleanRAR, unpack.BuildStoreRAR5(map[string][]byte{
		"Juno.2007.1080p.BluRay.mkv": payload,
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	if enc, err := unpack.InspectRARHeader(cleanRAR); err != nil || enc {
		t.Fatalf("clean RAR5 falsely flagged encrypted=%v err=%v", enc, err)
	}
	outDir := t.TempDir()
	files, err := unpack.SafeExtractRAR(cleanRAR, outDir, 1024*1024)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected clean RAR5 extraction, got files=%v err=%v", files, err)
	}
	gotBytes, err := os.ReadFile(files[0])
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("extracted RAR5 payload mismatch: got=%q err=%v", string(gotBytes), err)
	}

	// 2. Genuinely encrypted RAR5 header -> rejected as ErrPasswordProtected
	encRAR := filepath.Join(t.TempDir(), "encrypted.rar")
	if err := os.WriteFile(encRAR, unpack.BuildEncryptedRAR5(), 0o644); err != nil {
		t.Fatal(err)
	}
	if enc, err := unpack.InspectRARHeader(encRAR); err != nil || !enc {
		t.Fatalf("encrypted RAR5 not detected: enc=%v err=%v", enc, err)
	}
	if _, err := unpack.SafeExtractRAR(encRAR, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPasswordProtected) {
		t.Fatalf("expected ErrPasswordProtected for encrypted RAR5, got %v", err)
	}

	// 3. Path traversal in RAR5 -> rejected as ErrPathTraversal
	slipRAR := filepath.Join(t.TempDir(), "slip.rar")
	if err := os.WriteFile(slipRAR, unpack.BuildStoreRAR5(map[string][]byte{
		"../../etc/evil.mkv": []byte("evil"),
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := unpack.SafeExtractRAR(slipRAR, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for RAR5 traversal, got %v", err)
	}

	// 4. Poison file in RAR5 -> rejected as ErrPoisonFile
	poisonRAR := filepath.Join(t.TempDir(), "poison.rar")
	if err := os.WriteFile(poisonRAR, unpack.BuildStoreRAR5(map[string][]byte{
		"Juno.2007.mkv.exe": []byte("MZ"),
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := unpack.SafeExtractRAR(poisonRAR, t.TempDir(), 1024*1024); !errors.Is(err, unpack.ErrPoisonFile) {
		t.Fatalf("expected ErrPoisonFile for RAR5 poison, got %v", err)
	}

	// 5. Multi-volume helper detection
	if !unpack.IsFirstRARVolume("movie.rar") || !unpack.IsFirstRARVolume("movie.part01.rar") || !unpack.IsFirstRARVolume("movie.part1.rar") {
		t.Fatal("expected first RAR volume detection")
	}
	if unpack.IsFirstRARVolume("movie.part02.rar") || !unpack.IsSecondaryRARVolume("movie.part02.rar") || !unpack.IsSecondaryRARVolume("movie.r00") {
		t.Fatal("expected secondary RAR volume detection")
	}
}
