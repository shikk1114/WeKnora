//go:build noduckdb

// Package container: 带 noduckdb 标签构建时不注册 duckdb 驱动，避免链接
// libduckdb_static.a（内存受限机器上链接阶段会 OOM）。此构建必须配合运行期
// WEKNORA_DISABLE_DUCKDB=1 使用，NewDuckDB 会返回内存 sqlite 占位库；
// 若在未设置该环境变量的情况下走数据分析链路，sql.Open("duckdb") 会报
// "unknown driver"，属预期限制。
package container
