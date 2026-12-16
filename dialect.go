package olympian

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// Dialect generates the SQL for one database engine. Use Postgres(), MySQL() or SQLite().
type Dialect interface {
	BuildCreateTable(tb *TableBuilder) string
	BuildModifyTable(tb *TableBuilder) []string
	BuildDropTable(tableName string) string
	BuildDropColumn(tableName, columnName string) string
	GetDataType(column *Column) string
	BuildIndexStatements(tb *TableBuilder) []string
	Placeholder(n int) string
}

// PostgresDialect generates PostgreSQL SQL.
type PostgresDialect struct{}

// MySQLDialect generates MySQL SQL.
type MySQLDialect struct{}

// SQLiteDialect generates SQLite SQL.
type SQLiteDialect struct{}

// TransactionalDDL reports whether schema changes can be rolled back, so the
// migrator runs each migration in one transaction. MySQL commits DDL implicitly.
func (d *PostgresDialect) TransactionalDDL() bool { return true }

// TransactionalDDL returns false: MySQL commits DDL implicitly.
func (d *MySQLDialect) TransactionalDDL() bool { return false }

// TransactionalDDL returns true: SQLite can roll back schema changes.
func (d *SQLiteDialect) TransactionalDDL() bool { return true }

// transactionalDDL checks the optional TransactionalDDL method, so custom
// Dialects written before v1.6 keep compiling (and run without a transaction).
func transactionalDDL(d Dialect) bool {
	t, ok := d.(interface{ TransactionalDDL() bool })
	return ok && t.TransactionalDDL()
}

var reservedKeywords = map[string]bool{
	// SQL clauses and DML
	"select": true, "from": true, "where": true, "join": true, "on": true,
	"insert": true, "update": true, "delete": true, "into": true, "create": true,
	"alter": true, "drop": true, "truncate": true, "replace": true,

	// Logical operators
	"and": true, "or": true, "not": true, "like": true, "in": true,
	"between": true, "is": true, "exists": true, "having": true,

	// Sorting and grouping
	"order": true, "group": true, "by": true, "asc": true, "desc": true,
	"limit": true, "offset": true, "distinct": true,

	// Joins
	"inner": true, "outer": true, "left": true, "right": true, "cross": true,
	"natural": true, "using": true,

	// Set operations
	"union": true, "intersect": true, "except": true, "all": true,

	// Conditional
	"case": true, "when": true, "then": true, "else": true,

	// Constraints and keys
	"primary": true, "foreign": true, "key": true, "index": true,
	"references": true, "constraint": true, "unique": true, "check": true,
	"default": true, "null": true,

	// Table/column keywords
	"table": true, "column": true, "add": true, "modify": true,

	// Referential actions
	"cascade": true, "restrict": true, "set": true,

	// Transaction keywords
	"begin": true, "commit": true, "rollback": true, "start": true, "end": true,

	// Window functions and analytics
	"window": true, "over": true, "partition": true, "row": true, "rows": true,
	"range": true, "rank": true, "filter": true, "recursive": true, "with": true,

	// Types and casting
	"cast": true, "interval": true, "some": true, "any": true,

	// Common column names that are reserved
	"type": true, "user": true, "role": true, "status": true, "name": true,
	"value": true, "values": true, "usage": true, "action": true, "comment": true,
	"date": true, "time": true, "timestamp": true, "year": true, "month": true,
	"day": true, "hour": true, "minute": true, "second": true, "position": true,
	"level": true, "mode": true, "system": true, "session": true, "language": true,
	"domain": true, "scope": true, "state": true, "zone": true, "data": true,
	"number": true, "result": true, "size": true, "source": true, "work": true,
	"read": true, "write": true, "input": true, "output": true, "option": true,
	"open": true, "close": true, "release": true, "call": true, "signal": true,

	// Misc reserved
	"collate": true, "escape": true, "grant": true, "revoke": true,
}

func escapeIdentifier(name string, dialect Dialect) string {
	if reservedKeywords[strings.ToLower(name)] {
		switch dialect.(type) {
		case *MySQLDialect:
			return fmt.Sprintf("`%s`", name)
		case *PostgresDialect, *SQLiteDialect:
			return fmt.Sprintf(`"%s"`, name)
		}
	}
	return name
}

// escapeColumnName escapes a column name if it is a reserved keyword.
func escapeColumnName(name string, dialect Dialect) string {
	return escapeIdentifier(name, dialect)
}

// escapeTableName escapes a table name if it is a reserved keyword.
func escapeTableName(name string, dialect Dialect) string {
	return escapeIdentifier(name, dialect)
}

// escapeColumnList escapes each column name in a list and joins them with ", ".
func escapeColumnList(columns []string, dialect Dialect) string {
	escaped := make([]string, len(columns))
	for i, col := range columns {
		escaped[i] = escapeColumnName(col, dialect)
	}
	return strings.Join(escaped, ", ")
}

// defaultSQL renders a column's default value for a DEFAULT clause, or "" if
// it has none. A raw default wins and is never quoted.
func defaultSQL(col *Column, dialect Dialect) string {
	if col.defaultRaw != nil {
		return *col.defaultRaw
	}
	if col.defaultValue == nil {
		return ""
	}
	if col.dataType == "boolean" || col.dataType == "integer" || col.dataType == "bigint" {
		return *col.defaultValue
	}
	return quoteLiteral(*col.defaultValue, dialect)
}

// quoteLiteral renders s as a SQL string literal, doubling single quotes (and,
// on MySQL, escaping backslashes, which it treats as escapes by default).
func quoteLiteral(s string, dialect Dialect) string {
	if _, isMySQL := dialect.(*MySQLDialect); isMySQL {
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// maxIdentifierLen is the shortest identifier limit across dialects
// (Postgres truncates at 63 bytes, MySQL rejects over 64).
const maxIdentifierLen = 63

// autoIndexName builds idx_<table>_<cols>. Names over the limit are cut and
// given a hash suffix: Postgres would otherwise truncate two long names to
// the same identifier, and IF NOT EXISTS would silently skip the second index.
func autoIndexName(table string, columns ...string) string {
	name := fmt.Sprintf("idx_%s_%s", table, strings.Join(columns, "_"))
	if len(name) <= maxIdentifierLen {
		return name
	}
	h := fnv.New32a()
	h.Write([]byte(name))
	return fmt.Sprintf("%s_%08x", name[:maxIdentifierLen-9], h.Sum32())
}

// primaryKeyName returns the table-level primary key's constraint name.
func primaryKeyName(tb *TableBuilder) string {
	if tb.primaryKey.name != "" {
		return tb.primaryKey.name
	}
	return "pk_" + tb.tableName
}

// buildPrimaryKeyConstraint renders a table-level PRIMARY KEY clause for
// CREATE TABLE, or "" if the table has none.
func buildPrimaryKeyConstraint(tb *TableBuilder, dialect Dialect) string {
	if tb.primaryKey == nil {
		return ""
	}
	return fmt.Sprintf("  CONSTRAINT %s PRIMARY KEY (%s)", primaryKeyName(tb), escapeColumnList(tb.primaryKey.columns, dialect))
}

// buildAlterAddPrimaryKey renders ALTER TABLE ... ADD CONSTRAINT ... PRIMARY KEY.
func buildAlterAddPrimaryKey(tb *TableBuilder, dialect Dialect) string {
	return fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s PRIMARY KEY (%s)",
		escapeTableName(tb.tableName, dialect), primaryKeyName(tb), escapeColumnList(tb.primaryKey.columns, dialect))
}

// buildCompositeIndexSQL renders a CompIndex/IndexExpr as a CREATE INDEX
// statement and returns it with the index's resolved name.
func buildCompositeIndexSQL(tb *TableBuilder, ci *CompositeIndex, dialect Dialect) (name, query string) {
	name = ci.name
	if name == "" {
		name = autoIndexName(tb.tableName, ci.columns...)
	}
	create := "CREATE INDEX"
	if ci.unique {
		create = "CREATE UNIQUE INDEX"
	}
	if _, isMySQL := dialect.(*MySQLDialect); !isMySQL {
		create += " IF NOT EXISTS" // MySQL checks information_schema instead
	}
	query = fmt.Sprintf("%s %s ON %s (%s)", create, name, escapeTableName(tb.tableName, dialect), buildCompositeIndexColumns(ci, dialect))
	if ci.where != "" {
		query += " WHERE " + ci.where
	}
	return name, query
}

// buildCompositeIndexColumns renders a composite index's column list, appending
// " DESC" to any column marked descending. Expression entries are written
// verbatim (each in its own parentheses on MySQL, as functional key parts).
func buildCompositeIndexColumns(ci *CompositeIndex, dialect Dialect) string {
	_, isMySQL := dialect.(*MySQLDialect)
	parts := make([]string, len(ci.columns))
	for i, col := range ci.columns {
		s := escapeColumnName(col, dialect)
		if ci.expr {
			s = col
			if isMySQL {
				s = "(" + col + ")"
			}
		}
		if ci.desc[col] {
			s += " DESC"
		}
		parts[i] = s
	}
	return strings.Join(parts, ", ")
}

// buildFKConstraint generates a foreign key constraint clause for CREATE TABLE statements.
func buildFKConstraint(tableName string, col *Column, dialect Dialect, named bool) string {
	var fkDef string
	if named {
		fkDef = fmt.Sprintf("  CONSTRAINT fk_%s_%s FOREIGN KEY (%s) REFERENCES %s(%s)",
			tableName, col.name, escapeColumnName(col.name, dialect),
			escapeTableName(col.refTable, dialect), escapeColumnName(col.refColumn, dialect))
	} else {
		fkDef = fmt.Sprintf("  FOREIGN KEY (%s) REFERENCES %s(%s)",
			escapeColumnName(col.name, dialect), escapeTableName(col.refTable, dialect), escapeColumnName(col.refColumn, dialect))
	}
	if col.onDelete != "" {
		fkDef += fmt.Sprintf(" ON DELETE %s", strings.ToUpper(col.onDelete))
	}
	if col.onUpdate != "" {
		fkDef += fmt.Sprintf(" ON UPDATE %s", strings.ToUpper(col.onUpdate))
	}
	return fkDef
}

// buildFKConstraintFromFK generates a foreign key constraint clause from a ForeignKey struct.
func buildFKConstraintFromFK(tableName string, fk *ForeignKey, dialect Dialect, named bool) string {
	cols := escapeColumnList(fk.columns, dialect)
	refCols := escapeColumnList(fk.refColumns, dialect)

	var fkDef string
	if named {
		fkDef = fmt.Sprintf("  CONSTRAINT fk_%s_%s FOREIGN KEY (%s) REFERENCES %s(%s)",
			tableName, fk.columns[0], cols,
			escapeTableName(fk.refTable, dialect), refCols)
	} else {
		fkDef = fmt.Sprintf("  FOREIGN KEY (%s) REFERENCES %s(%s)",
			cols, escapeTableName(fk.refTable, dialect), refCols)
	}
	if fk.onDelete != "" {
		fkDef += fmt.Sprintf(" ON DELETE %s", strings.ToUpper(fk.onDelete))
	}
	if fk.onUpdate != "" {
		fkDef += fmt.Sprintf(" ON UPDATE %s", strings.ToUpper(fk.onUpdate))
	}
	return fkDef
}

// buildAlterAddFK generates an ALTER TABLE ADD CONSTRAINT statement for a foreign key.
func buildAlterAddFK(tableName string, col *Column, dialect Dialect) string {
	fkSQL := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT fk_%s_%s FOREIGN KEY (%s) REFERENCES %s(%s)",
		escapeTableName(tableName, dialect), tableName, col.name,
		escapeColumnName(col.name, dialect),
		escapeTableName(col.refTable, dialect), escapeColumnName(col.refColumn, dialect))
	if col.onDelete != "" {
		fkSQL += fmt.Sprintf(" ON DELETE %s", strings.ToUpper(col.onDelete))
	}
	if col.onUpdate != "" {
		fkSQL += fmt.Sprintf(" ON UPDATE %s", strings.ToUpper(col.onUpdate))
	}
	return fkSQL
}

// buildAlterAddFKFromFK generates an ALTER TABLE ADD CONSTRAINT from a ForeignKey struct.
func buildAlterAddFKFromFK(tableName string, fk *ForeignKey, dialect Dialect) string {
	cols := escapeColumnList(fk.columns, dialect)
	refCols := escapeColumnList(fk.refColumns, dialect)

	fkSQL := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT fk_%s_%s FOREIGN KEY (%s) REFERENCES %s(%s)",
		escapeTableName(tableName, dialect), tableName, fk.columns[0], cols,
		escapeTableName(fk.refTable, dialect), refCols)
	if fk.onDelete != "" {
		fkSQL += fmt.Sprintf(" ON DELETE %s", strings.ToUpper(fk.onDelete))
	}
	if fk.onUpdate != "" {
		fkSQL += fmt.Sprintf(" ON UPDATE %s", strings.ToUpper(fk.onUpdate))
	}
	return fkSQL
}

// GetDataType maps a column to its SQL type.
func (d *PostgresDialect) GetDataType(col *Column) string {
	switch col.dataType {
	case "uuid":
		return "UUID"
	case "ulid":
		return "CHAR(26)"
	case "string":
		length := 255
		if col.length > 0 {
			length = col.length
		}
		return fmt.Sprintf("VARCHAR(%d)", length)
	case "char":
		length := 1
		if col.length > 0 {
			length = col.length
		}
		return fmt.Sprintf("CHAR(%d)", length)
	case "text", "mediumtext", "longtext":
		return "TEXT"
	case "tinyint":
		return "SMALLINT"
	case "smallint":
		return "SMALLINT"
	case "mediumint":
		return "INTEGER"
	case "integer":
		if col.autoIncrement {
			return "SERIAL"
		}
		return "INTEGER"
	case "bigint":
		if col.autoIncrement {
			return "BIGSERIAL"
		}
		return "BIGINT"
	case "float":
		return "REAL"
	case "double":
		return "DOUBLE PRECISION"
	case "boolean":
		return "BOOLEAN"
	case "timestamp":
		return "TIMESTAMP"
	case "timestamptz":
		return "TIMESTAMPTZ"
	case "date":
		return "DATE"
	case "time":
		return "TIME"
	case "year":
		return "INTEGER"
	case "json":
		return "JSONB"
	case "binary":
		return "BYTEA"
	case "enum":
		return "VARCHAR(255)"
	default:
		if strings.HasPrefix(col.dataType, "decimal") {
			return "DECIMAL" + strings.TrimPrefix(col.dataType, "decimal")
		}
		return col.dataType
	}
}

// BuildCreateTable returns the CREATE TABLE statement for tb.
func (d *PostgresDialect) BuildCreateTable(tb *TableBuilder) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (", escapeTableName(tb.tableName, d)))

	var columnDefs []string
	for _, col := range tb.columns {
		def := fmt.Sprintf("  %s %s", escapeColumnName(col.name, d), d.GetDataType(col))

		if col.primary {
			def += " PRIMARY KEY"
		}
		if !col.nullable {
			def += " NOT NULL"
		}
		if col.unique && !col.primary {
			def += " UNIQUE"
		}
		if dv := defaultSQL(col, d); dv != "" {
			def += " DEFAULT " + dv
		}
		columnDefs = append(columnDefs, def)

		// Add CHECK constraint for enum types
		if col.dataType == "enum" && len(col.enumValues) > 0 {
			var enumVals []string
			for _, v := range col.enumValues {
				enumVals = append(enumVals, quoteLiteral(v, d))
			}
			checkConstraint := fmt.Sprintf("  CONSTRAINT chk_%s_%s CHECK (%s IN (%s))",
				tb.tableName, col.name, escapeColumnName(col.name, d), strings.Join(enumVals, ", "))
			columnDefs = append(columnDefs, checkConstraint)
		}
	}

	// Add inline foreign keys defined on columns
	for _, col := range tb.columns {
		if col.refTable != "" && col.refColumn != "" {
			columnDefs = append(columnDefs, buildFKConstraint(tb.tableName, col, d, true))
		}
	}

	// Add foreign keys defined using Foreign()
	for _, fk := range tb.foreignKeys {
		columnDefs = append(columnDefs, buildFKConstraintFromFK(tb.tableName, fk, d, true))
	}

	if pk := buildPrimaryKeyConstraint(tb, d); pk != "" {
		columnDefs = append(columnDefs, pk)
	}

	// Add composite unique constraints
	for _, uc := range tb.uniqueConstraints {
		constraintName := uc.name
		if constraintName == "" {
			constraintName = fmt.Sprintf("uq_%s_%s", tb.tableName, strings.Join(uc.columns, "_"))
		}
		ucDef := fmt.Sprintf("  CONSTRAINT %s UNIQUE (%s)", constraintName, escapeColumnList(uc.columns, d))
		columnDefs = append(columnDefs, ucDef)
	}

	parts = append(parts, strings.Join(columnDefs, ",\n"))
	parts = append(parts, ");")

	return strings.Join(parts, "\n")
}

// BuildModifyTable returns the ALTER TABLE statements for tb.
func (d *PostgresDialect) BuildModifyTable(tb *TableBuilder) []string {
	var sqls []string
	escapedTable := escapeTableName(tb.tableName, d)
	for _, col := range tb.columns {
		if col.isChange {
			// PostgreSQL requires separate statements for type, nullability, and default
			colName := escapeColumnName(col.name, d)

			// Change the data type
			sqls = append(sqls, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s",
				escapedTable, colName, d.GetDataType(col)))

			// Change nullability
			if col.nullable {
				sqls = append(sqls, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL",
					escapedTable, colName))
			} else {
				sqls = append(sqls, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL",
					escapedTable, colName))
			}

			// Change default
			if dv := defaultSQL(col, d); dv != "" {
				sqls = append(sqls, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s",
					escapedTable, colName, dv))
			}

			// Handle foreign key on changed column: drop old FK and re-add
			if col.refTable != "" && col.refColumn != "" {
				sqls = append(sqls, fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT IF EXISTS fk_%s_%s",
					escapedTable, tb.tableName, col.name))
				sqls = append(sqls, buildAlterAddFK(tb.tableName, col, d))
			}
		} else {
			query := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s",
				escapedTable, escapeColumnName(col.name, d), d.GetDataType(col))

			if !col.nullable {
				query += " NOT NULL"
			}
			if dv := defaultSQL(col, d); dv != "" {
				query += " DEFAULT " + dv
			}
			sqls = append(sqls, query)

			// Add CHECK constraint for enum types
			if col.dataType == "enum" && len(col.enumValues) > 0 {
				var enumVals []string
				for _, v := range col.enumValues {
					enumVals = append(enumVals, quoteLiteral(v, d))
				}
				checkConstraint := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT chk_%s_%s CHECK (%s IN (%s))",
					escapedTable, tb.tableName, col.name, escapeColumnName(col.name, d), strings.Join(enumVals, ", "))
				sqls = append(sqls, checkConstraint)
			}

			// Add foreign key constraint for inline references
			if col.refTable != "" && col.refColumn != "" {
				sqls = append(sqls, buildAlterAddFK(tb.tableName, col, d))
			}
		}
	}

	if tb.primaryKey != nil {
		sqls = append(sqls, buildAlterAddPrimaryKey(tb, d))
	}

	// Add foreign keys defined using Foreign()
	for _, fk := range tb.foreignKeys {
		sqls = append(sqls, buildAlterAddFKFromFK(tb.tableName, fk, d))
	}

	return sqls
}

// BuildDropTable returns the DROP TABLE statement for tableName.
func (d *PostgresDialect) BuildDropTable(tableName string) string {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", escapeTableName(tableName, d))
}

// BuildDropColumn returns the statement that drops columnName from tableName.
func (d *PostgresDialect) BuildDropColumn(tableName, columnName string) string {
	return fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", escapeTableName(tableName, d), escapeColumnName(columnName, d))
}

// BuildIndexStatements returns the CREATE INDEX statements for tb.
func (d *PostgresDialect) BuildIndexStatements(tb *TableBuilder) []string {
	var sqls []string
	for _, col := range tb.columns {
		if col.hasIndex {
			indexName := col.indexName
			if indexName == "" {
				indexName = autoIndexName(tb.tableName, col.name)
			}
			sql := fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s)",
				indexName, escapeTableName(tb.tableName, d), escapeColumnName(col.name, d))
			sqls = append(sqls, sql)
		}
	}
	for _, ci := range tb.compositeIndexes {
		_, sql := buildCompositeIndexSQL(tb, ci, d)
		sqls = append(sqls, sql)
	}
	return sqls
}

// Placeholder returns the bind parameter for the nth argument.
func (d *PostgresDialect) Placeholder(n int) string {
	return fmt.Sprintf("$%d", n)
}

// GetDataType maps a column to its SQL type.
func (d *MySQLDialect) GetDataType(col *Column) string {
	var baseType string
	switch col.dataType {
	case "uuid":
		return "CHAR(36) CHARACTER SET ascii COLLATE ascii_general_ci"
	case "ulid":
		return "CHAR(26) CHARACTER SET ascii COLLATE ascii_general_ci"
	case "string":
		length := 255
		if col.length > 0 {
			length = col.length
		}
		baseType = fmt.Sprintf("VARCHAR(%d)", length)
	case "char":
		length := 1
		if col.length > 0 {
			length = col.length
		}
		baseType = fmt.Sprintf("CHAR(%d)", length)
	case "text":
		baseType = "TEXT"
	case "mediumtext":
		baseType = "MEDIUMTEXT"
	case "longtext":
		baseType = "LONGTEXT"
	case "tinyint":
		baseType = "TINYINT"
	case "smallint":
		baseType = "SMALLINT"
	case "mediumint":
		baseType = "MEDIUMINT"
	case "integer":
		baseType = "INT"
	case "bigint":
		baseType = "BIGINT"
	case "float":
		baseType = "FLOAT"
	case "double":
		baseType = "DOUBLE"
	case "boolean":
		return "TINYINT(1)"
	case "timestamp", "timestamptz":
		return "TIMESTAMP"
	case "date":
		return "DATE"
	case "time":
		return "TIME"
	case "year":
		return "YEAR"
	case "json":
		return "JSON"
	case "binary":
		return "BLOB"
	case "enum":
		if len(col.enumValues) > 0 {
			var enumVals []string
			for _, v := range col.enumValues {
				enumVals = append(enumVals, quoteLiteral(v, d))
			}
			return fmt.Sprintf("ENUM(%s)", strings.Join(enumVals, ", "))
		}
		return "VARCHAR(255)"
	default:
		if strings.HasPrefix(col.dataType, "decimal") {
			baseType = "DECIMAL" + strings.TrimPrefix(col.dataType, "decimal")
		} else {
			baseType = col.dataType
		}
	}
	if col.unsigned {
		baseType += " UNSIGNED"
	}
	return baseType
}

// BuildCreateTable returns the CREATE TABLE statement for tb.
func (d *MySQLDialect) BuildCreateTable(tb *TableBuilder) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (", escapeTableName(tb.tableName, d)))

	var columnDefs []string
	for _, col := range tb.columns {
		def := fmt.Sprintf("  %s %s", escapeColumnName(col.name, d), d.GetDataType(col))

		if col.autoIncrement {
			def += " AUTO_INCREMENT"
		}
		if col.primary {
			def += " PRIMARY KEY"
		}
		if !col.nullable {
			def += " NOT NULL"
		}
		if col.unique && !col.primary {
			def += " UNIQUE"
		}
		if dv := defaultSQL(col, d); dv != "" {
			def += " DEFAULT " + dv
		}
		if col.comment != "" {
			def += " COMMENT " + quoteLiteral(col.comment, d)
		}
		columnDefs = append(columnDefs, def)
	}

	// Add inline foreign keys defined on columns
	for _, col := range tb.columns {
		if col.refTable != "" && col.refColumn != "" {
			columnDefs = append(columnDefs, buildFKConstraint(tb.tableName, col, d, true))
		}
	}

	// Add foreign keys defined using Foreign()
	for _, fk := range tb.foreignKeys {
		columnDefs = append(columnDefs, buildFKConstraintFromFK(tb.tableName, fk, d, true))
	}

	if pk := buildPrimaryKeyConstraint(tb, d); pk != "" {
		columnDefs = append(columnDefs, pk)
	}

	// Add composite unique constraints
	for _, uc := range tb.uniqueConstraints {
		constraintName := uc.name
		if constraintName == "" {
			constraintName = fmt.Sprintf("uq_%s_%s", tb.tableName, strings.Join(uc.columns, "_"))
		}
		ucDef := fmt.Sprintf("  CONSTRAINT %s UNIQUE (%s)", constraintName, escapeColumnList(uc.columns, d))
		columnDefs = append(columnDefs, ucDef)
	}

	parts = append(parts, strings.Join(columnDefs, ",\n"))
	parts = append(parts, ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;")

	return strings.Join(parts, "\n")
}

// BuildModifyTable returns the ALTER TABLE statements for tb.
func (d *MySQLDialect) BuildModifyTable(tb *TableBuilder) []string {
	var sqls []string
	escapedTable := escapeTableName(tb.tableName, d)
	for _, col := range tb.columns {
		var query string
		if col.isChange {
			query = fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s %s",
				escapedTable, escapeColumnName(col.name, d), d.GetDataType(col))
		} else {
			query = fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s",
				escapedTable, escapeColumnName(col.name, d), d.GetDataType(col))
		}

		if !col.nullable {
			query += " NOT NULL"
		} else if col.isChange {
			query += " NULL"
		}
		if dv := defaultSQL(col, d); dv != "" {
			query += " DEFAULT " + dv
		}
		if col.afterColumn != nil {
			query += fmt.Sprintf(" AFTER %s", escapeColumnName(*col.afterColumn, d))
		}
		if col.firstColumn {
			query += " FIRST"
		}
		if col.comment != "" {
			query += " COMMENT " + quoteLiteral(col.comment, d)
		}
		sqls = append(sqls, query)

		// Add foreign key constraint for inline references
		if col.refTable != "" && col.refColumn != "" {
			// Any existing FK on a changed column is dropped by Modify before
			// these statements run (MySQL has no DROP FOREIGN KEY IF EXISTS).
			sqls = append(sqls, buildAlterAddFK(tb.tableName, col, d))
		}
	}

	if tb.primaryKey != nil {
		sqls = append(sqls, buildAlterAddPrimaryKey(tb, d))
	}

	// Add foreign keys defined using Foreign()
	for _, fk := range tb.foreignKeys {
		sqls = append(sqls, buildAlterAddFKFromFK(tb.tableName, fk, d))
	}

	return sqls
}

// BuildDropTable returns the DROP TABLE statement for tableName.
func (d *MySQLDialect) BuildDropTable(tableName string) string {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s", escapeTableName(tableName, d))
}

// BuildDropColumn returns the statement that drops columnName from tableName.
func (d *MySQLDialect) BuildDropColumn(tableName, columnName string) string {
	return fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", escapeTableName(tableName, d), escapeColumnName(columnName, d))
}

// BuildIndexStatements returns the CREATE INDEX statements for tb.
func (d *MySQLDialect) BuildIndexStatements(tb *TableBuilder) []string {
	stmts := d.indexStatements(tb)
	sqls := make([]string, len(stmts))
	for i, s := range stmts {
		sqls[i] = s.sql
	}
	return sqls
}

// mysqlIndexStmt pairs an index's resolved name with its CREATE SQL so the
// executor can pre-check existence (MySQL has no CREATE INDEX IF NOT EXISTS).
type mysqlIndexStmt struct {
	name string
	sql  string
}

func (d *MySQLDialect) indexStatements(tb *TableBuilder) []mysqlIndexStmt {
	var stmts []mysqlIndexStmt
	for _, col := range tb.columns {
		if col.hasIndex {
			indexName := col.indexName
			if indexName == "" {
				indexName = autoIndexName(tb.tableName, col.name)
			}
			sql := fmt.Sprintf("CREATE INDEX %s ON %s (%s)",
				indexName, escapeTableName(tb.tableName, d), escapeColumnName(col.name, d))
			stmts = append(stmts, mysqlIndexStmt{name: indexName, sql: sql})
		}
	}
	for _, ci := range tb.compositeIndexes {
		name, sql := buildCompositeIndexSQL(tb, ci, d)
		stmts = append(stmts, mysqlIndexStmt{name: name, sql: sql})
	}
	return stmts
}

// ExecuteIndexStatements creates indexes idempotently on MySQL by checking
// information_schema.statistics first (MySQL lacks CREATE INDEX IF NOT EXISTS).
func (d *MySQLDialect) ExecuteIndexStatements(db execer, tb *TableBuilder) error {
	for _, stmt := range d.indexStatements(tb) {
		var exists int
		err := db.QueryRow(
			`SELECT COUNT(1) FROM information_schema.statistics
			 WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`,
			tb.tableName, stmt.name,
		).Scan(&exists)
		if err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		if _, err := db.Exec(stmt.sql); err != nil {
			return err
		}
	}
	return nil
}

// Placeholder returns the bind parameter for the nth argument.
func (d *MySQLDialect) Placeholder(_ int) string {
	return "?"
}

// GetDataType maps a column to its SQL type.
func (d *SQLiteDialect) GetDataType(col *Column) string {
	switch col.dataType {
	case "uuid", "ulid", "string", "char", "text", "mediumtext", "longtext":
		return "TEXT"
	case "tinyint", "smallint", "mediumint", "integer", "bigint":
		return "INTEGER"
	case "float", "double":
		return "REAL"
	case "boolean":
		return "INTEGER"
	case "timestamp", "timestamptz", "date", "time", "year":
		return "TEXT"
	case "json":
		return "TEXT"
	case "binary":
		return "BLOB"
	case "enum":
		return "TEXT"
	default:
		if strings.HasPrefix(col.dataType, "decimal") {
			return "REAL"
		}
		return "TEXT"
	}
}

// BuildCreateTable returns the CREATE TABLE statement for tb.
func (d *SQLiteDialect) BuildCreateTable(tb *TableBuilder) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (", escapeTableName(tb.tableName, d)))

	var columnDefs []string
	for _, col := range tb.columns {
		def := fmt.Sprintf("  %s %s", escapeColumnName(col.name, d), d.GetDataType(col))

		if col.primary {
			def += " PRIMARY KEY"
			if col.autoIncrement {
				def += " AUTOINCREMENT"
			}
		}
		if !col.nullable {
			def += " NOT NULL"
		}
		if col.unique && !col.primary {
			def += " UNIQUE"
		}
		if dv := defaultSQL(col, d); dv != "" {
			def += " DEFAULT " + dv
		}

		// Add CHECK constraint for enum types inline
		if col.dataType == "enum" && len(col.enumValues) > 0 {
			var enumVals []string
			for _, v := range col.enumValues {
				enumVals = append(enumVals, quoteLiteral(v, d))
			}
			def += fmt.Sprintf(" CHECK (%s IN (%s))", escapeColumnName(col.name, d), strings.Join(enumVals, ", "))
		}

		columnDefs = append(columnDefs, def)
	}

	// Add inline foreign keys defined on columns
	for _, col := range tb.columns {
		if col.refTable != "" && col.refColumn != "" {
			columnDefs = append(columnDefs, buildFKConstraint(tb.tableName, col, d, false))
		}
	}

	// Add foreign keys defined using Foreign()
	for _, fk := range tb.foreignKeys {
		columnDefs = append(columnDefs, buildFKConstraintFromFK(tb.tableName, fk, d, false))
	}

	if pk := buildPrimaryKeyConstraint(tb, d); pk != "" {
		columnDefs = append(columnDefs, pk)
	}

	// Add composite unique constraints
	for _, uc := range tb.uniqueConstraints {
		constraintName := uc.name
		if constraintName == "" {
			constraintName = fmt.Sprintf("uq_%s_%s", tb.tableName, strings.Join(uc.columns, "_"))
		}
		ucDef := fmt.Sprintf("  CONSTRAINT %s UNIQUE (%s)", constraintName, escapeColumnList(uc.columns, d))
		columnDefs = append(columnDefs, ucDef)
	}

	parts = append(parts, strings.Join(columnDefs, ",\n"))
	parts = append(parts, ");")

	return strings.Join(parts, "\n")
}

// BuildModifyTable returns the ALTER TABLE statements for tb.
func (d *SQLiteDialect) BuildModifyTable(tb *TableBuilder) []string {
	var sqls []string
	escapedTable := escapeTableName(tb.tableName, d)
	for _, col := range tb.columns {
		if col.isChange {
			// SQLite does not support modifying columns directly
			// This requires table recreation which is not currently supported
			sqls = append(sqls, fmt.Sprintf("-- ERROR: SQLite does not support MODIFY COLUMN for '%s'. Manual table recreation required.", col.name))
			continue
		}

		query := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s",
			escapedTable, escapeColumnName(col.name, d), d.GetDataType(col))

		if !col.nullable {
			query += " NOT NULL"
		}
		if dv := defaultSQL(col, d); dv != "" {
			query += " DEFAULT " + dv
		}

		// Add CHECK constraint for enum types inline
		if col.dataType == "enum" && len(col.enumValues) > 0 {
			var enumVals []string
			for _, v := range col.enumValues {
				enumVals = append(enumVals, quoteLiteral(v, d))
			}
			query += fmt.Sprintf(" CHECK (%s IN (%s))", escapeColumnName(col.name, d), strings.Join(enumVals, ", "))
		}

		sqls = append(sqls, query)

		// SQLite does not support adding foreign key constraints via ALTER TABLE
		if col.refTable != "" && col.refColumn != "" {
			sqls = append(sqls, fmt.Sprintf("-- WARNING: SQLite does not support adding foreign keys via ALTER TABLE for column '%s'. Foreign key must be defined at table creation.", col.name))
		}
	}
	if tb.primaryKey != nil {
		sqls = append(sqls, "-- WARNING: SQLite does not support adding a primary key via ALTER TABLE. It must be defined at table creation.")
	}
	return sqls
}

// BuildDropTable returns the DROP TABLE statement for tableName.
func (d *SQLiteDialect) BuildDropTable(tableName string) string {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s", escapeTableName(tableName, d))
}

// BuildDropColumn returns the statement that drops columnName from tableName.
func (d *SQLiteDialect) BuildDropColumn(tableName, columnName string) string {
	return fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", escapeTableName(tableName, d), escapeColumnName(columnName, d))
}

// BuildIndexStatements returns the CREATE INDEX statements for tb.
func (d *SQLiteDialect) BuildIndexStatements(tb *TableBuilder) []string {
	var sqls []string
	for _, col := range tb.columns {
		if col.hasIndex {
			indexName := col.indexName
			if indexName == "" {
				indexName = autoIndexName(tb.tableName, col.name)
			}
			sql := fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s)",
				indexName, escapeTableName(tb.tableName, d), escapeColumnName(col.name, d))
			sqls = append(sqls, sql)
		}
	}
	for _, ci := range tb.compositeIndexes {
		_, sql := buildCompositeIndexSQL(tb, ci, d)
		sqls = append(sqls, sql)
	}
	return sqls
}

// Placeholder returns the bind parameter for the nth argument.
func (d *SQLiteDialect) Placeholder(_ int) string {
	return "?"
}
