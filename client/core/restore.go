package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const restoreTmp = ".core-restore.tmp"

// ErrRestoreApplied: the new database is in place, but a later step failed; the previous database is NOT in place.
var ErrRestoreApplied = errors.New("restore applied, cleanup pending")

var removeFn = os.Remove // tests make removals fail

// Test hooks: a hook that returns an error simulates a crash at that stage (nothing is cleaned up or audited).
var (
	restoreHook = func(stage string) error { return nil }
	auditWriter = appendAudit // tests replace it to fail an append
)

// Restore replaces <dir>/core.db with the backup src. The gateway must be stopped: it takes the folder lock an
// open store holds. src is validated first (integrity, schema not newer, same gateway id). A database of schema 12 or
// newer has its search index rebuilt from the notes before the swap; if that fails, the restore fails with the old
// database in place. The epoch is set above both the old and the restored value, the project-id mark is the maximum of all.
//
// Crash safety: core.db is never absent. The new file is prepared as a temp file, the old database is hard-linked
// (or copied) to its snapshot, an intent line is fsynced to core.audit.log, and ONE rename puts the new file in
// place. On Windows os.Rename replaces an existing file (MoveFileEx with REPLACE_EXISTING) but fails if another
// process has core.db open without share-delete; the folder lock keeps our own processes out, and a failure just
// leaves the old database in place. recoverRestore (called by Open and Restore) finishes or rolls back an
// unfinished restore, so any failure leaves either the old or the new database, never a mix.
func Restore(dir, src string) (err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	if src, err = filepath.Abs(src); err != nil {
		return err
	}
	id := randID()
	detail := map[string]any{"id": id, "source": src, "revoke_machine_tokens": true}
	crashed := false
	tmp := filepath.Join(dir, restoreTmp)
	owned, swapped := false, false // owned: this call holds the folder lock; swapped: the new file is in place
	defer func() {
		if err == nil || crashed {
			return
		}
		detail["error"] = err.Error()
		if swapped { // applied: the intent stays open, the next Open finishes the cleanup
			return
		}
		auditWriter(dir, "restore.failed", detail) // first: after this the unfinished restore counts as resolved
		if owned {                                 // the temp file is shared by name: only the lock holder may remove it
			removeFiles(tmp, tmp+"-wal", tmp+"-shm")
		}
	}()
	stage := func(name string) error {
		if err := restoreHook(name); err != nil {
			crashed = true
			return err
		}
		return nil
	}
	lock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	owned = true
	if err := recoverRestore(dir); err != nil {
		return err
	}
	ctx := context.Background()

	side, err := readState(dir)
	if err != nil {
		return err
	}
	cur, oldSchema, err := currentState(ctx, dir, side)
	if err != nil {
		return err
	}
	// R5: the file that is validated is the file that is installed: the source is copied once into the exclusively created private
	// staging file (0600, in the core folder), and that copy is validated, stamped and renamed; a swap of the source after the copy
	// has no effect, and a hostile or corrupt copy is refused and removed (the deferred cleanup).
	if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
		if err == nil {
			err = errors.New(src + " is not a regular file")
		}
		return err
	}
	removeFiles(tmp, tmp+"-wal", tmp+"-shm")
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	if err := stage("staged"); err != nil {
		return err
	}
	in, err := validateAs(ctx, tmp, src, cur.GatewayID)
	if err != nil {
		return err
	}
	// An older backup is migrated HERE, in the staged copy, and then validated again as a current-schema database (objects, foreign
	// keys, memberships, segments): what a current-schema restore would refuse is refused too, and a failure in either step leaves the
	// previous database in place (the staged copy is removed). The live database is replaced only by a file that is already current.
	if err := migrateStaged(ctx, tmp); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	if in, err = validateAs(ctx, tmp, src, cur.GatewayID); err != nil {
		return fmt.Errorf("after migrating the backup to the current schema: %w", err)
	}
	next := state{
		GatewayID:   in.GatewayID,
		Epoch:       max(cur.Epoch, in.Epoch) + 1,
		ProjectHigh: max(cur.ProjectHigh, in.ProjectHigh),
	}
	detail["epoch_from"], detail["epoch_to"], detail["project_high"] = max(cur.Epoch, in.Epoch), next.Epoch, next.ProjectHigh

	// The staged file is next to the old one, so the final step is a rename on the same volume.
	if err := stamp(ctx, tmp, next, src); err != nil {
		return err
	}
	if err := revokeRestoredMachineTokens(dir, tmp); err != nil {
		return err
	}
	if err := stage("prepared"); err != nil {
		return err
	}
	if err := writeState(dir, next); err != nil { // before the swap: ahead of the database is harmless
		return err
	}

	db := filepath.Join(dir, dbFile)
	if fi, err := os.Lstat(db); err == nil && fi.Size() > 0 {
		snap := filepath.Join(dir, snapshotName(oldSchema))
		detail["snapshot"] = filepath.Base(snap)
		if err := os.Link(db, snap); err != nil { // no hard links (FAT, some shares): copy
			if err := copyFile(db, snap); err != nil {
				return err
			}
		}
		if fi, err := os.Stat(db + "-wal"); err == nil && fi.Size() > 0 { // checkpoint failed: keep the WAL with it
			if err := copyFile(db+"-wal", snap+"-wal"); err != nil {
				return err
			}
		}
	}
	if err := stage("snapshot"); err != nil {
		return err
	}
	if err := auditWriter(dir, "restore.intent", detail); err != nil {
		return err
	}
	if err := stage("intent"); err != nil {
		return err
	}
	if err := os.Rename(tmp, db); err != nil {
		return err
	}
	swapped = true
	syncDir(dir)
	if err := stage("swapped"); err != nil {
		return err
	}
	// The old WAL and SHM must never meet the new file.
	if err := removeFiles(db+"-wal", db+"-shm"); err != nil {
		return fmt.Errorf("%w: the old WAL could not be removed (the next start retries it): %v", ErrRestoreApplied, err)
	}
	pruneSnapshots(dir)
	if err := stage("cleaned"); err != nil {
		return err
	}
	// A failed append here does not make the restore a failure: the new database is in place, and the next Open
	// sees the intent without a completion and writes it.
	auditWriter(dir, "restore", detail)
	return nil
}

func randID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// removeFiles removes the files that exist; the first real error is returned.
func removeFiles(paths ...string) (err error) {
	for _, p := range paths {
		if e := removeFn(p); e != nil && !errors.Is(e, os.ErrNotExist) && err == nil {
			err = e
		}
	}
	return err
}

// unresolvedIntent returns the id of a restore intent in the audit file that has no completion, failure or rollback.
func unresolvedIntent(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, auditFile))
	if err != nil {
		return ""
	}
	open := ""
	for _, line := range strings.Split(string(b), "\n") {
		var e struct {
			Action string
			Detail struct{ ID string }
		}
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		switch e.Action {
		case "restore.intent":
			open = e.Detail.ID
		case "restore", "restore.failed", "restore.rolledback":
			if e.Detail.ID == open {
				open = ""
			}
		}
	}
	return open
}

// recoverRestore settles an unfinished restore before anything else touches the folder (the lock is held).
// Temp file still there: the swap did not happen, roll back. Temp file gone: the swap happened, so the old WAL and
// SHM are stale; remove them and write the completion.
func recoverRestore(dir string) error {
	tmp := filepath.Join(dir, restoreTmp)
	id := unresolvedIntent(dir)
	_, err := os.Lstat(tmp)
	tmpThere := err == nil
	switch {
	case id != "" && !tmpThere:
		db := filepath.Join(dir, dbFile)
		if err := removeFiles(db+"-wal", db+"-shm"); err != nil {
			return err
		}
		if err := revokeRestoredMachineTokens(dir, db); err != nil {
			return err
		}
		return appendAudit(dir, "restore", map[string]any{"id": id, "recovered": true})
	case id != "":
		if err := appendAudit(dir, "restore.rolledback", map[string]any{"id": id}); err != nil {
			return err
		}
	}
	return removeFiles(tmp, tmp+"-wal", tmp+"-shm")
}

// currentState reads the state of the existing database (best effort: a damaged file is what a restore may be for)
// merged with the sidecar. A missing database with a missing sidecar gives the zero state.
func currentState(ctx context.Context, dir string, side state) (state, int, error) {
	path := filepath.Join(dir, dbFile)
	fi, err := os.Lstat(path)
	if err != nil || fi.Size() == 0 {
		return side, 0, nil
	}
	if !fi.Mode().IsRegular() {
		return side, 0, errors.New(path + " is not a regular file")
	}
	db, err := openDB(path)
	if err != nil {
		return side, 0, nil
	}
	defer db.Close()
	m, err := readMetaFull(ctx, db)
	if err != nil {
		return side, 0, nil
	}
	db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`) // so the snapshot is complete without its WAL
	st := m.state
	st.Epoch, st.ProjectHigh = max(st.Epoch, side.Epoch), max(st.ProjectHigh, side.ProjectHigh)
	if st.GatewayID == "" {
		st.GatewayID = side.GatewayID
	}
	return st, m.Schema, nil
}

// validate opens src read-only and immutable (no WAL or SHM is created next to it) and checks it.
func validate(ctx context.Context, src, gateway string) (state, error) {
	return validateAs(ctx, src, src, gateway)
}

// validateAs checks the file at path; shown is the name in the errors (the staged copy stands for the backup).
func validateAs(ctx context.Context, path, shown, gateway string) (state, error) {
	src := path
	fi, err := os.Lstat(src)
	if err != nil {
		return state{}, err
	}
	if !fi.Mode().IsRegular() {
		return state{}, errors.New(shown + " is not a regular file")
	}
	db, err := sql.Open("sqlite", dsn(src, "mode=ro&immutable=1&_pragma=trusted_schema(0)"))
	if err != nil {
		return state{}, err
	}
	defer db.Close()
	var res string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil || res != "ok" {
		return state{}, fmt.Errorf("%s is not a valid core database (integrity check: %v %v)", shown, res, err)
	}
	v, err := schemaVersion(ctx, db)
	if err != nil || v == 0 {
		return state{}, fmt.Errorf("%s is not a core database", shown)
	}
	if v > len(migrations) {
		return state{}, fmt.Errorf("%w (schema %d, program %d)", ErrNewerSchema, v, len(migrations))
	}
	if err := checkSchemaObjects(ctx, db, v); err != nil {
		return state{}, fmt.Errorf("%s: %w", shown, err)
	}
	if err := checkForeignKeys(ctx, db); err != nil {
		return state{}, fmt.Errorf("%s: %w", shown, err)
	}
	if v >= 10 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return state{}, err
		}
		err = checkMemberships(tx)
		if err == nil && v >= 15 {
			var want map[string]string
			if want, err = expectedObjects(ctx, v); err == nil {
				err = checkSegmentsIn(tx, want)
			}
		}
		tx.Rollback()
		if err != nil {
			return state{}, fmt.Errorf("%s: %w", shown, err)
		}
	}
	m, err := readMetaFull(ctx, db)
	if err != nil {
		return state{}, err
	}
	if m.Epoch < 0 || m.Epoch > maxCounter || m.ProjectHigh < 0 || m.ProjectHigh > maxCounter {
		return state{}, fmt.Errorf("%s: epoch %d or project mark %d is outside 0..%d", shown, m.Epoch, m.ProjectHigh, int64(maxCounter))
	}
	if gateway != "" && m.GatewayID != gateway {
		return state{}, fmt.Errorf("%w (backup %s, this %s)", ErrForeign, m.GatewayID, gateway)
	}
	return m.state, nil
}

// maxCounter bounds the epoch and the project-id mark a backup may carry; a larger value would overflow max+1.
const maxCounter = 1 << 60

// checkForeignKeys refuses a database with any row that breaks a foreign key.
func checkForeignKeys(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return errors.New("rows break a foreign key (PRAGMA foreign_key_check)")
	}
	return rows.Err()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = out.ReadFrom(in); err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// migrateStaged runs the missing migrations on the staged copy (one transaction each, as Open does) and folds its WAL into the file.
// Before a pre-15 file is migrated, ids in the range reserved from schema 15 on (team segments) are refused: migration 15 would
// otherwise keep an ordinary project that sits on a team's segment id (INSERT OR IGNORE) and the team would read its notes.
func migrateStaged(ctx context.Context, path string) error {
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	v, err := schemaVersion(ctx, db)
	if err != nil {
		return err
	}
	if v < 15 && v < len(migrations) {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM projects WHERE id>=? OR slug LIKE '@%'`, segmentBase).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errors.New("the backup has a project in the id or name range reserved for team segments (id from 2^40 or a name starting with @): refused")
		}
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err = migrations[i](tx); err == nil {
			err = setMeta(tx, "schema", strconv.Itoa(i+1))
		}
		if err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
		if err != nil {
			return fmt.Errorf("migration %d of the backup: %w", i+1, err)
		}
	}
	_, err = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// stamp writes the new state and the restore event into the copy, folds its WAL into the file, and rebuilds the search index
// from the notes (the copy is current by now) so a damaged or stale index in the backup is not installed.
func stamp(ctx context.Context, path string, st state, src string) error {
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	version, err := schemaVersion(ctx, db)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for k, v := range map[string]string{"gateway_id": st.GatewayID, "epoch": i64(st.Epoch), "project_high": i64(st.ProjectHigh)} {
		if err = setMeta(tx, k, v); err != nil {
			tx.Rollback()
			return err
		}
	}
	if version >= 28 { // Graph files are excluded from backups; restore requires an owner rebuild.
		if _, err = tx.Exec(`DELETE FROM graph_revisions; DELETE FROM project_graphs`); err != nil {
			tx.Rollback()
			return err
		}
	}
	if version >= 13 { // notes.imported exists from schema 13 (only a program with fewer migrations, as in tests, meets less)
		if err = rebuildSearch(tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("the search index could not be rebuilt: %w", err)
		}
	}
	if version >= 24 { // upstream_links.read, last_pull_ok and pull_error exist from schema 24
		// The mirror in a backup may be content the hub no longer shares (it revoked this gateway after the backup): hidden from members
		// exactly as a stale one (last_pull_ok=0), nothing deleted, until a pull completes after the restore (a refused pull purges as usual).
		// A traversal that was under way in the backup is not resumed: the hub may have changed notes below its cursor, so the first pull is a full one.
		if _, err = tx.Exec(`UPDATE upstream_links SET last_pull_ok=0, pull_error='restored: waiting for a pull', pull_cursor=0, pull_failed=0, pull_skipped=0, pull_skipped_ids='' WHERE read=1`); err != nil {
			tx.Rollback()
			return err
		}
	}
	// The restored database no longer knows what it sent upstream: every link waits for the owner (see upstream_restore.go).
	if err = markRestored(tx, time.Now()); err != nil {
		tx.Rollback()
		return err
	}
	// As an upstream, the restored database is older than what linked gateways saw: a new generation makes them mark their links (hubGenerationSeen).
	if err = newHubGeneration(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err = Audit(tx, "core", "restore", filepath.Base(src), map[string]any{"epoch": st.Epoch}); err != nil {
		tx.Rollback()
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// checkSchemaObjects (L2): a backup may hold exactly the objects of its schema version, built here from this
// program's own migrations: no trigger, view, virtual table or unknown table that could run code or read data when the
// restored file is opened, and every table, index, virtual table and trigger with the definition the migrations produce
// (a table without its foreign keys or CHECKs, or an index that lost UNIQUE, is refused). There is no exemption by name:
// the automatic indexes are in the expected list, with their empty definition. Every database a released beta
// creates equals what the migrations produce (checked against the release builds 0.6.0 to 0.7.25), so no historic definition is allowed.
func checkSchemaObjects(ctx context.Context, db *sql.DB, version int) error {
	want, err := expectedObjects(ctx, version)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT type, name, coalesce(sql,'') FROM sqlite_master`)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var typ, name, def string
		if err := rows.Scan(&typ, &name, &def); err != nil {
			return err
		}
		seen[typ+" "+name] = true
		w, ok := want[typ+" "+name]
		if !ok {
			return fmt.Errorf("unexpected %s %q in a core database of schema %d", typ, name, version)
		}
		if strings.Join(strings.Fields(def), " ") != w { // the name alone proves nothing: the definition is what counts (a trigger's body is what fires)
			return fmt.Errorf("%s %q differs from the one this program creates in a core database of schema %d", typ, name, version)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for k := range want { // triggers guard permissions, constraints and indexes keep the data sound: a backup must not lack them
		if !seen[k] {
			return fmt.Errorf("missing %s in a core database of schema %d", k, version)
		}
	}
	return nil
}

// expectedObjects runs the first version migrations on an empty in-memory database and lists what they made.
func expectedObjects(ctx context.Context, version int) (map[string]string, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for i := 0; i < version; i++ {
		if err := migrations[i](tx); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query(`SELECT type, name, coalesce(sql,'') FROM sqlite_master`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[string]string{"table sqlite_sequence": ""}
	for rows.Next() {
		var typ, name, def string
		if err := rows.Scan(&typ, &name, &def); err != nil {
			return nil, err
		}
		want[typ+" "+name] = strings.Join(strings.Fields(def), " ")
	}
	return want, rows.Err()
}
