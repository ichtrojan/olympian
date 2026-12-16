package olympian

import (
	"database/sql"
	"strings"
	"testing"
)

// sqliteSchema opens a single-connection in-memory SQLite database, makes it
// the package database and creates a users table.
func sqliteSchema(t *testing.T) *sql.DB {
	t.Helper()
	db := setupTestDB(t)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	SetDB(db, SQLite())
	if err := Table("users").Create(func() {
		Increments("id")
		String("email")
		String("name").Nullable()
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func hasIndex(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?", name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestDialectConstructors(t *testing.T) {
	if _, ok := Postgres().(*PostgresDialect); !ok {
		t.Error("Postgres() should return *PostgresDialect")
	}
	if _, ok := MySQL().(*MySQLDialect); !ok {
		t.Error("MySQL() should return *MySQLDialect")
	}
	if _, ok := SQLite().(*SQLiteDialect); !ok {
		t.Error("SQLite() should return *SQLiteDialect")
	}
	if GetTimestamp() <= 0 {
		t.Error("GetTimestamp should return a Unix timestamp")
	}
}

func TestRegisterMigration(t *testing.T) {
	saved := registry
	t.Cleanup(func() { registry = saved })
	registry = nil

	RegisterMigration(Migration{Name: "001_a"})
	RegisterMigration(Migration{Name: "002_b"})
	got := GetMigrations()
	if len(got) != 2 || got[0].Name != "001_a" || got[1].Name != "002_b" {
		t.Errorf("GetMigrations() = %v", got)
	}
}

func TestRenameColumnAndTable(t *testing.T) {
	sqliteSchema(t)

	if err := RenameColumn("users", "name", "full_name"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HasColumn("users", "full_name"); !ok {
		t.Error("full_name should exist after RenameColumn")
	}
	if ok, _ := HasColumn("users", "name"); ok {
		t.Error("name should be gone after RenameColumn")
	}

	if err := RenameTable("users", "members"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HasTable("members"); !ok {
		t.Error("members should exist after RenameTable")
	}
	if ok, _ := HasTable("users"); ok {
		t.Error("users should be gone after RenameTable")
	}
}

func TestCreateAndDropIndex(t *testing.T) {
	db := sqliteSchema(t)

	if err := CreateIndex("users", []string{"name"}, "users_name"); err != nil {
		t.Fatal(err)
	}
	if err := CreateUniqueIndex("users", []string{"email"}, "users_email"); err != nil {
		t.Fatal(err)
	}
	if !hasIndex(t, db, "users_name") || !hasIndex(t, db, "users_email") {
		t.Fatal("indexes should exist")
	}

	if _, err := db.Exec("INSERT INTO users (email) VALUES ('a@x.io')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO users (email) VALUES ('a@x.io')"); err == nil {
		t.Error("CreateUniqueIndex should reject duplicate emails")
	}

	if err := DropIndex("users_name"); err != nil {
		t.Fatal(err)
	}
	if hasIndex(t, db, "users_name") {
		t.Error("users_name should be dropped")
	}
	if err := DropIndex("users_name"); err != nil {
		t.Errorf("dropping a missing index should be a no-op, got %v", err)
	}
}

func TestDropColumnIfExists(t *testing.T) {
	sqliteSchema(t)

	if err := DropColumnIfExists("users", "name"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HasColumn("users", "name"); ok {
		t.Error("name should be dropped")
	}
}

func TestColumnModifiersSQL(t *testing.T) {
	tb := &TableBuilder{tableName: "stats", dialect: MySQL()}
	sqls := tb.PreviewModify(func() {
		TinyInteger("a").Unsigned()
		MediumInteger("b").First()
		UnsignedInteger("c").After("a")
		UnsignedBigInteger("d").AutoIncrement()
		UnsignedSmallInteger("e")
		UnsignedTinyInteger("f")
		Year("g")
		Integer("owner_id").References("id").On("users").RestrictOnDelete().OnUpdate("cascade")
	})
	currentBuilder = nil
	joined := strings.Join(sqls, "\n")
	for _, want := range []string{
		"ADD COLUMN a TINYINT UNSIGNED NOT NULL",
		"ADD COLUMN b MEDIUMINT NOT NULL FIRST",
		"ADD COLUMN c INT UNSIGNED NOT NULL AFTER a",
		"ADD COLUMN d BIGINT UNSIGNED NOT NULL",
		"ADD COLUMN e SMALLINT UNSIGNED NOT NULL",
		"ADD COLUMN f TINYINT UNSIGNED NOT NULL",
		"ADD COLUMN g YEAR NOT NULL",
		"REFERENCES users(id) ON DELETE RESTRICT ON UPDATE CASCADE",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestShorthandHelpers(t *testing.T) {
	sqls, err := preview(t, Postgres(), "accounts", func() {
		Uuid("id").Primary()
		SoftDeletes()
		NullableMorphs("owner")
		RememberToken()
		Foreign("id").References("id").On("users").OnDelete("cascade").OnUpdate("restrict")
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(sqls, "\n")
	for _, want := range []string{
		"deleted_at TIMESTAMP,",
		"owner_id UUID,",
		"owner_type VARCHAR(255),",
		"remember_token VARCHAR(100)",
		"ON DELETE CASCADE ON UPDATE RESTRICT",
		"CREATE INDEX IF NOT EXISTS idx_accounts_owner_type ON accounts (owner_type)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestDropTableAndColumns(t *testing.T) {
	sqliteSchema(t)

	if err := Table("users").DropColumn("name"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HasColumn("users", "name"); ok {
		t.Error("name should be dropped")
	}
	if err := Table("users").Drop(); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HasTable("users"); ok {
		t.Error("users should be dropped")
	}
}
