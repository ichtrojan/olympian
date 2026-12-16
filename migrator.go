package olympian

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Migrator runs, rolls back and reports on migrations against one database.
type Migrator struct {
	db      *sql.DB
	dialect Dialect
}

// NewMigrator returns a Migrator for db using dialect.
func NewMigrator(db *sql.DB, dialect Dialect) *Migrator {
	return &Migrator{
		db:      db,
		dialect: dialect,
	}
}

// Init creates the olympian_migrations table if it does not exist.
func (m *Migrator) Init() error {
	SetDB(m.db, m.dialect)

	createTableSQL := `
	CREATE TABLE IF NOT EXISTS olympian_migrations (
		id INTEGER PRIMARY KEY,
		migration VARCHAR(255) NOT NULL,
		batch INTEGER NOT NULL,
		executed_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)`

	if _, ok := m.dialect.(*PostgresDialect); ok {
		createTableSQL = `
		CREATE TABLE IF NOT EXISTS olympian_migrations (
			id SERIAL PRIMARY KEY,
			migration VARCHAR(255) NOT NULL,
			batch INTEGER NOT NULL,
			executed_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`
	} else if _, ok := m.dialect.(*MySQLDialect); ok {
		createTableSQL = `
		CREATE TABLE IF NOT EXISTS olympian_migrations (
			id INT AUTO_INCREMENT PRIMARY KEY,
			migration VARCHAR(255) NOT NULL,
			batch INT NOT NULL,
			executed_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`
	}

	_, err := m.db.Exec(createTableSQL)
	return err
}

// GetLastBatch returns the highest batch number recorded, or 0 if none.
func (m *Migrator) GetLastBatch() (int, error) {
	var batch sql.NullInt64
	err := m.db.QueryRow("SELECT MAX(batch) FROM olympian_migrations").Scan(&batch)
	if err != nil {
		return 0, err
	}
	if !batch.Valid {
		return 0, nil
	}
	return int(batch.Int64), nil
}

// GetExecutedMigrations returns the names of migrations that have run.
func (m *Migrator) GetExecutedMigrations() (map[string]bool, error) {
	rows, err := m.db.Query("SELECT migration FROM olympian_migrations")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	executed := make(map[string]bool)
	for rows.Next() {
		var migration string
		if err := rows.Scan(&migration); err != nil {
			return nil, err
		}
		executed[migration] = true
	}
	return executed, rows.Err()
}

// RecordMigration marks a migration as run in the given batch.
func (m *Migrator) RecordMigration(name string, batch int) error {
	query := fmt.Sprintf("INSERT INTO olympian_migrations (migration, batch, executed_at) VALUES (%s, %s, %s)",
		m.dialect.Placeholder(1), m.dialect.Placeholder(2), m.dialect.Placeholder(3))
	_, err := m.exec().Exec(query, name, batch, time.Now())
	return err
}

// RemoveMigration deletes a migration's record, marking it as not run.
func (m *Migrator) RemoveMigration(name string) error {
	query := fmt.Sprintf("DELETE FROM olympian_migrations WHERE migration = %s", m.dialect.Placeholder(1))
	_, err := m.exec().Exec(query, name)
	return err
}

// exec returns the running migration's transaction, if any, else the database.
func (m *Migrator) exec() execer {
	mu.RLock()
	defer mu.RUnlock()
	if currentTx != nil {
		return currentTx
	}
	return m.db
}

// inTx runs fn in a transaction when the dialect can roll back DDL and the
// migration hasn't opted out, so a migration and its bookkeeping row commit
// together or not at all. Schema helpers and olympian.Exec join the transaction.
func (m *Migrator) inTx(migration Migration, fn func() error) error {
	if migration.NoTransaction || !transactionalDDL(m.dialect) {
		return fn()
	}
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("migration %s: begin transaction: %w", migration.Name, err)
	}
	setTx(tx, migration.Name)
	defer setTx(nil, "")
	if err := fn(); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migration %s: commit: %w", migration.Name, err)
	}
	return nil
}

// GetMigrationsFromBatch returns the migrations in a batch, newest first.
func (m *Migrator) GetMigrationsFromBatch(batch int) ([]string, error) {
	query := fmt.Sprintf("SELECT migration FROM olympian_migrations WHERE batch = %s ORDER BY id DESC", m.dialect.Placeholder(1))
	rows, err := m.db.Query(query, batch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var migrations []string
	for rows.Next() {
		var migration string
		if err := rows.Scan(&migration); err != nil {
			return nil, err
		}
		migrations = append(migrations, migration)
	}
	return migrations, rows.Err()
}

// migrationLockKey identifies olympian's Postgres advisory lock.
const migrationLockKey int64 = 0x6f6c796d70 // "olymp"

// lock stops two processes migrating the same database at once: the second
// waits, then finds nothing pending. It holds a dedicated connection, so a
// Postgres or MySQL pool needs at least two connections. SQLite needs no lock.
func (m *Migrator) lock() (unlock func(), err error) {
	var acquire, release string
	switch m.dialect.(type) {
	case *PostgresDialect:
		acquire = fmt.Sprintf("SELECT pg_advisory_lock(%d)", migrationLockKey)
		release = fmt.Sprintf("SELECT pg_advisory_unlock(%d)", migrationLockKey)
	case *MySQLDialect:
		// lock names are server-wide, so scope it to this database
		acquire = "SELECT GET_LOCK(CONCAT('olympian:', DATABASE()), -1)"
		release = "SELECT RELEASE_LOCK(CONCAT('olympian:', DATABASE()))"
	default:
		return func() {}, nil
	}

	ctx := context.Background()
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("migration lock: %w", err)
	}
	if _, isMySQL := m.dialect.(*MySQLDialect); isMySQL {
		var got sql.NullInt64
		if err := conn.QueryRowContext(ctx, acquire).Scan(&got); err != nil || got.Int64 != 1 {
			_ = conn.Close()
			return nil, fmt.Errorf("migration lock: GET_LOCK failed: %v", err)
		}
	} else if _, err := conn.ExecContext(ctx, acquire); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("migration lock: %w", err)
	}
	return func() {
		_, _ = conn.ExecContext(ctx, release)
		_ = conn.Close()
	}, nil
}

// Migrate runs every pending migration, in name order, as one new batch.
// On PostgreSQL and SQLite each migration runs in its own transaction, and on
// PostgreSQL and MySQL a database lock stops two processes migrating at once.
func (m *Migrator) Migrate(migrations []Migration) error {
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return m.migrate(migrations)
}

func (m *Migrator) migrate(migrations []Migration) error {
	SetDB(m.db, m.dialect)

	executed, err := m.GetExecutedMigrations()
	if err != nil {
		return fmt.Errorf("failed to get executed migrations: %w", err)
	}

	batch, err := m.GetLastBatch()
	if err != nil {
		return fmt.Errorf("failed to get last batch: %w", err)
	}
	batch++

	var pending []Migration
	for _, migration := range migrations {
		if !executed[migration.Name] {
			pending = append(pending, migration)
		}
	}

	if len(pending) == 0 {
		fmt.Println("Nothing to migrate")
		return nil
	}

	sort.Slice(pending, func(i, j int) bool {
		return pending[i].Name < pending[j].Name
	})

	for _, migration := range pending {
		fmt.Printf("Migrating: %s\n", migration.Name)

		if err := m.inTx(migration, func() error {
			if err := migration.Up(); err != nil {
				return fmt.Errorf("migration %s failed: %w", migration.Name, err)
			}
			if err := m.RecordMigration(migration.Name, batch); err != nil {
				return fmt.Errorf("failed to record migration %s: %w", migration.Name, err)
			}
			return nil
		}); err != nil {
			return err
		}

		fmt.Printf("Migrated:  %s\n", migration.Name)
	}

	return nil
}

// Rollback reverts the last steps batches by running their Down functions.
func (m *Migrator) Rollback(migrations []Migration, steps int) error {
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	SetDB(m.db, m.dialect)

	if steps <= 0 {
		steps = 1
	}

	migrationMap := make(map[string]Migration)
	for _, migration := range migrations {
		migrationMap[migration.Name] = migration
	}

	lastBatch, err := m.GetLastBatch()
	if err != nil {
		return fmt.Errorf("failed to get last batch: %w", err)
	}

	if lastBatch == 0 {
		fmt.Println("Nothing to rollback")
		return nil
	}

	for i := 0; i < steps; i++ {
		batch := lastBatch - i
		if batch <= 0 {
			break
		}

		toRollback, err := m.GetMigrationsFromBatch(batch)
		if err != nil {
			return fmt.Errorf("failed to get migrations from batch %d: %w", batch, err)
		}

		if len(toRollback) == 0 {
			continue
		}

		for _, name := range toRollback {
			migration, ok := migrationMap[name]
			if !ok {
				return fmt.Errorf("migration file not found: %s", name)
			}

			fmt.Printf("Rolling back: %s\n", name)

			if err := m.inTx(migration, func() error {
				if err := migration.Down(); err != nil {
					return fmt.Errorf("rollback %s failed: %w", name, err)
				}
				if err := m.RemoveMigration(name); err != nil {
					return fmt.Errorf("failed to remove migration record %s: %w", name, err)
				}
				return nil
			}); err != nil {
				return err
			}

			fmt.Printf("Rolled back: %s\n", name)
		}
	}

	return nil
}

// Status prints which migrations have run and which are pending.
func (m *Migrator) Status(migrations []Migration) error {
	SetDB(m.db, m.dialect)

	executed, err := m.GetExecutedMigrations()
	if err != nil {
		return fmt.Errorf("failed to get executed migrations: %w", err)
	}

	fmt.Println(strings.Repeat("-", 60))
	fmt.Printf("| %-8s | %-45s |\n", "Status", "Migration")
	fmt.Println(strings.Repeat("-", 60))

	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].Name < migrations[j].Name
	})

	for _, migration := range migrations {
		status := "Pending"
		if executed[migration.Name] {
			status = "Ran"
		}
		fmt.Printf("| %-8s | %-45s |\n", status, migration.Name)
	}

	fmt.Println(strings.Repeat("-", 60))
	return nil
}

// Reset rolls back every batch.
func (m *Migrator) Reset(migrations []Migration) error {
	SetDB(m.db, m.dialect)

	lastBatch, err := m.GetLastBatch()
	if err != nil {
		return err
	}

	if lastBatch == 0 {
		fmt.Println("Nothing to reset")
		return nil
	}

	return m.Rollback(migrations, lastBatch)
}

// Refresh rolls back all migrations and re-runs them.
// Unlike Fresh(), it uses the Down() functions rather than dropping tables directly.
func (m *Migrator) Refresh(migrations []Migration) error {
	if err := m.Reset(migrations); err != nil {
		return fmt.Errorf("failed to reset during refresh: %w", err)
	}
	return m.Migrate(migrations)
}

// Fresh drops every table, then runs all migrations from scratch.
func (m *Migrator) Fresh(migrations []Migration) error {
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	SetDB(m.db, m.dialect)

	// For MySQL, disable foreign key checks before dropping tables
	if _, isMySQL := m.dialect.(*MySQLDialect); isMySQL {
		if _, err := m.db.Exec("SET FOREIGN_KEY_CHECKS = 0"); err != nil {
			return fmt.Errorf("failed to disable foreign key checks: %w", err)
		}
		defer func() {
			_, _ = m.db.Exec("SET FOREIGN_KEY_CHECKS = 1")
		}()
	}

	rows, err := m.db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		if _, ok := m.dialect.(*PostgresDialect); ok {
			rows, err = m.db.Query("SELECT tablename FROM pg_tables WHERE schemaname='public'")
		} else if _, ok := m.dialect.(*MySQLDialect); ok {
			rows, err = m.db.Query("SHOW TABLES")
		}
		if err != nil {
			return fmt.Errorf("failed to get tables: %w", err)
		}
	}
	defer func() { _ = rows.Close() }()

	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			return err
		}
		if table != "olympian_migrations" {
			tables = append(tables, table)
		}
	}

	for _, table := range tables {
		var dropQuery string
		if _, ok := m.dialect.(*PostgresDialect); ok {
			dropQuery = fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", escapeTableName(table, m.dialect))
		} else {
			dropQuery = fmt.Sprintf("DROP TABLE IF EXISTS %s", escapeTableName(table, m.dialect))
		}
		if _, err := m.db.Exec(dropQuery); err != nil {
			return fmt.Errorf("failed to drop table %s: %w", table, err)
		}
	}

	if _, err := m.db.Exec("DELETE FROM olympian_migrations"); err != nil {
		return fmt.Errorf("failed to clear migrations table: %w", err)
	}

	return m.migrate(migrations) // already holding the lock
}
