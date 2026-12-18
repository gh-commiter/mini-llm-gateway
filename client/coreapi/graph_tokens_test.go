package coreapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestGraphMachineNoFallback(t *testing.T) {
	f := newFixture(t)
	p := f.pid["fakture"]
	_, credential, e := f.st.IssueMachineToken(bg, p)
	if e != nil {
		t.Fatal(e)
	}
	base := fmt.Sprintf("/minigw/v1/projects/%d/graph/imports", p)
	h := sha256.Sum256([]byte("x"))
	body, _ := json.Marshal(map[string]any{"revision": "r1", "size": 1, "sha256": hex.EncodeToString(h[:])})
	for _, headers := range []http.Header{
		{"Authorization": {"MinigwMachine " + credential}, "X-Api-Key": {"member"}},
		{"Authorization": {"Bearer member", "MinigwMachine " + credential}},
		{"Authorization": {"MinigwMachine " + credential, "MinigwMachine " + credential}},
		{"Authorization": {"MinigwMachine"}},
		{"Authorization": {"MinigwMachine " + credential + ",Bearer member"}},
		{"Authorization": {"MinigwMachine " + credential}, "Cookie": {"session=owner"}},
	} {
		if !MachineScheme(headers) {
			t.Fatal("scheme escaped")
		}
		r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, Request{Method: "POST", Path: base, Header: headers, Body: body})
		if r.Status != 403 || string(r.Body) != string(NoProjectAccess().Body) {
			t.Fatal(r.Status, string(r.Body))
		}
	}
	for _, cx := range []Context{
		{Kind: KindMachine}, {Kind: KindMachine, Encrypted: true, AgentPeer: true}, {Kind: KindMachine, Encrypted: true, Approved: true, DeviceID: "owner", AgentPeer: true},
	} {
		r := f.api.Handle(bg, cx, Request{Method: "POST", Path: base, Header: http.Header{"Authorization": {"MinigwMachine " + credential}}, Body: body})
		if r.Status != 403 {
			t.Fatal(r.Status, string(r.Body))
		}
	}
}

func TestGraphMachineScope(t *testing.T) {
	f := newFixture(t)
	p := f.pid["fakture"]
	_, credential, e := f.st.IssueMachineToken(bg, p)
	if e != nil {
		t.Fatal(e)
	}
	for _, path := range []string{
		"/minigw/v1/projects", fmt.Sprintf("/minigw/v1/projects/%d/graph/search", p), fmt.Sprintf("/minigw/v1/projects/%d/notes", p),
		"/v1/models", "/minigw/admin/v1/projects/1/machine-token", "/minigw/settings", "/internal/admit", "/minigw/run", "/minigw/v1/projects/1/graph/page",
		"/minigw/v1/projects/1/graph/imports/u", "/minigw/v1/projects/1/graph/imports/u/commit%2f", "/minigw/v1/projects/1/graph/imports/u/commit/",
	} {
		r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, Request{Method: "GET", Path: path, Header: http.Header{"Authorization": {"MinigwMachine " + credential}}})
		if r.Status != 403 || string(r.Body) != string(NoProjectAccess().Body) {
			t.Fatal(path, r.Status, string(r.Body))
		}
	}
	var n int
	if e = f.st.DB().QueryRow(`SELECT sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor=? AND action='machine.request'`, "machine-token:"+credential[:32]).Scan(&n); e != nil || n != 12 {
		t.Fatal(n, e)
	}
}

func TestGraphTokenAdmin(t *testing.T) {
	f := newFixture(t)
	path := fmt.Sprintf("/projects/%d/machine-token", f.pid["fakture"])
	for _, kind := range []Kind{KindMember, KindRun, KindMachine} {
		for _, method := range []string{"POST", "GET", "DELETE"} {
			r := f.api.Handle(bg, Context{Kind: kind, DeviceID: "dev-fani", Approved: true}, Request{Method: method, Path: path})
			if r.Status == 200 {
				t.Fatal("non-owner token access", kind, method)
			}
		}
	}
	r := f.api.Handle(bg, Context{Kind: KindAdmin}, Request{Method: "POST", Path: path})
	if r.Status != 200 || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatal(r.Status, string(r.Body))
	}
	var issued struct{ Credential string }
	if json.Unmarshal(r.Body, &issued) != nil || len(issued.Credential) != 97 {
		t.Fatal("missing one-time credential")
	}
	r = f.api.Handle(bg, Context{Kind: KindAdmin}, Request{Method: "GET", Path: path})
	var list []map[string]any
	if json.Unmarshal(r.Body, &list) != nil || len(list) != 1 || list[0]["credential"] != nil || list[0]["secret_hash"] != nil {
		t.Fatal("list secret")
	}
	r = f.api.Handle(bg, Context{Kind: KindAdmin}, Request{Method: "DELETE", Path: path + "/" + issued.Credential[:32]})
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
}
