package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/Tencent/WeKnora/internal/logger"
)

// DK-5（二开）：桌面端密钥落点与卸载脚本的冲突。
//
// 背景：aes.key / signing.key / jwt.key 原先落在 %APPDATA%\WeKnora Lite，而安装器卸载段
// 执行 RMDir /r "$AppData\WeKnora Lite"（本意清 WebView2 DataPath，见 project.nsi:186）。
// 卸载即删密钥，旧库里已加密的凭据（模型 API Key、数据源凭据）随库永久解不开 ——
// 2026-12-28 实测发生一次，只能靠备份里的两把 key 救回。
//
// 现在：密钥落在业务数据根内的 keys 子目录（~/.weknora/keys），与库、files 同根，
// 卸载脚本不碰。首次启动把旧位置的密钥「复制」（不是移动）过来，旧文件原样保留：
//   - 回退到不带本修复的旧版本时，旧位置仍在、内容同一把钥匙 → 旧库照旧可解；
//   - 新位置不可写（只读 HOME 等）时整体退回旧位置，行为等同修复前，不阻断启动。
//
// 官方修复后的退出判据（满足任一即可整体删除本文件并还原两处调用）：
//  1. 官方桌面端把密钥目录改到业务数据根（或其下 keys）内；或
//  2. 安装器不再 RMDir "$AppData\WeKnora Lite"，密钥不再随卸载丢失。

const (
	// desktopKeysDirName 是密钥目录名，位于业务数据根（~/.weknora）下。
	desktopKeysDirName = "keys"
	// desktopLegacyDirName 是修复前的密钥目录名，位于 UserConfigDir 下。
	desktopLegacyDirName = "WeKnora Lite"
)

// desktopKeyFiles 是需要随目录迁移的文件名。清单写死而不遍历目录：
// 旧目录里还躺着 prefs.json 与 WebView2 数据，不能整目录搬。
var desktopKeyFiles = []string{"aes.key", "signing.key", "jwt.key"}

// desktopKeysDir 返回统一密钥目录：<业务数据根>/keys，与 DB、files 同根（DK-3）。
func desktopKeysDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(desktopAppSupportDir(home), desktopKeysDirName), nil
}

// desktopLegacyKeysDir 返回修复前的密钥目录（%APPDATA%\WeKnora Lite）。
// 解析失败返回空串，调用方按"没有旧位置"处理。
func desktopLegacyKeysDir() string {
	cfg, err := desktopConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cfg, desktopLegacyDirName)
}

// desktopKeyReadyLogOnce 保证「密钥目录已就绪」只落一行。
//
// AES key 与 JWT secret 两处初始化都会调用 resolveDesktopKeyDir，原先每调一次打一行，
// 装后日志里出现两条一模一样的证据（2026-12-30 B10 验收发现，属噪音不属故障）。
// 保留「首次调用即记录」的语义：迁移与否、落到哪个目录，第一行就能看到。
var desktopKeyReadyLogOnce sync.Once

// resolveDesktopKeyDir 决定本次启动用哪个密钥目录，并把旧密钥一次性复制过来。
//
// 只用"文件是否存在"判断迁移，不看时间戳：旧位置里留着同名的旧钥匙也不会覆盖新位置，
// 因为写入用 O_EXCL（见 migrateDesktopKeys），并发启动也只有一方能成功落地。
func resolveDesktopKeyDir() (string, error) {
	dir, err := desktopKeysDir()
	if err != nil {
		return "", err
	}
	if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
		// 新位置建不出来（只读 HOME 等）：退回旧位置，宁可保持修复前的风险，
		// 也不能因为换个目录就让应用起不来。
		if legacy := desktopLegacyKeysDir(); legacy != "" {
			logger.Warnf(context.Background(),
				"desktop key dir %s unusable (%v), falling back to legacy %s", dir, mkErr, legacy)
			return legacy, nil
		}
		return "", mkErr
	}
	if legacy := desktopLegacyKeysDir(); legacy != "" && filepath.Clean(legacy) != filepath.Clean(dir) {
		copied := migrateDesktopKeys(dir, legacy)
		// 迁移路径已有 copied>0 的明细日志；「无需迁移」时原来完全静默，
		// 导致重装后查不到任何密钥目录证据（DK-5 验收时的坑）。这里补一行状态，
		// 只打目录不打内容，避免日志泄露密钥。
		if len(copied) == 0 {
			desktopKeyReadyLogOnce.Do(func() {
				logger.Infof(context.Background(),
					"Desktop key dir ready: %s (no migration needed, legacy %s kept for rollback)", dir, legacy)
			})
		}
	} else {
		desktopKeyReadyLogOnce.Do(func() {
			logger.Infof(context.Background(), "Desktop key dir ready: %s", dir)
		})
	}
	return dir, nil
}

// migrateDesktopKeys 把 legacy 里「dir 还没有」的密钥复制到 dir，返回复制成功的文件名。
// 已存在于 dir 的文件一律不覆盖；复制失败只记日志（AES key 仍可从旧位置救回，
// 见 resolveDesktopKeyDir 的兜底），不阻断启动。
func migrateDesktopKeys(dir, legacy string) []string {
	copied := make([]string, 0, len(desktopKeyFiles))
	for _, name := range desktopKeyFiles {
		src := filepath.Join(legacy, name)
		dst := filepath.Join(dir, name)
		if _, err := os.Stat(dst); err == nil {
			continue // 新位置已有，绝不覆盖
		}
		data, err := os.ReadFile(src)
		if err != nil {
			continue // 旧位置没有这个文件：首次安装的正常情况
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			logger.Warnf(context.Background(),
				"migrate desktop key %s -> %s failed: %v", src, dst, err)
			continue
		}
		_, werr := f.Write(data)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			logger.Warnf(context.Background(), "migrate desktop key %s write failed: %v / %v", name, werr, cerr)
			continue
		}
		copied = append(copied, name)
	}
	if len(copied) > 0 {
		logger.Infof(context.Background(),
			"Desktop key dir: %s (copied %v from legacy %s, legacy kept for rollback)", dir, copied, legacy)
	}
	return copied
}
