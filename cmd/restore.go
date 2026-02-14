// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"code.gitea.io/gitea/models/db"
	"code.gitea.io/gitea/modules/log"
	"code.gitea.io/gitea/modules/setting"
	"code.gitea.io/gitea/modules/storage"
	"code.gitea.io/gitea/modules/util"

	"github.com/mholt/archives"
	"github.com/urfave/cli/v3"
)

// CmdRestore represents the available restore sub-command.
var CmdRestore = &cli.Command{
	Name:  "restore",
	Usage: "Restore Gitea files and database from a dump",
	Description: `Restore extracts a dump archive created by "gitea dump" and restores the
configuration, database, repositories, and data files. The dump file is the
only required input; all paths are determined from the restored configuration.`,
	Action: runRestore,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:     "file",
			Aliases:  []string{"f"},
			Usage:    "Path to the dump file to restore from",
			Required: true,
		},
		&cli.BoolFlag{
			Name:    "verbose",
			Aliases: []string{"V"},
			Usage:   "Show process details",
		},
		&cli.BoolFlag{
			Name:    "quiet",
			Aliases: []string{"q"},
			Usage:   "Only display warnings and errors",
		},
		&cli.StringFlag{
			Name:    "tempdir",
			Aliases: []string{"t"},
			Value:   os.TempDir(),
			Usage:   "Temporary dir path for extraction",
		},
		&cli.BoolFlag{
			Name:    "skip-repository",
			Aliases: []string{"R"},
			Usage:   "Skip restoring repositories",
		},
		&cli.BoolFlag{
			Name:    "skip-log",
			Aliases: []string{"L"},
			Usage:   "Skip restoring log files",
		},
		&cli.BoolFlag{
			Name:  "skip-custom-dir",
			Usage: "Skip restoring custom directory",
		},
		&cli.BoolFlag{
			Name:  "skip-lfs-data",
			Usage: "Skip restoring LFS data",
		},
		&cli.BoolFlag{
			Name:  "skip-attachment-data",
			Usage: "Skip restoring attachment data",
		},
		&cli.BoolFlag{
			Name:  "skip-package-data",
			Usage: "Skip restoring package data",
		},
		&cli.BoolFlag{
			Name:  "skip-db",
			Usage: "Skip restoring the database",
		},
	},
}

func runRestore(ctx context.Context, cmd *cli.Command) error {
	quiet := cmd.Bool("quiet")
	verbose := cmd.Bool("verbose")
	if verbose && quiet {
		fatal("Option --quiet and --verbose cannot both be set")
	}

	setupConsoleLogger(util.Iif(quiet, log.WARN, log.INFO), log.CanColorStderr, os.Stderr)

	dumpFile := cmd.String("file")
	var err error
	dumpFile, err = filepath.Abs(dumpFile)
	if err != nil {
		fatal("Unable to get absolute path of dump file: %v", err)
	}
	if exist, _ := util.IsExist(dumpFile); !exist {
		fatal("Dump file %q does not exist", dumpFile)
	}

	tmpDir := cmd.String("tempdir")
	if _, err := os.Stat(tmpDir); os.IsNotExist(err) {
		fatal("Temporary directory does not exist: %s", tmpDir)
	}

	// Create a staging directory for extraction
	stagingDir, err := os.MkdirTemp(tmpDir, "gitea-restore-")
	if err != nil {
		fatal("Failed to create temp staging directory: %v", err)
	}
	defer os.RemoveAll(stagingDir)

	// Step 1: Extract archive
	log.Info("Extracting dump file %s ...", dumpFile)
	if err := extractArchive(ctx, dumpFile, stagingDir, verbose); err != nil {
		fatal("Failed to extract dump file: %v", err)
	}

	// Step 2: Restore app.ini
	appIniPath := filepath.Join(stagingDir, "app.ini")
	if exist, _ := util.IsExist(appIniPath); exist {
		log.Info("Restoring configuration to %s", setting.CustomConf)
		if err := os.MkdirAll(filepath.Dir(setting.CustomConf), os.ModePerm); err != nil {
			fatal("Failed to create config directory: %v", err)
		}
		if err := util.CopyFile(appIniPath, setting.CustomConf); err != nil {
			fatal("Failed to restore app.ini: %v", err)
		}
	} else {
		log.Warn("No app.ini found in dump, using existing configuration")
	}

	// Step 3: Reload settings from restored config
	setting.InitCfgProvider(setting.CustomConf)
	setting.LoadCommonSettings()
	setting.DisableLoggerInit()
	setting.LoadSettings()

	// Step 4: Prepare target directories
	if err := setting.PrepareAppDataPath(); err != nil {
		fatal("Failed to prepare app data path: %v", err)
	}

	// Step 5: Restore database
	if cmd.Bool("skip-db") {
		log.Info("Skipping database restore")
	} else {
		dbSQLPath := filepath.Join(stagingDir, "gitea-db.sql")
		if exist, _ := util.IsExist(dbSQLPath); exist {
			log.Info("Restoring database...")

			setting.InitSQLLoggersForCli(log.INFO)
			if err := db.InitEngine(ctx); err != nil {
				fatal("Failed to initialize database engine: %v", err)
			}

			if err := db.RestoreDatabase(ctx, dbSQLPath); err != nil {
				fatal("Failed to restore database: %v", err)
			}
			log.Info("Database restored successfully")
		} else {
			log.Warn("No gitea-db.sql found in dump, skipping database restore")
		}
	}

	// Step 6: Restore repositories
	if cmd.Bool("skip-repository") {
		log.Info("Skipping repository restore")
	} else {
		reposDir := filepath.Join(stagingDir, "repos")
		if exist, _ := util.IsExist(reposDir); exist {
			log.Info("Restoring repositories to %s ...", setting.RepoRootPath)
			if err := os.MkdirAll(setting.RepoRootPath, os.ModePerm); err != nil {
				fatal("Failed to create repo directory: %v", err)
			}
			if err := copyRecursive(reposDir, setting.RepoRootPath, verbose); err != nil {
				fatal("Failed to restore repositories: %v", err)
			}
		}
	}

	// Step 7: Restore data directory (excluding LFS, attachments, packages which are handled via storage)
	dataDir := filepath.Join(stagingDir, "data")
	if exist, _ := util.IsExist(dataDir); exist {
		log.Info("Restoring data directory to %s ...", setting.AppDataPath)
		excludes := []string{
			filepath.Join(dataDir, "lfs"),
			filepath.Join(dataDir, "attachments"),
			filepath.Join(dataDir, "packages"),
		}
		if err := copyRecursiveExclude(dataDir, setting.AppDataPath, excludes, verbose); err != nil {
			fatal("Failed to restore data directory: %v", err)
		}
	}

	// Step 8: Restore LFS, attachments, packages via storage API
	if err := storage.Init(); err != nil {
		fatal("Failed to initialize storage: %v", err)
	}

	if cmd.Bool("skip-lfs-data") {
		log.Info("Skipping LFS data restore")
	} else {
		lfsDir := filepath.Join(stagingDir, "data", "lfs")
		if exist, _ := util.IsExist(lfsDir); exist {
			log.Info("Restoring LFS objects...")
			if err := restoreStorageObjects(lfsDir, storage.LFS, verbose); err != nil {
				fatal("Failed to restore LFS objects: %v", err)
			}
		}
	}

	if cmd.Bool("skip-attachment-data") {
		log.Info("Skipping attachment data restore")
	} else {
		attachDir := filepath.Join(stagingDir, "data", "attachments")
		if exist, _ := util.IsExist(attachDir); exist {
			log.Info("Restoring attachments...")
			if err := restoreStorageObjects(attachDir, storage.Attachments, verbose); err != nil {
				fatal("Failed to restore attachments: %v", err)
			}
		}
	}

	if cmd.Bool("skip-package-data") {
		log.Info("Skipping package data restore")
	} else {
		pkgDir := filepath.Join(stagingDir, "data", "packages")
		if exist, _ := util.IsExist(pkgDir); exist {
			log.Info("Restoring packages...")
			if err := restoreStorageObjects(pkgDir, storage.Packages, verbose); err != nil {
				fatal("Failed to restore packages: %v", err)
			}
		}
	}

	// Step 9: Restore custom directory
	if cmd.Bool("skip-custom-dir") {
		log.Info("Skipping custom directory restore")
	} else {
		customDir := filepath.Join(stagingDir, "custom")
		if exist, _ := util.IsExist(customDir); exist {
			log.Info("Restoring custom directory to %s ...", setting.CustomPath)
			if err := os.MkdirAll(setting.CustomPath, os.ModePerm); err != nil {
				fatal("Failed to create custom directory: %v", err)
			}
			if err := copyRecursive(customDir, setting.CustomPath, verbose); err != nil {
				fatal("Failed to restore custom directory: %v", err)
			}
		}
	}

	// Step 10: Restore log directory
	if cmd.Bool("skip-log") {
		log.Info("Skipping log restore")
	} else {
		logDir := filepath.Join(stagingDir, "log")
		if exist, _ := util.IsExist(logDir); exist {
			log.Info("Restoring log directory to %s ...", setting.Log.RootPath)
			if err := os.MkdirAll(setting.Log.RootPath, os.ModePerm); err != nil {
				fatal("Failed to create log directory: %v", err)
			}
			if err := copyRecursive(logDir, setting.Log.RootPath, verbose); err != nil {
				fatal("Failed to restore log directory: %v", err)
			}
		}
	}

	log.Info("Restore completed successfully")
	return nil
}

// extractArchive extracts a dump archive to the destination directory using mholt/archives.
func extractArchive(ctx context.Context, archivePath, destDir string, verbose bool) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	format, stream, err := archives.Identify(ctx, filepath.Base(archivePath), f)
	if err != nil {
		return err
	}

	extractor, ok := format.(archives.Extractor)
	if !ok {
		return fmt.Errorf("archive format %T does not support extraction", format)
	}

	return extractor.Extract(ctx, stream, func(ctx context.Context, fi archives.FileInfo) error {
		destPath := filepath.Join(destDir, filepath.FromSlash(path.Clean(fi.NameInArchive)))

		if verbose {
			log.Info("Extracting: %s", fi.NameInArchive)
		}

		if fi.IsDir() {
			return os.MkdirAll(destPath, fi.Mode()|os.ModePerm)
		}

		if err := os.MkdirAll(filepath.Dir(destPath), os.ModePerm); err != nil {
			return err
		}

		srcFile, err := fi.Open()
		if err != nil {
			return err
		}
		defer srcFile.Close()

		outFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode())
		if err != nil {
			return err
		}
		defer outFile.Close()

		_, err = io.Copy(outFile, srcFile)
		return err
	})
}

// copyRecursive copies a directory tree from src to dst, preserving file permissions and timestamps.
func copyRecursive(src, dst string, verbose bool) error {
	return filepath.Walk(src, func(srcPath string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relPath, err := filepath.Rel(src, srcPath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dst, relPath)

		if info.IsDir() {
			return os.MkdirAll(dstPath, info.Mode()|os.ModePerm)
		}

		if !info.Mode().IsRegular() {
			return nil
		}

		if verbose {
			log.Info("Copying: %s", relPath)
		}

		return util.CopyFile(srcPath, dstPath)
	})
}

// copyRecursiveExclude copies a directory tree from src to dst, skipping any paths in the excludes list.
func copyRecursiveExclude(src, dst string, excludes []string, verbose bool) error {
	return filepath.Walk(src, func(srcPath string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}

		for _, excl := range excludes {
			if strings.HasPrefix(srcPath, excl) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}

		relPath, err := filepath.Rel(src, srcPath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dst, relPath)

		if info.IsDir() {
			return os.MkdirAll(dstPath, info.Mode()|os.ModePerm)
		}

		if !info.Mode().IsRegular() {
			return nil
		}

		if verbose {
			log.Info("Copying: %s", relPath)
		}

		return util.CopyFile(srcPath, dstPath)
	})
}

// restoreStorageObjects walks a local directory and saves each file to the given storage backend.
func restoreStorageObjects(srcDir string, objStorage storage.ObjectStorage, verbose bool) error {
	return filepath.Walk(srcDir, func(srcPath string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}

		relPath, err := filepath.Rel(srcDir, srcPath)
		if err != nil {
			return err
		}
		objPath := filepath.ToSlash(relPath)

		if verbose {
			log.Info("Restoring storage object: %s", objPath)
		}

		f, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		defer f.Close()

		_, err = objStorage.Save(objPath, f, info.Size())
		return err
	})
}
