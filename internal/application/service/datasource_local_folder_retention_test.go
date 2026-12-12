package service

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestLocalFolderRetentionDays(t *testing.T) {
	cases := []struct {
		name string
		raw  interface{}
		want int
	}{
		{"default when unset", nil, LocalFolderDefaultMissingRetentionDays},
		{"permanent", float64(0), 0},
		{"immediate", -1, LocalFolderImmediatePurge},
		{"immediate float", float64(-1), LocalFolderImmediatePurge},
		{"clamp negative", -50, LocalFolderImmediatePurge},
		{"7", "7", 7},
		{"30", float64(30), 30},
		{"90", 90, 90},
		{"clamp low", 3, 7},
		{"clamp mid", 45, 90},
		{"garbage string", "abc", LocalFolderDefaultMissingRetentionDays},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]interface{}{}
			if tc.raw != nil {
				settings[SettingLocalFolderMissingRetentionDays] = tc.raw
			}
			cfg := &types.DataSourceConfig{Type: types.ConnectorTypeLocalFolder, Settings: settings}
			blob, err := cfg.ToJSON()
			if err != nil {
				t.Fatalf("marshal config: %v", err)
			}
			ds := &types.DataSource{Type: types.ConnectorTypeLocalFolder, Config: blob}
			if got := localFolderRetentionDays(ds); got != tc.want {
				t.Fatalf("retention = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestNormalizeLocalFolderDeletionPolicy(t *testing.T) {
	build := func(settings map[string]interface{}, syncDeletions bool) *types.DataSource {
		cfg := &types.DataSourceConfig{Type: types.ConnectorTypeLocalFolder, Settings: settings}
		blob, err := cfg.ToJSON()
		if err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		return &types.DataSource{
			Type:          types.ConnectorTypeLocalFolder,
			Config:        blob,
			SyncDeletions: syncDeletions,
		}
	}

	t.Run("legacy sync deletions without retention migrates to immediate", func(t *testing.T) {
		ds := build(map[string]interface{}{}, true)
		normalizeLocalFolderDeletionPolicy(ds, types.ConnectorTypeLocalFolder)
		if ds.SyncDeletions {
			t.Fatalf("sync_deletions should be forced off")
		}
		if got := localFolderRetentionDays(ds); got != LocalFolderImmediatePurge {
			t.Fatalf("retention = %d, want immediate", got)
		}
	})

	t.Run("default retention when sync deletions is off", func(t *testing.T) {
		ds := build(map[string]interface{}{}, false)
		normalizeLocalFolderDeletionPolicy(ds, types.ConnectorTypeLocalFolder)
		if got := localFolderRetentionDays(ds); got != LocalFolderDefaultMissingRetentionDays {
			t.Fatalf("retention = %d, want default", got)
		}
	})

	t.Run("explicit retention wins over sync deletions", func(t *testing.T) {
		ds := build(map[string]interface{}{SettingLocalFolderMissingRetentionDays: float64(90)}, true)
		normalizeLocalFolderDeletionPolicy(ds, types.ConnectorTypeLocalFolder)
		if ds.SyncDeletions {
			t.Fatalf("sync_deletions should be forced off")
		}
		if got := localFolderRetentionDays(ds); got != 90 {
			t.Fatalf("retention = %d, want 90", got)
		}
	})

	t.Run("other connector keeps its flag", func(t *testing.T) {
		ds := &types.DataSource{Type: types.ConnectorTypeNotion, SyncDeletions: true}
		normalizeLocalFolderDeletionPolicy(ds, types.ConnectorTypeNotion)
		if !ds.SyncDeletions {
			t.Fatalf("non local folder connector should keep sync_deletions")
		}
	})
}

func TestMissingSinceOf(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	meta := map[string]interface{}{MetaKeyLocalFolderMissingSince: now.Format(time.RFC3339)}
	got, ok := missingSinceOf(meta)
	if !ok || !got.Equal(now) {
		t.Fatalf("rfc3339 parse failed: %v %v", got, ok)
	}

	meta = map[string]interface{}{MetaKeyLocalFolderMissingSince: "1796990199509"}
	got, ok = missingSinceOf(meta)
	if !ok || got.UnixMilli() != 1796990199509 {
		t.Fatalf("millis parse failed: %v %v", got, ok)
	}

	if _, ok := missingSinceOf(map[string]interface{}{}); ok {
		t.Fatalf("empty metadata should not report a missing-since time")
	}
}
