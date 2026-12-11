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
