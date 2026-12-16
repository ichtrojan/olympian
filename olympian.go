// Package olympian is a database migration library with a fluent schema
// builder for PostgreSQL, MySQL and SQLite, built on database/sql.
//
// Migrations are registered with RegisterMigration and run with a Migrator:
//
//	olympian.RegisterMigration(olympian.Migration{
//		Name: "1700000000_create_users",
//		Up: func() error {
//			return olympian.Table("users").Create(func() {
//				olympian.Uuid("id").Primary()
//				olympian.String("email").Unique()
//				olympian.TimestampTz("created_at").UseCurrent()
//			})
//		},
//		Down: func() error { return olympian.Table("users").Drop() },
//	})
//
//	m := olympian.NewMigrator(db, olympian.Postgres())
//	if err := m.Init(); err != nil { ... }
//	if err := m.Migrate(olympian.GetMigrations()); err != nil { ... }
package olympian

import (
	"database/sql"
	"fmt"
	"os"
	"sync"
)

var (
	globalDB      *sql.DB
	globalDialect Dialect
	currentTx     *sql.Tx
	currentMigr   string // name of the migration running in currentTx
	warnedGetDB   bool   // GetDB warning already printed for currentMigr
	mu            sync.RWMutex
)

// execer is satisfied by both *sql.DB and *sql.Tx, so schema helpers run on
// the migration's transaction when there is one.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// getExec returns the current executor: the running migration's transaction,
// or the *sql.DB set with SetDB.
func getExec() (execer, Dialect) {
	mu.RLock()
	defer mu.RUnlock()
	if currentTx != nil {
		return currentTx, globalDialect
	}
	return globalDB, globalDialect
}

func setTx(tx *sql.Tx, migration string) {
	mu.Lock()
	defer mu.Unlock()
	currentTx = tx
	currentMigr = migration
	warnedGetDB = false
}

// Exec runs raw SQL on the current executor, so inside a migration it joins
// the migration's transaction. Prefer it over GetDB().Exec in migrations.
func Exec(query string, args ...any) (sql.Result, error) {
	ex, _ := getExec()
	return ex.Exec(query, args...)
}

// SetDB sets the database and dialect the schema helpers use.
func SetDB(db *sql.DB, dialect Dialect) {
	mu.Lock()
	defer mu.Unlock()
	globalDB = db
	globalDialect = dialect
}

// GetDB returns the underlying *sql.DB. Inside a transactional migration, SQL
// run on it bypasses the migration's transaction; use Exec there instead.
func GetDB() (*sql.DB, Dialect) {
	mu.Lock()
	defer mu.Unlock()
	if currentTx != nil && !warnedGetDB {
		warnedGetDB = true
		fmt.Fprintf(os.Stderr, "olympian: warning: migration %s called GetDB() inside its transaction; SQL run on it bypasses the transaction. Use olympian.Exec, or set NoTransaction: true.\n", currentMigr)
	}
	return globalDB, globalDialect
}

// Migration is a named schema change with Up and Down functions.
type Migration struct {
	Name string
	Up   func() error
	Down func() error
	// NoTransaction runs the migration outside a transaction, for statements
	// such as CREATE INDEX CONCURRENTLY that Postgres refuses inside one.
	NoTransaction bool
}

// TableBuilder collects a table definition for Create or Modify. Get one from Table.
type TableBuilder struct {
	tableName         string
	columns           []*Column
	operation         string
	dialect           Dialect
	db                execer
	foreignKeys       []*ForeignKey
	uniqueConstraints []*UniqueConstraint
	compositeIndexes  []*CompositeIndex
	primaryKey        *PrimaryKeyConstraint
}

// Column is a column definition. Build one with the column helpers such as String or Integer.
type Column struct {
	name          string
	dataType      string
	nullable      bool
	primary       bool
	unique        bool
	defaultValue  *string
	defaultRaw    *string
	afterColumn   *string
	firstColumn   bool
	autoIncrement bool
	unsigned      bool
	length        int
	comment       string
	enumValues    []string
	// Foreign key fields
	refTable  string
	refColumn string
	onDelete  string
	onUpdate  string
	// Index fields
	hasIndex  bool
	indexName string
	// Change existing column
	isChange bool
}

// CompositeIndex defines a multi-column index
type CompositeIndex struct {
	columns []string
	name    string
	desc    map[string]bool
	unique  bool
	where   string
	expr    bool // columns are raw SQL expressions, written verbatim
}

// PrimaryKeyConstraint is a table-level (possibly composite) primary key.
type PrimaryKeyConstraint struct {
	columns []string
	name    string
}

// ForeignKey is a foreign key constraint declared with Foreign.
type ForeignKey struct {
	columns    []string
	refTable   string
	refColumns []string
	onDelete   string
	onUpdate   string
}

// UniqueConstraint is a multi-column unique constraint declared with Unique.
type UniqueConstraint struct {
	columns []string
	name    string
}

// Table starts a definition for the named table.
func Table(name string) *TableBuilder {
	db, dialect := getExec()
	return &TableBuilder{
		tableName:         name,
		columns:           make([]*Column, 0),
		dialect:           dialect,
		db:                db,
		foreignKeys:       make([]*ForeignKey, 0),
		uniqueConstraints: make([]*UniqueConstraint, 0),
		compositeIndexes:  make([]*CompositeIndex, 0),
	}
}

// Create creates the table from the columns and constraints declared in fn.
func (tb *TableBuilder) Create(fn func()) error {
	tb.operation = "create"
	currentBuilder = tb
	fn()

	if err := tb.validate(); err != nil {
		return err
	}
	query := tb.dialect.BuildCreateTable(tb)
	_, err := tb.db.Exec(query)
	if err != nil {
		return err
	}

	return executeIndexStatements(tb)
}

// Modify alters an existing table: columns declared in fn are added, or changed when marked with Change.
func (tb *TableBuilder) Modify(fn func()) error {
	tb.operation = "modify"
	currentBuilder = tb
	fn()

	if err := tb.validate(); err != nil {
		return err
	}
	if _, isMySQL := tb.dialect.(*MySQLDialect); isMySQL {
		// MySQL can't modify a column used by a foreign key, and has no
		// DROP FOREIGN KEY IF EXISTS: drop existing ones first; they are re-added below.
		for _, col := range tb.columns {
			if col.isChange && col.refTable != "" && col.refColumn != "" {
				if err := dropColumnForeignKeys(tb.tableName, col.name); err != nil {
					return err
				}
			}
		}
	}

	sqls := tb.dialect.BuildModifyTable(tb)
	for _, query := range sqls {
		if _, err := tb.db.Exec(query); err != nil {
			return err
		}
	}

	return executeIndexStatements(tb)
}

// indexExecutor is an optional interface a Dialect may implement to take full
// control of index statement execution (e.g. MySQL idempotency pre-checks).
type indexExecutor interface {
	ExecuteIndexStatements(db execer, tb *TableBuilder) error
}

// validate rejects definitions that would otherwise produce invalid or
// silently wrong SQL.
func (tb *TableBuilder) validate() error {
	if tb.primaryKey != nil {
		for _, col := range tb.columns {
			if col.primary {
				return fmt.Errorf("table %s: PrimaryKey(...) cannot be combined with column %s's Primary()", tb.tableName, col.name)
			}
		}
	}
	if _, isSQLite := tb.dialect.(*SQLiteDialect); isSQLite && tb.operation == "modify" {
		for _, col := range tb.columns {
			if col.isChange {
				return fmt.Errorf("table %s: SQLite cannot change column %s; recreate the table instead", tb.tableName, col.name)
			}
			if col.refTable != "" {
				return fmt.Errorf("table %s: SQLite cannot add a foreign key to existing table (column %s); define it in Create", tb.tableName, col.name)
			}
		}
		if len(tb.foreignKeys) > 0 {
			return fmt.Errorf("table %s: SQLite cannot add a foreign key to an existing table; define it in Create", tb.tableName)
		}
		if tb.primaryKey != nil {
			return fmt.Errorf("table %s: SQLite cannot add a primary key to an existing table; define it in Create", tb.tableName)
		}
	}
	_, isMySQL := tb.dialect.(*MySQLDialect)
	for _, ci := range tb.compositeIndexes {
		if ci.where != "" && isMySQL {
			return fmt.Errorf("table %s: partial indexes are not supported on MySQL", tb.tableName)
		}
		if ci.expr && ci.name == "" {
			return fmt.Errorf("table %s: IndexExpr(...) requires .Name(...)", tb.tableName)
		}
	}
	return nil
}

func executeIndexStatements(tb *TableBuilder) error {
	if ex, ok := tb.dialect.(indexExecutor); ok {
		return ex.ExecuteIndexStatements(tb.db, tb)
	}
	for _, stmt := range tb.dialect.BuildIndexStatements(tb) {
		if _, err := tb.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// PreviewCreate returns the SQL statements that would be executed by Create(),
// without actually executing them. Useful for dry-run and debugging.
func (tb *TableBuilder) PreviewCreate(fn func()) []string {
	tb.operation = "create"
	currentBuilder = tb
	fn()

	var sqls []string
	sqls = append(sqls, tb.dialect.BuildCreateTable(tb))
	sqls = append(sqls, tb.dialect.BuildIndexStatements(tb)...)
	return sqls
}

// PreviewModify returns the SQL statements that would be executed by Modify(),
// without actually executing them. Useful for dry-run and debugging.
func (tb *TableBuilder) PreviewModify(fn func()) []string {
	tb.operation = "modify"
	currentBuilder = tb
	fn()

	var sqls []string
	sqls = append(sqls, tb.dialect.BuildModifyTable(tb)...)
	sqls = append(sqls, tb.dialect.BuildIndexStatements(tb)...)
	return sqls
}

// Drop drops the table if it exists.
func (tb *TableBuilder) Drop() error {
	// For MySQL, disable foreign key checks temporarily
	if _, isMySQL := tb.dialect.(*MySQLDialect); isMySQL {
		if _, err := tb.db.Exec("SET FOREIGN_KEY_CHECKS = 0"); err != nil {
			return fmt.Errorf("failed to disable foreign key checks: %w", err)
		}
		defer func() {
			_, _ = tb.db.Exec("SET FOREIGN_KEY_CHECKS = 1")
		}()
	}

	query := tb.dialect.BuildDropTable(tb.tableName)
	_, err := tb.db.Exec(query)
	return err
}

// DropColumn drops a column, first dropping any foreign keys on it.
func (tb *TableBuilder) DropColumn(columnName string) error {
	if err := dropColumnForeignKeys(tb.tableName, columnName); err != nil {
		return err
	}
	query := tb.dialect.BuildDropColumn(tb.tableName, columnName)
	_, err := tb.db.Exec(query)
	return err
}

// DropColumns drops multiple columns from the table.
func (tb *TableBuilder) DropColumns(columnNames ...string) error {
	for _, name := range columnNames {
		if err := tb.DropColumn(name); err != nil {
			return err
		}
	}
	return nil
}

var currentBuilder *TableBuilder

// ColumnBuilder configures a column. Its methods return the builder for chaining.
type ColumnBuilder struct {
	column *Column
}

// Uuid adds a UUID column (CHAR(36) on MySQL, TEXT on SQLite).
func Uuid(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "uuid",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Ulid adds a ULID column, stored as CHAR(26).
func Ulid(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "ulid",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// String adds a VARCHAR column, 255 characters unless Length is set.
func String(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "string",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Text adds a TEXT column.
func Text(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "text",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// TinyInteger adds a TINYINT column (SMALLINT on PostgreSQL).
func TinyInteger(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "tinyint",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Integer adds an INTEGER column.
func Integer(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "integer",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// BigInteger adds a BIGINT column.
func BigInteger(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "bigint",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Boolean adds a BOOLEAN column (TINYINT(1) on MySQL).
func Boolean(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "boolean",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Decimal adds a DECIMAL(precision, scale) column.
func Decimal(name string, precision, scale int) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: fmt.Sprintf("decimal(%d,%d)", precision, scale),
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Timestamp adds a TIMESTAMP column without a time zone. See TimestampTz.
func Timestamp(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "timestamp",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// TimestampTz creates a time-zone-aware timestamp: TIMESTAMPTZ on Postgres,
// TIMESTAMP (stored as UTC) on MySQL, TEXT on SQLite.
func TimestampTz(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "timestamptz", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Date adds a DATE column.
func Date(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "date",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Json adds a JSON column (JSONB on PostgreSQL).
func Json(name string) *ColumnBuilder {
	col := &Column{
		name:     name,
		dataType: "json",
		nullable: false,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Enum adds a column restricted to values: ENUM on MySQL, a CHECK constraint elsewhere.
func Enum(name string, values ...string) *ColumnBuilder {
	col := &Column{
		name:       name,
		dataType:   "enum",
		nullable:   false,
		enumValues: values,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// SmallInteger adds a SMALLINT column.
func SmallInteger(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "smallint", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// MediumInteger adds a MEDIUMINT column (INTEGER on PostgreSQL).
func MediumInteger(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "mediumint", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// UnsignedInteger adds an unsigned INTEGER column (unsigned on MySQL only).
func UnsignedInteger(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "integer", nullable: false, unsigned: true}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// UnsignedBigInteger adds an unsigned BIGINT column (unsigned on MySQL only).
func UnsignedBigInteger(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "bigint", nullable: false, unsigned: true}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// UnsignedSmallInteger adds an unsigned SMALLINT column (unsigned on MySQL only).
func UnsignedSmallInteger(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "smallint", nullable: false, unsigned: true}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// UnsignedTinyInteger adds an unsigned TINYINT column (unsigned on MySQL only).
func UnsignedTinyInteger(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "tinyint", nullable: false, unsigned: true}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Float adds a single-precision floating-point column.
func Float(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "float", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Double adds a double-precision floating-point column.
func Double(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "double", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Char adds a fixed-length CHAR(length) column.
func Char(name string, length int) *ColumnBuilder {
	col := &Column{name: name, dataType: "char", nullable: false, length: length}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// MediumText adds a MEDIUMTEXT column (TEXT outside MySQL).
func MediumText(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "mediumtext", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// LongText adds a LONGTEXT column (TEXT outside MySQL).
func LongText(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "longtext", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Binary adds a binary column: BYTEA on PostgreSQL, BLOB elsewhere.
func Binary(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "binary", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Time adds a TIME column.
func Time(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "time", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Year adds a YEAR column (INTEGER outside MySQL).
func Year(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "year", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// ForeignId creates a UUID column with an inline foreign key reference.
// Equivalent to: Uuid("user_id").References("id").On("users")
// Usage: ForeignId("user_id").Constrained() or ForeignId("user_id").References("id").On("users")
func ForeignId(name string) *ColumnBuilder {
	col := &Column{name: name, dataType: "uuid", nullable: false}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Increments creates an auto-incrementing integer primary key column
func Increments(name string) *ColumnBuilder {
	col := &Column{
		name:          name,
		dataType:      "integer",
		nullable:      false,
		primary:       true,
		autoIncrement: true,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// BigIncrements creates an auto-incrementing bigint primary key column
func BigIncrements(name string) *ColumnBuilder {
	col := &Column{
		name:          name,
		dataType:      "bigint",
		nullable:      false,
		primary:       true,
		autoIncrement: true,
	}
	if currentBuilder != nil {
		currentBuilder.columns = append(currentBuilder.columns, col)
	}
	return &ColumnBuilder{column: col}
}

// Unique creates a composite unique constraint on multiple columns
func Unique(columns ...string) *UniqueConstraintBuilder {
	uc := &UniqueConstraint{
		columns: columns,
	}
	if currentBuilder != nil {
		currentBuilder.uniqueConstraints = append(currentBuilder.uniqueConstraints, uc)
	}
	return &UniqueConstraintBuilder{uc: uc}
}

// UniqueConstraintBuilder configures a constraint declared with Unique.
type UniqueConstraintBuilder struct {
	uc *UniqueConstraint
}

// Name sets a custom name for the unique constraint
func (ucb *UniqueConstraintBuilder) Name(name string) *UniqueConstraintBuilder {
	ucb.uc.name = name
	return ucb
}

// Timestamps adds nullable created_at and updated_at TIMESTAMP columns.
func Timestamps() {
	Timestamp("created_at").Nullable()
	Timestamp("updated_at").Nullable()
}

// TimestampsTz adds nullable, time-zone-aware created_at and updated_at columns.
func TimestampsTz() {
	TimestampTz("created_at").Nullable()
	TimestampTz("updated_at").Nullable()
}

// SoftDeletes adds a nullable deleted_at TIMESTAMP column.
func SoftDeletes() {
	Timestamp("deleted_at").Nullable()
}

// SoftDeletesTz adds a nullable, time-zone-aware deleted_at column.
func SoftDeletesTz() {
	TimestampTz("deleted_at").Nullable()
}

// Morphs adds polymorphic columns: {name}_id (UUID) and {name}_type (VARCHAR).
func Morphs(name string) {
	Uuid(name + "_id")
	String(name + "_type").Index()
}

// NullableMorphs adds nullable polymorphic columns.
func NullableMorphs(name string) {
	Uuid(name + "_id").Nullable()
	String(name + "_type").Nullable().Index()
}

// RememberToken adds a remember_token column for authentication.
func RememberToken() {
	String("remember_token").Length(100).Nullable()
}

// PrimaryKey declares a table-level primary key, e.g. PrimaryKey("user_id", "contact_id").
// The constraint is named pk_<table> unless .Name(...) is given.
func PrimaryKey(columns ...string) *PrimaryKeyBuilder {
	pk := &PrimaryKeyConstraint{columns: columns}
	if currentBuilder != nil {
		currentBuilder.primaryKey = pk
	}
	return &PrimaryKeyBuilder{pk: pk}
}

// PrimaryKeyBuilder configures a key declared with PrimaryKey.
type PrimaryKeyBuilder struct {
	pk *PrimaryKeyConstraint
}

// Name sets the constraint name, replacing pk_<table>.
func (pkb *PrimaryKeyBuilder) Name(name string) *PrimaryKeyBuilder {
	pkb.pk.name = name
	return pkb
}

// IndexExpr creates an index on SQL expressions, written verbatim, e.g.
// IndexExpr("least(a, b)", "greatest(a, b)").Name("pair"). A name is required.
// Expressions are trusted migration code, never user input.
func IndexExpr(exprs ...string) *CompositeIndexBuilder {
	cib := CompIndex(exprs...)
	cib.ci.expr = true
	return cib
}

// CompIndex creates a composite index on multiple columns.
// Usage: CompIndex("col1", "col2") or CompIndex("col1", "col2").Name("custom_name")
func CompIndex(columns ...string) *CompositeIndexBuilder {
	ci := &CompositeIndex{columns: columns}
	if currentBuilder != nil {
		currentBuilder.compositeIndexes = append(currentBuilder.compositeIndexes, ci)
	}
	return &CompositeIndexBuilder{ci: ci}
}

// CompositeIndexBuilder configures an index declared with CompIndex or IndexExpr.
type CompositeIndexBuilder struct {
	ci *CompositeIndex
}

// Name sets the index name, replacing idx_<table>_<columns>.
func (cib *CompositeIndexBuilder) Name(name string) *CompositeIndexBuilder {
	cib.ci.name = name
	return cib
}

// Unique makes the index a unique index.
func (cib *CompositeIndexBuilder) Unique() *CompositeIndexBuilder {
	cib.ci.unique = true
	return cib
}

// Where makes the index partial (Postgres, SQLite). cond is raw SQL from the
// migration author. Create/Modify return an error on MySQL.
func (cib *CompositeIndexBuilder) Where(cond string) *CompositeIndexBuilder {
	cib.ci.where = cond
	return cib
}

// Desc marks the given columns as descending in the composite index.
// Columns not listed remain ascending.
func (cib *CompositeIndexBuilder) Desc(columns ...string) *CompositeIndexBuilder {
	if cib.ci.desc == nil {
		cib.ci.desc = make(map[string]bool, len(columns))
	}
	for _, c := range columns {
		cib.ci.desc[c] = true
	}
	return cib
}

// Nullable allows NULL. Columns are NOT NULL by default.
func (cb *ColumnBuilder) Nullable() *ColumnBuilder {
	cb.column.nullable = true
	return cb
}

// Primary makes the column the primary key. For a key on several columns use PrimaryKey.
func (cb *ColumnBuilder) Primary() *ColumnBuilder {
	cb.column.primary = true
	return cb
}

// Unique adds a UNIQUE constraint on the column.
func (cb *ColumnBuilder) Unique() *ColumnBuilder {
	cb.column.unique = true
	return cb
}

// Default sets a literal default value. Strings are quoted; for SQL expressions such as now() use DefaultRaw or UseCurrent.
func (cb *ColumnBuilder) Default(value interface{}) *ColumnBuilder {
	val := fmt.Sprintf("%v", value)
	cb.column.defaultValue = &val
	return cb
}

// DefaultRaw sets a default written as given, never quoted, e.g.
// DefaultRaw("gen_random_uuid()"). It takes precedence over Default. The
// caller owns portability across dialects.
func (cb *ColumnBuilder) DefaultRaw(expr string) *ColumnBuilder {
	cb.column.defaultRaw = &expr
	return cb
}

// UseCurrent defaults the column to CURRENT_TIMESTAMP.
func (cb *ColumnBuilder) UseCurrent() *ColumnBuilder {
	return cb.DefaultRaw("CURRENT_TIMESTAMP")
}

// After places the new column after columnName (MySQL only).
func (cb *ColumnBuilder) After(columnName string) *ColumnBuilder {
	cb.column.afterColumn = &columnName
	return cb
}

// AutoIncrement makes the column auto-incrementing.
func (cb *ColumnBuilder) AutoIncrement() *ColumnBuilder {
	cb.column.autoIncrement = true
	return cb
}

// Length sets a custom length for string/char columns.
// String("name").Length(100) produces VARCHAR(100) instead of VARCHAR(255).
func (cb *ColumnBuilder) Length(length int) *ColumnBuilder {
	cb.column.length = length
	return cb
}

// Unsigned marks an integer column as unsigned (MySQL).
func (cb *ColumnBuilder) Unsigned() *ColumnBuilder {
	cb.column.unsigned = true
	return cb
}

// First places the column at the beginning of the table (MySQL only).
func (cb *ColumnBuilder) First() *ColumnBuilder {
	cb.column.firstColumn = true
	return cb
}

// Comment adds a comment to the column.
func (cb *ColumnBuilder) Comment(comment string) *ColumnBuilder {
	cb.column.comment = comment
	return cb
}

// Constrained is a shorthand for defining a foreign key reference using naming conventions.
// ForeignId("user_id").Constrained() is equivalent to:
// Uuid("user_id").References("id").On("users")
// It derives the table name by removing the _id suffix and pluralizing.
func (cb *ColumnBuilder) Constrained() *ColumnBuilder {
	name := cb.column.name
	if len(name) > 3 && name[len(name)-3:] == "_id" {
		tableName := name[:len(name)-3] + "s"
		cb.column.refColumn = "id"
		cb.column.refTable = tableName
	}
	return cb
}

// CascadeOnDelete sets ON DELETE CASCADE for inline foreign key.
func (cb *ColumnBuilder) CascadeOnDelete() *ColumnBuilder {
	cb.column.onDelete = "cascade"
	return cb
}

// CascadeOnUpdate sets ON UPDATE CASCADE for inline foreign key.
func (cb *ColumnBuilder) CascadeOnUpdate() *ColumnBuilder {
	cb.column.onUpdate = "cascade"
	return cb
}

// RestrictOnDelete sets ON DELETE RESTRICT for inline foreign key.
func (cb *ColumnBuilder) RestrictOnDelete() *ColumnBuilder {
	cb.column.onDelete = "restrict"
	return cb
}

// RestrictOnUpdate sets ON UPDATE RESTRICT for inline foreign key.
func (cb *ColumnBuilder) RestrictOnUpdate() *ColumnBuilder {
	cb.column.onUpdate = "restrict"
	return cb
}

// NullOnDelete sets ON DELETE SET NULL for inline foreign key.
func (cb *ColumnBuilder) NullOnDelete() *ColumnBuilder {
	cb.column.onDelete = "set null"
	return cb
}

// Foreign key methods for inline definitions
func (cb *ColumnBuilder) References(column string) *ColumnBuilder {
	cb.column.refColumn = column
	return cb
}

// On sets the table a foreign key references. Use with References.
func (cb *ColumnBuilder) On(table string) *ColumnBuilder {
	cb.column.refTable = table
	return cb
}

// OnDelete sets the foreign key's ON DELETE action, such as "cascade".
func (cb *ColumnBuilder) OnDelete(action string) *ColumnBuilder {
	cb.column.onDelete = action
	return cb
}

// OnUpdate sets the foreign key's ON UPDATE action, such as "cascade".
func (cb *ColumnBuilder) OnUpdate(action string) *ColumnBuilder {
	cb.column.onUpdate = action
	return cb
}

// Index methods for creating indexes on columns
func (cb *ColumnBuilder) Index() *ColumnBuilder {
	cb.column.hasIndex = true
	// Index name will be auto-generated as idx_tablename_columnname
	return cb
}

// IndexWithName adds an index on the column with the given name.
func (cb *ColumnBuilder) IndexWithName(name string) *ColumnBuilder {
	cb.column.hasIndex = true
	cb.column.indexName = name
	return cb
}

// Change marks this column definition as a modification to an existing column
// Use this in a Modify() closure to alter an existing column's type or properties
func (cb *ColumnBuilder) Change() *ColumnBuilder {
	cb.column.isChange = true
	return cb
}

// ForeignKeyBuilder configures a constraint declared with Foreign.
type ForeignKeyBuilder struct {
	fk *ForeignKey
}

// Foreign creates a foreign key constraint on one or more columns.
// For single-column FKs: Foreign("business_id").References("id").On("businesses")
// For composite FKs: Foreign("user_id", "tenant_id").References("id", "tenant_id").On("users")
func Foreign(columnNames ...string) *ForeignKeyBuilder {
	fk := &ForeignKey{
		columns: columnNames,
	}
	if currentBuilder != nil {
		currentBuilder.foreignKeys = append(currentBuilder.foreignKeys, fk)
	}
	return &ForeignKeyBuilder{fk: fk}
}

// References specifies the referenced column(s) in the foreign table.
// For composite FKs, pass multiple column names matching the order of Foreign() columns.
func (fkb *ForeignKeyBuilder) References(columns ...string) *ForeignKeyBuilder {
	fkb.fk.refColumns = columns
	return fkb
}

// On sets the referenced table.
func (fkb *ForeignKeyBuilder) On(table string) *ForeignKeyBuilder {
	fkb.fk.refTable = table
	return fkb
}

// OnDelete sets the ON DELETE action, such as "cascade".
func (fkb *ForeignKeyBuilder) OnDelete(action string) *ForeignKeyBuilder {
	fkb.fk.onDelete = action
	return fkb
}

// OnUpdate sets the ON UPDATE action, such as "cascade".
func (fkb *ForeignKeyBuilder) OnUpdate(action string) *ForeignKeyBuilder {
	fkb.fk.onUpdate = action
	return fkb
}
