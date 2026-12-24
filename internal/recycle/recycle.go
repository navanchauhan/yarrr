package recycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/navanchauhan/yarrr/internal/bittorrent"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/store"
)

var (
	ErrRestoreCollision   = errors.New("recycle restore blocked: original_path is occupied by an active file")
	ErrRestoreOutOfBounds = errors.New("recycle restore blocked: original_path escapes root folder")
)

type Manager struct {
	Store *store.Store
}

func NewManager(st *store.Store) *Manager {
	return &Manager{Store: st}
}

// MoveToRecycle moves a media file and all companion subtitles together into the root folder's
// recycle directory with configurable retention (default 30 days). Never immediate hard-delete.
func (m *Manager) MoveToRecycle(
	ctx context.Context,
	rf domain.RootFolder,
	mediaItemID, episodeID, oldVideoPath string,
	companionSubPaths []string,
	reason string,
	now time.Time,
) (domain.RecycleEntry, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	retention := rf.RecycleRetentionDays
	if retention <= 0 {
		retention = 30
	}
	id := "rec-" + uuid.NewString()[:8]
	bucketDir := filepath.Join(rf.RecyclePath, fmt.Sprintf("%s-%s", now.Format("20060102T150405Z"), id))
	if err := os.MkdirAll(bucketDir, 0o755); err != nil {
		return domain.RecycleEntry{}, err
	}

	recycledVideo := filepath.Join(bucketDir, filepath.Base(oldVideoPath))
	if err := bittorrent.MoveZeroDuplication(oldVideoPath, recycledVideo); err != nil {
		return domain.RecycleEntry{}, fmt.Errorf("move video to recycle: %w", err)
	}

	var recycledCompanions []string
	for _, subPath := range companionSubPaths {
		if _, err := os.Stat(subPath); err != nil {
			continue
		}
		dst := filepath.Join(bucketDir, filepath.Base(subPath))
		if err := bittorrent.MoveZeroDuplication(subPath, dst); err != nil {
			return domain.RecycleEntry{}, fmt.Errorf("move companion subtitle %s to recycle: %w", subPath, err)
		}
		recycledCompanions = append(recycledCompanions, subPath+"=>"+dst)
	}

	entry, err := m.Store.AddRecycleEntry(ctx, domain.RecycleEntry{
		ID:             id,
		RootFolderID:   rf.ID,
		MediaItemID:    mediaItemID,
		EpisodeID:      episodeID,
		OriginalPath:   oldVideoPath,
		RecycledPath:   recycledVideo,
		CompanionPaths: recycledCompanions,
		Reason:         reason,
		RecycledAt:     now,
		ExpiresAt:      now.Add(time.Duration(retention) * 24 * time.Hour),
	})
	if err != nil {
		return domain.RecycleEntry{}, err
	}
	_, _ = m.Store.EmitEvent(ctx, "upgrade.recycled", "recycle_entry", entry.ID, map[string]any{
		"original_path": oldVideoPath,
		"recycled_path": recycledVideo,
		"companions":    len(recycledCompanions),
		"expires_at":    entry.ExpiresAt.Format(time.RFC3339),
	})
	return entry, nil
}

// Restore returns a recycled video file and its companion subtitles back to their original paths.
// Never overwrites an active file occupying original_path and never restores outside the root folder.
func (m *Manager) Restore(ctx context.Context, entryID string) (domain.RecycleEntry, error) {
	entry, err := m.Store.GetRecycleEntry(ctx, entryID)
	if err != nil {
		return domain.RecycleEntry{}, err
	}
	rf, err := m.Store.GetRootFolder(ctx, entry.RootFolderID)
	if err != nil {
		return entry, err
	}
	absRoot, err := filepath.Abs(rf.Path)
	if err != nil {
		return entry, err
	}
	absOrig, err := filepath.Abs(entry.OriginalPath)
	if err != nil {
		return entry, err
	}
	rootPrefix := absRoot
	if !strings.HasSuffix(rootPrefix, string(os.PathSeparator)) {
		rootPrefix += string(os.PathSeparator)
	}
	if !strings.HasPrefix(absOrig, rootPrefix) {
		return entry, ErrRestoreOutOfBounds
	}
	if _, err := os.Stat(absOrig); err == nil {
		return entry, ErrRestoreCollision
	}
	if err := bittorrent.MoveZeroDuplication(entry.RecycledPath, absOrig); err != nil {
		return entry, fmt.Errorf("restore video: %w", err)
	}
	for _, pair := range entry.CompanionPaths {
		orig, rec, ok := splitPair(pair)
		if !ok {
			continue
		}
		absComp, err := filepath.Abs(orig)
		if err != nil || !strings.HasPrefix(absComp, rootPrefix) {
			continue
		}
		if _, err := os.Stat(rec); err == nil {
			if _, occ := os.Stat(absComp); occ == nil {
				continue
			}
			if err := bittorrent.MoveZeroDuplication(rec, absComp); err != nil {
				return entry, fmt.Errorf("restore companion %s: %w", absComp, err)
			}
		}
	}
	if err := m.Store.MarkRecyclePruned(ctx, entry.ID, time.Now().UTC()); err != nil {
		return entry, err
	}
	return entry, nil
}

// PruneExpired deletes only recycle entries whose ExpiresAt <= now.
func (m *Manager) PruneExpired(ctx context.Context, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	entries, err := m.Store.ListRecycleEntries(ctx)
	if err != nil {
		return 0, err
	}
	pruned := 0
	for _, e := range entries {
		if now.Before(e.ExpiresAt) {
			continue
		}
		_ = os.Remove(e.RecycledPath)
		for _, pair := range e.CompanionPaths {
			if _, rec, ok := splitPair(pair); ok {
				_ = os.Remove(rec)
			}
		}
		_ = os.Remove(filepath.Dir(e.RecycledPath))
		if err := m.Store.MarkRecyclePruned(ctx, e.ID, now); err != nil {
			return pruned, err
		}
		pruned++
	}
	return pruned, nil
}

func splitPair(s string) (string, string, bool) {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '=' && s[i+1] == '>' {
			return s[:i], s[i+2:], true
		}
	}
	return "", "", false
}
