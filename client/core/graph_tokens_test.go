package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func machineBegin(t *testing.T, s *Store, project int64, credential, input string) string {
	t.Helper()
	h := sha256.Sum256([]byte(input))
	r, _, e := s.MachineGraph(ctx, credential, project, "begin", "", "r1", int64(len(input)), 0, nil, hex.EncodeToString(h[:]))
	if e != nil {
		t.Fatal(e)
	}
	return r.(map[string]string)["id"]
}

func TestGraphMachineScope(t *testing.T) {
	s, p, _ := graphWorld(t)
	token, credential, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	if len(credential) != 97 || token.Expires-token.Created != int64(90*24*time.Hour/time.Millisecond) {
		t.Fatal("credential or expiry")
	}
	if _, _, e = s.IssueMachineToken(ctx, p); !errors.Is(e, ErrIdempotency) {
		t.Fatal(e)
	}
	input := graphFixture(t)
	id := machineBegin(t, s, p, credential, input)
	for _, c := range []struct {
		credential string
		project    int64
		upload     string
	}{
		{credential, p + 1, id}, {credential, p, "unknown"}, {credential + "x", p, id}, {strings.Repeat("0", 32) + credential[32:], p, id},
	} {
		if _, _, e = s.MachineGraph(ctx, c.credential, c.project, "chunk", c.upload, "", 0, 0, []byte(input), ""); !errors.Is(e, ErrNoProjectAccess) {
			t.Fatal(e)
		}
	}
	if _, _, e = s.MachineGraph(ctx, credential, p, "chunk", id, "", 0, 0, []byte(input), ""); e != nil {
		t.Fatal(e)
	}
	if _, _, e = s.MachineGraph(ctx, credential, p, "chunk", id, "", 0, 0, []byte(input), ""); e != nil {
		t.Fatal(e)
	}
	end := time.Now().Add(10 * time.Second)
	for {
		_, pending, e := s.MachineGraph(ctx, credential, p, "commit", id, "", 0, 0, nil, "")
		if e != nil {
			t.Fatal(e)
		}
		if !pending {
			break
		}
		if time.Now().After(end) {
			t.Fatal("commit timeout")
		}
		time.Sleep(time.Millisecond)
	}
	rows, e := s.ListMachineTokens(ctx, p)
	if e != nil || len(rows) != 1 || rows[0].LastUse == 0 {
		t.Fatal(rows, e)
	}
	b, _ := json.Marshal(rows)
	if strings.Contains(string(b), credential[33:]) || strings.Contains(string(b), "hash") {
		t.Fatal("secret metadata")
	}
	var hash []byte
	if e = s.db.QueryRow(`SELECT secret_hash FROM graph_machine_tokens WHERE id=?`, token.ID).Scan(&hash); e != nil || len(hash) != 32 {
		t.Fatal(e)
	}
	expected := machineHash(token.ID, credential[33:])
	if hex.EncodeToString(hash) != hex.EncodeToString(expected[:]) {
		t.Fatal("hash")
	}
	var actor string
	if e = s.db.QueryRow(`SELECT actor FROM audit_events WHERE action='graph.import' ORDER BY id DESC LIMIT 1`).Scan(&actor); e != nil || actor != "machine-token:"+token.ID {
		t.Fatal(actor, e)
	}
}

func TestGraphMachineRevoked(t *testing.T) {
	for _, mode := range []string{"revoked", "expired", "missing-ledger", "corrupt-ledger", "archived"} {
		t.Run(mode, func(t *testing.T) {
			s, p, _ := graphWorld(t)
			token, credential, e := s.IssueMachineToken(ctx, p)
			if e != nil {
				t.Fatal(e)
			}
			input := graphFixture(t)
			id := machineBegin(t, s, p, credential, input)
			switch mode {
			case "revoked":
				e = s.RevokeMachineToken(ctx, p, token.ID)
			case "expired":
				s.now = func() time.Time { return time.UnixMilli(token.Expires) }
			case "missing-ledger":
				e = os.Rename(filepath.Join(s.dir, machineLedgerFile), filepath.Join(s.dir, "saved-ledger"))
			case "corrupt-ledger":
				e = os.WriteFile(filepath.Join(s.dir, machineLedgerFile), []byte("{"), 0600)
			case "archived":
				e = s.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE projects SET archived=1 WHERE id=?`, p); return e })
			}
			if e != nil {
				t.Fatal(e)
			}
			for _, op := range []string{"chunk", "commit"} {
				if _, _, e = s.MachineGraph(ctx, credential, p, op, id, "", 0, 0, []byte(input), ""); !errors.Is(e, ErrNoProjectAccess) {
					t.Fatal(mode, op, e)
				}
			}
		})
	}
}

func TestGraphMachineRevokedBeforePublication(t *testing.T) {
	s, p, _ := graphWorld(t)
	token, credential, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	cx := context.WithValue(ctx, machineContextKey{}, machineCall{credential, p})
	_, e = s.importGraph(cx, p, "r1", strings.NewReader(graphFixture(t)), func(stage string) error {
		if stage == "written" {
			return s.RevokeMachineToken(ctx, p, token.ID)
		}
		return nil
	})
	if !errors.Is(e, ErrNoProjectAccess) {
		t.Fatal(e)
	}
	var n int
	if e = s.rdb.QueryRow(`SELECT count(*) FROM graph_revisions WHERE project_id=?`, p).Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

func TestGraphRestoreAuth(t *testing.T) {
	for _, mode := range []string{"official", "crashed", "raw-rollback", "missing-ledger", "corrupt-ledger", "crashed-missing-ledger"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			s := openT(t, dir)
			p, e := s.CreateProject(ctx, "machine-restore", "Restore")
			if e != nil {
				s.Close()
				t.Fatal(e)
			}
			token, credential, e := s.IssueMachineToken(ctx, p.ID)
			if e != nil {
				s.Close()
				t.Fatal(e)
			}
			bak := filepath.Join(t.TempDir(), "core.db")
			if e = s.Backup(ctx, bak); e != nil {
				s.Close()
				t.Fatal(e)
			}
			if mode == "raw-rollback" {
				if e = s.RevokeMachineToken(ctx, p.ID, token.ID); e != nil {
					s.Close()
					t.Fatal(e)
				}
			}
			if _, e = s.BumpEpoch(ctx, "ledger persistence"); e != nil {
				s.Close()
				t.Fatal(e)
			}
			s.Close()
			if mode == "missing-ledger" {
				if e = os.Rename(filepath.Join(dir, machineLedgerFile), filepath.Join(dir, "saved-ledger")); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "corrupt-ledger" {
				if e = os.WriteFile(filepath.Join(dir, machineLedgerFile), []byte("{"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "raw-rollback" {
				e = os.Rename(filepath.Join(dir, dbFile), filepath.Join(dir, "pre-rollback.db"))
				if e == nil {
					e = copyFile(bak, filepath.Join(dir, dbFile))
				}
			} else {
				old := restoreHook
				if mode == "crashed" || mode == "crashed-missing-ledger" {
					restoreHook = func(stage string) error {
						if stage == "swapped" {
							if mode == "crashed-missing-ledger" {
								if e := os.Rename(filepath.Join(dir, machineLedgerFile), filepath.Join(dir, "saved-ledger")); e != nil {
									return e
								}
							}
							return errors.New("crash")
						}
						return nil
					}
				}
				e = Restore(dir, bak)
				restoreHook = old
				if mode == "crashed" || mode == "crashed-missing-ledger" {
					if e == nil {
						t.Fatal("expected crash")
					}
					e = nil
				}
			}
			if e != nil {
				t.Fatal(e)
			}
			s = openT(t, dir)
			defer s.Close()
			if _, _, e = s.MachineGraph(ctx, credential, p.ID, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); !errors.Is(e, ErrNoProjectAccess) {
				t.Fatal(e)
			}
			l, e := readMachineLedger(dir)
			if e != nil || !l.Revoked[token.ID] {
				t.Fatal("lost revocation", e)
			}
		})
	}
}

func TestGraphRestoreAuthProcessCrash(t *testing.T) {
	if dir := os.Getenv("MINIGW_RESTORE_CRASH_DIR"); dir != "" {
		restoreHook = func(stage string) error {
			if stage == "swapped" {
				os.Exit(73)
			}
			return nil
		}
		if e := Restore(dir, os.Getenv("MINIGW_RESTORE_CRASH_BACKUP")); e != nil {
			t.Fatal(e)
		}
		t.Fatal("restore did not reach the crash point")
	}
	dir := t.TempDir()
	s := openT(t, dir)
	p, e := s.CreateProject(ctx, "crash-restore", "Crash restore")
	if e != nil {
		s.Close()
		t.Fatal(e)
	}
	token, credential, e := s.IssueMachineToken(ctx, p.ID)
	if e != nil {
		s.Close()
		t.Fatal(e)
	}
	backup := filepath.Join(t.TempDir(), "core.db")
	if e = s.Backup(ctx, backup); e != nil {
		s.Close()
		t.Fatal(e)
	}
	s.Close()
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	cmd := osexec.Command(bin, "-test.run=^TestGraphRestoreAuthProcessCrash$")
	cmd.Env = append(os.Environ(), "MINIGW_RESTORE_CRASH_DIR="+dir, "MINIGW_RESTORE_CRASH_BACKUP="+backup)
	out, e := cmd.CombinedOutput()
	var exited *osexec.ExitError
	if !errors.As(e, &exited) || exited.ExitCode() != 73 {
		t.Fatalf("crash process: %v: %s", e, out)
	}
	if unresolvedIntent(dir) == "" {
		t.Fatal("crash did not leave an unfinished restore intent")
	}
	s = openT(t, dir)
	defer s.Close()
	if unresolvedIntent(dir) != "" {
		t.Fatal("Open did not finish restore recovery")
	}
	l, e := readMachineLedger(dir)
	if e != nil || !l.Revoked[token.ID] {
		t.Fatal("recovery lost revocation", e)
	}
	if _, _, e = s.MachineGraph(ctx, credential, p.ID, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); !errors.Is(e, ErrNoProjectAccess) {
		t.Fatal("restored token admitted", e)
	}
}

func TestGraphMachineRevokedFreesUpload(t *testing.T) {
	s, p, _ := graphWorld(t)
	token, credential, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	input := graphFixture(t)
	machineBegin(t, s, p, credential, input)
	if e = s.RevokeMachineToken(ctx, p, token.ID); e != nil {
		t.Fatal(e)
	}
	_, next, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	machineBegin(t, s, p, next, input)
}

func TestGraphMachineAuditBounded(t *testing.T) {
	s, _, _ := graphWorld(t)
	now := s.now()
	s.now = func() time.Time { return now }
	for i := 0; i < 100; i++ {
		credential := fmt.Sprintf("%032x.%064x", i, i)
		if e := s.AuditMachine(ctx, credential, "refused", "0", false); e != nil {
			t.Fatal(e)
		}
	}
	s.FlushMachineRefusals()
	var rows, attempts int
	if e := s.rdb.QueryRow(`SELECT count(*),sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor='machine-token:invalid' AND action='machine.request'`).Scan(&rows, &attempts); e != nil || rows != 1 || attempts != 100 {
		t.Fatal(rows, attempts, e)
	}
}

func TestMachineAuthenticatedRefusalReasons(t *testing.T) {
	for _, reason := range []string{"project", "revoked", "expired"} {
		t.Run(reason, func(t *testing.T) {
			s, p, _ := graphWorld(t)
			now := s.now()
			s.now = func() time.Time { return now }
			token, credential, e := s.IssueMachineToken(ctx, p)
			if e != nil {
				t.Fatal(e)
			}
			target := p
			switch reason {
			case "project":
				target++
			case "revoked":
				if e := s.RevokeMachineToken(ctx, p, token.ID); e != nil {
					t.Fatal(e)
				}
			case "expired":
				exec(t, s, `UPDATE graph_machine_tokens SET expires=0 WHERE id=?`, token.ID)
			}
			for i := 0; i < 2; i++ {
				if e := s.AuditMachine(ctx, credential, "begin", fmt.Sprint(target), false); e != nil {
					t.Fatal(e)
				}
				if _, _, e := s.MachineGraph(ctx, credential, target, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); !errors.Is(e, ErrNoProjectAccess) {
					t.Fatal(e)
				}
				wrong := credential[:len(credential)-1] + string(credential[len(credential)-1]^1)
				if e := s.AuditMachine(ctx, wrong, "begin", fmt.Sprint(target), false); e != nil {
					t.Fatal(e)
				}
				if _, _, e := s.MachineGraph(ctx, wrong, target, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); !errors.Is(e, ErrNoProjectAccess) {
					t.Fatal(e)
				}
			}
			var rows, attempts int
			if e := s.rdb.QueryRow(`SELECT count(*),sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor=? AND action='machine.request' AND json_extract(detail,'$.reason')=?`, "machine-token:"+token.ID, reason).Scan(&rows, &attempts); e != nil || rows != 1 || attempts != 4 {
				t.Fatal(rows, attempts, e)
			}
			s.machineRefusalMu.Lock()
			defer s.machineRefusalMu.Unlock()
			if s.machineRefusals["credential"] != 4 {
				t.Fatal(s.machineRefusals)
			}
		})
	}
}

func TestMachineAnonymousAuditUsesReadTransaction(t *testing.T) {
	s, p, _ := graphWorld(t)
	_, credential, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	s.mu.Lock()
	done := make(chan error, 1)
	wrong := credential[:len(credential)-1] + string(credential[len(credential)-1]^1)
	go func() {
		done <- s.AuditMachine(ctx, wrong, "begin", fmt.Sprint(p), false)
	}()
	select {
	case e := <-done:
		s.mu.Unlock()
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("anonymous audit waited for the writer")
	}
	for i := 0; i < 2; i++ {
		if _, _, e := s.MachineGraph(ctx, credential+"wrong", p, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); !errors.Is(e, ErrNoProjectAccess) {
			t.Fatal(e)
		}
	}
	s.machineRefusalMu.Lock()
	defer s.machineRefusalMu.Unlock()
	if s.machineRefusals["credential"] != 3 {
		t.Fatal(s.machineRefusals)
	}
}

func TestGraphMachineAuditFailurePreventsMutation(t *testing.T) {
	s, p, _ := graphWorld(t)
	_, credential, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	exec(t, s, `DROP TABLE audit_events`)
	if _, _, e = s.MachineGraph(ctx, credential, p, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); e == nil {
		t.Fatal("audit failure admitted mutation")
	}
	if len(s.graphUploads) != 0 {
		t.Fatal("upload created without audit")
	}
}

func TestGraphMachineInputHash(t *testing.T) {
	s, p, _ := graphWorld(t)
	_, credential, e := s.IssueMachineToken(ctx, p)
	if e != nil {
		t.Fatal(e)
	}
	input := graphFixture(t)
	result, _, e := s.MachineGraph(ctx, credential, p, "begin", "", "r1", int64(len(input)), 0, nil, strings.Repeat("0", 64))
	if e != nil {
		t.Fatal(e)
	}
	id := result.(map[string]string)["id"]
	if _, _, e = s.MachineGraph(ctx, credential, p, "chunk", id, "", 0, 0, []byte(input), ""); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, pending, e := s.MachineGraph(ctx, credential, p, "commit", id, "", 0, 0, nil, "")
		if e != nil {
			var invalid ErrInvalid
			if !errors.As(e, &invalid) {
				t.Fatal(e)
			}
			break
		}
		if !pending || time.Now().After(deadline) {
			t.Fatal("hash mismatch accepted or timed out")
		}
		time.Sleep(time.Millisecond)
	}
	assertMachineFailure(t, s, credential, "commit", 400)
	var n int
	if e = s.rdb.QueryRow(`SELECT count(*) FROM graph_revisions WHERE project_id=?`, p).Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

func TestGraphRestoreAuthLedgerBound(t *testing.T) {
	s, p, _ := graphWorld(t)
	if _, _, e := s.IssueMachineToken(ctx, p); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(s.dir, machineLedgerFile)
	before, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	l, e := readMachineLedger(s.dir)
	if e != nil {
		t.Fatal(e)
	}
	l.Revoked[strings.Repeat("x", 8<<20)] = true
	if e = writeMachineLedger(s.dir, l); !errors.Is(e, ErrTooLarge) {
		t.Fatal(e)
	}
	after, e := os.ReadFile(path)
	if e != nil || !bytes.Equal(before, after) {
		t.Fatal("ledger changed after oversized write", e)
	}
}

func TestGraphMachineAuditRollback(t *testing.T) {
	s, _, _ := graphWorld(t)
	injected := errors.New("rollback")
	if e := s.write(ctx, func(tx *sql.Tx) error {
		if e := s.auditMachineTx(tx, "invalid", "refused", "0", false, 0); e != nil {
			return e
		}
		return injected
	}); !errors.Is(e, injected) {
		t.Fatal(e)
	}
	if e := s.write(ctx, func(tx *sql.Tx) error {
		return Audit(tx, "machine-token:invalid", "machine.request", "other", map[string]any{"operation": "refused", "admitted": false, "attempts": 777, "bytes": 0})
	}); e != nil {
		t.Fatal(e)
	}
	if e := s.write(ctx, func(tx *sql.Tx) error { return s.auditMachineTx(tx, "invalid", "refused", "0", false, 0) }); e != nil {
		t.Fatal(e)
	}
	var n int
	if e := s.rdb.QueryRow(`SELECT json_extract(detail,'$.attempts') FROM audit_events WHERE subject='other' AND action='machine.request'`).Scan(&n); e != nil || n != 777 {
		t.Fatal("rolled-back row ID changed another event", n, e)
	}
}

func TestMachineLedgerResetRecovery(t *testing.T) {
	for _, mode := range []string{"missing", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			s, p, _ := graphWorld(t)
			token, credential, e := s.IssueMachineToken(ctx, p)
			if e != nil {
				t.Fatal(e)
			}
			other, e := s.CreateProject(ctx, "reset-other", "Other")
			if e != nil {
				t.Fatal(e)
			}
			_, otherCredential, e := s.IssueMachineToken(ctx, other.ID)
			if e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(s.dir, machineLedgerFile)
			if mode == "missing" {
				e = os.Rename(path, path+".saved")
			} else {
				e = os.WriteFile(path, []byte("broken"), 0600)
			}
			if e != nil {
				t.Fatal(e)
			}
			if _, _, e = s.IssueMachineToken(ctx, p); e == nil || !strings.Contains(e.Error(), "reset") {
				t.Fatal("no recovery guidance", e)
			}
			if e = s.ResetMachineTokens(ctx, p); e != nil {
				t.Fatal(e)
			}
			for i, c := range []string{credential, otherCredential} {
				project := p
				if i == 1 {
					project = other.ID
				}
				if _, e = s.MachineProjectID(ctx, c, fmt.Sprint(project)); !errors.Is(e, ErrNoProjectAccess) {
					t.Fatal("old token admitted", e)
				}
			}
			l, e := readMachineLedger(s.dir)
			if e != nil || !l.Revoked[token.ID] {
				t.Fatal("ledger", e)
			}
			var active, events int
			if e = s.db.QueryRow("SELECT count(*) FROM graph_machine_tokens WHERE revoked=0").Scan(&active); e != nil || active != 0 {
				t.Fatal(active, e)
			}
			if e = s.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='machine-token.reset'").Scan(&events); e != nil || events != 1 {
				t.Fatal(events, e)
			}
			if _, _, e = s.IssueMachineToken(ctx, p); e != nil {
				t.Fatal("reissue", e)
			}
		})
	}
}

func assertMachineFailure(t *testing.T, s *Store, credential, operation string, status int) {
	t.Helper()
	var rows, attempts, got int
	e := s.rdb.QueryRow(`SELECT count(*),sum(json_extract(detail,'$.attempts')),max(json_extract(detail,'$.status')) FROM audit_events WHERE actor=? AND json_extract(detail,'$.operation')=? AND json_extract(detail,'$.admitted')=0`, "machine-token:"+MachineID(credential), operation).Scan(&rows, &attempts, &got)
	if e != nil || rows != 1 || attempts != 1 || got != status {
		t.Fatal(rows, attempts, got, e)
	}
}

func TestMachineGraphStagingFailuresAudited(t *testing.T) {
	t.Run("upload limit", func(t *testing.T) {
		s, p, _ := graphWorld(t)
		_, credential, e := s.IssueMachineToken(ctx, p)
		if e != nil {
			t.Fatal(e)
		}
		for i := 0; i < 4; i++ {
			project, e := s.CreateProject(ctx, fmt.Sprintf("limit-%d", i), "Limit")
			if e != nil {
				t.Fatal(e)
			}
			if _, e = s.BeginGraphUpload(ctx, project.ID, "r1", 1); e != nil {
				t.Fatal(e)
			}
		}
		if _, _, e = s.MachineGraph(ctx, credential, p, "begin", "", "r1", 1, 0, nil, strings.Repeat("0", 64)); e == nil || !strings.Contains(e.Error(), "four uploads") {
			t.Fatal(e)
		}
		assertMachineFailure(t, s, credential, "begin", 400)
	})
	t.Run("idempotency", func(t *testing.T) {
		s, p, _ := graphWorld(t)
		_, credential, e := s.IssueMachineToken(ctx, p)
		if e != nil {
			t.Fatal(e)
		}
		id := machineBegin(t, s, p, credential, "x")
		if _, _, e = s.MachineGraph(ctx, credential, p, "chunk", id, "", 0, 0, []byte("x"), ""); e != nil {
			t.Fatal(e)
		}
		if _, _, e = s.MachineGraph(ctx, credential, p, "chunk", id, "", 0, 0, []byte("y"), ""); !errors.Is(e, ErrIdempotency) {
			t.Fatal(e)
		}
		assertMachineFailure(t, s, credential, "chunk", 409)
	})
}

func TestMachineRefusalFlushDoesNotBlockCounter(t *testing.T) {
	s, _, _ := graphWorld(t)
	s.RefuseMachine("credential")
	s.mu.Lock()
	flushed := make(chan struct{})
	go func() { s.FlushMachineRefusals(); close(flushed) }()
	// Wait until the flusher has detached its counters and is waiting for the writer.
	deadline := time.Now().Add(time.Second)
	detached := false
	for time.Now().Before(deadline) {
		if s.machineRefusalMu.TryLock() {
			detached = s.machineRefusals == nil
			s.machineRefusalMu.Unlock()
			if detached {
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	counted := make(chan struct{})
	go func() { s.RefuseMachine("credential"); close(counted) }()
	select {
	case <-counted:
	case <-time.After(time.Second):
		s.mu.Unlock()
		<-flushed
		t.Fatal("refusal counter blocked behind database write")
	}
	s.mu.Unlock()
	<-flushed
	if !detached {
		t.Fatal("flush did not detach counters")
	}
	s.FlushMachineRefusals()
	var attempts int
	if e := s.rdb.QueryRow(`SELECT sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor='machine-token:invalid'`).Scan(&attempts); e != nil || attempts != 2 {
		t.Fatal(attempts, e)
	}
}

func TestMachineRefusalFlushRetriesWithoutLosingCounts(t *testing.T) {
	s, _, _ := graphWorld(t)
	exec(t, s, `CREATE TRIGGER refuse_machine_audit BEFORE INSERT ON audit_events WHEN NEW.action='machine.request' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	s.RefuseMachine("credential")
	s.FlushMachineRefusals()
	s.RefuseMachine("credential")
	exec(t, s, `DROP TRIGGER refuse_machine_audit`)
	s.FlushMachineRefusals()
	var rows, attempts int
	if e := s.rdb.QueryRow(`SELECT count(*),sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor='machine-token:invalid'`).Scan(&rows, &attempts); e != nil || rows != 1 || attempts != 2 {
		t.Fatal(rows, attempts, e)
	}
}
