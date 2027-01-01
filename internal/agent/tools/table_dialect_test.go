package tools

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// 本文件覆盖「不链接 DuckDB 的表格引擎」这一条路径。
// 断言分三层：方言片段、语句与参数的配套关系、真实文件的端到端查询。
// DuckDB 侧的语句文本在同一批断言里对照，避免抽象层悄悄改坏官方输出。

func newDialectTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:dialect_test_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	require.NoError(t, db.Ping())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type dialectSheet struct {
	name string
	rows [][]string
}

func writeDialectWorkbook(t *testing.T, sheets []dialectSheet) string {
	t.Helper()
	book := excelize.NewFile()
	first := book.GetSheetName(0)
	for i, sheet := range sheets {
		if i == 0 {
			require.NoError(t, book.SetSheetName(first, sheet.name))
		} else {
			_, err := book.NewSheet(sheet.name)
			require.NoError(t, err)
		}
		for r, row := range sheet.rows {
			for c, value := range row {
				if value == "" {
					continue
				}
				cell, err := excelize.CoordinatesToCellName(c+1, r+1)
				require.NoError(t, err)
				require.NoError(t, book.SetCellStr(sheet.name, cell, value))
			}
		}
	}
	path := filepath.Join(t.TempDir(), "book.xlsx")
	require.NoError(t, book.SaveAs(path))
	require.NoError(t, book.Close())
	return path
}

func columnNames(schema *TableSchema) []string {
	names := make([]string, len(schema.Columns))
	for i, col := range schema.Columns {
		names[i] = col.Name
	}
	return names
}

func TestDialectDetectionFollowsDriver(t *testing.T) {
	require.Equal(t, "duckdb", detectTableDialect(nil).Name(),
		"an unknown connection must keep the official DuckDB behaviour")
	require.Equal(t, "sqlite", detectTableDialect(newDialectTestDB(t)).Name())
}

func TestDialectFragmentsKeepOnePlaceholderPerValue(t *testing.T) {
	value := "前缀"
	q := TableQuery{
		Where: []TableFilter{
			{Field: "name", Op: "contains", Value: &value},
			{Field: "name", Op: "starts_with", Value: &value},
			{Field: "amount", Op: "gt", Numeric: true, Value: &value},
		},
		GroupBy: []TableGroup{{Field: "day", Bucket: "month"}},
	}
	schema := &TableSchema{
		TableName: "k_t",
		Columns:   []ColumnInfo{{Name: "name"}, {Name: "amount"}, {Name: "day"}},
	}
	for _, dialect := range []tableDialect{duckdbDialect{}, sqliteDialect{}} {
		plan, err := compileTableQueryWith(schema, q, dialect)
		require.NoError(t, err, dialect.Name())
		require.Equal(t, strings.Count(plan.statement, "?"), len(plan.args),
			"%s: every placeholder must consume exactly one bound argument\n%s",
			dialect.Name(), plan.statement)
	}
}

func TestDuckDBDialectKeepsOfficialSQL(t *testing.T) {
	value := "华东"
	schema := &TableSchema{
		TableName: "k_t",
		Columns:   []ColumnInfo{{Name: "地区"}, {Name: "销售额"}},
	}
	plan, err := compileTableQuery(schema, TableQuery{
		Where: []TableFilter{{Field: "地区", Op: "contains", Value: &value}},
	})
	require.NoError(t, err)
	require.Contains(t, plan.statement, `FROM "k_t" AS src(c0, c1)`)
	require.Contains(t, plan.statement, "contains(src.c0, ?)")
	require.Contains(t, plan.statement, "ORDER BY src.rowid")
	require.Equal(t, []any{value, 51, 0}, plan.args)

	numeric := "10"
	plan, err = compileTableQuery(schema, TableQuery{
		Where: []TableFilter{{Field: "销售额", Op: "gt", Numeric: true, Value: &numeric}},
	})
	require.NoError(t, err)
	require.Contains(t, plan.statement, "CAST(NULLIF(trim(src.c1), '') AS DECIMAL(38,10))")
	require.Contains(t, plan.statement, "CAST(? AS DECIMAL(38,10))")

	grouped, err := compileTableQuery(schema, TableQuery{
		GroupBy: []TableGroup{{Field: "地区", Bucket: "month"}},
	})
	require.NoError(t, err)
	require.Contains(t, grouped.statement, "date_trunc(?, ")
}

func TestSQLiteDialectLoadsMultiSheetAsUnionByName(t *testing.T) {
	path := writeDialectWorkbook(t, []dialectSheet{
		{name: "上半年", rows: [][]string{
			{"地区", "销售额"},
			{"华东", "10"},
			{"华南", "20"},
		}},
		{name: "下半年", rows: [][]string{
			{"地区", "成本"},
			{"华北", "5"},
		}},
	})

	db := newDialectTestDB(t)
	loader := NewTableLoader(nil, nil, nil, db, "dialect-sheets")
	defer loader.Cleanup(context.Background())

	schema, err := loader.loadFromExcel(context.Background(), path, "k_multi")
	require.NoError(t, err)
	require.Equal(t, []string{"地区", "销售额", "成本", excelSheetNameColumn}, columnNames(schema))
	require.EqualValues(t, 3, schema.RowCount)

	result, err := loader.Query(context.Background(), schema, TableQuery{})
	require.NoError(t, err)
	rows, ok := result.Data["rows"].([]map[string]string)
	require.True(t, ok)
	require.Len(t, rows, 3)
	require.Equal(t, "上半年", rows[0][excelSheetNameColumn])
	require.Equal(t, "下半年", rows[2][excelSheetNameColumn])
	// NULL 经 fmt.Sprint 渲染成 "<nil>"，这是 Query 的既有渲染行为，
	// 与引擎无关（DuckDB 侧同样如此），此处锁定以证明两版一致。
	require.Equal(t, "<nil>", rows[2]["销售额"],
		"a sheet without the column must read back as NULL")
}

func TestSQLiteDialectNamesBlankAndReservedHeaders(t *testing.T) {
	path := writeDialectWorkbook(t, []dialectSheet{
		{name: "S1", rows: [][]string{
			{"", "rowid", "__sheet_name", "v"},
			{"a", "r1", "s1", "1"},
		}},
	})

	db := newDialectTestDB(t)
	loader := NewTableLoader(nil, nil, nil, db, "dialect-headers")
	defer loader.Cleanup(context.Background())

	schema, err := loader.loadFromExcel(context.Background(), path, "k_headers")
	require.NoError(t, err)
	require.Equal(t,
		[]string{"C0", "rowid_1", "__sheet_name_1", "v", excelSheetNameColumn},
		columnNames(schema),
		"blank headers and sqlite reserved row-id names must not collide")
}

func TestSQLiteDialectFiltersAndPaginates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orders.csv")
	require.NoError(t, os.WriteFile(path, []byte(
		"名称,金额\n苹果,10\n苹果醋,20\n香蕉,30\n红苹果,40\n",
	), 0o600))

	db := newDialectTestDB(t)
	loader := NewTableLoader(nil, nil, nil, db, "dialect-filters")
	defer loader.Cleanup(context.Background())

	schema, err := loader.loadFromCSV(context.Background(), path, "k_filters")
	require.NoError(t, err)

	contains := "苹果"
	result, err := loader.Query(context.Background(), schema, TableQuery{
		Where: []TableFilter{{Field: "名称", Op: "contains", Value: &contains}},
	})
	require.NoError(t, err)
	rows, _ := result.Data["rows"].([]map[string]string)
	require.Len(t, rows, 3)

	result, err = loader.Query(context.Background(), schema, TableQuery{
		Where: []TableFilter{{Field: "名称", Op: "starts_with", Value: &contains}},
	})
	require.NoError(t, err)
	rows, _ = result.Data["rows"].([]map[string]string)
	require.Len(t, rows, 2, "starts_with must anchor at the first character")
	require.Equal(t, "苹果", rows[0]["名称"])
	require.Equal(t, "苹果醋", rows[1]["名称"])

	result, err = loader.Query(context.Background(), schema, TableQuery{Limit: 2, Offset: 2})
	require.NoError(t, err)
	rows, _ = result.Data["rows"].([]map[string]string)
	require.Len(t, rows, 2)
	require.Equal(t, "香蕉", rows[0]["名称"], "pagination must follow load order")
	require.Equal(t, "红苹果", rows[1]["名称"])
}

func TestSQLiteDialectDescribesOnSingleConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "single.csv")
	require.NoError(t, os.WriteFile(path, []byte("a,b\n1,2\n"), 0o600))

	db := newDialectTestDB(t)
	loader := NewTableLoader(nil, nil, nil, db, "dialect-describe")
	defer loader.Cleanup(context.Background())

	_, err := loader.loadFromCSV(context.Background(), path, "k_describe")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	columns, count, err := loader.dialect.Describe(ctx, db, "k_describe")
	require.NoError(t, err, "schema reading must release the only connection before COUNT")
	require.Equal(t, []string{"a", "b", excelSheetNameColumn}, columnNames(&TableSchema{Columns: columns}))
	require.EqualValues(t, 1, count)
}

func TestSQLiteDialectAggregatesAndGrouping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sales.csv")
	require.NoError(t, os.WriteFile(path, []byte(
		"地区,金额\n华东,10.5\n华南,20\n华东,4.5\n",
	), 0o600))

	db := newDialectTestDB(t)
	loader := NewTableLoader(nil, nil, nil, db, "dialect-agg")
	defer loader.Cleanup(context.Background())

	schema, err := loader.loadFromCSV(context.Background(), path, "k_agg")
	require.NoError(t, err)

	result, err := loader.Query(context.Background(), schema, TableQuery{
		GroupBy:    []TableGroup{{Field: "地区"}},
		Aggregates: []TableAggregate{{Fn: "sum", Field: "金额"}},
		OrderBy:    []TableOrder{{Field: "sum_金额", Numeric: true, Dir: "desc"}},
	})
	require.NoError(t, err)
	rows, _ := result.Data["rows"].([]map[string]string)
	require.Len(t, rows, 2)
	require.Equal(t, "华南", rows[0]["地区"], "descending numeric order")
	require.Equal(t, "20", rows[0]["sum_金额"])
	require.Equal(t, "华东", rows[1]["地区"])
	require.Equal(t, "15", rows[1]["sum_金额"])
}
