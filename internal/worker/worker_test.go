package worker

import (
	"errors"
	"testing"
)

func TestCorruptUsenetReleaseClassification_ADV17(t *testing.T) {
	corruptCases := []string{
		"yenc pcrc32 mismatch: got aaaaaaaa want bbbbbbbb",
		"yenc crc32 mismatch: got aaaaaaaa want bbbbbbbb",
		"yenc whole-file crc32 mismatch for part01.rar: got 62e47d52 want 1b0dd0a7",
		"missing =ybegin header",
		"unsafe yEnc filename: \"../evil\"",
		"par2_unrepairable: 2 corrupt blocks exceed 1 recovery blocks",
	}
	for _, msg := range corruptCases {
		if !isCorruptUsenetRelease(errors.New(msg)) {
			t.Fatalf("expected corrupt Usenet classification for %q", msg)
		}
	}

	transientCases := []string{
		"nntp auth failed (code 502)",
		"dial tcp 1.2.3.4:563: i/o timeout",
		"nntp tls handshake: EOF",
		"connection reset by peer",
	}
	for _, msg := range transientCases {
		if isCorruptUsenetRelease(errors.New(msg)) {
			t.Fatalf("did NOT expect permanent corrupt classification for transient error %q", msg)
		}
	}
}
