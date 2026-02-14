// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package db

import (
	"context"
	"fmt"
	"os"

	"code.gitea.io/gitea/modules/log"
	"code.gitea.io/gitea/modules/setting"
)

// RestoreDatabase drops all existing tables and imports the SQL dump file.
// The database engine must be initialized before calling this function.
func RestoreDatabase(ctx context.Context, sqlFilePath string) error {
	if setting.Database.Type.IsSQLite3() {
		return restoreSQLiteDB(ctx, sqlFilePath)
	}
	return restoreServerDB(sqlFilePath)
}

// restoreSQLiteDB handles SQLite restore by removing the DB file and importing fresh.
func restoreSQLiteDB(ctx context.Context, sqlFilePath string) error {
	dbPath := setting.Database.Path
	log.Info("SQLite: removing existing database file %s", dbPath)

	// Close the current engine to release file locks
	UnsetDefaultEngine()

	// Remove the existing database file if it exists
	if err := os.Remove(dbPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove existing SQLite database: %w", err)
	}

	// Re-initialize the engine (creates a fresh SQLite file via the rwc mode in the connection string)
	if err := InitEngine(ctx); err != nil {
		return fmt.Errorf("failed to re-init database engine: %w", err)
	}

	return importSQL(sqlFilePath)
}

// restoreServerDB handles MySQL/PostgreSQL/MSSQL restore by dropping all tables then importing.
func restoreServerDB(sqlFilePath string) error {
	log.Info("Dropping all existing tables...")
	if err := dropAllTables(); err != nil {
		return fmt.Errorf("failed to drop existing tables: %w", err)
	}
	log.Info("Importing database from SQL dump...")
	return importSQL(sqlFilePath)
}

// dropAllTables enumerates all tables in the database and drops them.
func dropAllTables() error {
	tables, err := xormEngine.DBMetas()
	if err != nil {
		return fmt.Errorf("failed to get table list: %w", err)
	}

	if len(tables) == 0 {
		return nil
	}

	sess := xormEngine.NewSession()
	defer sess.Close()
	if err := sess.Begin(); err != nil {
		return err
	}

	// Disable foreign key checks for MySQL
	if setting.Database.Type.IsMySQL() {
		if _, err := sess.Exec("SET FOREIGN_KEY_CHECKS = 0"); err != nil {
			return err
		}
	}

	for _, table := range tables {
		var dropSQL string
		if setting.Database.Type.IsPostgreSQL() {
			dropSQL = fmt.Sprintf(`DROP TABLE IF EXISTS "%s" CASCADE`, table.Name)
		} else {
			dropSQL = fmt.Sprintf("DROP TABLE IF EXISTS `%s`", table.Name)
		}
		log.Info("Dropping table: %s", table.Name)
		if _, err := sess.Exec(dropSQL); err != nil {
			return fmt.Errorf("failed to drop table %s: %w", table.Name, err)
		}
	}

	// Re-enable foreign key checks for MySQL
	if setting.Database.Type.IsMySQL() {
		if _, err := sess.Exec("SET FOREIGN_KEY_CHECKS = 1"); err != nil {
			return err
		}
	}

	return sess.Commit()
}

// importSQL reads the SQL dump file and imports it using xorm's Import method.
func importSQL(sqlFilePath string) error {
	f, err := os.Open(sqlFilePath)
	if err != nil {
		return fmt.Errorf("failed to open SQL file %s: %w", sqlFilePath, err)
	}
	defer f.Close()

	_, err = xormEngine.Import(f)
	if err != nil {
		return fmt.Errorf("failed to import SQL: %w", err)
	}
	return nil
}
