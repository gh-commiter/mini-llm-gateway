package coreapi

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"minigw/core"
)

func (a *API) memberGraph(ctx context.Context, st *core.Store, p core.Principal, r Request, seg []string) Response {
	if strings.ContainsAny(r.Path, "%\\") {
		return a.errResponse(core.ErrInvalid{What: "graph path"})
	}
	if len(seg) != 3 || r.Method != "GET" {
		return a.errResponse(core.ErrNotFound)
	}
	project, ok := posID(seg[0])
	if !ok {
		return noAccess()
	}
	q, e := url.ParseQuery(r.RawQuery)
	if e != nil {
		return a.errResponse(core.ErrInvalid{What: "query"})
	}
	field := "text"
	traversal := seg[2] == "impact" || seg[2] == "trace"
	if seg[2] == "entity" || traversal {
		field = "key"
	}
	for k, v := range q {
		if (k != field && k != "revision" && !(traversal && k == "depth")) || len(v) != 1 {
			return a.errResponse(core.ErrInvalid{What: "query"})
		}
	}
	depth := 0
	if v, ok := q["depth"]; ok {
		depth, e = strconv.Atoi(v[0])
		if e != nil || depth < 1 || depth > 6 {
			return a.errResponse(core.ErrInvalid{What: "depth"})
		}
	}
	result, e := st.GraphQueryDepth(ctx, p, project, seg[2], q.Get(field), q.Get("revision"), depth)
	if errors.Is(e, context.DeadlineExceeded) {
		return jsonErr(504, "query_timeout", "Graph query deadline exceeded")
	}
	if e != nil {
		return a.errResponse(e)
	}
	return resp(200, result)
}

// Owner imports use bounded chunks so both gateways keep the existing body and helper frame limits.
func (a *API) adminGraph(ctx context.Context, st *core.Store, r Request, seg []string) Response {
	project, ok := posID(seg[1])
	if !ok || strings.ContainsAny(r.Path, "%\\") || r.RawQuery != "" {
		return a.errResponse(core.ErrInvalid{What: "graph path"})
	}
	if r.BodyTooLarge || len(r.Body) > MaxBody {
		return a.errResponse(core.ErrTooLarge)
	}
	if r.BodyUnreadable {
		return a.errResponse(core.ErrInvalid{What: "body"})
	}
	var result any
	var e error
	switch {
	case len(seg) == 3 && r.Method == "GET":
		result, e = st.ListGraphs(ctx, project)
	case len(seg) == 4 && seg[3] == "imports" && r.Method == "POST":
		var b struct {
			Revision string `json:"revision"`
			Size     int64  `json:"size"`
		}
		if decodeStrict(r.Body, &b) != nil {
			return a.errResponse(core.ErrInvalid{What: "graph import"})
		}
		var id string
		id, e = st.BeginGraphUpload(ctx, project, b.Revision, b.Size)
		result = map[string]string{"id": id}
	case len(seg) == 5 && seg[3] == "imports" && r.Method == "DELETE":
		e = st.AbortGraphUpload(project, seg[4])
		result = map[string]bool{"ok": true}
	case len(seg) == 6 && seg[3] == "imports" && seg[5] == "commit" && r.Method == "POST":
		e = st.StartGraphCommit(project, seg[4])
		if e == nil {
			return resp(202, map[string]string{"id": seg[4], "status": "building"})
		}
	case len(seg) == 5 && seg[3] == "imports" && r.Method == "GET":
		var ready bool
		result, ready, e = st.GraphCommitResult(project, seg[4])
		if e == nil && !ready {
			return resp(202, map[string]string{"id": seg[4], "status": "building"})
		}
	case len(seg) == 7 && seg[3] == "imports" && seg[5] == "chunks" && r.Method == "PUT":
		index, err := strconv.Atoi(seg[6])
		if err != nil || index < 0 {
			return a.errResponse(core.ErrInvalid{What: "chunk index"})
		}
		var b struct {
			Data []byte `json:"data"`
		}
		if decodeStrict(r.Body, &b) != nil {
			return a.errResponse(core.ErrInvalid{What: "chunk"})
		}
		e = st.GraphUploadChunk(ctx, project, seg[4], index, b.Data)
		result = map[string]bool{"ok": true}
	default:
		return a.errResponse(core.ErrNotFound)
	}
	if e != nil {
		return a.errResponse(e)
	}
	return resp(200, result)
}
