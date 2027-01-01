package tools

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// tableDialect 把「与具体数据库方言相关的一切」收敛到一处：
//
//  1. 文件导入（read_xlsx / read_csv_auto 之于 DuckDB；Go 逐格读取之于 sqlite）
//  2. 表结构读取（DESCRIBE 之于 DuckDB；PRAGMA table_info 之于 sqlite）
//  3. compileTableQuery 需要的 SQL 片段（函数名、类型转换、FROM 子句形态）
//
// 上层 TableLoader 与 compileTableQuery 只通过本接口工作，代码里不再出现
// read_xlsx / DESCRIBE / contains() / date_trunc() 这类具体方言字面量。
//
// 这样做的目的是「可逆」：把 WEKNORA_DISABLE_DUCKDB 置 0 并换成 DuckDB 连接，
// 全链路自动切回官方实现，无需删改任何调用方代码。
type tableDialect interface {
	// Name 用于日志与诊断。
	Name() string

	// LoadExcel 把本地 xlsx/xlsm 文件（以及已由 prepareExcelForDuckDB 转好的
	// 临时 xlsx）导入成一张表。表名已由调用方生成并负责清理。
	LoadExcel(ctx context.Context, db *sql.DB, path, tableName string) error

	// LoadCSV 把本地 CSV 文件（编码已由 prepareCSVForDuckDB 归一）导入成表。
	LoadCSV(ctx context.Context, db *sql.DB, path, tableName string) error

	// Describe 返回表的列信息与行数。
	Describe(ctx context.Context, db *sql.DB, tableName string) ([]ColumnInfo, int64, error)

	// --- 以下为 compileTableQuery 使用的 SQL 片段 ---

	// SourceClause 生成 FROM 之后的数据源子句。
	// DuckDB 支持 `"t" AS src(c0, c1)` 的列别名列表；sqlite 不支持，
	// 需要用投影子查询把真实列名映射成 c0..cN。
	SourceClause(tableName string, columns []ColumnInfo, aliases []string) string

	// OrderRowID 返回用于稳定分页的排序键表达式。
	// DuckDB 直接暴露 src.rowid；sqlite 需在子查询里显式带出。
	OrderRowID() string

	// Contains / StartsWith 文本包含与前缀匹配。
	Contains(col, placeholder string) string
	StartsWith(col, placeholder string) string

	// DateBucket 把文本日期按 day/week/month/year 截断成 YYYY-MM-DD。
	// usesArg 为 true 表示表达式里用了一个绑定参数占位符，调用方需要把
	// bucket 值按参数顺序追加到 args，以保持官方 DuckDB 的绑定序列不变。
	DateBucket(col, bucket string) (expr string, usesArg bool)

	// NumberCast 把 VARCHAR 表达式转成可比较/可聚合的数值。
	NumberCast(expr string) string

	// NumberCastParam 把数值比较的绑定参数转成数值。
	// 与 NumberCast 分开，是因为官方把参数侧写成 CAST(? AS DECIMAL(38,10))，
	// 没有 trim/NULLIF 包裹，必须逐字节保留。
	NumberCastParam() string
}

// detectTableDialect 依据驱动类型选择方言实现。
//
// 判定依据是 database/sql 的驱动类型名，而不是环境变量：环境变量描述的是
// 「容器想用什么」，驱动类型描述的是「实际拿到什么」。以实际连接为准，
// 才能在测试里直接塞一个 DuckDB 或 sqlite 连接而不改任何配置。
//
// 识别不出来时一律按 DuckDB 处理，保持官方行为不变。
func detectTableDialect(db *sql.DB) tableDialect {
	if db == nil {
		return duckdbDialect{}
	}
	driver := strings.ToLower(fmt.Sprintf("%T", db.Driver()))
	if strings.Contains(driver, "sqlite") {
		return sqliteDialect{}
	}
	return duckdbDialect{}
}

// excelRowIDAlias 是 sqlite 投影子查询里带出的行标识别名。
// 不能直接用 rowid：Excel 表头真的可能叫 rowid，会与隐式列冲突。
const excelRowIDAlias = "wn_rowid"
