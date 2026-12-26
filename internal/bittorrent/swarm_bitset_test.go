package bittorrent

import "testing"

func TestSwarmPieceBitsetAndAllCompleteFastPath(t *testing.T) {
	ts := &swarmTorrentStore{numPieces: 130, allComplete: true}
	if len(ts.completedBits) != 0 {
		t.Fatalf("expected 0-byte completedBits on allComplete fast path")
	}
	for _, idx := range []int{0, 63, 64, 129} {
		if !ts.isPieceComplete(idx) {
			t.Fatalf("expected piece %d complete on allComplete fast path", idx)
		}
	}
	if ts.isPieceComplete(130) || ts.isPieceComplete(-1) {
		t.Fatalf("out-of-range piece must not report complete")
	}

	// Clearing a piece expands allComplete cleanly into the bitset and clears only that bit.
	ts.clearPieceComplete(64)
	if ts.allComplete {
		t.Fatalf("expected allComplete=false after clear")
	}
	if ts.isPieceComplete(64) {
		t.Fatalf("expected piece 64 incomplete after clear")
	}
	if !ts.isPieceComplete(0) || !ts.isPieceComplete(63) || !ts.isPieceComplete(129) {
		t.Fatalf("expected sibling pieces to remain complete after clearing piece 64")
	}

	ts.setPieceComplete(64)
	if !ts.isPieceComplete(64) {
		t.Fatalf("expected piece 64 complete after set")
	}
}
