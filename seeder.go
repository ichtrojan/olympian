package olympian

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode"
)

// Seeder is a named function that inserts data.
type Seeder struct {
	Name string
	Run  func() error
}

var seederRegistry []Seeder

// RegisterSeeder adds a seeder to the package registry.
func RegisterSeeder(s Seeder) {
	seederRegistry = append(seederRegistry, s)
}

// GetSeeders returns the registered seeders.
func GetSeeders() []Seeder {
	return seederRegistry
}

// SeederRunner runs seeders against one database.
type SeederRunner struct {
	db      *sql.DB
	dialect Dialect
}

// NewSeederRunner returns a SeederRunner for db using dialect.
func NewSeederRunner(db *sql.DB, dialect Dialect) *SeederRunner {
	return &SeederRunner{
		db:      db,
		dialect: dialect,
	}
}

// Run runs seeders in order and stops at the first error.
func (sr *SeederRunner) Run(seeders []Seeder) error {
	if len(seeders) == 0 {
		fmt.Println("No seeders to run")
		return nil
	}

	for _, seeder := range seeders {
		fmt.Printf("Seeding: %s\n", seeder.Name)
		if err := seeder.Run(); err != nil {
			return fmt.Errorf("failed to run seeder %s: %w", seeder.Name, err)
		}
		fmt.Printf("Seeded:  %s\n", seeder.Name)
	}

	fmt.Println("\nDatabase seeding completed successfully")
	return nil
}

// RunSpecific runs only the seeders with the given names.
func (sr *SeederRunner) RunSpecific(seeders []Seeder, names ...string) error {
	nameSet := make(map[string]bool)
	for _, name := range names {
		nameSet[name] = true
	}

	var toRun []Seeder
	for _, seeder := range seeders {
		if nameSet[seeder.Name] {
			toRun = append(toRun, seeder)
		}
	}

	if len(toRun) == 0 {
		return fmt.Errorf("no seeders found matching the specified names")
	}

	return sr.Run(toRun)
}

// Seed inserts records into tableName. Each record is a struct, a map or a slice of either;
// struct fields map to columns by their db tag, then json tag, then snake_case name.
func Seed(tableName string, data ...interface{}) error {
	db, dialect := getExec()
	if db == (*sql.DB)(nil) {
		return fmt.Errorf("database connection not set")
	}

	for _, record := range data {
		if err := seedRecord(db, dialect, tableName, record); err != nil {
			return err
		}
	}

	return nil
}

func seedRecord(db execer, dialect Dialect, tableName string, record interface{}) error {
	v := reflect.ValueOf(record)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	if v.Kind() == reflect.Slice {
		for i := 0; i < v.Len(); i++ {
			if err := seedSingleRecord(db, dialect, tableName, v.Index(i).Interface()); err != nil {
				return err
			}
		}
		return nil
	}

	return seedSingleRecord(db, dialect, tableName, record)
}

func seedSingleRecord(db execer, dialect Dialect, tableName string, record interface{}) error {
	columns, values, placeholders := extractColumnsAndValues(record, dialect)
	if len(columns) == 0 {
		return nil
	}

	query := buildInsertQuery(tableName, columns, placeholders, dialect)
	if _, err := db.Exec(query, values...); err != nil {
		return fmt.Errorf("failed to seed %s: %w", tableName, err)
	}
	return nil
}

func extractColumnsAndValues(record interface{}, dialect Dialect) ([]string, []interface{}, []string) {
	var columns []string
	var values []interface{}
	var placeholders []string

	v := reflect.ValueOf(record)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := t.Field(i)
			fieldValue := v.Field(i)

			if !field.IsExported() {
				continue
			}

			columnName := field.Tag.Get("db")
			if columnName == "" {
				columnName = field.Tag.Get("json")
				if columnName == "" {
					columnName = toSnakeCase(field.Name)
				}
			}

			if columnName == "-" {
				continue
			}

			if idx := strings.Index(columnName, ","); idx != -1 {
				columnName = columnName[:idx]
			}

			value := convertValue(fieldValue)
			columns = append(columns, escapeSeederColumnName(columnName, dialect))
			values = append(values, value)
			placeholders = append(placeholders, getPlaceholder(len(placeholders)+1, dialect))
		}

	case reflect.Map:
		for _, key := range v.MapKeys() {
			keyStr := fmt.Sprintf("%v", key.Interface())
			columnName := toSnakeCase(keyStr)
			value := convertValue(v.MapIndex(key))

			columns = append(columns, escapeSeederColumnName(columnName, dialect))
			values = append(values, value)
			placeholders = append(placeholders, getPlaceholder(len(placeholders)+1, dialect))
		}
	}

	return columns, values, placeholders
}

func convertValue(v reflect.Value) interface{} {
	if !v.IsValid() {
		return nil
	}

	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}

	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}

	if v.Type() == reflect.TypeOf(time.Time{}) {
		t := v.Interface().(time.Time)
		if t.IsZero() {
			return nil
		}
		return t.Format("2006-01-02 15:04:05")
	}

	return v.Interface()
}

// toSnakeCase converts a Go field name to a column name, keeping acronyms
// together: UserID -> user_id, HTTPServer -> http_server.
func toSnakeCase(s string) string {
	runes := []rune(s)
	var result strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			prevLower := i > 0 && !unicode.IsUpper(runes[i-1])
			acronymEnd := i > 0 && i+1 < len(runes) && unicode.IsUpper(runes[i-1]) && unicode.IsLower(runes[i+1])
			if prevLower || acronymEnd {
				result.WriteRune('_')
			}
			r = unicode.ToLower(r)
		}
		result.WriteRune(r)
	}
	return result.String()
}

func escapeSeederColumnName(name string, dialect Dialect) string {
	switch dialect.(type) {
	case *MySQLDialect:
		return fmt.Sprintf("`%s`", name)
	case *PostgresDialect:
		return fmt.Sprintf(`"%s"`, name)
	default:
		return name
	}
}

func getPlaceholder(index int, dialect Dialect) string {
	switch dialect.(type) {
	case *PostgresDialect:
		return fmt.Sprintf("$%d", index)
	default:
		return "?"
	}
}

func buildInsertQuery(tableName string, columns []string, placeholders []string, dialect Dialect) string {
	var tableNameEscaped string
	switch dialect.(type) {
	case *MySQLDialect:
		tableNameEscaped = fmt.Sprintf("`%s`", tableName)
	case *PostgresDialect:
		tableNameEscaped = fmt.Sprintf(`"%s"`, tableName)
	default:
		tableNameEscaped = tableName
	}

	return fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s)",
		tableNameEscaped,
		strings.Join(columns, ", "),
		strings.Join(placeholders, ", "),
	)
}
