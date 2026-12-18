package coreapi

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	f.st.FlushMachineRefusals()
	if e = f.st.DB().QueryRow("SELECT sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor='machine-token:invalid' AND subject='credential'").Scan(&attempts); e != nil || attempts != 1 {
		t.Fatal(attempts, e)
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

func TestMachineBodyFailuresAudited(t *testing.T) {
	for _, tc := range []struct {
		name, method, suffix, body string
		large, unreadable          bool
		status                     int
	}{
		{"oversized", "POST", "", "", true, false, 413},
		{"oversized bytes", "POST", "", strings.Repeat("x", MaxBody+1), false, false, 413},
		{"unreadable", "POST", "", "", false, true, 400},
		{"begin decode", "POST", "", "{", false, false, 400},
		{"begin unknown field", "POST", "", `{"extra":1}`, false, false, 400},
		{"chunk decode", "PUT", "/unused/chunks/0", "{", false, false, 400},
		{"commit body", "POST", "/unused/commit", "{}", false, false, 400},
		{"invalid scope", "POST", "", `{"revision":"r1","size":0,"sha256":"bad"}`, false, false, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			_, credential, e := f.st.IssueMachineToken(bg, f.pid["fakture"])
			if e != nil {
				t.Fatal(e)
			}
			q := Request{Method: tc.method, Path: "/minigw/v1/projects/fakture/graph/imports" + tc.suffix,
				Header: http.Header{"Authorization": {"MinigwMachine " + credential}}, Body: []byte(tc.body), BodyTooLarge: tc.large, BodyUnreadable: tc.unreadable}
			r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, q)
			if r.Status != tc.status {
				t.Fatal(r.Status, string(r.Body))
			}
			var rows, attempts, status int
			e = f.st.DB().QueryRow(`SELECT count(*),sum(json_extract(detail,'$.attempts')),max(json_extract(detail,'$.status')) FROM audit_events WHERE actor=? AND json_extract(detail,'$.admitted')=0`, "machine-token:"+credential[:32]).Scan(&rows, &attempts, &status)
			if e != nil || rows != 1 || attempts != 1 || status != r.Status {
				t.Fatal(rows, attempts, status, e)
			}
		})
	}
}

func TestMachineProjectCheckRefusalsAttributed(t *testing.T) {
	for _, reason := range []string{"project", "revoked", "expired"} {
		t.Run(reason, func(t *testing.T) {
			dir := t.TempDir()
			f := newFixtureIn(t, dir)
			p := f.pid["fakture"]
			token, credential, e := f.st.IssueMachineToken(bg, p)
			if e != nil {
				t.Fatal(e)
			}
			target := "fakture"
			switch reason {
			case "project":
				target = "missing-project"
			case "revoked":
				if e := f.st.RevokeMachineToken(bg, p, token.ID); e != nil {
					t.Fatal(e)
				}
			case "expired":
				db, e := sql.Open("sqlite", filepath.Join(dir, "core.db")) // DB() is read-only
				if e != nil {
					t.Fatal(e)
				}
				_, e = db.Exec(`UPDATE graph_machine_tokens SET expires=0 WHERE id=?`, token.ID)
				db.Close()
				if e != nil {
					t.Fatal(e)
				}
			}
			q := Request{Method: "POST", Path: "/minigw/v1/projects/" + target + "/graph/imports", Header: http.Header{"Authorization": {"MinigwMachine " + credential}}}
			if r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, q); r.Status != 403 {
				t.Fatal(r.Status, string(r.Body))
			}
			f.st.FlushMachineRefusals()
			var attempts, anonymous int
			if e := f.st.DB().QueryRow(`SELECT coalesce(sum(json_extract(detail,'$.attempts')),0) FROM audit_events WHERE actor=? AND json_extract(detail,'$.reason')=?`, "machine-token:"+token.ID, reason).Scan(&attempts); e != nil || attempts != 1 {
				t.Fatal(attempts, e)
			}
			if e := f.st.DB().QueryRow(`SELECT count(*) FROM audit_events WHERE actor='machine-token:invalid'`).Scan(&anonymous); e != nil || anonymous != 0 {
				t.Fatal(anonymous, e)
			}
		})
	}
}

func TestMachineNoiseCredentialFlood(t *testing.T) {
	f := newFixture(t)
	_, credential, e := f.st.IssueMachineToken(bg, f.pid["fakture"])
	if e != nil {
		t.Fatal(e)
	}
	conn, e := f.st.DB().Conn(bg)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	var before, after int64
	if e = conn.QueryRowContext(bg, "PRAGMA data_version").Scan(&before); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 1000; i++ {
		secret := fmt.Sprintf("%032x.%064x", i, i)
		if i%2 == 0 {
			secret = credential[:32] + ".wrong"
		}
		q := Request{Method: "POST", Path: "/minigw/v1/projects/fakture/graph/imports", Header: http.Header{"Authorization": {"MinigwMachine " + secret}}}
		if i%3 == 0 {
			q.Header.Set("Cookie", "session=owner")
		}
		if r := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, q); r.Status != 403 {
			t.Fatal(r.Status)
		}
	}
	if e = conn.QueryRowContext(bg, "PRAGMA data_version").Scan(&after); e != nil || before != after {
		t.Fatal("credential flood wrote", before, after, e)
	}
	f.st.FlushMachineRefusals()
	var rows, attempts int
	if e = f.st.DB().QueryRow(`SELECT count(*),sum(json_extract(detail,'$.attempts')) FROM audit_events WHERE actor='machine-token:invalid' AND action='machine.request'`).Scan(&rows, &attempts); e != nil || rows != 1 || attempts != 1000 {
		t.Fatal(rows, attempts, e)
	}
}
