package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"
)

var graphArticleKey = regexp.MustCompile(`^[^:@.[:space:]]+:[0-9]+[a-z]?(\.[0-9]+){0,2}@[^@[:space:]]+$`)

const graphQueryTimeout = 2 * time.Second
const graphResultBytes = 1 << 20
const graphResultRows = 100

type GraphResult struct {
	Revision       GraphRevision     `json:"revision"`
	Rows           []json.RawMessage `json:"rows"`
	Truncated      bool              `json:"truncated"`
	Limit          int               `json:"limit"`
	DeadlineMS     int64             `json:"deadline_ms"`
	Depth          int               `json:"depth,omitempty"`
	FanOut         int               `json:"fan_out,omitempty"`
	States         int               `json:"states_limit,omitempty"`
	LeftOut        int               `json:"left_out,omitempty"`
	LeftOutAtLeast bool              `json:"left_out_at_least,omitempty"`
	Article        *GraphArticle     `json:"article,omitempty"`
}

// memberships is the materialized direct/team union. Grants and dependencies never enter this predicate.
func (s *Store) graphMember(ctx context.Context, p Principal, project int64) error {
	var n int
	e := s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM memberships m JOIN users u ON u.id=m.user_id AND u.active=1 JOIN device_bindings b ON b.user_id=u.id AND b.device_id=? WHERE m.project_id=? AND m.user_id=? AND m.project_id<?`, p.DeviceID, project, p.UserID, segmentBase).Scan(&n)
	if e != nil {
		return e
	}
	if n == 0 {
		return ErrNoProjectAccess
	}
	return nil
}

func (s *Store) ListGraphs(ctx context.Context, project int64) ([]GraphRevision, error) {
	return s.listGraphs(ctx, project, false)
}
func (s *Store) listGraphs(ctx context.Context, project int64, includePending bool) ([]GraphRevision, error) {
	q := `SELECT id,project_id,label,input_sha256,sha256,size,counts,current,created FROM graph_revisions WHERE project_id=?`
	if !includePending {
		q += ` AND pending_delete=0`
	}
	q += ` ORDER BY current DESC,rowid DESC`
	rows, e := s.rdb.QueryContext(ctx, q, project)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []GraphRevision{}
	for rows.Next() {
		var r GraphRevision
		var raw string
		if e = rows.Scan(&r.ID, &r.Project, &r.Label, &r.InputSHA256, &r.SHA256, &r.Size, &raw, &r.Current, &r.Created); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &r.Counts); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GraphQuery pins a single immutable revision and uses its own interruptible connection, without the core writer lock.
func (s *Store) GraphQuery(ctx context.Context, p Principal, project int64, kind, text, revision string) (GraphResult, error) {
	return s.GraphQueryDepth(ctx, p, project, kind, text, revision, 0)
}

func (s *Store) GraphQueryDepth(ctx context.Context, p Principal, project int64, kind, text, revision string, depth int) (out GraphResult, err error) {
	if err = s.graphMember(ctx, p, project); err != nil {
		return out, err
	}
	if err = s.rate(p.UserID, false); err != nil {
		return out, err
	}
	if kind != "search" && kind != "entity" && kind != "impact" && kind != "trace" {
		return out, graphInvalid("query")
	}
	if !graphText(text, 512) || revision != "" && !graphServerID.MatchString(revision) {
		return out, graphInvalid("query value")
	}
	if depth < 0 || depth > 6 || (depth != 0 && kind != "impact" && kind != "trace") {
		return out, graphInvalid("depth")
	}
	if depth == 0 {
		depth = 3
	}
	ctx, cancel := context.WithTimeout(ctx, graphQueryTimeout)
	defer cancel()
	if err = s.graphReadLock(ctx); err != nil {
		return out, err
	}
	defer s.graphMu.RUnlock()
	revisions, e := s.listGraphs(ctx, project, false)
	if e != nil {
		return out, e
	}
	found := false
	for _, r := range revisions {
		if revision == "" && r.Current || revision != "" && r.ID == revision {
			out.Revision = r
			found = true
			break
		}
	}
	if !found {
		return out, ErrNotFound
	}
	path := graphPath(s.dir, out.Revision.ID)
	if e := s.verifyGraph(ctx, out.Revision); e != nil {
		return out, e
	}
	db, e := sql.Open("sqlite", dsn(path, "mode=ro&immutable=1&_defensive=1&_pragma=query_only(1)&_pragma=trusted_schema(0)"))
	if e != nil {
		return out, e
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	out.Rows = []json.RawMessage{}
	out.Limit = graphResultRows
	out.DeadlineMS = graphQueryTimeout.Milliseconds()
	budget := 0
	collect := func(q string, args ...any) error {
		rows, e := db.QueryContext(ctx, q, args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if e = rows.Scan(&raw); e != nil {
				return e
			}
			if len(out.Rows) >= graphResultRows || budget+len(raw) > graphResultBytes {
				out.Truncated = true
				break
			}
			out.Rows = append(out.Rows, json.RawMessage(raw))
			budget += len(raw)
		}
		return rows.Err()
	}
	if kind == "search" {
		// instr treats punctuation and FTS-looking input literally; all SQL is fixed and parameterized.
		err = collect(`SELECT payload FROM entities WHERE instr(lower(key),lower(?))>0 OR instr(lower(label),lower(?))>0 ORDER BY key LIMIT 101`, text, text)
	} else if kind == "impact" || kind == "trace" {
		err = graphTraverse(ctx, db, &out, kind, text, depth)
	} else {
		err = collect(`SELECT payload FROM entities WHERE key=?`, text)
		if err == nil && len(out.Rows) == 0 {
			return GraphResult{}, ErrNotFound
		}
		for _, q := range []string{
			`SELECT payload FROM entity_values WHERE entity=? ORDER BY property,valid_from,id LIMIT 101`,
			`SELECT payload FROM edges WHERE source=? OR (target=? AND external_project='') ORDER BY id LIMIT 101`,
			`SELECT DISTINCT e.payload FROM evidence e WHERE e.id IN(SELECT evidence FROM edge_evidence ee JOIN edges r ON r.id=ee.edge WHERE r.source=? OR (r.target=? AND r.external_project='') UNION SELECT evidence FROM value_evidence ve JOIN entity_values v ON v.id=ve.value WHERE v.entity=?) ORDER BY e.id LIMIT 101`,
		} {
			if err != nil || out.Truncated {
				break
			}
			n := strings.Count(q, "?")
			args := make([]any, n)
			for i := range args {
				args[i] = text
			}
			err = collect(q, args...)
		}
	}
	if ctx.Err() != nil {
		return GraphResult{}, ctx.Err()
	}
	if err != nil {
		return GraphResult{}, err
	}
	if kind == "entity" && len(out.Rows) > 0 {
		var entity struct {
			Kind string `json:"kind"`
			Key  string `json:"key"`
		}
		if e := json.Unmarshal(out.Rows[0], &entity); e != nil {
			return GraphResult{}, e
		}
		if entity.Kind == "article" {
			article, e := s.resolveGraphArticle(ctx, p, entity.Key)
			if e != nil {
				return GraphResult{}, e
			}
			out.Article = &article
		}
	}
	// A removal or device rebind while SQLite worked must invalidate the buffered answer.
	if err = s.graphMember(ctx, p, project); err != nil {
		return GraphResult{}, err
	}
	return out, nil
}

var graphServerID = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Pending rows survive a sharing violation and are retried on Open and each publication.
func (s *Store) pruneGraphs(ctx context.Context) {
	rows, e := s.rdb.QueryContext(ctx, `SELECT id FROM graph_revisions WHERE pending_delete=1 AND current=0`)
	if e != nil {
		return
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && graphServerID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		path := graphPath(s.dir, id)
		tomb := path + ".delete"
		e = graphRename(path, tomb)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e = os.Remove(tomb); e != nil && !errors.Is(e, os.ErrNotExist) {
			continue
		}
		s.graphVerifyMu.Lock()
		delete(s.graphVerified, id)
		s.graphVerifyMu.Unlock()
		syncDir(s.dir)
		s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`DELETE FROM graph_revisions WHERE id=? AND current=0 AND pending_delete=1`, id)
			return e
		})
	}
}

func (s *Store) graphReadLock(ctx context.Context) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !s.graphMu.TryRLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	if e := ctx.Err(); e != nil {
		s.graphMu.RUnlock()
		return e
	}
	return nil
}
