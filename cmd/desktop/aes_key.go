package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Tencent/WeKnora/internal/utils"
)

// ensureDesktopAESKey 在首次安装（SYSTEM_AES_KEY 未设置）时生成凭据加密密钥，
// 落盘到 <业务数据根>/keys/aes.key（DK-5：不再用 %APPDATA%\WeKnora Lite —— 那里会被
// 卸载脚本整目录删掉，见 key_dir.go），并注入当前进程。
//
// 三条边界：
//  1. 已配置且能解出 32 字节 → 原样使用，绝不替换。换钥匙会让库里已加密的
//     凭据（模型 API Key、数据源凭据）永久解不开；官方 ensureDesktopSigningKey
//     同样刻意不碰 AES key。
//  2. 已配置但解不出 32 字节 → 什么都不做，交给 runtime.ValidateStartupEnv
//     报错退出。这里换一把新钥匙等于悄悄废掉旧密文。
//  3. 必须在 ensureDesktopSigningKey 之前调用：那边的分支取决于
//     utils.SystemHMACKey() 是否为空，而它会回落到 SYSTEM_AES_KEY。
//
// 生成失败不阻断启动（与官方"未配置即不加密"语义一致），由调用方记错误日志。
func ensureDesktopAESKey() error {
	if len(utils.GetAESKey()) != 0 {
		return nil
	}
	if strings.TrimSpace(os.Getenv("SYSTEM_AES_KEY")) != "" {
		return nil
	}
	dir, err := resolveDesktopKeyDir()
	if err != nil {
		return err
	}
	return ensureDesktopAESKeyInDir(dir)
}

// ensureDesktopAESKeyInDir 是 ensureDesktopAESKey 的可测内核：只依赖传入目录，
// 不碰 UserConfigDir，测试可以在临时目录里验证生成与复用。
func ensureDesktopAESKeyInDir(dir string) error {
	key, err := desktopAESKey(dir)
	if err != nil {
		return err
	}
	return os.Setenv("SYSTEM_AES_KEY", key)
}

// desktopAESKey 读取或创建 <dir>/aes.key。与 signing.key / jwt.key 同一目录、
// 同一权限模型，写入用 O_EXCL 保证并发启动只有一个能创建成功。
func desktopAESKey(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "aes.key")
	key, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		raw := make([]byte, 32)
		if _, rerr := rand.Read(raw); rerr != nil {
			return "", rerr
		}
		key = []byte(base64.RawURLEncoding.EncodeToString(raw))
		f, createErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(createErr) {
			key, err = os.ReadFile(path)
		} else if createErr != nil {
			return "", createErr
		} else {
			_, err = f.Write(key)
			closeErr := f.Close()
			if err == nil {
				err = closeErr
			}
		}
	}
	if err != nil {
		return "", err
	}
	key = []byte(strings.TrimSpace(string(key)))
	if len(key) < 32 {
		return "", fmt.Errorf("invalid desktop aes key in %s", path)
	}
	return string(key), nil
}
