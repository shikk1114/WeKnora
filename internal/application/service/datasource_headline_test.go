package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestPickHeadlineSyncLog(t *testing.T) {
	items := func(id string, total int) *types.SyncLog {
		return &types.SyncLog{ID: id, ItemsTotal: total}
	}

	t.Run("empty", func(t *testing.T) {
		if got := pickHeadlineSyncLog(nil); got != nil {
			t.Fatalf("expected nil, got %#v", got)
		}
	})

	t.Run("prefers newest run that moved items", func(t *testing.T) {
		logs := []*types.SyncLog{
			items("newest-noop", 0),
			items("older-real", 3),
			items("oldest", 8),
		}
		if got := pickHeadlineSyncLog(logs); got == nil || got.ID != "older-real" {
			t.Fatalf("expected older-real, got %#v", got)
		}
	})

	t.Run("falls back to newest run when all are no-ops", func(t *testing.T) {
		logs := []*types.SyncLog{items("newest-noop", 0), items("older-noop", 0)}
		if got := pickHeadlineSyncLog(logs); got == nil || got.ID != "newest-noop" {
			t.Fatalf("expected newest-noop, got %#v", got)
		}
	})

	t.Run("ignores nil rows", func(t *testing.T) {
		logs := []*types.SyncLog{nil, items("real", 2)}
		if got := pickHeadlineSyncLog(logs); got == nil || got.ID != "real" {
			t.Fatalf("expected real, got %#v", got)
		}
	})
}
