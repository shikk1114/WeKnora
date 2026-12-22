//go:build !noduckdb

// Package container: 默认构建下注册 duckdb database/sql 驱动。
// 带 noduckdb 标签构建时由 duckdb_driver_off.go 取代，不链接 duckdb 静态库。
package container

import (
	_ "github.com/duckdb/duckdb-go/v2"
)
