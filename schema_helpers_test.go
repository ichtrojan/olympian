package olympian

import (
	"database/sql"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

var allDialects = []struct {
	name    string
	dialect Dialect
}{
	{"PostgreSQL", &PostgresDialect{}},
	{"MySQL", &MySQLDialect{}},
	{"SQLite", &SQLiteDialect{}},
}

// preview builds fn against a fresh TableBuilder for the dialect, validating
// as Create does, and returns the generated SQL.
func preview(t *testing.T, d Dialect, table string, fn func()) ([]string, error) {
	t.Helper()
	tb := &TableBuilder{tableName: table, dialect: d}
	sqls := tb.PreviewCreate(fn)
	currentBuilder = nil
	return sqls, tb.validate()
}

func TestTimestampTzAndDefaults(t *testing.T) {
	want := map[string][]string{
		"PostgreSQL": {"created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP", "read_at TIMESTAMPTZ,", "id UUID PRIMARY KEY NOT NULL DEFAULT gen_random_uuid()"},
		"MySQL":      {"created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP", "read_at TIMESTAMP,"},
		"SQLite":     {"created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP", "read_at TEXT,"},
	}
	for _, tt := range allDialects {
		t.Run(tt.name, func(t *testing.T) {
			sqls, err := preview(t, tt.dialect, "messages", func() {
				Uuid("id").Primary().DefaultRaw("gen_random_uuid()")
				TimestampTz("created_at").UseCurrent()
				TimestampTz("read_at").Nullable()
				Text("body").Default("now()") // plain Default stays quoted
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range want[tt.name] {
				if !strings.Contains(sqls[0], w) {
					t.Errorf("missing %q in:\n%s", w, sqls[0])
				}
			}
			if !strings.Contains(sqls[0], "DEFAULT 'now()'") {
				t.Errorf("Default() should still quote:\n%s", sqls[0])
			}
		})
	}
}

func TestTimestampsTzIsTimeZoneAware(t *testing.T) {
	sqls, _ := preview(t, &PostgresDialect{}, "posts", func() {
		TimestampsTz()
		SoftDeletesTz()
	})
	if strings.Count(sqls[0], "TIMESTAMPTZ") != 3 {
		t.Errorf("expected three TIMESTAMPTZ columns:\n%s", sqls[0])
	}
}

func TestModifyDefaultRaw(t *testing.T) {
	tb := &TableBuilder{tableName: "users", dialect: &PostgresDialect{}}
	sqls := tb.PreviewModify(func() {
		TimestampTz("seen_at").UseCurrent()
		TimestampTz("created_at").UseCurrent().Change()
	})
	currentBuilder = nil
	joined := strings.Join(sqls, "\n")
	for _, w := range []string{
		"ADD COLUMN seen_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP",
		"ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP",
	} {
		if !strings.Contains(joined, w) {
			t.Errorf("missing %q in:\n%s", w, joined)
		}
	}
}

func TestCompositePrimaryKey(t *testing.T) {
	for _, tt := range allDialects {
		t.Run(tt.name, func(t *testing.T) {
			sqls, err := preview(t, tt.dialect, "contacts", func() {
				Text("user_id")
				Text("contact_id")
				PrimaryKey("user_id", "contact_id")
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(sqls[0], "CONSTRAINT pk_contacts PRIMARY KEY (user_id, contact_id)") {
				t.Errorf("missing composite key:\n%s", sqls[0])
			}
		})
	}

	sqls, _ := preview(t, &PostgresDialect{}, "contacts", func() {
		Text("a")
		Text("b")
		PrimaryKey("a", "b").Name("contacts_pkey")
	})
	if !strings.Contains(sqls[0], "CONSTRAINT contacts_pkey PRIMARY KEY (a, b)") {
		t.Errorf("custom name ignored:\n%s", sqls[0])
	}

	tb := &TableBuilder{tableName: "contacts", dialect: &PostgresDialect{}}
	mod := tb.PreviewModify(func() { PrimaryKey("a", "b") })
	currentBuilder = nil
	if mod[0] != "ALTER TABLE contacts ADD CONSTRAINT pk_contacts PRIMARY KEY (a, b)" {
		t.Errorf("unexpected modify SQL: %v", mod)
	}
}

func TestCompositePrimaryKeyWithColumnPrimaryErrors(t *testing.T) {
	_, err := preview(t, &SQLiteDialect{}, "contacts", func() {
		Text("user_id").Primary()
		Text("contact_id")
		PrimaryKey("user_id", "contact_id")
	})
	if err == nil {
		t.Fatal("expected an error mixing PrimaryKey with Primary()")
	}
}

func TestUniquePartialIndex(t *testing.T) {
	want := `CREATE UNIQUE INDEX IF NOT EXISTS contact_requests_open ON contact_requests (from_id, to_id) WHERE status = 'open'`
	for _, d := range []Dialect{&PostgresDialect{}, &SQLiteDialect{}} {
		sqls, err := preview(t, d, "contact_requests", func() {
			Text("from_id")
			Text("to_id")
			CompIndex("from_id", "to_id").Unique().Where("status = 'open'").Name("contact_requests_open")
		})
		if err != nil {
			t.Fatal(err)
		}
		if sqls[1] != want {
			t.Errorf("%T:\n got %s\nwant %s", d, sqls[1], want)
		}
	}

	sqls, err := preview(t, &MySQLDialect{}, "t", func() { CompIndex("a", "b").Unique() })
	if err != nil || sqls[1] != "CREATE UNIQUE INDEX idx_t_a_b ON t (a, b)" {
		t.Errorf("MySQL unique index: %v %v", sqls, err)
	}
	_, err = preview(t, &MySQLDialect{}, "t", func() { CompIndex("a").Where("a > 0") })
	if err == nil || !strings.Contains(err.Error(), "partial indexes are not supported on MySQL") {
		t.Errorf("expected MySQL partial index error, got %v", err)
	}
}

func TestIndexExpr(t *testing.T) {
	want := map[string]string{
		"PostgreSQL": "CREATE INDEX IF NOT EXISTS messages_pair ON messages (least(from_id, to_id), greatest(from_id, to_id), created_at DESC)",
		"SQLite":     "CREATE INDEX IF NOT EXISTS messages_pair ON messages (least(from_id, to_id), greatest(from_id, to_id), created_at DESC)",
		"MySQL":      "CREATE INDEX messages_pair ON messages ((least(from_id, to_id)), (greatest(from_id, to_id)), (created_at) DESC)",
	}
	for _, tt := range allDialects {
		sqls, err := preview(t, tt.dialect, "messages", func() {
			IndexExpr("least(from_id, to_id)", "greatest(from_id, to_id)", "created_at").Desc("created_at").Name("messages_pair")
		})
		if err != nil {
			t.Fatal(err)
		}
		if sqls[1] != want[tt.name] {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, sqls[1], want[tt.name])
		}
	}

	if _, err := preview(t, &PostgresDialect{}, "m", func() { IndexExpr("lower(email)") }); err == nil {
		t.Error("expected IndexExpr without a name to error")
	}
}

func TestUseCurrentIsEvaluatedPerRow(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	SetDB(db, &SQLiteDialect{})

	if err := Table("events").Create(func() {
		Integer("n")
		TimestampTz("created_at").UseCurrent()
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO events (n) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := db.Exec("INSERT INTO events (n) VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	var distinct int
	if err := db.QueryRow("SELECT COUNT(DISTINCT created_at) FROM events").Scan(&distinct); err != nil {
		t.Fatal(err)
	}
	if distinct != 2 {
		t.Errorf("rows inserted a second apart share created_at: default is not evaluated per row")
	}
}

// failingMigration creates one table, then fails on the second.
func failingMigration() Migration {
	return Migration{
		Name: "001_half_built",
		Up: func() error {
			if err := Table("first_table").Create(func() { Integer("id").Primary() }); err != nil {
				return err
			}
			_, err := Exec("CREATE TABLE first_table (id INTEGER)") // already exists
			return err
		},
		Down: func() error { return nil },
	}
}

func assertNothingBuilt(t *testing.T, db *sql.DB, hasTable func(string) bool) {
	t.Helper()
	if hasTable("first_table") {
		t.Error("first_table survived a failed migration")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM olympian_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("failed migration was recorded (%d rows)", n)
	}
}

func TestFailedMigrationRollsBackSQLite(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1) // one :memory: database

	m := NewMigrator(db, &SQLiteDialect{})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	err := m.Migrate([]Migration{failingMigration()})
	if err == nil || !strings.Contains(err.Error(), "001_half_built") {
		t.Fatalf("expected error naming the migration, got %v", err)
	}
	assertNothingBuilt(t, db, func(name string) bool {
		ok, err := HasTable(name)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	})
}

// Postgres tests run only when OLYMPIAN_TEST_POSTGRES_DSN points at a
// disposable database, e.g. postgres://localhost/olympian_test?sslmode=disable.
func postgresDB(t *testing.T) *sql.DB {
	dsn := os.Getenv("OLYMPIAN_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OLYMPIAN_TEST_POSTGRES_DSN not set")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP TABLE IF EXISTS first_table, ci_table, olympian_migrations CASCADE"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestFailedMigrationRollsBackPostgres(t *testing.T) {
	db := postgresDB(t)
	defer func() { _ = db.Close() }()

	m := NewMigrator(db, &PostgresDialect{})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate([]Migration{failingMigration()}); err == nil {
		t.Fatal("expected migration to fail")
	}
	assertNothingBuilt(t, db, func(name string) bool {
		ok, err := HasTable(name)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	})
}

func TestNoTransactionAllowsConcurrentIndex(t *testing.T) {
	db := postgresDB(t)
	defer func() { _ = db.Close() }()

	m := NewMigrator(db, &PostgresDialect{})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	err := m.Migrate([]Migration{
		{Name: "001_table", Up: func() error {
			return Table("ci_table").Create(func() { Integer("id").Primary(); Text("email") })
		}, Down: func() error { return nil }},
		{Name: "002_concurrent_index", NoTransaction: true, Up: func() error {
			_, err := Exec("CREATE INDEX CONCURRENTLY IF NOT EXISTS ci_table_email ON ci_table (email)")
			return err
		}, Down: func() error { return nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGetDBInsideTransactionWarns(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	r, w, _ := os.Pipe()
	stderr := os.Stderr
	os.Stderr = w
	m := NewMigrator(db, &SQLiteDialect{})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	_ = m.Migrate([]Migration{{Name: "001_uses_getdb", Up: func() error {
		GetDB()
		GetDB() // warns once per migration
		return nil
	}, Down: func() error { return nil }}})
	GetDB() // outside a migration: no warning
	os.Stderr = stderr
	_ = w.Close()
	out, _ := io.ReadAll(r)

	if n := strings.Count(string(out), "001_uses_getdb called GetDB()"); n != 1 {
		t.Errorf("expected one warning naming the migration, got %d:\n%s", n, out)
	}
}

func TestLiteralsAreEscaped(t *testing.T) {
	want := map[string][]string{
		"PostgreSQL": {`DEFAULT 'it''s'`, `IN ('o''neil', 'x')`},
		"MySQL":      {`DEFAULT 'it''s'`, `ENUM('o''neil', 'x')`, `COMMENT 'C:\\tmp'`},
		"SQLite":     {`DEFAULT 'it''s'`, `IN ('o''neil', 'x')`},
	}
	for _, tt := range allDialects {
		sqls, _ := preview(t, tt.dialect, "t", func() {
			String("a").Default("it's")
			Enum("b", "o'neil", "x")
			String("c").Comment(`C:\tmp`)
		})
		for _, w := range want[tt.name] {
			if !strings.Contains(sqls[0], w) {
				t.Errorf("%s: missing %s in:\n%s", tt.name, w, sqls[0])
			}
		}
	}

	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	SetDB(db, &SQLiteDialect{})
	if err := Table("quotes").Create(func() {
		String("a").Default("it's")
		Enum("b", "o'neil", "x").Default("o'neil")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO quotes DEFAULT VALUES"); err != nil {
		t.Fatal(err)
	}
}

func TestLongAutoIndexNames(t *testing.T) {
	if got := autoIndexName("users", "email"); got != "idx_users_email" {
		t.Errorf("short names must not change, got %s", got)
	}
	a := autoIndexName("challenge_entries", "league_identifier", "season_identifier", "user_id")
	b := autoIndexName("challenge_entries", "league_identifier", "season_identifier", "team_id")
	if len(a) > maxIdentifierLen || len(b) > maxIdentifierLen || a == b {
		t.Errorf("long names must fit and stay distinct:\n%s\n%s", a, b)
	}
	if a[:maxIdentifierLen-9] != b[:maxIdentifierLen-9] {
		t.Fatal("test names should share a prefix to exercise the collision")
	}
}

func TestSQLiteModifyRejectsUnsupported(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	SetDB(db, &SQLiteDialect{})
	if err := Table("t").Create(func() { Integer("id").Primary(); Text("a") }); err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func(){
		"change":      func() { Text("a").Nullable().Change() },
		"inline fk":   func() { Text("b").Nullable().References("id").On("t") },
		"foreign":     func() { Foreign("a").References("id").On("t") },
		"primary key": func() { PrimaryKey("id", "a") },
	} {
		if err := Table("t").Modify(fn); err == nil {
			t.Errorf("%s: expected an error instead of a silent no-op", name)
		}
	}
	if err := Table("t").Modify(func() { Text("c").Nullable() }); err != nil {
		t.Errorf("adding a plain column should still work: %v", err)
	}
}

func TestLongIndexNamesBothCreatedPostgres(t *testing.T) {
	db := postgresDB(t)
	defer func() { _ = db.Close() }()
	SetDB(db, &PostgresDialect{})
	if _, err := db.Exec("DROP TABLE IF EXISTS challenge_entries"); err != nil {
		t.Fatal(err)
	}
	if err := Table("challenge_entries").Create(func() {
		Text("league_identifier")
		Text("season_identifier")
		Text("user_id")
		Text("team_id")
		CompIndex("league_identifier", "season_identifier", "user_id")
		CompIndex("league_identifier", "season_identifier", "team_id")
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM pg_indexes WHERE tablename = 'challenge_entries'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("expected 2 indexes, got %d", n)
	}
}

// runConcurrently runs Migrate from two migrators at once and returns how
// many times the migration's Up ran.
func runConcurrently(t *testing.T, db *sql.DB, d Dialect) int {
	t.Helper()
	m := NewMigrator(db, d)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	var runs int
	var mu sync.Mutex
	migs := []Migration{{Name: "001_slow", Up: func() error {
		mu.Lock()
		runs++
		mu.Unlock()
		time.Sleep(300 * time.Millisecond)
		return nil
	}, Down: func() error { return nil }}}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- NewMigrator(db, d).Migrate(migs)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return int(runs)
}

func TestMigrateLockPostgres(t *testing.T) {
	db := postgresDB(t)
	defer func() { _ = db.Close() }()
	if n := runConcurrently(t, db, &PostgresDialect{}); n != 1 {
		t.Errorf("migration ran %d times, want 1", n)
	}
}

// MySQL tests run only when OLYMPIAN_TEST_MYSQL_DSN points at a disposable
// database, e.g. root@tcp(127.0.0.1:3306)/olympian_test.
func mysqlDB(t *testing.T) *sql.DB {
	dsn := os.Getenv("OLYMPIAN_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("OLYMPIAN_TEST_MYSQL_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP TABLE IF EXISTS members, businesses, olympian_migrations"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestMigrateLockMySQL(t *testing.T) {
	db := mysqlDB(t)
	defer func() { _ = db.Close() }()
	if n := runConcurrently(t, db, &MySQLDialect{}); n != 1 {
		t.Errorf("migration ran %d times, want 1", n)
	}
}

func TestMySQLChangeColumnWithForeignKey(t *testing.T) {
	db := mysqlDB(t)
	defer func() { _ = db.Close() }()
	SetDB(db, &MySQLDialect{})

	if err := Table("businesses").Create(func() { Uuid("id").Primary() }); err != nil {
		t.Fatal(err)
	}
	if err := Table("members").Create(func() {
		Uuid("id").Primary()
		Uuid("business_id").References("id").On("businesses")
	}); err != nil {
		t.Fatal(err)
	}
	// with an existing FK, and again on a column that has none
	for i := 0; i < 2; i++ {
		if err := Table("members").Modify(func() {
			Uuid("business_id").Nullable().References("id").On("businesses").CascadeOnDelete().Change()
		}); err != nil {
			t.Fatalf("change %d: %v", i, err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.referential_constraints
		WHERE constraint_schema = DATABASE() AND table_name = 'members' AND delete_rule = 'CASCADE'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("expected exactly one CASCADE foreign key, got %d", n)
	}

	ok, err := HasTable("members")
	if err != nil || !ok {
		t.Errorf("HasTable(members) = %v, %v", ok, err)
	}
	ok, err = HasTable("tables") // exists in information_schema, not here
	if err != nil || ok {
		t.Errorf("HasTable must be scoped to the current database, got %v, %v", ok, err)
	}
}
