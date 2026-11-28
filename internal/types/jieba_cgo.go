//go:build cgo

package types

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/yanyiwu/gojieba"
)

// Jieba is a global instance of Chinese text segmentation tool.
var Jieba = newJieba()

// resolveJiebaDictDir returns a directory containing gojieba's five dict
// files, or "" when none can be found. It is called at package init time, so
// it cannot rely on .env (loaded later in main) — it must locate the dict
// folder via the executable path (installed builds ship ./dict next to the
// exe) and only fall back to the environment variable / gojieba defaults
// (developer machines, where the module cache exists).
func resolveJiebaDictDir() string {
	if dictDir := strings.TrimSpace(os.Getenv("JIEBA_DICT_DIR")); dictDir != "" {
		if _, err := os.Stat(filepath.Join(dictDir, "jieba.dict.utf8")); err == nil {
			return dictDir
		}
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "dict")
		if _, statErr := os.Stat(filepath.Join(candidate, "jieba.dict.utf8")); statErr == nil {
			return candidate
		}
	}
	return ""
}

func newJieba() *gojieba.Jieba {
	dictDir := resolveJiebaDictDir()
	if dictDir == "" {
		return gojieba.NewJieba()
	}

	return gojieba.NewJieba(
		filepath.Join(dictDir, "jieba.dict.utf8"),
		filepath.Join(dictDir, "hmm_model.utf8"),
		filepath.Join(dictDir, "user.dict.utf8"),
		filepath.Join(dictDir, "idf.utf8"),
		filepath.Join(dictDir, "stop_words.utf8"),
	)
}
