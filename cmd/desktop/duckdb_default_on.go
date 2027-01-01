//go:build !noduckdb

package main

// applyDesktopDuckDBDefault 在带真 DuckDB 的构建里什么都不做，保持官方行为。
func applyDesktopDuckDBDefault() {}
