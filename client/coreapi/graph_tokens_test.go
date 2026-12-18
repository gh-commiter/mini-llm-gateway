package coreapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"minigw/core"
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
	b, e := os.ReadFile("testdata/machine-scope.json")
	if e != nil {
		t.Fatal(e)
	}
	var paths []string
	if e = json.Unmarshal(b, &paths); e != nil || len(paths) == 0 {
		t.Fatal("machine scope fixture", e)
	}
	for _, path := range paths {
		path = strings.ReplaceAll(path, "{project}", fmt.Sprint(p))
		r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, Request{Method: "GET", Path: path, Header: http.Header{"Authorization": {"MinigwMachine " + credential}}})
		if r.Status != 403 || string(r.Body) != string(NoProjectAccess().Body) {
			t.Fatal(path, r.Status, string(r.Body))
		}
	}
	var n int
	if e = f.st.DB().QueryRow(`SELECT sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor=? AND action='machine.request'`, "machine-token:"+credential[:32]).Scan(&n); e != nil || n != len(paths) {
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

func TestMachineTransportFloodAndSlugAudit(t *testing.T) {
	f := newFixture(t)
	_, credential, e := f.st.IssueMachineToken(bg, f.pid["fakture"])
	if e != nil {
		t.Fatal(e)
	}
	auditConn, e := f.st.DB().Conn(bg)
	if e != nil {
		t.Fatal(e)
	}
	defer auditConn.Close()
	before := int64(0)
	if e = auditConn.QueryRowContext(bg, "PRAGMA data_version").Scan(&before); e != nil {
		t.Fatal(e)
	}
	for _, cx := range []Context{{Kind: KindMachine}, {Kind: KindMachine, Encrypted: true, AgentPeer: true}, {Kind: KindMachine, Encrypted: true, Run: &core.RunCap{}}} {
		for i := 0; i < 1000; i++ {
			r := f.api.Handle(bg, cx, Request{Method: "POST", Path: "/minigw/v1/projects/fakture/graph/imports", Header: http.Header{"Authorization": {"MinigwMachine " + credential}}})
			if r.Status != 403 {
				t.Fatal(r.Status)
			}
		}
	}
	var after int64
	if e = auditConn.QueryRowContext(bg, "PRAGMA data_version").Scan(&after); e != nil || after != before {
		t.Fatal("flood wrote to database", before, after, e)
	}
	f.st.FlushMachineRefusals()
	if e = auditConn.QueryRowContext(bg, "PRAGMA data_version").Scan(&after); e != nil || after == before {
		t.Fatal("flush did not write", before, after, e)
	}
	var rows, attempts int
	if e = f.st.DB().QueryRow("SELECT count(*),sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE json_extract(detail,'$.reason') IS NOT NULL").Scan(&rows, &attempts); e != nil || rows != 3 || attempts != 3000 {
		t.Fatal(rows, attempts, e)
	}
	path := "/minigw/v1/projects/fakture/graph/imports"
	body := []byte(`{"revision":"r1","size":1,"sha256":"0000000000000000000000000000000000000000000000000000000000000000"}`)
	q := Request{Method: "POST", Path: path, Header: http.Header{"Authorization": {"MinigwMachine " + credential}}, Body: body}
	if r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, q); r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	if e = f.st.DB().QueryRow("SELECT count(*) FROM audit_events WHERE actor=? AND json_extract(detail,'$.admitted')=0", "machine-token:"+credential[:32]).Scan(&rows); e != nil || rows != 0 {
		t.Fatal("false refusal", rows, e)
	}
	q.Header.Set("Authorization", "MinigwMachine "+credential[:32]+".wrong")
	if r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, q); r.Status != 403 {
		t.Fatal(r.Status)
	}
	var target string
	if e = f.st.DB().QueryRow("SELECT subject FROM audit_events WHERE actor=? AND json_extract(detail,'$.admitted')=0", "machine-token:"+credential[:32]).Scan(&target); e != nil || target != "fakture" {
		t.Fatal(target, e)
	}
}
func TestMachineResetOwnerOnly(t *testing.T) {
	f := newFixture(t)
	path := fmt.Sprintf("/projects/%d/machine-token/reset", f.pid["fakture"])
	for _, cx := range []Context{{Kind: KindMember, DeviceID: "dev-fani", Approved: true}, {Kind: KindRun}, {Kind: KindMachine, Encrypted: true}} {
		if r := f.api.Handle(bg, cx, Request{Method: "POST", Path: path}); r.Status == 200 {
			t.Fatal("non-owner reset")
		}
	}
	if r := f.api.Handle(bg, Context{Kind: KindAdmin}, Request{Method: "POST", Path: path}); r.Status != 200 || !strings.Contains(string(r.Body), "every project") {
		t.Fatal(r.Status, string(r.Body))
	}
}
