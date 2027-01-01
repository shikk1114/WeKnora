//go:build noduckdb

package main

import "os"

// applyDesktopDuckDBDefault 在 noduckdb 构建里兜底钉死占位引擎。
//
// 该构建不链接 libduckdb_static.a，也不注册 duckdb 驱动；若 WEKNORA_DISABLE_DUCKDB
// 为空，数据分析链路会走到 sql.Open("duckdb") 并报 "unknown driver"。安装包可能不带
// .env，用户也可能改坏配置，因此这里在 .env 之后补默认值；显式配置成 0/false 的
// 用户仍按自己的配置执行。
func applyDesktopDuckDBDefault() {
	if v, ok := os.LookupEnv("WEKNORA_DISABLE_DUCKDB"); ok && v != "" {
		return
	}
	_ = os.Setenv("WEKNORA_DISABLE_DUCKDB", "1")
	if v, ok := os.LookupEnv("DUCKDB_SKIP_EXTENSION_LOAD"); !ok || v == "" {
		_ = os.Setenv("DUCKDB_SKIP_EXTENSION_LOAD", "1")
	}
}
