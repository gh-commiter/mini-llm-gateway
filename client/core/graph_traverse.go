package core

import (
	"context"
	"database/sql"
	"encoding/json"
)

const graphFanOut = 20
const graphStates = 500

// The recursive queue is bounded inside SQLite. Hex keys keep path delimiters unambiguous.
func graphTraverse(ctx context.Context, db *sql.DB, out *GraphResult, kind, key string, depth int) error {
	var exists int
	if e := db.QueryRowContext(ctx, `SELECT 1 FROM entities WHERE key=?`, key).Scan(&exists); e != nil {
		return notFound(e)
	}
	from, to := "source", "target"
	if kind == "impact" {
		from, to = "target", "source"
	}
	// These identifiers come only from the fixed directions above.
	eligible := `e.external_project='' AND e.kind IN ('calls','imports','depends_on','implements','references','contains','refers_to') AND e.` + from + `=w.node AND instr(w.path,'/'||hex(e.` + to + `)||'/')=0`
	q := `WITH RECURSIVE walk(node,depth,path,edge) AS (
 SELECT ?,0,'/'||hex(?)||'/',NULL
 UNION ALL
 SELECT e.` + to + `,w.depth+1,w.path||hex(e.` + to + `)||'/',e.id FROM walk w JOIN edges e ON ` + eligible + `
 WHERE w.depth<? AND e.id IN (SELECT e.id FROM edges e WHERE ` + eligible + ` ORDER BY e.id LIMIT ?)
 ORDER BY 2,4,3
 LIMIT ?
 ) SELECT w.depth,w.edge,
 (SELECT count(*) FROM (SELECT 1 FROM edges e WHERE ` + eligible + ` LIMIT ?)),
 COALESCE((SELECT payload FROM edges WHERE id=w.edge),''),
 COALESCE((SELECT json_group_array(json(payload)) FROM
 (SELECT ev.payload FROM edge_evidence ee JOIN evidence ev ON ev.id=ee.evidence WHERE ee.edge=w.edge ORDER BY ev.id LIMIT 32)),'[]')
 FROM walk w`
	rows, e := db.QueryContext(ctx, q, key, key, depth, graphFanOut, graphStates+2, graphFanOut+1)
	if e != nil {
		return e
	}
	defer rows.Close()
	out.Depth, out.FanOut, out.States = depth, graphFanOut, graphStates
	budget, states := 0, 0
	for rows.Next() {
		var payload, evidence string
		var d, degree int
		var edge sql.NullString
		if e = rows.Scan(&d, &edge, &degree, &payload, &evidence); e != nil {
			return e
		}
		if edge.Valid {
			states++
		}
		if states > graphStates {
			out.LeftOut++
			out.LeftOutAtLeast = true
			break
		}
		if d == depth {
			out.LeftOut += degree
		} else if degree > graphFanOut {
			out.LeftOut += degree - graphFanOut
		}
		if !edge.Valid {
			continue
		}
		raw, e := json.Marshal(struct {
			Edge     json.RawMessage `json:"edge"`
			Evidence json.RawMessage `json:"evidence"`
			Depth    int             `json:"depth"`
		}{json.RawMessage(payload), json.RawMessage(evidence), d})
		if e != nil {
			return e
		}
		if len(out.Rows) >= graphResultRows || budget+len(raw) > graphResultBytes {
			out.LeftOut++
			continue
		}
		out.Rows = append(out.Rows, raw)
		budget += len(raw)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	out.Truncated = out.LeftOut > 0
	// Pruned branches may contain descendants; never claim an exhaustive count.
	if out.Truncated {
		out.LeftOutAtLeast = true
	}
	return nil
}
