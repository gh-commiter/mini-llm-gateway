package core

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var graphInputLimit int64 = GraphMaxInput // tests use a small exchange budget

// GraphRevision identifies immutable server-created bytes, not just a reusable producer label.
type GraphRevision struct {
	ID          string      `json:"id"`
	Project     int64       `json:"project"`
	Label       string      `json:"label"`
	InputSHA256 string      `json:"input_sha256"`
	SHA256      string      `json:"sha256"`
	Size        int64       `json:"size"`
	Counts      GraphCounts `json:"counts"`
	Current     bool        `json:"current"`
	Created     int64       `json:"created"`
}

func graphPath(dir, id string) string { return filepath.Join(dir, "graph-"+id+".db") }
func graphInvalid(what string) error  { return ErrInvalid{What: "graph: " + what} }

func (s *Store) graphProject(ctx context.Context, project int64) error {
	var archived bool
	var mirror int
	err := s.rdb.QueryRowContext(ctx, `SELECT archived,EXISTS(SELECT 1 FROM upstream_links WHERE project_id=projects.id AND read=1) FROM projects WHERE id=? AND id<?`, project, segmentBase).Scan(&archived, &mirror)
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if archived {
		return ErrArchived
	}
	if mirror != 0 {
		return ErrForbidden
	}
	return nil
}

// ImportGraph builds outside the core writer transaction. The filesystem is durable before the catalogue changes.
func (s *Store) ImportGraph(ctx context.Context, project int64, label string, input io.Reader) (GraphRevision, error) {
	return s.importGraph(ctx, project, label, input, nil)
}
func (s *Store) importGraph(ctx context.Context, project int64, label string, input io.Reader, hook func(string) error) (out GraphRevision, err error) {
	if !graphLabel.MatchString(label) {
		return out, graphInvalid("revision label")
	}
	if err = s.graphProject(ctx, project); err != nil {
		return out, err
	}
	// One importer globally also bounds SQLite scratch and prevents concurrent quota admission races.
	if err = s.graphBuildLock(ctx); err != nil {
		return out, err
	}
	defer s.graphImportMu.Unlock()
	s.graphMu.Lock()
	s.pruneGraphs(ctx)
	s.graphMu.Unlock()
	s.graphUploadMu.Lock()
	active := s.graphActiveUploadsLocked()
	s.graphUploadMu.Unlock()
	if err = s.graphAdmission(ctx, project, active); err != nil {
		return out, err
	}
	var generation int64
	err = s.rdb.QueryRowContext(ctx, `SELECT generation FROM project_graphs WHERE project_id=?`, project).Scan(&generation)
	if err != nil && err != sql.ErrNoRows {
		return out, err
	}
	id := randID()
	path := graphPath(s.dir, id)
	if err = createPrivate(path); err != nil {
		return out, err
	}
	published, crashed := false, false
	defer func() {
		if !published && !crashed {
			os.Remove(path)
		}
	}()
	tmp := path + ".partial"
	if err = createPrivate(tmp); err != nil {
		return out, err
	}
	defer func() { os.Remove(tmp) }()
	db, err := sql.Open("sqlite", dsn(tmp, "_pragma=foreign_keys(1)&_pragma=trusted_schema(0)&_pragma=temp_store(2)"))
	if err != nil {
		return out, err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err = db.ExecContext(ctx, graphDDL); err != nil {
		return out, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	h := sha256.New()
	limited := &io.LimitedReader{R: input, N: graphInputLimit + 1}
	scan := bufio.NewScanner(io.TeeReader(limited, h))
	scan.Buffer(make([]byte, 4096), graphMaxRecord+2)
	var manifest graphManifest
	var counts GraphCounts
	order := map[string]int{"manifest": 0, "entity": 1, "source": 2, "evidence": 3, "edge": 4, "value": 5, "finding": 6}
	last, line := -1, 0
	for scan.Scan() {
		line++
		b := scan.Bytes()
		if len(b) == 0 || len(b) > graphMaxRecord {
			return out, graphInvalid("record size")
		}
		var typ struct {
			Type string `json:"type"`
		}
		// The full typed decoder below validates all keys, including nested ones.
		if e := json.Unmarshal(b, &typ); e != nil {
			return out, graphInvalid("JSON")
		}
		rank, ok := order[typ.Type]
		if !ok || rank < last || line == 1 && rank != 0 || line > 1 && rank == 0 {
			return out, graphInvalid("record order")
		}
		last = rank
		if rank == 0 {
			if e := graphJSON(b, &manifest); e != nil {
				return out, graphInvalid(e.Error())
			}
			if manifest.Format != "minigw-graph/1" || manifest.Revision != label || !graphText(manifest.Producer, 128) || !graphText(manifest.ProducerVersion, 128) || manifest.SourceRevisions == nil {
				return out, graphInvalid("manifest")
			}
			if manifest.Domain != "code" && manifest.Domain != "legislation" && manifest.Domain != "company_norms" && manifest.Domain != "mixed" {
				return out, graphInvalid("domain")
			}
			var fields map[string]json.RawMessage
			json.Unmarshal(b, &fields)
			var countFields map[string]json.RawMessage
			json.Unmarshal(fields["counts"], &countFields)
			if len(countFields) != 6 {
				return out, graphInvalid("required manifest counts")
			}
			for _, name := range []string{"entities", "sources", "evidence", "edges", "values", "findings"} {
				if string(countFields[name]) == "null" || len(countFields[name]) == 0 {
					return out, graphInvalid("required manifest counts")
				}
			}
			c := manifest.Counts
			if c.Entities < 0 || c.Entities > 250000 || c.Sources < 0 || c.Sources > 1000000 || c.Evidence < 0 || c.Evidence > 1000000 || c.Edges < 0 || c.Edges > 1000000 || c.Values < 0 || c.Values > 1000000 || c.Findings < 0 || c.Findings > 10000 {
				return out, graphInvalid("counts")
			}
			for k, v := range manifest.SourceRevisions {
				if !graphText(k, 256) || !graphText(v, 256) {
					return out, graphInvalid("source revisions")
				}
			}
			continue
		}
		if e := s.graphRecord(ctx, project, tx, typ.Type, b, manifest.Domain, manifest.SourceRevisions, &counts); e != nil {
			var inv ErrInvalid
			if errors.As(e, &inv) {
				return out, fmt.Errorf("record %d: %w", line, e)
			}
			return out, graphInvalid("record constraint or reference")
		}
		c := manifest.Counts
		if counts.Entities > c.Entities || counts.Sources > c.Sources || counts.Evidence > c.Evidence || counts.Edges > c.Edges || counts.Values > c.Values || counts.Findings > c.Findings {
			return out, graphInvalid("counts")
		}
		if e := ctx.Err(); e != nil {
			return out, e
		}
	}
	if scan.Err() != nil {
		return out, graphInvalid("record size or read failure")
	}
	if limited.N <= 0 {
		return out, ErrTooLarge
	}
	if line == 0 || counts != manifest.Counts {
		return out, graphInvalid("manifest counts")
	}
	var dangling int
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM edges e WHERE external_project='' AND NOT EXISTS(SELECT 1 FROM entities n WHERE n.key=e.target)) OR EXISTS(SELECT 1 FROM entities e WHERE json_extract(e.payload,'$.source') IS NOT NULL AND json_extract(e.payload,'$.source')<>'' AND NOT EXISTS(SELECT 1 FROM sources s WHERE s.id=json_extract(e.payload,'$.source')))`).Scan(&dangling); err != nil {
		return out, err
	}
	if dangling != 0 {
		return out, graphInvalid("dangling local reference")
	}
	if err = tx.Commit(); err != nil {
		return out, err
	}
	var check string
	if err = db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		return out, graphInvalid("integrity")
	}
	if err = db.Close(); err != nil {
		return out, err
	}
	sum, size, err := graphDigest(tmp)
	if err != nil {
		return out, err
	}
	if size > GraphMaxInput {
		return out, ErrTooLarge
	}
	s.graphMu.Lock()
	defer s.graphMu.Unlock()
	if err = os.Rename(tmp, path); err != nil {
		return out, err
	}
	syncDir(s.dir)
	if hook != nil {
		if err = hook("written"); err != nil {
			crashed = true
			return out, err
		}
	}
	out = GraphRevision{id, project, label, hex.EncodeToString(h.Sum(nil)), sum, size, counts, true, s.now().UnixMilli()}
	// A retained label is idempotent only for exactly the same exchange bytes.
	old, err := s.listGraphs(ctx, project, false)
	if err != nil {
		return out, err
	}
	var pending int
	if err = s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM graph_revisions WHERE project_id=? AND label=? AND pending_delete=1`, project, label).Scan(&pending); err != nil {
		return out, err
	}
	if pending != 0 {
		return out, ErrIdempotency
	}
	for _, r := range old {
		if r.Label == label {
			if r.InputSHA256 == out.InputSHA256 {
				os.Remove(path)
				return r, nil
			}
			return out, ErrIdempotency
		}
	}
	raw, _ := json.Marshal(counts)
	err = s.adminWrite(ctx, "graph.import", strconv.FormatInt(project, 10), map[string]any{"revision": id, "sha256": sum, "size": size}, func(tx *sql.Tx) (string, error) {
		var current int64
		if e := s.graphProjectTx(tx, project); e != nil {
			return "", e
		}
		e := tx.QueryRow(`SELECT generation FROM project_graphs WHERE project_id=?`, project).Scan(&current)
		if e != nil && e != sql.ErrNoRows {
			return "", e
		}
		if current != generation {
			return "", ErrIdempotency
		}
		if _, e = tx.Exec(`UPDATE graph_revisions SET current=0 WHERE project_id=?`, project); e != nil {
			return "", e
		}
		if _, e = tx.Exec(`INSERT INTO graph_revisions(id,project_id,label,input_sha256,sha256,size,counts,current,created) VALUES(?,?,?,?,?,?,?,1,?)`, id, project, label, out.InputSHA256, sum, size, string(raw), out.Created); e != nil {
			return "", e
		}
		if _, e = tx.Exec(`INSERT INTO project_graphs VALUES(?,1) ON CONFLICT(project_id) DO UPDATE SET generation=generation+1`, project); e != nil {
			return "", e
		}
		_, e = tx.Exec(`UPDATE graph_revisions SET pending_delete=1 WHERE project_id=? AND id NOT IN(SELECT id FROM graph_revisions WHERE project_id=? ORDER BY current DESC,rowid DESC LIMIT 2)`, project, project)
		return "", e
	})
	if err != nil {
		// A commit error may be ambiguous. Retain the file unless a fresh read proves it unreferenced.
		check, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		var referenced int
		e := s.rdb.QueryRowContext(check, `SELECT count(*) FROM graph_revisions WHERE id=?`, id).Scan(&referenced)
		cancel()
		if e != nil || referenced != 0 {
			published = true
		}
		return out, err
	}
	published = true
	if hook != nil {
		if err = hook("switched"); err != nil {
			return out, err
		}
	}
	// Cleanup failures leave durable pending rows; retry at the next import or Open.
	s.pruneGraphs(ctx)
	return out, nil
}
func (s *Store) graphProjectTx(tx *sql.Tx, project int64) error {
	var archived bool
	var mirror int
	e := tx.QueryRow(`SELECT archived,EXISTS(SELECT 1 FROM upstream_links WHERE project_id=projects.id AND read=1) FROM projects WHERE id=? AND id<?`, project, segmentBase).Scan(&archived, &mirror)
	if e == sql.ErrNoRows {
		return ErrNotFound
	}
	if e != nil {
		return e
	}
	if archived {
		return ErrArchived
	}
	if mirror != 0 {
		return ErrForbidden
	}
	return nil
}
func graphDigest(path string) (string, int64, error) {
	f, e := os.OpenFile(path, os.O_RDWR, 0)
	if e != nil {
		return "", 0, e
	}
	defer f.Close()
	if e = f.Sync(); e != nil {
		return "", 0, e
	}
	h := sha256.New()
	n, e := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, e
}
func (s *Store) graphRecord(ctx context.Context, project int64, tx *sql.Tx, typ string, b []byte, domain string, revisions map[string]string, c *GraphCounts) error {
	invalid := func() error { return graphInvalid(typ) }
	switch typ {
	case "entity":
		var r graphEntity
		if e := graphJSON(b, &r); e != nil {
			return graphInvalid(e.Error())
		}
		if !graphText(r.Key, 512) || !graphText(r.Kind, 64) || !graphText(r.Label, 1024) {
			return invalid()
		}
		a, _ := json.Marshal(r.Attributes)
		if len(a) > 16<<10 || len(r.Attributes) > 128 {
			return invalid()
		}
		for k, v := range r.Attributes {
			if !graphText(k, 128) || !v.valid() {
				return invalid()
			}
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO entities VALUES(?,?,?,?)`, r.Key, r.Kind, r.Label, string(b))
		c.Entities++
		return e
	case "source":
		var r graphSource
		if e := graphJSON(b, &r); e != nil {
			return graphInvalid(e.Error())
		}
		if !graphText(r.ID, 256) || !graphText(r.Kind, 64) || !graphText(r.Identity, 1024) || !graphText(r.Version, 256) || revisions[r.Identity] != r.Version || !graphHash.MatchString(r.SHA256) || len(r.Excerpt) > 32<<10 {
			return invalid()
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO sources VALUES(?,?)`, r.ID, string(b))
		c.Sources++
		return e
	case "evidence":
		var r graphEvidence
		if e := graphJSON(b, &r); e != nil {
			return graphInvalid(e.Error())
		}
		if !graphText(r.ID, 256) || !graphText(r.Source, 256) || len(r.Quote) > 16<<10 {
			return invalid()
		}
		if r.Article == "" {
			if !graphText(r.Path, 1024) || strings.HasPrefix(r.Path, "/") || strings.ContainsAny(r.Path, "\\:") || r.LineFrom < 1 || r.LineTo < r.LineFrom {
				return invalid()
			}
			for _, p := range strings.Split(r.Path, "/") {
				if p == ".." || p == "" {
					return invalid()
				}
			}
		} else if !graphText(r.Article, 512) || !graphArticleKey.MatchString(r.Article) {
			return invalid()
		}
		var raw string
		if e := tx.QueryRowContext(ctx, `SELECT payload FROM sources WHERE id=?`, r.Source).Scan(&raw); e != nil {
			return e
		}
		var src graphSource
		if e := json.Unmarshal([]byte(raw), &src); e != nil {
			return e
		}
		if r.Quote != "" {
			if r.Start == nil || r.End == nil || *r.Start < 0 || *r.End < *r.Start || *r.End > len(src.Excerpt) || src.Excerpt[*r.Start:*r.End] != r.Quote {
				return graphInvalid("quote offsets")
			}
			// Quotes require an independently stored, same-project structure note and immutable revision.
			var body string
			e := s.rdb.QueryRowContext(ctx, `SELECT body FROM notes WHERE id=? AND project_id=? AND revision=? AND class='structure' UNION ALL SELECT h.body FROM note_history h JOIN notes n ON n.id=h.note_id WHERE n.id=? AND n.project_id=? AND h.revision=? AND n.class='structure' AND h.class='structure' LIMIT 1`, src.NoteID, project, src.NoteRevision, src.NoteID, project, src.NoteRevision).Scan(&body)
			digest := sha256.Sum256([]byte(body))
			if e != nil || src.NoteRevision < 1 || hex.EncodeToString(digest[:]) != src.SHA256 || !strings.Contains(body, src.Excerpt) {
				return graphInvalid("quote requires same-project source revision")
			}
		} else if r.Start != nil || r.End != nil {
			return invalid()
		}
		var payload map[string]any
		json.Unmarshal(b, &payload)
		payload["source_version"] = src.Version
		payload["source_sha256"] = src.SHA256
		if r.Quote != "" {
			payload["verification_basis"] = "same_project_structure_note_revision"
			payload["note_id"] = src.NoteID
			payload["note_revision"] = src.NoteRevision
		}
		saved, e := json.Marshal(payload)
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO evidence VALUES(?,?,?)`, r.ID, r.Source, string(saved))
		c.Evidence++
		return e
	case "edge":
		var r graphEdge
		if e := graphJSON(b, &r); e != nil {
			return graphInvalid(e.Error())
		}
		if !graphText(r.ID, 256) || !graphText(r.Source, 512) || !graphText(r.Target, 512) || !graphText(r.Kind, 64) || !graphText(r.Method, 128) || len(r.Confidence) > 128 || !graphDecimal.MatchString(r.Confidence) || len(r.Evidence) == 0 || len(r.Evidence) > 32 || r.ExternalProject != "" && !graphLabel.MatchString(r.ExternalProject) {
			return invalid()
		}
		confidence, ok := new(big.Rat).SetString(r.Confidence)
		if !ok || confidence.Sign() < 0 || confidence.Cmp(big.NewRat(1, 1)) > 0 {
			return invalid()
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO edges VALUES(?,?,?,?,?,?)`, r.ID, r.Source, r.Target, r.ExternalProject, r.Kind, string(b)); e != nil {
			return e
		}
		for _, id := range r.Evidence {
			if _, e := tx.ExecContext(ctx, `INSERT INTO edge_evidence VALUES(?,?)`, r.ID, id); e != nil {
				return e
			}
		}
		c.Edges++
		return nil
	case "value":
		var r graphValue
		if e := graphJSON(b, &r); e != nil {
			return graphInvalid(e.Error())
		}
		if !graphText(r.Entity, 512) || !graphText(r.Property, 128) || !r.Value.valid() || !graphText(r.Unit, 64) {
			return invalid()
		}
		if _, e := time.Parse("2006-01-02", r.ValidFrom); e != nil {
			return invalid()
		}
		if r.ValidTo != nil {
			if _, e := time.Parse("2006-01-02", *r.ValidTo); e != nil || *r.ValidTo <= r.ValidFrom {
				return invalid()
			}
		}
		if domain != "code" {
			var raw string
			if e := tx.QueryRowContext(ctx, `SELECT payload FROM evidence WHERE id=?`, r.Evidence).Scan(&raw); e != nil {
				return e
			}
			var ev graphEvidence
			json.Unmarshal([]byte(raw), &ev)
			if ev.Quote == "" {
				return graphInvalid("structured value needs checked quote")
			}
		}
		var overlap int
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entity_values WHERE entity=? AND property=? AND (multiple=0 OR ?=0) AND valid_from<COALESCE(?,'9999-12-31') AND COALESCE(valid_to,'9999-12-31')>?)`, r.Entity, r.Property, r.Multiple, r.ValidTo, r.ValidFrom).Scan(&overlap); e != nil {
			return e
		}
		if overlap != 0 {
			return graphInvalid("overlapping value")
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO entity_values(entity,property,valid_from,valid_to,multiple,payload) VALUES(?,?,?,?,?,?)`, r.Entity, r.Property, r.ValidFrom, r.ValidTo, r.Multiple, string(b))
		if e != nil {
			return e
		}
		id, e := res.LastInsertId()
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO value_evidence VALUES(?,?)`, id, r.Evidence)
		c.Values++
		return e
	case "finding":
		var r graphFinding
		if e := graphJSON(b, &r); e != nil {
			return graphInvalid(e.Error())
		}
		if !graphText(r.ID, 256) || !graphText(r.Rule, 128) || (r.Entity == "" && r.Edge == "") || len(r.Evidence) > 32 || (r.Severity != "info" && r.Severity != "warning" && r.Severity != "error") {
			return invalid()
		}
		nullable := func(s string) any {
			if s == "" {
				return nil
			}
			return s
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO findings VALUES(?,?,?,?)`, r.ID, nullable(r.Entity), nullable(r.Edge), string(b)); e != nil {
			return e
		}
		for _, id := range r.Evidence {
			if _, e := tx.ExecContext(ctx, `INSERT INTO finding_evidence VALUES(?,?)`, r.ID, id); e != nil {
				return e
			}
		}
		c.Findings++
		return nil
	}
	return invalid()
}

func (s *Store) graphBuildLock(ctx context.Context) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !s.graphImportMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	if e := ctx.Err(); e != nil {
		s.graphImportMu.Unlock()
		return e
	}
	return nil
}
