package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func traversalFixture(n int, edges [][2]int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"type":"manifest","format":"minigw-graph/1","producer":"fixture","producer_version":"1","domain":"code","revision":"r1","source_revisions":{"repo":"abc123"},"counts":{"entities":%d,"sources":1,"evidence":1,"edges":%d,"values":0,"findings":0}}`+"\n", n, len(edges))
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"type":"entity","key":"node:%d","kind":"class","label":"Node"}`+"\n", i)
	}
	lines := strings.Split(graphFixtureSource(), "\n")
	b.WriteString(lines[0] + "\n" + lines[1] + "\n")
	for i, edge := range edges {
		fmt.Fprintf(&b, `{"type":"edge","id":"e%04d","source":"node:%d","target":"node:%d","kind":"calls","confidence":"1","method":"static","evidence":["ev"]}`+"\n", i, edge[0], edge[1])
	}
	return b.String()
}

func graphFixtureSource() string {
	return `{"type":"source","id":"src","kind":"repository","identity":"repo","version":"abc123","sha256":"0000000000000000000000000000000000000000000000000000000000000000"}` + "\n" + `{"type":"evidence","id":"ev","source":"src","path":"src/main.go","line_from":1,"line_to":2}`
}

func TestGraphTraversalProducerRelations(t *testing.T) {
	for _, relation := range []string{"calls", "imports", "depends_on", "implements", "references", "contains", "refers_to", "amends", "repeals", "Producer relation", strings.Repeat("r", 64), "povezuje_člen", "relation'quoted"} {
		t.Run(relation, func(t *testing.T) {
			s, p, member := graphWorld(t)
			var edges [][2]int
			for i := 1; i <= 27; i++ {
				if i%2 == 0 {
					edges = append(edges, [2]int{0, i})
				} else {
					edges = append(edges, [2]int{i, 0})
				}
			}
			data := traversalFixture(28, edges)
			data = strings.ReplaceAll(data, `"kind":"calls"`, `"kind":"`+relation+`"`)
			data = strings.ReplaceAll(data, `"node:0"`, `"ZZavar-1:545@NPB6"`)
			data = strings.Replace(data, `"key":"ZZavar-1:545@NPB6","kind":"class"`, `"key":"ZZavar-1:545@NPB6","kind":"article"`, 1)
			if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(data)); e != nil {
				t.Fatal(e)
			}
			entity, e := s.GraphQuery(ctx, member, p, "entity", "ZZavar-1:545@NPB6", "")
			// One entity, 27 immediate edges and their shared evidence.
			if e != nil || len(entity.Rows) != 29 {
				t.Fatal(entity, e)
			}
			for kind, want := range map[string]int{"impact": 14, "trace": 13} {
				r, e := s.GraphQuery(ctx, member, p, kind, "ZZavar-1:545@NPB6", "")
				if e != nil || len(r.Rows) != want || r.Truncated {
					t.Fatal(kind, r, e)
				}
			}
		})
	}
}

func TestGraphTraversalDirectionDepthCycleEvidence(t *testing.T) {
	s, p, member := graphWorld(t)
	edges := [][2]int{{0, 1}, {1, 2}, {2, 3}, {3, 4}, {2, 0}}
	if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(traversalFixture(5, edges))); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		kind, key         string
		depth, want, left int
	}{
		{"trace", "node:0", 0, 3, 1}, {"trace", "node:0", 1, 1, 1}, {"trace", "node:0", 6, 4, 0},
		{"impact", "node:4", 6, 4, 0}, {"impact", "node:4", 1, 1, 1},
	} {
		r, e := s.GraphQueryDepth(ctx, member, p, tc.kind, tc.key, "", tc.depth)
		if e != nil || len(r.Rows) != tc.want || r.LeftOut != tc.left || r.Truncated != (tc.left > 0) {
			t.Fatalf("%+v: %+v %v", tc, r, e)
		}
		for _, raw := range r.Rows {
			var row struct {
				Edge     struct{ ID string }
				Evidence []struct{ ID string }
			}
			if e = json.Unmarshal(raw, &row); e != nil || row.Edge.ID == "" || len(row.Evidence) != 1 || row.Evidence[0].ID != "ev" {
				t.Fatalf("evidence: %s %v", raw, e)
			}
		}
	}
	for _, d := range []int{-1, 7} {
		if _, e := s.GraphQueryDepth(ctx, member, p, "trace", "node:0", "", d); e == nil {
			t.Fatal("invalid depth", d)
		}
	}
	if _, e := s.GraphQuery(ctx, member, p, "trace", "missing", ""); !errors.Is(e, ErrNotFound) {
		t.Fatal(e)
	}
}

func TestGraphTraversalFanOutRowsStatesDeadline(t *testing.T) {
	s, p, member := graphWorld(t)
	var edges [][2]int
	for i := 1; i < 1100; i++ {
		parent := (i - 1) / 20
		edges = append(edges, [2]int{parent, i})
	}
	// Root exceeds fan-out by five; all deeper nodes still have enough branches to hit the queue bound.
	for i := 1095; i < 1100; i++ {
		edges = append(edges, [2]int{0, i})
	}
	revision, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(traversalFixture(1100, edges)))
	if e != nil {
		t.Fatal(e)
	}
	r, e := s.GraphQueryDepth(ctx, member, p, "trace", "node:0", "", 1)
	if e != nil || len(r.Rows) != 20 || r.LeftOut != 401 || !r.Truncated || !r.LeftOutAtLeast {
		t.Fatal(r, e)
	}
	r, e = s.GraphQueryDepth(ctx, member, p, "trace", "node:0", "", 6)
	if e != nil || len(r.Rows) != 100 || !r.Truncated || r.LeftOut < 401 || !r.LeftOutAtLeast {
		t.Fatal(r, e)
	}
	// Cancellation must interrupt recursive SQLite work, not just check after materializing it.
	db, e := sql.Open("sqlite", dsn(graphPath(s.dir, revision.ID), "mode=ro&immutable=1&_defensive=1&_pragma=query_only(1)&_pragma=trusted_schema(0)"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if e = db.PingContext(ctx); e != nil {
		t.Fatal(e)
	}
	shortQuery, stop := context.WithTimeout(ctx, time.Millisecond)
	start := time.Now()
	e = graphTraverse(shortQuery, db, &GraphResult{}, "trace", "node:0", 6)
	if e == nil || shortQuery.Err() == nil || time.Since(start) > time.Second {
		t.Fatalf("SQLite traversal cancellation: %v", e)
	}
	stop()
	deadline, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Millisecond))
	defer cancel()
	if _, e = s.GraphQueryDepth(deadline, member, p, "trace", "node:0", "", 6); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	s.graphMu.Lock()
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	_, e = s.GraphQueryDepth(short, member, p, "impact", "node:1", "", 6)
	cancel()
	s.graphMu.Unlock()
	if !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
}

func TestGraphTraversalConvergentFanOutBound(t *testing.T) {
	s, p, member := graphWorld(t)
	var edges [][2]int
	for i := 1; i <= 20; i++ {
		edges = append(edges, [2]int{0, i}, [2]int{i, 21})
	}
	for i := 22; i < 2022; i++ {
		edges = append(edges, [2]int{21, i})
	}
	_, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(traversalFixture(2022, edges)))
	if e != nil {
		t.Fatal(e)
	}
	for _, depth := range []int{2, 3} {
		r, e := s.GraphQueryDepth(ctx, member, p, "trace", "node:0", "", depth)
		// Twenty paths reach the dense node. Detect at most 21 neighbours per path,
		// including when no further expansion is allowed at maximum depth.
		want := 20 * 21
		if depth == 3 {
			want = 20 + 340 // fan-out pruning plus the 100-row response bound
		}
		if e != nil || !r.Truncated || !r.LeftOutAtLeast || r.LeftOut != want {
			t.Fatalf("depth %d: %+v %v", depth, r, e)
		}
	}
}
