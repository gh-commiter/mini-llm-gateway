package coreapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"minigw/core"
)

// MachineScheme claims even malformed or combined credentials before any fallback.
func machineHeaders(h http.Header, name string) (values []string) {
	for key, list := range h {
		if strings.EqualFold(key, name) {
			values = append(values, list...)
		}
	}
	return
}

func MachineScheme(h http.Header) bool {
	for _, value := range machineHeaders(h, "Authorization") {
		if strings.Contains(strings.ToLower(value), "minigwmachine") {
			return true
		}
	}
	return false
}

func MachineCredential(h http.Header) (string, bool) {
	values := machineHeaders(h, "Authorization")
	credential := ""
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			fields := strings.Fields(part)
			if len(fields) == 2 && strings.EqualFold(fields[0], "MinigwMachine") {
				credential = fields[1]
				break
			}
		}
		if credential != "" {
			break
		}
	}
	if len(values) != 1 {
		return credential, false
	}
	parts := strings.Fields(values[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "MinigwMachine") {
		return credential, false
	}
	credential = parts[1]
	if len(machineHeaders(h, "X-Api-Key")) != 0 || len(machineHeaders(h, "Cookie")) != 0 || strings.ContainsAny(credential, ",\r\n") {
		return credential, false
	}
	return credential, true
}

func (a *API) MachineTransport(c Context) bool {
	reason := ""
	switch {
	case c.Run != nil:
		reason = "run"
	case c.AgentPeer:
		reason = "agent"
	case !c.Encrypted:
		reason = "plaintext"
	}
	if reason == "" {
		return true
	}
	if st := a.store(); st != nil {
		st.RefuseMachine(reason)
	}
	return false
}
func (a *API) machine(ctx context.Context, c Context, r Request) Response {
	if !a.MachineTransport(c) {
		return noAccess()
	}
	st := a.store()
	if st == nil {
		return unavailable()
	}
	credential, clean := MachineCredential(r.Header)
	// An adapter vouches for transport only; the secret is always checked by core.
	admitted := clean && c.Encrypted && !c.AgentPeer && c.Run == nil
	seg := strings.Split(r.Path, "/")
	var project int64
	target := "invalid"
	operation, upload := "", ""
	index := 0
	if len(seg) >= 7 && seg[0] == "" && seg[1] == "minigw" && seg[2] == "v1" && seg[3] == "projects" && seg[5] == "graph" && seg[6] == "imports" && !strings.ContainsAny(r.Path, "%\\") && r.RawQuery == "" {
		if len(seg[4]) > 0 && len(seg[4]) <= 64 {
			target = seg[4]
		}
		if len(seg[4]) == 0 || len(seg[4]) > 64 {
			admitted = false
		}
		switch {
		case len(seg) == 7 && r.Method == "POST":
			operation = "begin"
		case len(seg) == 9 && seg[8] == "commit" && r.Method == "POST":
			operation = "commit"
			upload = seg[7]
		case len(seg) == 10 && seg[8] == "chunks" && r.Method == "PUT":
			operation = "chunk"
			upload = seg[7]
			var e error
			index, e = strconv.Atoi(seg[9])
			if e != nil || index < 0 || strconv.Itoa(index) != seg[9] {
				admitted = false
			}
		}
	}
	admitted = admitted && operation != ""
	refuse := func() Response {
		if e := st.AuditMachine(ctx, credential, operation, target, false); e != nil {
			return unavailable()
		}
		return noAccess()
	}
	if !admitted {
		return refuse()
	}
	var projectErr error
	project, projectErr = st.MachineProjectID(ctx, credential, seg[4])
	if projectErr != nil {
		st.RefuseMachine("credential")
		return noAccess()
	}
	fail := func(e error) Response {
		r := a.errResponse(e)
		if e := st.AuditMachineStatus(ctx, credential, operation, target, r.Status); e != nil {
			return unavailable()
		}
		return r
	}
	if r.BodyTooLarge || len(r.Body) > MaxBody {
		return fail(core.ErrTooLarge)
	}
	if r.BodyUnreadable {
		return fail(core.ErrTooLarge)
	}
	var label, inputHash string
	var size int64
	var data []byte
	switch operation {
	case "begin":
		var b struct {
			Revision string `json:"revision"`
			Size     int64  `json:"size"`
			SHA256   string `json:"sha256"`
		}
		if decodeStrict(r.Body, &b) != nil {
			return fail(core.ErrInvalid{What: "graph import"})
		}
		label, size, inputHash = b.Revision, b.Size, b.SHA256
	case "chunk":
		var b struct {
			Data []byte `json:"data"`
		}
		if decodeStrict(r.Body, &b) != nil {
			return fail(core.ErrInvalid{What: "chunk"})
		}
		data = b.Data
	case "commit":
		if len(r.Body) != 0 {
			return fail(core.ErrInvalid{What: "commit body"})
		}
	}
	result, pending, e := st.MachineGraph(ctx, credential, project, operation, upload, label, size, index, data, inputHash)
	if e != nil {
		return a.errResponse(e)
	}
	if pending {
		return resp(202, map[string]string{"status": "building"})
	}
	return resp(200, result)
}

func (a *API) adminMachineToken(ctx context.Context, st *core.Store, r Request, seg []string) Response {
	project, ok := posID(seg[1])
	if !ok || strings.ContainsAny(r.Path, "%\\") || r.RawQuery != "" || len(r.Body) != 0 || r.BodyTooLarge || r.BodyUnreadable {
		return a.errResponse(core.ErrInvalid{What: "machine token request"})
	}
	var result any
	var e error
	switch {
	case len(seg) == 3 && r.Method == "POST":
		var token core.MachineToken
		var secret string
		token, secret, e = st.IssueMachineToken(ctx, project)
		result = map[string]any{"token": token, "credential": secret}
	case len(seg) == 4 && seg[3] == "reset" && r.Method == "POST":
		e = st.ResetMachineTokens(ctx, project)
		result = map[string]any{"ok": true, "message": "All machine tokens for every project revoked; issue new tokens"}
	case len(seg) == 3 && r.Method == "GET":
		result, e = st.ListMachineTokens(ctx, project)
	case len(seg) == 4 && r.Method == "DELETE":
		e = st.RevokeMachineToken(ctx, project, seg[3])
		result = map[string]bool{"ok": true}
	default:
		return noAccess()
	}
	if e != nil {
		return a.errResponse(e)
	}
	response := resp(200, result)
	response.Header.Set("Cache-Control", "no-store")
	return response
}
