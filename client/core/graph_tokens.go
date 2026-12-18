package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const machineLedgerFile = "core.machine-revocations"

type MachineToken struct {
	ID      string `json:"id"`
	Project int64  `json:"project"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
	Revoked bool   `json:"revoked"`
	LastUse int64  `json:"last_use"`
}

type machineLedger struct {
	Version int             `json:"version"`
	Gateway string          `json:"gateway"`
	Revoked map[string]bool `json:"tokens"`
}

func migrate30(tx *sql.Tx) error {
	_, e := tx.Exec(`CREATE TABLE graph_machine_tokens(id TEXT PRIMARY KEY, project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 secret_hash BLOB NOT NULL, created INTEGER NOT NULL, expires INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0, last_use INTEGER NOT NULL DEFAULT 0);
 CREATE UNIQUE INDEX graph_machine_active ON graph_machine_tokens(project_id) WHERE revoked=0;`)
	return e
}

func machineHash(id, secret string) [32]byte {
	return sha256.Sum256([]byte("minigw/graph-machine/v1\x00" + id + "\x00" + secret))
}

func readMachineLedger(dir string) (machineLedger, error) {
	var l machineLedger
	path := filepath.Join(dir, machineLedgerFile)
	fi, e := os.Lstat(path)
	if e != nil {
		return l, e
	}
	if !fi.Mode().IsRegular() || fi.Size() > 8<<20 {
		return l, ErrNoProjectAccess
	}
	b, e := os.ReadFile(path)
	if e == nil {
		e = json.Unmarshal(b, &l)
	}
	if e == nil && (l.Version != 1 || l.Gateway == "" || l.Revoked == nil) {
		e = ErrNoProjectAccess
	}
	return l, e
}

func writeMachineLedger(dir string, l machineLedger) error {
	b, e := json.Marshal(l)
	if e != nil {
		return e
	}
	if len(b)+1 > 8<<20 {
		return ErrTooLarge
	}
	path := filepath.Join(dir, machineLedgerFile)
	f, e := os.CreateTemp(dir, "."+machineLedgerFile+"-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(append(b, '\n')); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = graphRename(f.Name(), path); e != nil {
		return e
	}
	return graphSyncPublication(path)
}

func (s *Store) machineGraphWrite(ctx context.Context, action, subject string, detail any, fn func(*sql.Tx) (string, error)) error {
	m, ok := ctx.Value(machineContextKey{}).(machineCall)
	if !ok {
		return s.adminWrite(ctx, action, subject, detail, fn)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if e := s.checkMachineTx(tx, m.credential, m.project); e != nil {
			return e
		}
		if _, e := fn(tx); e != nil {
			return e
		}
		return Audit(tx, "machine-token:"+MachineID(m.credential), action, subject, detail)
	})
}

// A lost ledger never reconstructs authority from a database that may have been rolled back.
func (s *Store) machineLedger(tx *sql.Tx) (machineLedger, error) {
	l, e := readMachineLedger(s.dir)
	if errors.Is(e, os.ErrNotExist) {
		var n int
		if e = tx.QueryRow(`SELECT count(*) FROM graph_machine_tokens`).Scan(&n); e != nil {
			return l, e
		}
		if n != 0 {
			return l, ErrNoProjectAccess
		}
		return machineLedger{1, s.gw, map[string]bool{}}, nil
	}
	if e != nil || l.Gateway != s.gw {
		return l, ErrNoProjectAccess
	}
	return l, nil
}

func (s *Store) IssueMachineToken(ctx context.Context, project int64) (token MachineToken, credential string, err error) {
	s.machineMu.Lock()
	defer s.machineMu.Unlock()
	err = s.adminWrite(ctx, "machine-token.issue", i64(project), nil, func(tx *sql.Tx) (string, error) {
		if e := s.graphProjectTx(tx, project); e != nil {
			return "", e
		}
		l, e := s.machineLedger(tx)
		if e != nil {
			return "", ErrRefusal{Msg: "Machine token ledger unavailable; run minigw gw project machine-token <project> reset (revokes tokens for every project), then issue new tokens"}
		}
		rows, e := tx.Query(`SELECT id,expires FROM graph_machine_tokens WHERE project_id=? AND revoked=0`, project)
		if e != nil {
			return "", e
		}
		for rows.Next() {
			var id string
			var expiry int64
			if e = rows.Scan(&id, &expiry); e != nil {
				rows.Close()
				return "", e
			}
			if !l.Revoked[id] && expiry > s.now().UnixMilli() {
				rows.Close()
				return "", ErrIdempotency
			}
			l.Revoked[id] = true
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return "", e
		}
		if _, e = tx.Exec(`UPDATE graph_machine_tokens SET revoked=1 WHERE project_id=?`, project); e != nil {
			return "", e
		}
		var idBytes [16]byte
		var secretBytes [32]byte
		if _, e = rand.Read(idBytes[:]); e != nil {
			return "", e
		}
		if _, e = rand.Read(secretBytes[:]); e != nil {
			return "", e
		}
		id, secret := hex.EncodeToString(idBytes[:]), hex.EncodeToString(secretBytes[:])
		now := s.now()
		token = MachineToken{ID: id, Project: project, Created: now.UnixMilli(), Expires: now.Add(90 * 24 * time.Hour).UnixMilli()}
		hash := machineHash(id, secret)
		l.Revoked[id] = false
		if e = writeMachineLedger(s.dir, l); e != nil {
			return "", e
		}
		_, e = tx.Exec(`INSERT INTO graph_machine_tokens(id,project_id,secret_hash,created,expires) VALUES(?,?,?,?,?)`, id, project, hash[:], token.Created, token.Expires)
		if e == nil {
			credential = id + "." + secret
		}
		return "", e
	})
	if err != nil {
		credential = ""
	}
	return
}

func (s *Store) ListMachineTokens(ctx context.Context, project int64) ([]MachineToken, error) {
	out := []MachineToken{}
	e := s.write(ctx, func(tx *sql.Tx) error {
		l, e := s.machineLedger(tx)
		if e != nil {
			return ErrRefusal{Msg: "Machine token ledger unavailable; run minigw gw project machine-token <project> reset (revokes tokens for every project), then issue new tokens"}
		}
		rows, e := tx.Query(`SELECT id,project_id,created,expires,revoked,last_use FROM graph_machine_tokens WHERE project_id=? ORDER BY created,id`, project)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var t MachineToken
			if e = rows.Scan(&t.ID, &t.Project, &t.Created, &t.Expires, &t.Revoked, &t.LastUse); e != nil {
				return e
			}
			revoked, known := l.Revoked[t.ID]
			t.Revoked = t.Revoked || revoked || !known
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, e
}

func (s *Store) RevokeMachineToken(ctx context.Context, project int64, id string) error {
	s.machineMu.Lock()
	defer s.machineMu.Unlock()
	err := s.adminWrite(ctx, "machine-token.revoke", id, nil, func(tx *sql.Tx) (string, error) {
		var n int
		if e := tx.QueryRow(`SELECT count(*) FROM graph_machine_tokens WHERE id=? AND project_id=?`, id, project).Scan(&n); e != nil {
			return "", e
		}
		if n != 1 {
			return "", ErrNotFound
		}
		l, e := s.machineLedger(tx)
		if e != nil {
			return "", ErrRefusal{Msg: "Machine token ledger unavailable; run minigw gw project machine-token <project> reset (revokes tokens for every project), then issue new tokens"}
		}
		l.Revoked[id] = true
		if e = writeMachineLedger(s.dir, l); e != nil {
			return "", e
		}
		_, e = tx.Exec(`UPDATE graph_machine_tokens SET revoked=1 WHERE id=?`, id)
		return "", e
	})
	if err != nil {
		return err
	}
	s.graphUploadMu.Lock()
	var uploads []string
	for upload, u := range s.graphUploads {
		if MachineID(u.machine) == id {
			uploads = append(uploads, upload)
		}
	}
	s.graphUploadMu.Unlock()
	var cleanup error
	for _, upload := range uploads {
		if e := s.AbortGraphUpload(project, upload); e != nil && !errors.Is(e, ErrNotFound) {
			cleanup = errors.Join(cleanup, e)
		}
	}
	return cleanup
}

// MachineID bounds untrusted audit identifiers. No secret reaches audit or diagnostics.
func MachineID(credential string) string {
	id, _, _ := strings.Cut(credential, ".")
	if len(id) != 32 {
		return "invalid"
	}
	if _, e := hex.DecodeString(id); e != nil {
		return "invalid"
	}
	return id
}

func (s *Store) checkMachineTx(tx *sql.Tx, credential string, project int64) error {
	if s.machineRefusalTx(tx, credential, project) != "" {
		return ErrNoProjectAccess
	}
	return nil
}

// Only a matching secret can attribute a refusal to a token.
func (s *Store) machineRefusalTx(tx *sql.Tx, credential string, project int64) string {
	id, secret, ok := strings.Cut(credential, ".")
	hash := machineHash(id, secret)
	var stored []byte
	var p, expires int64
	var revoked bool
	e := tx.QueryRow(`SELECT secret_hash,project_id,expires,revoked FROM graph_machine_tokens WHERE id=?`, id).Scan(&stored, &p, &expires, &revoked)
	var expected [32]byte
	copy(expected[:], stored)
	equal := subtle.ConstantTimeCompare(hash[:], expected[:])
	if !ok || len(secret) != 64 || MachineID(credential) == "invalid" || e != nil || equal != 1 || len(stored) != 32 {
		return "credential"
	}
	l, le := s.machineLedger(tx)
	ledgerRevoked, known := l.Revoked[id]
	switch {
	case le != nil || !known:
		return "ledger"
	case revoked || ledgerRevoked:
		return "revoked"
	case expires <= s.now().UnixMilli():
		return "expired"
	case p != project:
		return "project"
	}
	if e := s.graphProjectTx(tx, project); e != nil {
		return "project"
	}
	return ""
}

// Audit failure cannot admit a mutation.
func (s *Store) AuditMachine(ctx context.Context, credential, operation, target string, allowed bool) error {
	if len(target) > 256 || strings.ContainsAny(target, "\r\n") {
		target = "invalid"
	}
	if len(operation) > 16 {
		operation = "invalid"
	}
	tx, e := s.rdb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if e != nil {
		return e
	}
	var project int64
	_ = tx.QueryRow("SELECT project_id FROM graph_machine_tokens WHERE id=?", MachineID(credential)).Scan(&project)
	reason := s.machineRefusalTx(tx, credential, project)
	if reason == "" {
		var requested int64
		query := `SELECT id FROM projects WHERE slug=?`
		if _, e := strconv.ParseInt(target, 10, 64); e == nil {
			query = `SELECT id FROM projects WHERE CAST(id AS TEXT)=?`
		}
		if e := tx.QueryRow(query, target).Scan(&requested); e != nil || requested != project {
			reason = "project"
		}
	}
	if reason == "" && !allowed {
		reason = "request"
	}
	tx.Rollback()
	if reason == "credential" {
		s.RefuseMachine(reason)
		return nil
	}
	status := 0
	if !allowed {
		status = 403
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return s.auditMachineReasonTx(tx, credential, operation, target, allowed, 0, status, reason)
	})
}

// AuditMachineStatus records an authenticated request failure.
func (s *Store) AuditMachineStatus(ctx context.Context, credential, operation, target string, status int) error {
	if len(target) > 256 || strings.ContainsAny(target, "\r\n") {
		target = "invalid"
	}
	if len(operation) > 16 {
		operation = "invalid"
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return s.auditMachineStatusTx(tx, credential, operation, target, false, 0, status)
	})
}

// Repeated calls update one metadata-only event per principal, operation and outcome per minute.
// Unknown public IDs share a sanitized actor, so random IDs cannot grow the audit without bound.
type machineAuditRow struct {
	id  int64
	tag string
}

func (s *Store) auditMachineTx(tx *sql.Tx, credential, operation, target string, allowed bool, bytes int) error {
	return s.auditMachineStatusTx(tx, credential, operation, target, allowed, bytes, 0)
}

func (s *Store) auditMachineStatusTx(tx *sql.Tx, credential, operation, target string, allowed bool, bytes, status int) error {
	return s.auditMachineReasonTx(tx, credential, operation, target, allowed, bytes, status, "")
}

func (s *Store) auditMachineReasonTx(tx *sql.Tx, credential, operation, target string, allowed bool, bytes, status int, reason string) error {
	id := MachineID(credential)
	var known int
	if e := tx.QueryRow(`SELECT count(*) FROM graph_machine_tokens WHERE id=?`, id).Scan(&known); e != nil {
		return e
	}
	if known != 1 {
		id = "invalid"
	}
	switch operation {
	case "begin", "chunk", "commit":
	default:
		operation = "refused"
	}
	minute := s.now().Unix() / 60
	if s.machineAuditRows == nil || s.machineAuditMinute != minute {
		s.machineAuditRows = map[string]machineAuditRow{}
		s.machineAuditMinute = minute
	}
	actor := "machine-token:" + id
	key := actor + "\x00" + operation + "\x00" + strconv.FormatBool(allowed) + "\x00" + strconv.Itoa(status) + "\x00" + reason
	if event := s.machineAuditRows[key]; event.id != 0 {
		result, e := tx.Exec(`UPDATE audit_events SET detail=json_set(detail,'$.attempts',json_extract(detail,'$.attempts')+1,'$.bytes',json_extract(detail,'$.bytes')+?,'$.last_target',?) WHERE id=? AND actor=? AND action='machine.request' AND json_extract(detail,'$.operation')=? AND json_extract(detail,'$.admitted')=? AND json_extract(detail,'$.window')=?`, bytes, target, event.id, actor, operation, allowed, event.tag)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if n != 0 {
			return nil
		}
	}
	tag := randID()
	if e := Audit(tx, actor, "machine.request", target, map[string]any{"operation": operation, "admitted": allowed, "attempts": 1, "bytes": bytes, "last_target": target, "window": tag, "status": status, "reason": reason}); e != nil {
		return e
	}
	var event int64
	if e := tx.QueryRow(`SELECT last_insert_rowid()`).Scan(&event); e != nil {
		return e
	}
	s.machineAuditRows[key] = machineAuditRow{event, tag}
	return nil
}

type machineContextKey struct{}
type machineCall struct {
	credential string
	project    int64
}

func (s *Store) MachineProjectID(ctx context.Context, credential, ref string) (int64, error) {
	if !graphLabel.MatchString(ref) {
		return 0, ErrNoProjectAccess
	}
	var project int64
	e := s.write(ctx, func(tx *sql.Tx) error {
		query := `SELECT id FROM projects WHERE slug=?`
		if _, e := strconv.ParseInt(ref, 10, 64); e == nil {
			query = `SELECT id FROM projects WHERE CAST(id AS TEXT)=?`
		}
		if e := tx.QueryRow(query, ref).Scan(&project); e != nil {
			return ErrNoProjectAccess
		}
		return s.checkMachineTx(tx, credential, project)
	})
	if e != nil {
		return 0, ErrNoProjectAccess
	}
	return project, nil
}

func (s *Store) reconcileMachineTokens(ctx context.Context) error {
	l, e := readMachineLedger(s.dir)
	// Other routes remain usable; every machine check still refuses a lost or corrupt ledger.
	if e != nil || l.Gateway != s.gw {
		return nil
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		rows, e := tx.Query(`SELECT id FROM graph_machine_tokens WHERE revoked=0`)
		if e != nil {
			return e
		}
		var revoked []string
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			v, known := l.Revoked[id]
			if v || !known {
				revoked = append(revoked, id)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		for _, id := range revoked {
			if _, e = tx.Exec(`UPDATE graph_machine_tokens SET revoked=1 WHERE id=?`, id); e != nil {
				return e
			}
		}
		return nil
	})
}

// Staging writes hold admission against revocation. Publication checks again in its transaction.
func (s *Store) MachineGraph(ctx context.Context, credential string, project int64, operation, upload, label string, size int64, index int, data []byte, inputHash string) (result any, pending bool, err error) {
	s.machineMu.Lock()
	defer s.machineMu.Unlock()
	audited := false
	defer func() {
		if err != nil && !audited {
			status := 500
			var invalid ErrInvalid
			switch {
			case errors.Is(err, ErrNoProjectAccess), errors.Is(err, ErrArchived), errors.Is(err, ErrForbidden):
				status = 403
			case errors.Is(err, ErrIdempotency):
				status = 409
			case errors.Is(err, ErrTooLarge):
				status = 413
			case errors.Is(err, ErrNotFound):
				status = 404
			case errors.As(err, &invalid):
				status = 400
			case errors.Is(err, ErrGraphUnavailable):
				status = 503
			}
			if e := s.AuditMachineStatus(ctx, credential, operation, i64(project), status); e != nil {
				err = e
			}
		}
	}()
	var scopeErr error
	switch operation {
	case "begin":
		if digest, e := hex.DecodeString(inputHash); e != nil || len(digest) != 32 || !graphLabel.MatchString(label) || size < 1 || size > GraphMaxInput {
			scopeErr = ErrInvalid{What: "graph import"}
		}
	case "chunk", "commit":
		s.graphUploadMu.Lock()
		u := s.graphUploads[upload]
		own := u != nil && u.project == project && u.machine == credential
		s.graphUploadMu.Unlock()
		if !own {
			scopeErr = ErrNoProjectAccess
		}
	default:
		scopeErr = ErrNoProjectAccess
	}
	refusal := ""
	e := s.write(ctx, func(tx *sql.Tx) error {
		audited = false
		refusal = s.machineRefusalTx(tx, credential, project)
		if refusal == "credential" {
			audited = true
			return ErrNoProjectAccess
		}
		if refusal != "" {
			return s.auditMachineReasonTx(tx, credential, operation, i64(project), false, 0, 403, refusal)
		}
		if scopeErr != nil {
			status := 403
			var invalid ErrInvalid
			if errors.As(scopeErr, &invalid) {
				status = 400
			}
			return s.auditMachineStatusTx(tx, credential, operation, i64(project), false, 0, status)
		}
		if e := s.auditMachineTx(tx, credential, operation, i64(project), true, len(data)); e != nil {
			return e
		}
		_, e := tx.Exec(`UPDATE graph_machine_tokens SET last_use=? WHERE id=?`, s.now().UnixMilli(), MachineID(credential))
		return e
	})
	if audited && refusal == "credential" {
		s.RefuseMachine("credential")
	}
	if e != nil {
		return nil, false, e
	}
	if refusal != "" {
		audited = true
		return nil, false, ErrNoProjectAccess
	}
	if scopeErr != nil {
		audited = true
		return nil, false, scopeErr
	}
	ctx = context.WithValue(ctx, machineContextKey{}, machineCall{credential, project})
	if operation == "begin" {
		id, e := s.beginGraphUpload(ctx, project, label, size, credential, inputHash)
		return map[string]string{"id": id}, false, e
	}
	s.graphUploadMu.Lock()
	u := s.graphUploads[upload]
	own := u != nil && u.project == project && u.machine == credential
	s.graphUploadMu.Unlock()
	if !own {
		return nil, false, ErrNoProjectAccess
	}
	switch operation {
	case "chunk":
		return map[string]bool{"ok": true}, false, s.GraphUploadChunk(ctx, project, upload, index, data)
	case "commit":
		if e := s.StartGraphCommit(project, upload); e != nil {
			return nil, false, e
		}
		result, ready, e := s.GraphCommitResult(project, upload)
		return result, !ready, e
	}
	return nil, false, ErrNoProjectAccess
}

// Replayed on the installed database for an unfinished restore intent.
func revokeRestoredMachineTokens(dir, path string) error {
	db, e := openDB(path)
	if e != nil {
		return e
	}
	defer db.Close()
	var n int
	if e = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='graph_machine_tokens'`).Scan(&n); e != nil || n == 0 {
		return e
	}
	rows, e := db.Query(`SELECT id FROM graph_machine_tokens`)
	if e != nil {
		return e
	}
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil || len(ids) == 0 {
		return e
	}
	l, e := readMachineLedger(dir)
	var gateway string
	if ge := db.QueryRow(`SELECT value FROM meta WHERE key='gateway_id'`).Scan(&gateway); ge != nil {
		return ge
	}
	if e != nil {
		l = machineLedger{1, gateway, map[string]bool{}}
	} else if l.Gateway != gateway {
		return ErrForeign
	}
	for _, id := range ids {
		l.Revoked[id] = true
	}
	if e = writeMachineLedger(dir, l); e != nil {
		return e
	}
	if _, e = db.Exec(`UPDATE graph_machine_tokens SET revoked=1`); e != nil {
		return e
	}
	_, e = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return e
}

// Transport refusals retain only fixed reasons and never write per request.
func (s *Store) RefuseMachine(reason string) {
	switch reason {
	case "plaintext", "agent", "run", "credential":
	default:
		reason = "plaintext"
	}
	s.machineRefusalMu.Lock()
	defer s.machineRefusalMu.Unlock()
	if s.machineRefusalClosed {
		return
	}
	if s.machineRefusals == nil {
		s.machineRefusals = map[string]int{}
	}
	s.machineRefusals[reason]++
	if s.machineRefusalTimer == nil {
		s.machineRefusalTimer = time.AfterFunc(time.Minute, s.FlushMachineRefusals)
	}
}
func (s *Store) FlushMachineRefusals() {
	s.machineRefusalFlushMu.Lock()
	defer s.machineRefusalFlushMu.Unlock()
	s.machineRefusalMu.Lock()
	if s.machineRefusalTimer != nil {
		s.machineRefusalTimer.Stop()
		s.machineRefusalTimer = nil
	}
	if len(s.machineRefusals) == 0 {
		s.machineRefusalMu.Unlock()
		return
	}
	counts := s.machineRefusals
	s.machineRefusals = nil
	s.machineRefusalMu.Unlock()
	e := s.write(context.Background(), func(tx *sql.Tx) error {
		for reason, count := range counts {
			if e := Audit(tx, "machine-token:invalid", "machine.request", reason, map[string]any{"reason": reason, "admitted": false, "attempts": count}); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		s.machineRefusalMu.Lock()
		defer s.machineRefusalMu.Unlock()
		if s.machineRefusals == nil {
			s.machineRefusals = map[string]int{}
		}
		for reason, count := range counts {
			s.machineRefusals[reason] += count
		}
		if !s.machineRefusalClosed && s.machineRefusalTimer == nil {
			s.machineRefusalTimer = time.AfterFunc(time.Minute, s.FlushMachineRefusals)
		}
	}
}

// A damaged ledger cannot safely preserve authority for any project.
func (s *Store) ResetMachineTokens(ctx context.Context, project int64) error {
	s.machineMu.Lock()
	defer s.machineMu.Unlock()
	return s.adminWrite(ctx, "machine-token.reset", i64(project), map[string]bool{"all_projects": true}, func(tx *sql.Tx) (string, error) {
		if e := s.graphProjectTx(tx, project); e != nil {
			return "", e
		}
		l := machineLedger{1, s.gw, map[string]bool{}}
		rows, e := tx.Query(`SELECT id FROM graph_machine_tokens`)
		if e != nil {
			return "", e
		}
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return "", e
			}
			l.Revoked[id] = true
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return "", e
		}
		if e = writeMachineLedger(s.dir, l); e != nil {
			return "", e
		}
		_, e = tx.Exec(`UPDATE graph_machine_tokens SET revoked=1`)
		return "", e
	})
}
