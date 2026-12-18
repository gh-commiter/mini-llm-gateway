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
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func graphFixture(t *testing.T) string {
	t.Helper()
	b, e := os.ReadFile("../testdata/graph/import.ndjson")
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

func TestGraphLetteredArticleEvidence(t *testing.T) {
	for _, key := range []string{"Act:8a@v1", "Act:543b.2.3@V1", "Act:8@v1", "Act:a8@v1", "Act:8a.2b@v1", "Act:8a.1.2.3@v1", "Act:8a@", "Act:8a b@v1"} {
		t.Run(key, func(t *testing.T) {
			s, p, _ := graphWorld(t)
			data := strings.Replace(traversalFixture(2, [][2]int{{0, 1}}), `"path":"src/main.go","line_from":1,"line_to":2`, `"article":"`+key+`"`, 1)
			_, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(data))
			valid := key == "Act:8a@v1" || key == "Act:543b.2.3@V1" || key == "Act:8@v1"
			if (e == nil) != valid {
				t.Fatal(key, e)
			}
		})
	}
}
func graphWorld(t *testing.T) (*Store, int64, Principal) {
	t.Helper()
	s := openT(t, t.TempDir())
	t.Cleanup(func() { s.Close() })
	p, e := s.CreateProject(ctx, "graph-test", "Graph")
	if e != nil {
		t.Fatal(e)
	}
	u, e := s.CreateUser(ctx, "graph reader")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetBinding(ctx, "graph-device", u.ID); e != nil {
		t.Fatal(e)
	}
	if e = s.SetMember(ctx, p.ID, u.ID, Reader); e != nil {
		t.Fatal(e)
	}
	return s, p.ID, Principal{u.ID, "graph-device"}
}
func TestGraphImportQueriesRetentionCrash(t *testing.T) {
	s, p, member := graphWorld(t)
	data := graphFixture(t)
	first, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(data))
	if e != nil {
		t.Fatal(e)
	}
	if first.Counts.Entities != 2 || first.Size == 0 || first.SHA256 == first.InputSHA256 {
		t.Fatal(first)
	}
	again, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(data))
	if e != nil || again.ID != first.ID {
		t.Fatal(again, e)
	}
	if _, e = s.ImportGraph(ctx, p, "r1", strings.NewReader(strings.Replace(data, "First class", "Changed", 1))); !errors.Is(e, ErrIdempotency) {
		t.Fatal(e)
	}
	for _, kind := range []string{"search", "entity"} {
		text := "class"
		if kind == "entity" {
			text = "repo:one"
		}
		r, e := s.GraphQuery(ctx, member, p, kind, text, "")
		if e != nil || len(r.Rows) == 0 || r.Revision.ID != first.ID {
			t.Fatal(r, e)
		}
	}
	r, e := s.GraphQuery(ctx, member, p, "search", "% OR *", "")
	if e != nil || len(r.Rows) != 0 {
		t.Fatal(r, e)
	}
	crash := errors.New("crash before catalogue")
	_, e = s.importGraph(ctx, p, "r2", strings.NewReader(strings.Replace(data, `"revision":"r1"`, `"revision":"r2"`, 1)), func(stage string) error {
		if stage == "written" {
			return crash
		}
		return nil
	})
	if !errors.Is(e, crash) {
		t.Fatal(e)
	}
	r, e = s.GraphQuery(ctx, member, p, "search", "class", "")
	if e != nil || r.Revision.ID != first.ID {
		t.Fatal(r, e)
	}
	for _, label := range []string{"r2", "r3"} {
		if _, e = s.ImportGraph(ctx, p, label, strings.NewReader(strings.Replace(data, `"revision":"r1"`, `"revision":"`+label+`"`, 1))); e != nil {
			t.Fatal(e)
		}
	}
	revisions, e := s.ListGraphs(ctx, p)
	if e != nil || len(revisions) != 2 || revisions[0].Label != "r3" {
		t.Fatal(revisions, e)
	}
	if _, e = os.Stat(graphPath(s.dir, first.ID)); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("pruned file", e)
	}
	if _, e = s.GraphQuery(ctx, member, p, "entity", "repo:one", first.ID); !errors.Is(e, ErrNotFound) {
		t.Fatal(e)
	}
}
func TestGraphMalformedNDJSON(t *testing.T) {
	data := graphFixture(t)
	cases := map[string]string{
		"case variant":             strings.Replace(data, `"kind":"class"`, `"kind":"class","Kind":"other"`, 1),
		"duplicate key":            strings.Replace(data, `"kind":"class"`, `"kind":"class","kind":"other"`, 1),
		"nested duplicate":         strings.Replace(data, `"boolean":true`, `"boolean":true,"boolean":false`, 1),
		"depth":                    strings.Replace(data, `"boolean":true`, `"boolean":[[[[[[[[[true]]]]]]]]]`, 1),
		"unknown field":            strings.Replace(data, `"kind":"class"`, `"kind":"class","sql":"DROP TABLE entities"`, 1),
		"bad utf8":                 strings.Replace(data, "First class", string([]byte{0xff}), 1),
		"large record":             strings.Replace(data, "First class", strings.Repeat("a", graphMaxRecord), 1),
		"manifest first":           strings.Join(strings.Split(data, "\n")[1:], "\n"),
		"manifest twice":           strings.Split(data, "\n")[0] + "\n" + data,
		"count mismatch":           strings.Replace(data, `"entities":2`, `"entities":3`, 1),
		"dangling edge":            strings.Replace(data, `"target":"repo:two"`, `"target":"missing"`, 1),
		"dangling evidence":        strings.Replace(data, `"evidence":["ev"]`, `"evidence":["missing"]`, 1),
		"duplicate id":             strings.Replace(data, `"key":"repo:two"`, `"key":"repo:one"`, 1),
		"quote offsets":            strings.Replace(data, `"line_to":2`, `"line_to":2,"quote":"a","start":0,"end":90000`, 1),
		"unverified quote":         strings.Replace(data, `"line_to":2`, `"line_to":2,"quote":"a","start":0,"end":1`, 1),
		"source manifest mismatch": strings.Replace(data, `"version":"abc123"`, `"version":"different"`, 1),
		"unsupported format":       strings.Replace(data, "minigw-graph/1", "minigw-graph/99", 1),
		"nonfinite":                strings.Replace(data, `"decimal":"2"`, `"decimal":NaN`, 1),
		"out of order":             strings.Replace(data, `"type":"value"`, `"type":"entity"`, 1),
		"reversed interval":        strings.Replace(data, `"valid_to":null`, `"valid_to":"2025-01-01"`, 1),
		"sql input":                "SQLite format 3\x00",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			s, p, _ := graphWorld(t)
			if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(input)); e == nil {
				t.Fatal("accepted malformed graph")
			}
			r, e := s.ListGraphs(ctx, p)
			if e != nil || len(r) != 0 {
				t.Fatal(r, e)
			}
		})
	}
}
func TestGraphQuerySQLiteDeadline(t *testing.T) {
	s, p, _ := graphWorld(t)
	r, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(graphFixture(t)))
	if e != nil {
		t.Fatal(e)
	}
	db, e := sql.Open("sqlite", dsn(graphPath(s.dir, r.ID), "mode=ro&immutable=1&_defensive=1&_pragma=query_only(1)&_pragma=trusted_schema(0)"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	deadline, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	var total int64
	e = db.QueryRowContext(deadline, `WITH RECURSIVE n(x) AS (VALUES(0) UNION ALL SELECT x+1 FROM n WHERE x<1000000000) SELECT sum(x) FROM n`).Scan(&total)
	if e == nil || deadline.Err() == nil || time.Since(start) > time.Second {
		t.Fatalf("deadline: %v elapsed %v", e, time.Since(start))
	}
	if e = s.DB().QueryRowContext(ctx, `SELECT 1`).Scan(&total); e != nil {
		t.Fatal("core connection affected", e)
	}
}
func TestGraphBackupRestoreRequiresRebuild(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir)
	p, e := s.CreateProject(ctx, "backup-graph", "Graph")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.ImportGraph(ctx, p.ID, "r1", strings.NewReader(graphFixture(t))); e != nil {
		t.Fatal(e)
	}
	dest := filepath.Join(t.TempDir(), "backup.db")
	if e = s.Backup(ctx, dest); e != nil {
		t.Fatal(e)
	}
	s.Close()
	if e = Restore(dir, dest); e != nil {
		t.Fatal(e)
	}
	s = openT(t, dir)
	defer s.Close()
	list, e := s.ListGraphs(ctx, p.ID)
	if e != nil || len(list) != 0 {
		t.Fatal(list, e)
	}
	if _, e = s.ImportGraph(ctx, p.ID, "r1", strings.NewReader(graphFixture(t))); e != nil {
		t.Fatal("owner rebuild", e)
	}
}
func TestGraphUploadBounds(t *testing.T) {
	s, p, _ := graphWorld(t)
	data := graphFixture(t)
	id, e := s.BeginGraphUpload(ctx, p, "r1", int64(len(data)))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.BeginGraphUpload(ctx, p, "r2", 1); e == nil {
		t.Fatal("concurrent upload")
	}
	if e = s.GraphUploadChunk(ctx, p, id, 1, []byte(data)); e == nil {
		t.Fatal("out of order")
	}
	if e = s.GraphUploadChunk(ctx, p, id, 0, []byte(data+"x")); e == nil {
		t.Fatal("overrun")
	}
	if _, e = s.CommitGraphUpload(ctx, p, id); e == nil {
		t.Fatal("incomplete")
	}
	if e = s.GraphUploadChunk(ctx, p, id, 0, []byte(data)); e != nil {
		t.Fatal(e)
	}
	if e = s.GraphUploadChunk(ctx, p, id, 0, []byte(data)); e != nil {
		t.Fatal("identical retry", e)
	}
	changed := strings.Replace(data, "First class", "Other class", 1)
	if e = s.GraphUploadChunk(ctx, p, id, 0, []byte(changed)); !errors.Is(e, ErrIdempotency) {
		t.Fatal("conflicting retry", e)
	}
	if _, e = s.CommitGraphUpload(ctx, p, id); e != nil {
		t.Fatal(e)
	}
}

func TestGraphRecoveryAndPendingDelete(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir)
	p, e := s.CreateProject(ctx, "recovery-graph", "Graph")
	if e != nil {
		t.Fatal(e)
	}
	data := graphFixture(t)
	first, e := s.ImportGraph(ctx, p.ID, "r1", strings.NewReader(data))
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.importGraph(ctx, p.ID, "r2", strings.NewReader(strings.Replace(data, `"revision":"r1"`, `"revision":"r2"`, 1)), func(stage string) error {
		if stage == "written" {
			return errCrash
		}
		return nil
	})
	if !errors.Is(e, errCrash) {
		t.Fatal(e)
	}
	s.Close()
	s = openT(t, dir)
	defer s.Close()
	files, e := filepath.Glob(filepath.Join(dir, "graph-*.db"))
	if e != nil || len(files) != 1 {
		t.Fatal(files, e)
	}
	// A process killed after the pending rename leaves the row and tombstone for restart recovery.
	other := randID()
	path := graphPath(dir, other)
	if e = os.WriteFile(path, []byte("old graph"), 0600); e != nil {
		t.Fatal(e)
	}
	exec(t, s, `INSERT INTO graph_revisions(id,project_id,label,input_sha256,sha256,size,counts,current,created,pending_delete) VALUES(?,?,?,'','',9,'{}',0,1,1)`, other, p.ID, "old")
	if e = graphRename(path, path+".delete"); e != nil {
		t.Fatal(e)
	}
	s.recoverGraphs(ctx)
	if _, e = os.Stat(path + ".delete"); !errors.Is(e, os.ErrNotExist) {
		t.Fatal(e)
	}
	revisions, e := s.ListGraphs(ctx, p.ID)
	if e != nil || len(revisions) != 1 || revisions[0].ID != first.ID {
		t.Fatal(revisions, e)
	}
}
func TestGraphUnicodeAndRequiredCounts(t *testing.T) {
	for _, b := range []string{`{"x":"\ud800"}`, `{"x":"\udc00"}`, `{"x":"\ud800\u0041"}`} {
		var v any
		if graphJSON([]byte(b), &v) == nil {
			t.Fatal("accepted surrogate", b)
		}
	}
	var v any
	if e := graphJSON([]byte(`{"x":"\ud83d\ude00"}`), &v); e != nil {
		t.Fatal(e)
	}
	s, p, _ := graphWorld(t)
	data := graphFixture(t)
	for _, bad := range []string{strings.Replace(data, `"findings":1`, `"findings":null`, 1), strings.Replace(data, `"findings":1`, `"omitted":1`, 1)} {
		if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(bad)); e == nil {
			t.Fatal("missing count accepted")
		}
	}
}

func TestGraphQueryDeadlineWhilePublicationPinned(t *testing.T) {
	s, p, member := graphWorld(t)
	if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(graphFixture(t))); e != nil {
		t.Fatal(e)
	}
	s.graphMu.Lock()
	defer s.graphMu.Unlock()
	deadline, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, e := s.GraphQuery(deadline, member, p, "search", "class", "")
	if !errors.Is(e, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatal(e, time.Since(start))
	}
}

func TestGraphCheckedQuotesAndOverlap(t *testing.T) {
	s, p, member := graphWorld(t)
	if e := s.SetMember(ctx, p, member.UserID, Admin); e != nil {
		t.Fatal(e)
	}
	body := "člen: quote text"
	note, _, e := s.CreateNote(ctx, member, p, "graph-source", NoteInput{Class: Structure, Title: "Source", Body: body})
	if e != nil {
		t.Fatal(e)
	}
	digest := sha256.Sum256([]byte(body))
	lines := strings.Split(strings.TrimSpace(graphFixture(t)), "\n")
	var source map[string]any
	json.Unmarshal([]byte(lines[3]), &source)
	source["excerpt"] = body
	source["note_id"] = note.ID
	source["note_revision"] = note.Revision
	source["sha256"] = hex.EncodeToString(digest[:])
	raw, _ := json.Marshal(source)
	lines[3] = string(raw)
	var evidence map[string]any
	json.Unmarshal([]byte(lines[4]), &evidence)
	evidence["quote"] = "quote"
	evidence["start"] = len("člen: ")
	evidence["end"] = len("člen: quote")
	raw, _ = json.Marshal(evidence)
	lines[4] = string(raw)
	data := strings.Join(lines, "\n") + "\n"
	if _, e = s.ImportGraph(ctx, p, "r1", strings.NewReader(data)); e != nil {
		t.Fatal("checked source quote", e)
	}
	result, e := s.GraphQuery(ctx, member, p, "entity", "repo:one", "")
	if e != nil {
		t.Fatal(e)
	}
	verified := false
	for _, row := range result.Rows {
		if strings.Contains(string(row), `"verification_basis":"same_project_structure_note_revision"`) {
			verified = true
		}
	}
	if !verified {
		t.Fatal("query omitted quote verification basis")
	}

	foreign, e := s.CreateProject(ctx, "foreign-source", "Foreign")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.ImportGraph(ctx, foreign.ID, "r1", strings.NewReader(data)); e == nil {
		t.Fatal("cross-project quote")
	}
	if _, e = s.ImportGraph(ctx, p, "r2", strings.NewReader(strings.Replace(strings.Replace(data, `"revision":"r1"`, `"revision":"r2"`, 1), `"start":7`, `"start":6`, 1))); e == nil {
		t.Fatal("byte offset must not be rune offset")
	}
	overlap := strings.Replace(data, `"values":1`, `"values":2`, 1)
	overlap = strings.Replace(overlap, lines[6], lines[6]+"\n"+lines[6], 1)
	if _, e = s.ImportGraph(ctx, p, "r1", strings.NewReader(overlap)); e == nil {
		t.Fatal("overlapping single value")
	}
}
func TestGraphResultBoundsAndFreshBinding(t *testing.T) {
	s, p, member := graphWorld(t)
	var b strings.Builder
	fmt.Fprintln(&b, `{"type":"manifest","format":"minigw-graph/1","producer":"fixture","producer_version":"1","domain":"code","revision":"large","source_revisions":{},"counts":{"entities":110,"sources":0,"evidence":0,"edges":0,"values":0,"findings":0}}`)
	for i := 0; i < 110; i++ {
		fmt.Fprintf(&b, "{\"type\":\"entity\",\"key\":\"key%03d\",\"kind\":\"class\",\"label\":\"Class\"}\n", i)
	}
	if _, e := s.ImportGraph(ctx, p, "large", strings.NewReader(b.String())); e != nil {
		t.Fatal(e)
	}
	r, e := s.GraphQuery(ctx, member, p, "search", "Class", "")
	if e != nil || len(r.Rows) != 100 || !r.Truncated {
		t.Fatal(r, e)
	}
	if e = s.SetUserActive(ctx, member.UserID, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.GraphQuery(ctx, member, p, "search", "Class", ""); !errors.Is(e, ErrNoProjectAccess) {
		t.Fatal(e)
	}
	if e = s.SetUserActive(ctx, member.UserID, true); e != nil {
		t.Fatal(e)
	}
	other, e := s.CreateUser(ctx, "other graph reader")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetBinding(ctx, member.DeviceID, other.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.GraphQuery(ctx, member, p, "search", "Class", ""); !errors.Is(e, ErrNoProjectAccess) {
		t.Fatal(e)
	}
}

func TestGraphTotalInputBudgetAndLabels(t *testing.T) {
	s, p, _ := graphWorld(t)
	data := graphFixture(t)
	original := graphInputLimit
	graphInputLimit = int64(len(data) - 10)
	defer func() { graphInputLimit = original }()
	if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(data)); e == nil {
		t.Fatal("accepted input beyond total byte budget")
	}
	graphInputLimit = original
	for _, label := range []string{"", "../core", "UPPER", "a/b", "a\\b", "a%2fb", "a\x00b", strings.Repeat("a", 65)} {
		if _, e := s.ImportGraph(ctx, p, label, strings.NewReader(data)); e == nil {
			t.Fatal("invalid revision label", label)
		}
	}
	if _, e := s.BeginGraphUpload(ctx, p, "r1", GraphMaxInput+1); e == nil {
		t.Fatal("oversized declared upload")
	}
}

func TestGraphAsyncCommitFailureReleasesProject(t *testing.T) {
	s, p, _ := graphWorld(t)
	data := strings.Replace(graphFixture(t), `"entities":2`, `"entities":3`, 1)
	id, e := s.BeginGraphUpload(ctx, p, "r1", int64(len(data)))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.GraphUploadChunk(ctx, p, id, 0, []byte(data)); e != nil {
		t.Fatal(e)
	}
	if e = s.StartGraphCommit(p, id); e != nil {
		t.Fatal(e)
	}
	end := time.Now().Add(5 * time.Second)
	ready := false
	for !ready && time.Now().Before(end) {
		_, ready, e = s.GraphCommitResult(p, id)
		if !ready {
			time.Sleep(time.Millisecond)
		}
	}
	if !ready || e == nil {
		t.Fatal("failed asynchronous import", ready, e)
	}
	if _, e = s.BeginGraphUpload(ctx, p, "r1", int64(len(data))); e != nil {
		t.Fatal("failed import blocks next attempt", e)
	}
}

func TestGraphQueuedBuildCancellation(t *testing.T) {
	s, p, _ := graphWorld(t)
	s.graphImportMu.Lock()
	defer s.graphImportMu.Unlock()
	deadline, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, e := s.ImportGraph(deadline, p, "r1", strings.NewReader(graphFixture(t)))
	if !errors.Is(e, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatal(e, time.Since(start))
	}
}

func TestGraphDurabilityFailureKeepsCurrent(t *testing.T) {
	s, p, member := graphWorld(t)
	first, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(graphFixture(t)))
	if e != nil {
		t.Fatal(e)
	}
	failure := errors.New("injected sync failure")
	s.graphSyncPublication = func(path string) error {
		if _, e := os.Stat(path); e != nil {
			t.Fatal(e)
		}
		return failure
	}
	_, e = s.ImportGraph(ctx, p, "r2", strings.NewReader(strings.Replace(graphFixture(t), `"revision":"r1"`, `"revision":"r2"`, 1)))
	if !errors.Is(e, failure) {
		t.Fatal(e)
	}
	result, e := s.GraphQuery(ctx, member, p, "search", "class", "")
	if e != nil || result.Revision.ID != first.ID {
		t.Fatal(result, e)
	}
	revisions, e := s.ListGraphs(ctx, p)
	if e != nil || len(revisions) != 1 {
		t.Fatal(revisions, e)
	}
}

func TestGraphIntegritySameSizeMutation(t *testing.T) {
	for _, mode := range []string{"modified", "recovery", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			s, p, member := graphWorld(t)
			for _, label := range []string{"r1", "r2"} {
				if _, e := s.ImportGraph(ctx, p, label, strings.NewReader(strings.Replace(graphFixture(t), `"revision":"r1"`, `"revision":"`+label+`"`, 1))); e != nil {
					t.Fatal(e)
				}
			}
			result, e := s.GraphQuery(ctx, member, p, "search", "class", "")
			if e != nil {
				t.Fatal(e)
			}
			r := result.Revision
			path := graphPath(s.dir, r.ID)
			data, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			changed := bytes.ReplaceAll(data, []byte("First class"), []byte("Other class"))
			if bytes.Equal(data, changed) || len(data) != len(changed) {
				t.Fatal("mutation failed")
			}
			info, e := os.Stat(path)
			if e != nil {
				t.Fatal(e)
			}
			target := path
			if mode == "replaced" {
				target += ".replacement"
			}
			if e = os.WriteFile(target, changed, 0600); e != nil {
				t.Fatal(e)
			}
			stamp := time.Now().Add(time.Minute)
			if mode == "replaced" {
				stamp = info.ModTime()
			}
			if e = os.Chtimes(target, stamp, stamp); e != nil {
				t.Fatal(e)
			}
			if target != path {
				if e = graphRename(target, path); e != nil {
					t.Fatal(e)
				}
			}
			db, e := sql.Open("sqlite", dsn(path, "mode=ro&immutable=1"))
			if e != nil {
				t.Fatal(e)
			}
			var check string
			e = db.QueryRow("PRAGMA integrity_check").Scan(&check)
			db.Close()
			if e != nil || check != "ok" {
				t.Fatal("mutation broke SQLite", check, e)
			}
			if mode == "recovery" {
				s.graphVerified = nil
				s.recoverGraphs(ctx)
				if cached, ok := s.graphVerified[r.ID]; !ok || cached.err == nil {
					t.Fatal("recovery did not verify corruption")
				}
			}
			for _, revision := range []string{"", r.ID} {
				_, e = s.GraphQuery(ctx, member, p, "search", "class", revision)
				if e == nil || !strings.Contains(e.Error(), "SHA256 integrity") {
					t.Fatal("corrupt revision served or fallback", e)
				}
			}
		})
	}
}

func TestGraphRequiredNullableAndTypedFields(t *testing.T) {
	data := graphFixture(t)
	for name, bad := range map[string]string{
		"missing text":        strings.Replace(data, `"type":"boolean","boolean":true`, `"type":"string"`, 1),
		"null text":           strings.Replace(data, `"type":"boolean","boolean":true`, `"type":"string","text":null`, 1),
		"missing valid_to":    strings.Replace(data, `,"valid_to":null`, "", 1),
		"null required array": strings.Replace(data, `"severity":"info","evidence":["ev"]`, `"severity":"info","evidence":null`, 1),
		"missing unit":        strings.Replace(data, `,"unit":"items"`, "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			s, p, _ := graphWorld(t)
			if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(bad)); e == nil {
				t.Fatal("missing field accepted")
			}
			revisions, e := s.ListGraphs(ctx, p)
			if e != nil || len(revisions) != 0 {
				t.Fatal(revisions, e)
			}
		})
	}
	s, p, _ := graphWorld(t)
	valid := strings.Replace(data, `"type":"boolean","boolean":true`, `"type":"string","text":""`, 1)
	if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(valid)); e != nil {
		t.Fatal("empty text or explicit null rejected", e)
	}
}

func TestSyncDirOpenFailure(t *testing.T) {
	if e := syncDir(filepath.Join(t.TempDir(), "missing")); e == nil {
		t.Fatal("directory open failure ignored")
	}
}

func TestGraphVerificationDeadline(t *testing.T) {
	s, _, _ := graphWorld(t)
	s.graphVerifyMu.Lock()
	defer s.graphVerifyMu.Unlock()
	deadline, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	if e := s.verifyGraph(deadline, GraphRevision{}); !errors.Is(e, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatal(e, time.Since(start))
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	reader := graphContextReader{canceled, strings.NewReader("bytes")}
	if _, e := reader.Read(make([]byte, 5)); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}
