package main

import (
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type MigrationType string

const (
	TypeVersioned MigrationType = "V"
	TypeRepeatable MigrationType = "R"
	TypeUndo MigrationType = "U"
)

type Migration struct {
	Type     MigrationType
	Version  int
	Name     string
	Filename string
	Path     string
	Checksum string
}

type MigrationRecord struct {
	Version   int
	Filename  string
	Checksum  string
	AppliedAt string
	Status    string
}

var (
	dbPath     string
	migrationsDir string
	schemaName string
)

func main() {
	flag.StringVar(&dbPath, "db", "./app.db", "Path to SQLite database file")
	flag.StringVar(&migrationsDir, "dir", "./migrations", "Directory containing migration files")
	flag.StringVar(&schemaName, "schema", "public", "Schema name for ${SCHEMA} placeholder replacement")
	flag.Parse()

	args := flag.Args()
	if len(args) == 0 {
		fmt.Println("Usage: go run main.go -db <db_path> <command> [args]")
		fmt.Println("Commands: migrate, rollback <N>, info")
		os.Exit(1)
	}

	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		fmt.Printf("Failed to open database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	if err := initSchemaMigrationsTable(db); err != nil {
		fmt.Printf("Failed to initialize schema_migrations table: %v\n", err)
		os.Exit(1)
	}

	command := args[0]
	switch command {
	case "migrate":
		if err := runMigrate(db); err != nil {
			fmt.Printf("Migration failed: %v\n", err)
			os.Exit(1)
		}
	case "rollback":
		if len(args) < 2 {
			fmt.Println("Usage: rollback <N>")
			os.Exit(1)
		}
		n, err := strconv.Atoi(args[1])
		if err != nil {
			fmt.Printf("Invalid N: %v\n", err)
			os.Exit(1)
		}
		if err := runRollback(db, n); err != nil {
			fmt.Printf("Rollback failed: %v\n", err)
			os.Exit(1)
		}
	case "info":
		if err := runInfo(db); err != nil {
			fmt.Printf("Info command failed: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Printf("Unknown command: %s\n", command)
		os.Exit(1)
	}
}

func initSchemaMigrationsTable(db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		filename TEXT NOT NULL,
		checksum TEXT NOT NULL,
		applied_at DATETIME NOT NULL,
		status TEXT NOT NULL
	);
	`
	_, err := db.Exec(query)
	return err
}

func parseMigrationFiles() ([]Migration, error) {
	files, err := os.ReadDir(migrationsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Migration{}, nil
		}
		return nil, err
	}

	var migrations []Migration
	pattern := regexp.MustCompile(`^([VRU])(\d+)__([A-Za-z0-9_]+)\.sql$`)

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		matches := pattern.FindStringSubmatch(file.Name())
		if matches == nil {
			continue
		}

		version, err := strconv.Atoi(matches[2])
		if err != nil {
			continue
		}

		path := filepath.Join(migrationsDir, file.Name())
		checksum, err := calculateChecksum(path)
		if err != nil {
			return nil, err
		}

		migrations = append(migrations, Migration{
			Type:     MigrationType(matches[1]),
			Version:  version,
			Name:     matches[3],
			Filename: file.Name(),
			Path:     path,
			Checksum: checksum,
		})
	}

	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].Version < migrations[j].Version
	})

	return migrations, nil
}

func calculateChecksum(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := md5.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

func getAppliedMigrations(db *sql.DB) (map[int]MigrationRecord, error) {
	rows, err := db.Query(`
		SELECT version, filename, checksum, applied_at, status 
		FROM schema_migrations 
		ORDER BY version
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int]MigrationRecord)
	for rows.Next() {
		var record MigrationRecord
		err := rows.Scan(&record.Version, &record.Filename, &record.Checksum, &record.AppliedAt, &record.Status)
		if err != nil {
			return nil, err
		}
		result[record.Version] = record
	}

	return result, nil
}

func replacePlaceholders(sql string) string {
	return strings.ReplaceAll(sql, "${SCHEMA}", schemaName)
}

func executeMigration(db *sql.DB, migration Migration) error {
	content, err := os.ReadFile(migration.Path)
	if err != nil {
		return err
	}

	sql := replacePlaceholders(string(content))

	tx, err := db.Begin()
	if err != nil {
		return err
	}

	if _, err := tx.Exec(sql); err != nil {
		tx.Rollback()
		return err
	}

	status := "Applied"
	now := time.Now().Format("2006-01-02 15:04:05")

	if migration.Type == TypeRepeatable {
		_, err = tx.Exec(`
			INSERT OR REPLACE INTO schema_migrations (version, filename, checksum, applied_at, status)
			VALUES (?, ?, ?, ?, ?)
		`, migration.Version, migration.Filename, migration.Checksum, now, status)
	} else {
		_, err = tx.Exec(`
			INSERT INTO schema_migrations (version, filename, checksum, applied_at, status)
			VALUES (?, ?, ?, ?, ?)
		`, migration.Version, migration.Filename, migration.Checksum, now, status)
	}

	if err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit()
}

func markMigrationFailed(db *sql.DB, migration Migration) error {
	now := time.Now().Format("2006-01-02 15:04:05")
	_, err := db.Exec(`
		INSERT OR REPLACE INTO schema_migrations (version, filename, checksum, applied_at, status)
		VALUES (?, ?, ?, ?, ?)
	`, migration.Version, migration.Filename, migration.Checksum, now, "Failed")
	return err
}

func runMigrate(db *sql.DB) error {
	migrations, err := parseMigrationFiles()
	if err != nil {
		return err
	}

	applied, err := getAppliedMigrations(db)
	if err != nil {
		return err
	}

	var versioned []Migration
	var repeatable []Migration

	for _, m := range migrations {
		if m.Type == TypeVersioned {
			versioned = append(versioned, m)
		} else if m.Type == TypeRepeatable {
			repeatable = append(repeatable, m)
		}
	}

	for _, m := range versioned {
		record, exists := applied[m.Version]
		if !exists {
			fmt.Printf("Executing versioned migration: %s\n", m.Filename)
			if err := executeMigration(db, m); err != nil {
				markMigrationFailed(db, m)
				fmt.Printf("Failed to execute migration %s: %v\n", m.Filename, err)
				return err
			}
			fmt.Printf("Successfully applied: %s\n", m.Filename)
		} else if record.Status == "Failed" {
			fmt.Printf("Retrying failed migration: %s\n", m.Filename)
			if err := executeMigration(db, m); err != nil {
				markMigrationFailed(db, m)
				fmt.Printf("Failed to execute migration %s: %v\n", m.Filename, err)
				return err
			}
			fmt.Printf("Successfully applied: %s\n", m.Filename)
		}
	}

	for _, m := range repeatable {
		record, exists := applied[m.Version]
		if !exists || record.Checksum != m.Checksum {
			if exists {
				fmt.Printf("Updating repeatable migration (checksum changed): %s\n", m.Filename)
			} else {
				fmt.Printf("Executing repeatable migration: %s\n", m.Filename)
			}
			if err := executeMigration(db, m); err != nil {
				markMigrationFailed(db, m)
				fmt.Printf("Failed to execute migration %s: %v\n", m.Filename, err)
				return err
			}
			fmt.Printf("Successfully applied: %s\n", m.Filename)
		}
	}

	fmt.Println("All migrations completed successfully!")
	return nil
}

func runRollback(db *sql.DB, n int) error {
	migrations, err := parseMigrationFiles()
	if err != nil {
		return err
	}

	applied, err := getAppliedMigrations(db)
	if err != nil {
		return err
	}

	undoMap := make(map[int]Migration)
	versionedMap := make(map[int]Migration)
	for _, m := range migrations {
		if m.Type == TypeUndo {
			undoMap[m.Version] = m
		} else if m.Type == TypeVersioned {
			versionedMap[m.Version] = m
		}
	}

	var appliedVersions []int
	for v, record := range applied {
		if record.Status == "Applied" {
			appliedVersions = append(appliedVersions, v)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(appliedVersions)))

	if len(appliedVersions) < n {
		n = len(appliedVersions)
	}

	for i := 0; i < n; i++ {
		version := appliedVersions[i]
		undo, exists := undoMap[version]
		if !exists {
			vFile, vExists := versionedMap[version]
			var expectedName string
			if vExists {
				expectedName = fmt.Sprintf("U%d__%s.sql", version, vFile.Name)
			} else {
				expectedName = fmt.Sprintf("U%d__<name>.sql", version)
			}
			return fmt.Errorf("missing undo file for V%d: %s", version, expectedName)
		}

		fmt.Printf("Rolling back version %d using: %s\n", version, undo.Filename)
		if err := executeRollback(db, undo, version); err != nil {
			fmt.Printf("Failed to rollback version %d: %v\n", version, err)
			return err
		}
		fmt.Printf("Successfully rolled back version %d\n", version)
	}

	fmt.Printf("Rollback of %d migrations completed!\n", n)
	return nil
}

func executeRollback(db *sql.DB, undo Migration, version int) error {
	content, err := os.ReadFile(undo.Path)
	if err != nil {
		return err
	}

	sql := replacePlaceholders(string(content))

	tx, err := db.Begin()
	if err != nil {
		return err
	}

	if _, err := tx.Exec(sql); err != nil {
		tx.Rollback()
		return err
	}

	_, err = tx.Exec("DELETE FROM schema_migrations WHERE version = ?", version)
	if err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit()
}

func runInfo(db *sql.DB) error {
	migrations, err := parseMigrationFiles()
	if err != nil {
		return err
	}

	applied, err := getAppliedMigrations(db)
	if err != nil {
		return err
	}

	fmt.Printf("%-10s %-30s %-10s %s\n", "Version", "Filename", "Status", "Applied At")
	fmt.Println(strings.Repeat("-", 80))

	for _, m := range migrations {
		if m.Type == TypeUndo {
			continue
		}

		record, exists := applied[m.Version]
		status := "Pending"
		appliedAt := "-"

		if exists {
			status = record.Status
			if status == "Applied" {
				if m.Type == TypeRepeatable && record.Checksum != m.Checksum {
					status = "Outdated"
				}
			}
			appliedAt = record.AppliedAt
		}

		fmt.Printf("%-10d %-30s %-10s %s\n", m.Version, m.Filename, status, appliedAt)
	}

	return nil
}
