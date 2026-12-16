package olympian

import (
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestToSnakeCase(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"Name", "name"},
		{"UserAge", "user_age"},
		{"FirstName", "first_name"},
		{"ID", "id"},
		{"UserID", "user_id"},
		{"HTTPServer", "http_server"},
		{"name", "name"},
		{"CreatedAt", "created_at"},
	}

	for _, test := range tests {
		result := toSnakeCase(test.input)
		if result != test.expected {
			t.Errorf("toSnakeCase(%q) = %q, expected %q", test.input, result, test.expected)
		}
	}
}

func TestConvertValue(t *testing.T) {
	now := time.Date(2024, 1, 15, 10, 30, 45, 0, time.UTC)

	tests := []struct {
		name     string
		input    interface{}
		expected interface{}
	}{
		{"string", "hello", "hello"},
		{"int", 42, 42},
		{"bool", true, true},
		{"time.Time", now, "2024-01-15 10:30:45"},
		{"nil time.Time", time.Time{}, nil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := convertValue(reflect.ValueOf(test.input))
			if result != test.expected {
				t.Errorf("convertValue(%v) = %v, expected %v", test.input, result, test.expected)
			}
		})
	}
}

func TestExtractColumnsAndValuesFromStruct(t *testing.T) {
	type User struct {
		ID        string `db:"id"`
		Name      string `json:"name"`
		Email     string
		UserAge   int
		CreatedAt time.Time
	}

	now := time.Date(2024, 1, 15, 10, 30, 45, 0, time.UTC)
	user := User{
		ID:        "123",
		Name:      "John",
		Email:     "john@example.com",
		UserAge:   25,
		CreatedAt: now,
	}

	dialect := &SQLiteDialect{}
	columns, values, placeholders := extractColumnsAndValues(user, dialect)

	if len(columns) != 5 {
		t.Errorf("Expected 5 columns, got %d", len(columns))
	}

	if len(values) != 5 {
		t.Errorf("Expected 5 values, got %d", len(values))
	}

	if len(placeholders) != 5 {
		t.Errorf("Expected 5 placeholders, got %d", len(placeholders))
	}
}

func TestExtractColumnsAndValuesFromMap(t *testing.T) {
	data := map[string]interface{}{
		"ID":      "123",
		"Name":    "John",
		"UserAge": 25,
	}

	dialect := &SQLiteDialect{}
	columns, values, placeholders := extractColumnsAndValues(data, dialect)

	if len(columns) != 3 {
		t.Errorf("Expected 3 columns, got %d", len(columns))
	}

	if len(values) != 3 {
		t.Errorf("Expected 3 values, got %d", len(values))
	}

	if len(placeholders) != 3 {
		t.Errorf("Expected 3 placeholders, got %d", len(placeholders))
	}
}

func TestGetPlaceholder(t *testing.T) {
	tests := []struct {
		dialect  Dialect
		index    int
		expected string
	}{
		{&PostgresDialect{}, 1, "$1"},
		{&PostgresDialect{}, 5, "$5"},
		{&MySQLDialect{}, 1, "?"},
		{&MySQLDialect{}, 5, "?"},
		{&SQLiteDialect{}, 1, "?"},
	}

	for _, test := range tests {
		result := getPlaceholder(test.index, test.dialect)
		if result != test.expected {
			t.Errorf("getPlaceholder(%d, %T) = %q, expected %q", test.index, test.dialect, result, test.expected)
		}
	}
}

func TestEscapeSeederColumnName(t *testing.T) {
	tests := []struct {
		dialect  Dialect
		name     string
		expected string
	}{
		{&MySQLDialect{}, "name", "`name`"},
		{&PostgresDialect{}, "name", `"name"`},
		{&SQLiteDialect{}, "name", "name"},
	}

	for _, test := range tests {
		result := escapeSeederColumnName(test.name, test.dialect)
		if result != test.expected {
			t.Errorf("escapeSeederColumnName(%q, %T) = %q, expected %q", test.name, test.dialect, result, test.expected)
		}
	}
}

func TestBuildInsertQuery(t *testing.T) {
	tests := []struct {
		dialect      Dialect
		tableName    string
		columns      []string
		placeholders []string
		expected     string
	}{
		{
			&MySQLDialect{},
			"users",
			[]string{"`name`", "`email`"},
			[]string{"?", "?"},
			"INSERT INTO `users` (`name`, `email`) VALUES (?, ?)",
		},
		{
			&PostgresDialect{},
			"users",
			[]string{`"name"`, `"email"`},
			[]string{"$1", "$2"},
			`INSERT INTO "users" ("name", "email") VALUES ($1, $2)`,
		},
		{
			&SQLiteDialect{},
			"users",
			[]string{"name", "email"},
			[]string{"?", "?"},
			"INSERT INTO users (name, email) VALUES (?, ?)",
		},
	}

	for _, test := range tests {
		result := buildInsertQuery(test.tableName, test.columns, test.placeholders, test.dialect)
		if result != test.expected {
			t.Errorf("buildInsertQuery() = %q, expected %q", result, test.expected)
		}
	}
}

func TestRegisterSeeder(t *testing.T) {
	seederRegistry = nil

	seeder := Seeder{
		Name: "test_seeder",
		Run: func() error {
			return nil
		},
	}

	RegisterSeeder(seeder)

	seeders := GetSeeders()
	if len(seeders) != 1 {
		t.Errorf("Expected 1 seeder, got %d", len(seeders))
	}

	if seeders[0].Name != "test_seeder" {
		t.Errorf("Expected seeder name 'test_seeder', got '%s'", seeders[0].Name)
	}

	seederRegistry = nil
}

func TestSeedRecordWithSlice(t *testing.T) {
	type User struct {
		ID   string
		Name string
	}

	users := []User{
		{ID: "1", Name: "John"},
		{ID: "2", Name: "Jane"},
		{ID: "3", Name: "Bob"},
	}

	v := reflect.ValueOf(users)
	if v.Kind() != reflect.Slice {
		t.Errorf("Expected slice kind, got %v", v.Kind())
	}

	if v.Len() != 3 {
		t.Errorf("Expected slice length 3, got %d", v.Len())
	}

	dialect := &SQLiteDialect{}
	for i := 0; i < v.Len(); i++ {
		columns, values, _ := extractColumnsAndValues(v.Index(i).Interface(), dialect)
		if len(columns) != 2 {
			t.Errorf("Expected 2 columns for record %d, got %d", i, len(columns))
		}
		if len(values) != 2 {
			t.Errorf("Expected 2 values for record %d, got %d", i, len(values))
		}
	}
}

func TestSeederRunnerAndSeed(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	SetDB(db, SQLite())
	if err := Table("players").Create(func() {
		Integer("id")
		String("display_name")
		Timestamp("joined_at").Nullable()
	}); err != nil {
		t.Fatal(err)
	}

	type Player struct {
		ID          int
		DisplayName string
		JoinedAt    *time.Time
		internal    string //nolint:unused // unexported fields are skipped
	}
	joined := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	seeders := []Seeder{
		{Name: "structs", Run: func() error {
			return Seed("players", Player{ID: 1, DisplayName: "Ada"}, &Player{ID: 2, DisplayName: "Lin", JoinedAt: &joined})
		}},
		{Name: "maps", Run: func() error {
			return Seed("players", []map[string]interface{}{{"id": 3, "display_name": "Bo"}})
		}},
	}

	if err := NewSeederRunner(db, SQLite()).RunSpecific(seeders, "structs"); err != nil {
		t.Fatal(err)
	}
	if err := NewSeederRunner(db, SQLite()).RunSpecific(seeders, "missing"); err == nil {
		t.Error("RunSpecific with unknown names should error")
	}
	if err := NewSeederRunner(db, SQLite()).Run(seeders[1:]); err != nil {
		t.Fatal(err)
	}
	if err := NewSeederRunner(db, SQLite()).Run(nil); err != nil {
		t.Errorf("running no seeders should succeed, got %v", err)
	}

	var n int
	var at sql.NullString
	if err := db.QueryRow("SELECT COUNT(*) FROM players").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT joined_at FROM players WHERE id = 2").Scan(&at); err != nil {
		t.Fatal(err)
	}
	if n != 3 || at.String != "2026-01-02 03:04:05" {
		t.Errorf("seeded %d rows, joined_at=%q", n, at.String)
	}

	failing := []Seeder{{Name: "bad", Run: func() error { return Seed("no_such_table", map[string]int{"a": 1}) }}}
	if err := NewSeederRunner(db, SQLite()).Run(failing); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Errorf("expected error naming the seeder, got %v", err)
	}
}
