package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	migrationDirName          = "migration"
	migrationScriptName       = "migrate.sh"
	migrationDispatcherMarker = "# capsulad-migration-dispatcher"
	appliedMigrationsFileName = "migrations.applied"
)

// migrationTimeout bounds each bundle migration script so a hung script cannot
// leave the daemon stopped indefinitely.
var migrationTimeout = 5 * time.Minute

// migrationStep describes one ordered POSIX-shell migration discovered inside a
// bundle's migration/ directory. A migration is either a self-contained *.sh
// script or a subdirectory containing migrate.sh and companion files.
type migrationStep struct {
	name   string // logical ID (filename without .sh, subdir name, or "migrate" for legacy bundles)
	script string // path to the POSIX-shell entrypoint
	dir    string // non-empty when the migration owns a directory (subdir or legacy migration/)
}

// appliedMigration is one recorded entry in <data-dir>/migrations.applied.
type appliedMigration struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

type appliedLedger struct {
	entries []appliedMigration
	byPair  map[string]bool
}

func (l *appliedLedger) has(name, hash string) bool {
	if l == nil {
		return false
	}
	return l.byPair[name+"\x00"+hash]
}

func (l *appliedLedger) add(name, hash string) {
	if l.byPair == nil {
		l.byPair = map[string]bool{}
	}
	key := name + "\x00" + hash
	if l.byPair[key] {
		return
	}
	l.byPair[key] = true
	l.entries = append(l.entries, appliedMigration{Name: name, SHA256: hash})
}

// scanMigrationDir discovers ordered migration steps inside dir.
//
// Supported layouts:
//   - Multi-script layout: one or more top-level *.sh scripts (excluding
//     migrate.sh) and/or subdirectories each containing migrate.sh, sorted
//     lexicographically by migration name. A generated migrate.sh carrying the
//     # capsulad-migration-dispatcher marker may sit beside them for v1.1.0 OTA
//     compatibility and is returned separately as dispatcherPath.
//   - Legacy single-script layout (v1.1.0 bundles): a single migrate.sh without
//     the dispatcher marker and no sibling named migrations.
func scanMigrationDir(dir string) ([]migrationStep, string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("bundle entry %q: symlinks are not supported; copy the target into the bundle instead", dir)
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("bundle entry %q must be a directory", dir)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", err
	}

	var (
		steps          []migrationStep
		seenNames      = map[string]string{}
		dispatcherPath string
		legacyScript   string
		otherEntries   []string
	)
	for _, entry := range entries {
		name := entry.Name()
		if isAppleDouble(name) {
			continue
		}
		entryPath := filepath.Join(dir, name)
		entryInfo, err := os.Lstat(entryPath)
		if err != nil {
			return nil, "", err
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			return nil, "", fmt.Errorf("bundle migration entry %q: symlinks are not supported; copy the target into the bundle instead", entryPath)
		}
		if name == migrationScriptName {
			if !entryInfo.Mode().IsRegular() {
				return nil, "", fmt.Errorf("bundle migration script %q must be a regular file", entryPath)
			}
			isDisp, err := isMigrationDispatcher(entryPath)
			if err != nil {
				return nil, "", err
			}
			if isDisp {
				dispatcherPath = entryPath
			} else {
				legacyScript = entryPath
			}
			continue
		}
		if entryInfo.IsDir() {
			if strings.ContainsAny(name, " \t\r\n") {
				return nil, "", fmt.Errorf("bundle migration %q: name must not contain whitespace", entryPath)
			}
			scriptPath := filepath.Join(entryPath, migrationScriptName)
			scriptInfo, err := os.Lstat(scriptPath)
			if errors.Is(err, fs.ErrNotExist) {
				return nil, "", fmt.Errorf("bundle migration directory %q has no %s", entryPath, migrationScriptName)
			}
			if err != nil {
				return nil, "", err
			}
			if scriptInfo.Mode()&os.ModeSymlink != 0 {
				return nil, "", fmt.Errorf("bundle migration script %q: symlinks are not supported; copy the script into the bundle instead", scriptPath)
			}
			if !scriptInfo.Mode().IsRegular() {
				return nil, "", fmt.Errorf("bundle migration script %q must be a regular file", scriptPath)
			}
			if err := validateMigrationTree(entryPath); err != nil {
				return nil, "", err
			}
			if prev, dup := seenNames[name]; dup {
				return nil, "", fmt.Errorf("bundle migration %q duplicates %q", entryPath, prev)
			}
			seenNames[name] = entryPath
			steps = append(steps, migrationStep{name: name, script: scriptPath, dir: entryPath})
			continue
		}
		if !entryInfo.Mode().IsRegular() {
			return nil, "", fmt.Errorf("bundle migration entry %q: only regular files and directories are supported", entryPath)
		}
		if strings.HasSuffix(name, ".sh") {
			stepName := strings.TrimSuffix(name, ".sh")
			if stepName == "" || strings.ContainsAny(stepName, " \t\r\n") {
				return nil, "", fmt.Errorf("bundle migration %q: invalid migration name", entryPath)
			}
			if prev, dup := seenNames[stepName]; dup {
				return nil, "", fmt.Errorf("bundle migration %q duplicates %q", entryPath, prev)
			}
			seenNames[stepName] = entryPath
			steps = append(steps, migrationStep{name: stepName, script: entryPath})
			continue
		}
		otherEntries = append(otherEntries, entryPath)
	}

	if len(steps) > 0 {
		if legacyScript != "" {
			return nil, "", fmt.Errorf("bundle migration directory %q mixes legacy %s with named migrations; remove %s or convert it into a named migration script", dir, migrationScriptName, migrationScriptName)
		}
		sort.Slice(steps, func(i, j int) bool { return steps[i].name < steps[j].name })
		for _, p := range otherEntries {
			fmt.Fprintf(os.Stderr, "deploy: ignoring unknown migration entry %q\n", p)
		}
		return steps, dispatcherPath, nil
	}

	if legacyScript != "" {
		for _, p := range otherEntries {
			fmt.Fprintf(os.Stderr, "deploy: ignoring unknown migration entry %q\n", p)
		}
		return []migrationStep{{name: "migrate", script: legacyScript, dir: dir}}, "", nil
	}
	if dispatcherPath != "" {
		return nil, "", fmt.Errorf("bundle migration directory %q has dispatcher %s but no migration scripts", dir, migrationScriptName)
	}
	return nil, "", fmt.Errorf("bundle migration directory %q has no migration scripts", dir)
}

func validateMigrationTree(dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == dir {
			return nil
		}
		if isAppleDouble(entry.Name()) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("bundle migration entry %q: symlinks are not supported; copy the target into the bundle instead", path)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("bundle migration entry %q: only regular files are supported", path)
		}
		return nil
	})
}

func isMigrationDispatcher(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(io.LimitReader(f, 4096))
	for i := 0; i < 5 && scanner.Scan(); i++ {
		if strings.TrimSpace(scanner.Text()) == migrationDispatcherMarker {
			return true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func validateMigrationSteps(steps []migrationStep, dispatcherPath string) error {
	for _, step := range steps {
		if err := validateShellScriptAt(step.script, "migration script "+step.name); err != nil {
			return err
		}
	}
	if dispatcherPath != "" {
		if err := validateShellScriptAt(dispatcherPath, "migration dispatcher"); err != nil {
			return err
		}
	}
	return nil
}

// runMigrations executes pending migrations in order with dataDir as the
// working directory. Each migration is hashed independently with SHA-256 and
// tracked by (name, sha256) in <data-dir>/migrations.applied: unchanged
// migrations already recorded are skipped, updated or newly added migrations
// run once and record atomically after exit 0, and a failing migration stops
// execution without recording its own entry.
func runMigrations(dataDir, platform, fromVersion, toVersion string, steps []migrationStep) error {
	if len(steps) == 0 {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return fmt.Errorf("create data directory for migration: %w", err)
	}
	appliedPath := filepath.Join(dataDir, appliedMigrationsFileName)
	ledger, err := readAppliedMigrations(appliedPath)
	if err != nil {
		return fmt.Errorf("read applied migrations %s: %w", appliedPath, err)
	}

	for _, step := range steps {
		// A directory bundle may have been named relatively; cmd.Dir changes the
		// child's working directory, so resolve script paths before execution.
		absStep := step
		script, err := filepath.Abs(step.script)
		if err != nil {
			return fmt.Errorf("resolve migration script %s: %w", step.script, err)
		}
		absStep.script = script
		if step.dir != "" {
			dir, err := filepath.Abs(step.dir)
			if err != nil {
				return fmt.Errorf("resolve migration directory %s: %w", step.dir, err)
			}
			absStep.dir = dir
		}

		hash, err := migrationStepSHA256(absStep)
		if err != nil {
			return fmt.Errorf("hash migration %s: %w", step.name, err)
		}
		if ledger.has(step.name, hash) {
			fmt.Printf("migration %s already applied (%s); skipping\n", step.name, hash[:12])
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), migrationTimeout)
		cmd := exec.CommandContext(ctx, "/bin/sh", absStep.script)
		cmd.Dir = dataDir
		cmd.Env = migrationEnv(dataDir, platform, fromVersion, toVersion, step.name, hash)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		runErr := cmd.Run()
		timedOut := ctx.Err() == context.DeadlineExceeded
		cancel()
		if runErr != nil {
			if timedOut {
				return fmt.Errorf("migration script %s (%s) timed out after %s", step.name, step.script, migrationTimeout)
			}
			return fmt.Errorf("migration script %s (%s) failed: %w", step.name, step.script, runErr)
		}

		if err := recordAppliedMigration(appliedPath, step.name, hash); err != nil {
			return fmt.Errorf("record applied migration %s: %w", appliedPath, err)
		}
		ledger.add(step.name, hash)
		fmt.Printf("migration %s completed (%s)\n", step.name, hash[:12])
	}
	return nil
}

func migrationStepSHA256(step migrationStep) (string, error) {
	if step.dir != "" {
		return migrationDirSHA256(step.dir)
	}
	raw, err := os.ReadFile(step.script)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// migrationDirSHA256 computes a deterministic SHA-256 digest over every regular
// non-AppleDouble file in dir, ordered by slash-normalized relative path, so
// modifying migrate.sh or any companion file beside it produces a new digest.
func migrationDirSHA256(dir string) (string, error) {
	var rels []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == dir {
			return nil
		}
		if isAppleDouble(entry.Name()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %s is not supported", path)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(rels)
	h := sha256.New()
	for _, rel := range rels {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", rel, len(raw))
		_, _ = h.Write(raw)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readAppliedMigrations(path string) (*appliedLedger, error) {
	ledger := &appliedLedger{byPair: map[string]bool{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ledger, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		ledger.add(fields[1], fields[0])
	}
	return ledger, nil
}

func recordAppliedMigration(path, name, hash string) error {
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var b strings.Builder
	seen := false
	for _, line := range strings.Split(string(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "#") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 && fields[0] == hash && fields[1] == name {
				seen = true
			}
		}
		b.WriteString(trimmed)
		b.WriteByte('\n')
	}
	if !seen {
		fmt.Fprintf(&b, "%s  %s\n", hash, name)
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// migrationEnv inherits the operator's environment but replaces the identity
// values this deployment defines, so a stale shell setting cannot redirect the
// script to another installation.
func migrationEnv(dataDir, platform, fromVersion, toVersion, migrationName, migrationHash string) []string {
	env := os.Environ()
	kept := make([]string, 0, len(env)+6)
	for _, kv := range env {
		if strings.HasPrefix(kv, "CAPSULAD_DATA_DIR=") || strings.HasPrefix(kv, "CAPSULAD_PLATFORM=") ||
			strings.HasPrefix(kv, "CAPSULAD_FROM_VERSION=") || strings.HasPrefix(kv, "CAPSULAD_TO_VERSION=") ||
			strings.HasPrefix(kv, "CAPSULAD_MIGRATION_NAME=") || strings.HasPrefix(kv, "CAPSULAD_MIGRATION_SHA256=") {
			continue
		}
		kept = append(kept, kv)
	}
	kept = append(kept, "CAPSULAD_DATA_DIR="+dataDir)
	if platform != "" {
		kept = append(kept, "CAPSULAD_PLATFORM="+platform)
	}
	if fromVersion != "" {
		kept = append(kept, "CAPSULAD_FROM_VERSION="+fromVersion)
	}
	if toVersion != "" {
		kept = append(kept, "CAPSULAD_TO_VERSION="+toVersion)
	}
	if migrationName != "" {
		kept = append(kept, "CAPSULAD_MIGRATION_NAME="+migrationName)
	}
	if migrationHash != "" {
		kept = append(kept, "CAPSULAD_MIGRATION_SHA256="+migrationHash)
	}
	return kept
}

// runMigrate implements `capsulad-cli migrate status` and
// `capsulad-cli migrate run DIR`. The generated migration/migrate.sh
// compatibility dispatcher invokes `migrate run` when a v1.1.0 deployer
// upgrades to a multi-script bundle.
func runMigrate(args []string, dataDir string, jsonOut bool) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: capsulad-cli migrate status | run DIR [-platform P] [-from-version V] [-to-version V]")
	}
	dir := resolveDataDir(dataDir)
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return fmt.Errorf("usage: capsulad-cli migrate status")
		}
		ledger, err := readAppliedMigrations(filepath.Join(dir, appliedMigrationsFileName))
		if err != nil {
			return err
		}
		if jsonOut {
			entries := ledger.entries
			if entries == nil {
				entries = []appliedMigration{}
			}
			return printJSON(entries)
		}
		if len(ledger.entries) == 0 {
			fmt.Println("no migrations applied")
			return nil
		}
		for _, e := range ledger.entries {
			fmt.Printf("%s  %s\n", e.SHA256, e.Name)
		}
		return nil
	case "run":
		fs := flag.NewFlagSet("migrate run", flag.ContinueOnError)
		platform := fs.String("platform", "", "deployment platform (exported as CAPSULAD_PLATFORM)")
		fromVersion := fs.String("from-version", "", "version upgrading from (exported as CAPSULAD_FROM_VERSION)")
		toVersion := fs.String("to-version", "", "version upgrading to (exported as CAPSULAD_TO_VERSION)")
		positional, err := parseSubcommandFlags(fs, args[1:])
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if len(positional) != 1 {
			return fmt.Errorf("usage: capsulad-cli migrate run DIR [-platform P] [-from-version V] [-to-version V]")
		}
		steps, dispatcher, err := scanMigrationDir(positional[0])
		if err != nil {
			return err
		}
		if err := validateMigrationSteps(steps, dispatcher); err != nil {
			return err
		}
		return runMigrations(dir, *platform, *fromVersion, *toVersion, steps)
	default:
		return fmt.Errorf("usage: capsulad-cli migrate status | run DIR [-platform P] [-from-version V] [-to-version V]")
	}
}
