package coreapi

import (
	"encoding/json"
	"net/url"

	"minigw/core"
)

const pageGraphNodes = 40
const pageGraphEdges = 60

type pageGraphNode struct {
	Key, Label, Href string
	Y                int
}
type pageGraphEdge struct{ Y1, Y2 int }

// Imported records remain text. Only this template's fixed SVG elements are rendered.
func fillPageGraph(d *kbPageData, r core.GraphResult) {
	d.LeftOut = r.LeftOut
	if r.Truncated && d.LeftOut == 0 {
		d.LeftOut = 1
	}
	nodes := map[string]int{}
	omitted := map[string]bool{}
	add := func(key, label string) int {
		if i, ok := nodes[key]; ok {
			return i
		}
		if len(d.Nodes) == pageGraphNodes {
			if !omitted[key] {
				d.LeftOut++
				omitted[key] = true
			}
			return -1
		}
		if label == "" {
			label = key
		}
		i := len(d.Nodes)
		nodes[key] = i
		d.Nodes = append(d.Nodes, pageGraphNode{key, kbClean(label), "entity?key=" + url.QueryEscape(key) + "&revision=" + url.QueryEscape(r.Revision.ID), 28 + i*28})
		return i
	}
	for _, raw := range r.Rows {
		var row struct {
			Type, Key, Label, Source, Target string
			Edge                             *struct {
				Source, Target  string
				ExternalProject string `json:"external_project"`
			}
		}
		// external_project is deliberately checked separately from local target keys.
		var external struct {
			Project string `json:"external_project"`
		}
		if json.Unmarshal(raw, &row) != nil {
			d.LeftOut++
			continue
		}
		_ = json.Unmarshal(raw, &external)
		if row.Type == "entity" {
			add(row.Key, row.Label)
		}
		source, target, foreign := row.Source, row.Target, external.Project
		if row.Edge != nil {
			source, target, foreign = row.Edge.Source, row.Edge.Target, row.Edge.ExternalProject
		}
		if source != "" && target != "" && foreign == "" {
			if len(d.Edges) == pageGraphEdges {
				d.LeftOut++
				continue
			}
			a, b := add(source, ""), add(target, "")
			if a >= 0 && b >= 0 {
				d.Edges = append(d.Edges, pageGraphEdge{d.Nodes[a].Y, d.Nodes[b].Y})
			} else {
				d.LeftOut++
			}
		}
		d.GraphRows = append(d.GraphRows, core.ReviewText(string(raw)))
	}
	if d.GraphKind != "search" && d.GraphValue != "" { // an entity with no traversable edges still shows itself
		add(d.GraphValue, "")
	}
}
