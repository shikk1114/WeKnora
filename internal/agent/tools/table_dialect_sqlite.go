package tools

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/xuri/excelize/v2"

	"github.com/Tencent/WeKnora/internal/logger"
)

// sqliteDialect 是不依赖 DuckDB 的表格引擎实现。
//
// 设计约束（避免留坑）：
//   - 只复用官方已有的纯 Go 解析件：listExcelSheetsFromWorkbook（zip+xml）、
//     filterEmptyExcelSheets、detectExcelSheetRanges、prepareCSVForDuckDB（编码归一）、
//     prepareExcelForDuckDB（BIFF .xls → xlsx）。这些都不碰数据库连接。
//   - 所有列一律 TEXT，与 DuckDB 的 all_varchar=true 对齐；空单元格落 NULL。
//   - 多 sheet 取列并集，缺列补 NULL，并追加 __sheet_name 标注来源，
//     与官方 UNION ALL BY NAME 的语义目标一致。
//   - 表结构读取用 PRAGMA table_info；查询 SQL 由 compileTableQueryWith 按方言生成。
type sqliteDialect struct{}

func (sqliteDialect) Name() string { return "sqlite" }

// excelSheetData 是一个工作表解析后的内存形态。
type excelSheetData struct {
	name   string
	header []string
	rows   [][]string
}

// LoadExcel 用 excelize 逐格读取工作表，再灌入 sqlite。
func (sqliteDialect) LoadExcel(ctx context.Context, db *sql.DB, filename, tableName string) error {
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

	sheets, err := listExcelSheetsFromWorkbook(ctx, filename)
	if err != nil {
		return fmt.Errorf("failed to enumerate Excel worksheets: %w", err)
	}
	if len(sheets) > 0 {
		filtered, filterErr := filterEmptyExcelSheets(ctx, filename, sheets)
		switch {
		case filterErr != nil && ctx.Err() != nil:
			return fmt.Errorf("inspect Excel worksheets: %w", filterErr)
		case filterErr != nil:
			logger.Warnf(ctx,
				"[TableLoader] Could not inspect worksheets of '%s': %v. Keeping all sheets.",
				filename, filterErr)
		case len(filtered) == 0:
			return fmt.Errorf("excel workbook contains no non-empty worksheets")
		default:
			sheets = filtered
		}
	}

	book, err := excelize.OpenFile(filename)
	if err != nil {
		return fmt.Errorf("failed to open Excel workbook: %w", err)
	}
	defer func() { _ = book.Close() }()

	// 表头范围由官方已有的纯 Go 检测器给出（处理合并横幅、前置说明行）。
	ranges, rangeErr := detectExcelSheetRanges(ctx, filename, sheets)
	if rangeErr != nil {
		logger.Warnf(ctx,
			"[TableLoader] Could not inspect headers of '%s': %v. Using default range.",
			filename, rangeErr)
		ranges = nil
	}

	parsed := make([]excelSheetData, 0, len(sheets))
	for _, sheet := range sheets {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, readErr := readSheetTable(book, sheet, ranges[sheet])
		if readErr != nil {
			return readErr
		}
		if data == nil {
			continue
		}
		parsed = append(parsed, *data)
	}
	if len(parsed) == 0 {
		return fmt.Errorf("excel workbook contains no non-empty worksheets")
	}
	return writeTableFromSheets(ctx, db, tableName, parsed)
}

// LoadCSV 用 encoding/csv 读取（编码已由 prepareCSVForDuckDB 归一为 UTF-8）。
func (sqliteDialect) LoadCSV(ctx context.Context, db *sql.DB, filename, tableName string) error {
	path, cleanup, err := prepareCSVForDuckDB(ctx, filename)
	if err != nil {
		return fmt.Errorf("failed to prepare CSV: %w", err)
	}
	defer cleanup()

	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open CSV: %w", err)
	}
	defer func() { _ = file.Close() }()

	reader := csv.NewReader(file)
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true

	var raw [][]string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("failed to parse CSV: %w", readErr)
		}
		// 与 read_csv_auto 一致：跳过完全空行。
		if isBlankRow(record) {
			continue
		}
		raw = append(raw, record)
	}
	if len(raw) == 0 {
		return fmt.Errorf("CSV contains no data rows")
	}

	header := raw[0]
	body := raw[1:]
	width := maxInt(len(header), maxRowLen(body))
	for len(header) < width {
		header = append(header, "")
	}
	sheet := excelSheetData{name: "", header: normalizeHeader(header), rows: body}
	return writeTableFromSheets(ctx, db, tableName, []excelSheetData{sheet})
}

// Describe 用 PRAGMA table_info 读列，用 COUNT(*) 读行数。
// table_info 的列顺序是 cid,name,type,notnull,dflt_value,pk。
func (sqliteDialect) Describe(
	ctx context.Context, db *sql.DB, tableName string,
) ([]ColumnInfo, int64, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", quoteIdent(tableName)))
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get table schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	columns := make([]ColumnInfo, 0)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var defaultValue interface{}
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &pk); err != nil {
			return nil, 0, fmt.Errorf("failed to scan column info: %w", err)
		}
		nullable := "YES"
		if notNull != 0 {
			nullable = "NO"
		}
		if strings.TrimSpace(colType) == "" {
			colType = "VARCHAR"
		}
		columns = append(columns, ColumnInfo{Name: name, Type: colType, Nullable: nullable})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("error iterating schema rows: %w", err)
	}
	// 引擎只有一条连接，必须先把 schema 游标关掉再发 COUNT，
	// 否则两条查询互相等待直到超时。
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("failed to close schema cursor: %w", err)
	}
	if len(columns) == 0 {
		return nil, 0, fmt.Errorf("table %q does not exist", tableName)
	}

	var rowCount int64
	if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteIdent(tableName))).
		Scan(&rowCount); err != nil {
		return nil, 0, fmt.Errorf("failed to get row count: %w", err)
	}
	return columns, rowCount, nil
}

// SourceClause 把真实列名映射成 c0..cN 的投影子查询，并显式带出 rowid。
// sqlite 不支持 `AS src(c0, c1)` 这种列别名列表，只能用子查询等价表达。
func (sqliteDialect) SourceClause(
	tableName string, columns []ColumnInfo, aliases []string,
) string {
	parts := make([]string, 0, len(aliases)+1)
	for i, alias := range aliases {
		if i >= len(columns) {
			break
		}
		parts = append(parts, quoteIdent(columns[i].Name)+" AS "+alias)
	}
	parts = append(parts, "rowid AS "+excelRowIDAlias)
	return fmt.Sprintf("(SELECT %s FROM %s) AS src",
		strings.Join(parts, ", "), quoteIdent(tableName))
}

func (sqliteDialect) OrderRowID() string { return "src." + excelRowIDAlias }

func (sqliteDialect) Contains(col, placeholder string) string {
	return "instr(" + col + ", " + placeholder + ") > 0"
}

// StartsWith 用 instr(...)=1 表达前缀匹配。
// 注意只能出现一个占位符：调用方为每个过滤值只追加一个参数，
// 写成 substr(x,1,length(?))=? 会多要一个参数，执行期直接报绑定数量错误。
func (sqliteDialect) StartsWith(col, placeholder string) string {
	return "instr(" + col + ", " + placeholder + ") = 1"
}

// DateBucket 在 sqlite 侧直接生成字面量表达式，不消耗绑定参数，
// 因此返回 usesArg=false，调用方不需要往 args 里塞 bucket。
func (sqliteDialect) DateBucket(col, bucket string) (string, bool) {
	switch bucket {
	case "week":
		// sqlite 没有 ISO 周函数：取该日期所属周的周一。
		return "date(" + col + ", '-6 days', 'weekday 1')", false
	case "month":
		return "strftime('%Y-%m-01', " + col + ")", false
	case "year":
		return "strftime('%Y-01-01', " + col + ")", false
	default:
		return "strftime('%Y-%m-%d', " + col + ")", false
	}
}

func (sqliteDialect) NumberCast(expr string) string {
	return "CAST(NULLIF(trim(" + expr + "), '') AS REAL)"
}

func (sqliteDialect) NumberCastParam() string {
	return "CAST(? AS REAL)"
}

// readSheetTable 按表头范围读取一个工作表。
// cellRange 形如 "A2:D"；为空时从 A1 开始。
// 遇到第一处全空行即停止（等价于 read_xlsx 的 stop_at_empty=true）。
func readSheetTable(book *excelize.File, sheet, cellRange string) (*excelSheetData, error) {
	rows, err := book.GetRows(sheet)
	if err != nil {
		return nil, fmt.Errorf("failed to read worksheet %q: %w", sheet, err)
	}
	startCol, startRow := parseRangeStart(cellRange)

	trimmed := make([][]string, 0, len(rows))
	for i := startRow - 1; i < len(rows); i++ {
		trimmed = append(trimmed, sliceFromColumn(rows[i], startCol))
	}
	if len(trimmed) == 0 {
		return nil, nil
	}

	header := trimmed[0]
	body := trimmed[1:]
	cut := len(body)
	for i, row := range body {
		if isBlankRow(row) {
			cut = i
			break
		}
	}
	body = body[:cut]

	width := maxInt(len(header), maxRowLen(body))
	if width == 0 {
		return nil, nil
	}
	for len(header) < width {
		header = append(header, "")
	}
	return &excelSheetData{name: sheet, header: normalizeHeader(header), rows: body}, nil
}

// writeTableFromSheets 建表并灌数据。
//
// 列按首次出现顺序做并集；每个 sheet 缺的列补 NULL。
// 插入包在一个事务里，行数大也不至于每条一个 fsync。
func writeTableFromSheets(
	ctx context.Context, db *sql.DB, tableName string, sheets []excelSheetData,
) error {
	columns := make([]string, 0)
	seen := make(map[string]bool)
	for _, sheet := range sheets {
		for _, name := range sheet.header {
			if !seen[name] {
				seen[name] = true
				columns = append(columns, name)
			}
		}
	}
	if len(columns) == 0 {
		return fmt.Errorf("excel workbook contains no columns")
	}

	defs := make([]string, 0, len(columns)+1)
	for _, name := range columns {
		defs = append(defs, quoteIdent(name)+" TEXT")
	}
	defs = append(defs, quoteIdent(excelSheetNameColumn)+" TEXT")
	if _, err := db.ExecContext(ctx,
		fmt.Sprintf("CREATE TABLE %s (%s)", quoteIdent(tableName), strings.Join(defs, ", ")),
	); err != nil {
		return fmt.Errorf("failed to create table: %w", err)
	}

	quoted := make([]string, 0, len(columns)+1)
	marks := make([]string, 0, len(columns)+1)
	for _, name := range columns {
		quoted = append(quoted, quoteIdent(name))
		marks = append(marks, "?")
	}
	quoted = append(quoted, quoteIdent(excelSheetNameColumn))
	marks = append(marks, "?")
	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		quoteIdent(tableName), strings.Join(quoted, ", "), strings.Join(marks, ", "))

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, insertSQL)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to prepare insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	position := make(map[string]int, len(columns))
	for i, name := range columns {
		position[name] = i
	}

	for _, sheet := range sheets {
		lookup := make(map[string]int, len(sheet.header))
		for i, name := range sheet.header {
			lookup[name] = i
		}
		for _, row := range sheet.rows {
			if err := ctx.Err(); err != nil {
				_ = tx.Rollback()
				return err
			}
			args := make([]any, len(columns)+1)
			for _, name := range columns {
				colIdx, ok := lookup[name]
				if !ok || colIdx >= len(row) {
					args[position[name]] = nil
					continue
				}
				if value := strings.TrimSpace(row[colIdx]); value != "" {
					args[position[name]] = row[colIdx]
				}
			}
			if sheet.name != "" {
				args[len(columns)] = sheet.name
			}
			if _, err := stmt.ExecContext(ctx, args...); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("failed to insert row: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit inserted rows: %w", err)
	}
	return nil
}

// normalizeHeader 处理空表头与重名。
// 空表头补 C{列序号}（从 0 起），重名追加 _1、_2…，与官方测试里
// `C0` / `C1` / `_1` 的命名意图对齐。
func normalizeHeader(header []string) []string {
	out := make([]string, len(header))
	used := make(map[string]bool, len(header))
	for i, raw := range header {
		name := strings.TrimSpace(raw)
		if name == "" {
			name = fmt.Sprintf("C%d", i)
		}
		if name == excelSheetNameColumn || isSQLiteRowIDAlias(name) {
			name = name + "_1"
		}
		if used[name] {
			for suffix := 1; ; suffix++ {
				candidate := fmt.Sprintf("%s_%d", name, suffix)
				if !used[candidate] {
					name = candidate
					break
				}
			}
		}
		used[name] = true
		out[i] = name
	}
	return out
}

// isSQLiteRowIDAlias 判断表头是否与 sqlite 的隐式行标识别名冲突。
// rowid / _rowid_ / oid 三个名字在 sqlite 里指向同一隐式列，
// 若原样建成普通列，SourceClause 里的 rowid 会指向用户列而不是行序号，
// 分页排序就会错位。
func isSQLiteRowIDAlias(name string) bool {
	switch strings.ToLower(name) {
	case "rowid", "_rowid_", "oid":
		return true
	}
	return false
}

// parseRangeStart 解析 "A2:D" 这类范围的起始单元格，返回 1-based 的列与行。
func parseRangeStart(cellRange string) (startCol, startRow int) {
	startCol, startRow = 1, 1
	trimmed := strings.TrimSpace(cellRange)
	if trimmed == "" {
		return startCol, startRow
	}
	first := strings.SplitN(trimmed, ":", 2)[0]
	if col, row, err := excelize.CellNameToCoordinates(first); err == nil {
		startCol, startRow = col, row
	}
	return startCol, startRow
}

// sliceFromColumn 返回从 1-based 列开始的切片，越界时返回空。
func sliceFromColumn(row []string, startCol int) []string {
	if startCol <= 1 {
		return row
	}
	if startCol-1 >= len(row) {
		return nil
	}
	return row[startCol-1:]
}

func isBlankRow(row []string) bool {
	for _, cell := range row {
		if strings.TrimSpace(cell) != "" {
			return false
		}
	}
	return true
}

func maxRowLen(rows [][]string) int {
	width := 0
	for _, row := range rows {
		if len(row) > width {
			width = len(row)
		}
	}
	return width
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// quoteIdent 生成 sqlite 的标识符引用，内部双引号按双写转义。
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
