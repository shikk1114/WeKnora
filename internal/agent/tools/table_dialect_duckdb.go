package tools

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Tencent/WeKnora/internal/logger"
)

// duckdbDialect 是官方实现的原样封装。
//
// 约束：这里生成的 SQL 文本必须与官方逐字节一致，因为现有单测直接断言
// SQL 字面量（buildExcelCreateTableSQL / read_xlsx 参数顺序等）。
// 任何优化都只能加在 sqliteDialect 上，不能改这里。
type duckdbDialect struct{}

func (duckdbDialect) Name() string { return "duckdb" }

// LoadExcel 把 xlsx/xlsm（或已转换的 xls）通过 excel 扩展导入。
// 多 sheet 用 UNION ALL BY NAME 合并，并追加 __sheet_name 标注来源。
func (duckdbDialect) LoadExcel(ctx context.Context, db *sql.DB, filename, tableName string) error {
	if hasLegacyXLSContainer(filename) {
		prepared, cleanup, err := prepareExcelForDuckDB(filename)
		if err != nil {
			logger.Warnf(ctx,
				"[TableLoader] Could not convert legacy binary .xls workbook '%s': %v", filename, err)
			return errLegacyBinaryXLS
		}
		defer cleanup()
		filename = prepared
	}

	sheetNames, err := listExcelSheetsWithDB(ctx, db, filename)
	if err != nil {
		return fmt.Errorf("failed to enumerate Excel worksheets: %w", err)
	}
	if len(sheetNames) > 0 && strings.EqualFold(filepath.Ext(filename), ".xlsx") {
		filtered, err := filterEmptyExcelSheets(ctx, filename, sheetNames)
		switch {
		case err != nil && ctx.Err() != nil:
			return fmt.Errorf("inspect Excel worksheets: %w", err)
		case err != nil:
			// 预检是尽力而为：保持和以前一样加载所有 sheet。
			logger.Warnf(ctx,
				"[TableLoader] Could not inspect worksheets of '%s': %v. Keeping all sheets.", filename, err)
		case len(filtered) == 0:
			return fmt.Errorf("excel workbook contains no non-empty worksheets")
		default:
			sheetNames = filtered
		}
	}

	var sheetRanges map[string]string
	if len(sheetNames) > 0 {
		detected, err := detectExcelSheetRanges(ctx, filename, sheetNames)
		switch {
		case err != nil && ctx.Err() != nil:
			return fmt.Errorf("inspect Excel headers: %w", err)
		case err != nil:
			logger.Warnf(ctx,
				"[TableLoader] Could not inspect headers of '%s': %v. Using default range.", filename, err)
		default:
			sheetRanges = detected
		}
	}

	createTableSQL := buildExcelCreateTableSQLWithRanges(tableName, filename, sheetNames, sheetRanges)
	if _, err := db.ExecContext(ctx, createTableSQL); err != nil {
		logger.Errorf(ctx, "[TableLoader] Failed to create table from Excel (sheets=%v): %v", sheetNames, err)
		return fmt.Errorf("failed to create table from Excel file (sheets=%v): %w", sheetNames, err)
	}
	return nil
}

// LoadCSV 通过 read_csv_auto 导入，与 Excel 路径一致地按 VARCHAR 载入。
func (duckdbDialect) LoadCSV(ctx context.Context, db *sql.DB, filename, tableName string) error {
	csvPath, cleanup, err := prepareCSVForDuckDB(ctx, filename)
	if err != nil {
		return fmt.Errorf("failed to prepare CSV for DuckDB: %w", err)
	}
	defer cleanup()

	createTableSQL := fmt.Sprintf(
		"CREATE TABLE \"%s\" AS SELECT * FROM read_csv_auto('%s', header=true, all_varchar=true)",
		tableName, sqlSingleQuoteEscape(csvPath),
	)
	if _, err := db.ExecContext(ctx, createTableSQL); err != nil {
		logger.Errorf(ctx, "[TableLoader] Failed to create table from CSV: %v", err)
		return fmt.Errorf("failed to create table from CSV: %w", err)
	}
	return nil
}

// Describe 使用 DuckDB 的 DESCRIBE。
// DESCRIBE 返回 6 列（column_name, column_type, null, key, default, extra），
// 官方代码用「先试 6 列、失败退 3 列」的方式兼容，这里保持一致。
func (duckdbDialect) Describe(
	ctx context.Context, db *sql.DB, tableName string,
) ([]ColumnInfo, int64, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("DESCRIBE \"%s\"", tableName))
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get table schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	columns := make([]ColumnInfo, 0)
	for rows.Next() {
		var colName, colType, nullable string
		var extra1, extra2, extra3 interface{}

		if err := rows.Scan(&colName, &colType, &nullable, &extra1, &extra2, &extra3); err != nil {
			if err := rows.Scan(&colName, &colType, &nullable); err != nil {
				return nil, 0, fmt.Errorf("failed to scan column info: %w", err)
			}
		}
		columns = append(columns, ColumnInfo{Name: colName, Type: colType, Nullable: nullable})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("error iterating schema rows: %w", err)
	}

	var rowCount int64
	if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM \"%s\"", tableName)).
		Scan(&rowCount); err != nil {
		return nil, 0, fmt.Errorf("failed to get row count: %w", err)
	}
	return columns, rowCount, nil
}

// SourceClause 使用 DuckDB 的列别名列表：`"t" AS src(c0, c1, ...)`。
func (duckdbDialect) SourceClause(tableName string, _ []ColumnInfo, aliases []string) string {
	return fmt.Sprintf(`"%s" AS src(%s)`,
		strings.ReplaceAll(tableName, `"`, `""`), strings.Join(aliases, ", "))
}

func (duckdbDialect) OrderRowID() string { return "src.rowid" }

func (duckdbDialect) Contains(col, placeholder string) string {
	return "contains(" + col + ", " + placeholder + ")"
}

func (duckdbDialect) StartsWith(col, placeholder string) string {
	return "starts_with(" + col + ", " + placeholder + ")"
}

func (duckdbDialect) DateBucket(col, _ string) (string, bool) {
	return "strftime(date_trunc(?, CAST(" + col + " AS TIMESTAMP)), '%Y-%m-%d')", true
}

func (duckdbDialect) NumberCast(expr string) string {
	return "CAST(NULLIF(trim(" + expr + "), '') AS DECIMAL(38,10))"
}

// NumberCastParam 保持官方参数侧的原样写法（没有 trim / NULLIF 包裹）。
func (duckdbDialect) NumberCastParam() string {
	return "CAST(? AS DECIMAL(38,10))"
}

// listExcelSheetsWithDB 优先用 spatial 扩展的 st_read_meta 枚举 sheet，
// 失败时回退到直接读 OOXML 的 workbook.xml（纯 Go，无扩展依赖）。
func listExcelSheetsWithDB(ctx context.Context, db *sql.DB, filename string) ([]string, error) {
	names, metaErr := listExcelSheetsFromSpatialWithDB(ctx, db, filename)
	if metaErr == nil && len(names) > 0 {
		return names, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if metaErr == nil {
		metaErr = fmt.Errorf("spatial metadata contains no worksheets")
	}
	names, err := listExcelSheetsFromWorkbook(ctx, filename)
	if err != nil {
		return nil, fmt.Errorf("spatial metadata: %v; workbook metadata: %w", metaErr, err)
	}
	logger.Warnf(ctx,
		"[TableLoader] Using workbook metadata for '%s' after spatial enumeration failed: %v",
		filename, metaErr)
	return names, nil
}

// listExcelSheetsFromSpatialWithDB 通过 spatial 扩展的 st_read_meta 枚举图层。
// st_read_meta 返回单行，layers 是 STRUCT 列表，UNNEST 后取 name 字段。
func listExcelSheetsFromSpatialWithDB(ctx context.Context, db *sql.DB, filename string) ([]string, error) {
	metaSQL := fmt.Sprintf("SELECT UNNEST(layers).name FROM st_read_meta('%s')",
		sqlSingleQuoteEscape(filename))
	rows, err := db.QueryContext(ctx, metaSQL)
	if err != nil {
		return nil, fmt.Errorf("failed to query sheet metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("failed to scan sheet name: %w", err)
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating sheet metadata rows: %w", err)
	}
	return names, nil
}
