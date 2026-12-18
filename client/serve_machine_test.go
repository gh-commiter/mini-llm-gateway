package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"minigw/coreapi"
)

func TestGraphAdapterParity(t *testing.T) {
	f := newCoreFx(t, func(c *serveConfig) { c.Devices = nil; c.AllowPlainRemote = true })
	saved := adminPeerCheckFn
	adminPeerCheckFn = func(net.Conn) error { return nil }
	defer func() { adminPeerCheckFn = saved }()
	_, credential, e := f.s.core.IssueMachineToken(t0, f.pid["fakture"])
	if e != nil {
		t.Fatal(e)
	}
	h := sha256.Sum256([]byte("x"))
	body, _ := json.Marshal(map[string]any{"revision": "r1", "size": 1, "sha256": hex.EncodeToString(h[:])})
	path := fmt.Sprintf("/minigw/v1/projects/%d/graph/imports", f.pid["fakture"])
	r := f.raw(nil, "", "POST", path, string(body), "Authorization", "MinigwMachine "+credential)
	if r.status != 200 {
		t.Fatal(r.status, r.body)
	}
	for _, target := range []string{"/minigw/admin/v1/projects", "/minigw/settings", "/v1/models", "/minigw/v1/projects", "/internal/admit", path + "%252f"} {
		r = f.raw(nil, "", "GET", target, "", "Authorization", "MinigwMachine "+credential)
		if r.status != 403 || r.body != noAccessBody {
			t.Fatal(target, r.status, r.body)
		}
	}
	for _, headers := range [][]string{
		{"Authorization", "MinigwMachine " + credential, "X-Api-Key", "tok"},
		{"Authorization", "Bearer tok", "Authorization", "MinigwMachine " + credential},
		{"Authorization", "MinigwMachine " + credential, "Authorization", "MinigwMachine " + credential},
		{"Authorization", "MinigwMachine"},
	} {
		r = f.raw(nil, "", "GET", "/v1/models", "", headers...)
		if r.status != 403 || r.body != noAccessBody {
			t.Fatal(r.status, r.body)
		}
	}
	// The adapter marks an agent peer only on a loopback connection (the Noise pipe of f.raw is not one), so the core
	// is asked directly with the context the adapter builds for it.
	adminPeerCheckFn = func(net.Conn) error { return errors.New("agent") }
	if a := f.s.api.Handle(context.Background(), coreapi.Context{Kind: coreapi.KindMachine, Encrypted: true, AgentPeer: true},
		coreapi.Request{Method: "POST", Path: path, Header: http.Header{"Authorization": {"MinigwMachine " + credential}}, Body: body}); a.Status != 403 {
		t.Fatal(a.Status, string(a.Body))
	}
	// Plain loopback and forged context headers cannot supply Noise proof.
	adminPeerCheckFn = func(net.Conn) error { return nil }
	hr := httptest.NewRequest("POST", path, bytes.NewReader(body))
	hr.Header.Set("Authorization", "MinigwMachine "+credential)
	hr.Header.Set("X-Minigw-Encrypted", "true")
	hr = hr.WithContext(context.WithValue(hr.Context(), connKey{}, &serveConn{peer: "127.0.0.1"}))
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, hr)
	if w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	// The run port must claim the scheme before replacing credentials with its member identity.
	hr = httptest.NewRequest("GET", "/v1/models", nil)
	hr.Header.Set("Authorization", "MinigwMachine "+credential)
	hr.Header.Set("X-Api-Key", "run-secret")
	hr = hr.WithContext(context.WithValue(hr.Context(), connKey{}, &serveConn{peer: "127.0.0.1"}))
	w = httptest.NewRecorder()
	f.s.runHandler(&agentRun{token: "run-secret"}).ServeHTTP(w, hr)
	if w.Code != 403 || w.Body.String() != string(coreapi.NoProjectAccess().Body) {
		t.Fatal(w.Code, w.Body.String())
	}
}

type machineUnreadBody struct{ reads int }

func (b *machineUnreadBody) Read(p []byte) (int, error) {
	b.reads++
	return 0, errors.New("must not read")
}
func (b *machineUnreadBody) Close() error { return nil }
func TestMachinePlaintextDoesNotReadBody(t *testing.T) {
	f := newCoreFx(t, nil)
	saved := adminPeerCheckFn
	adminPeerCheckFn = func(net.Conn) error { return nil }
	defer func() { adminPeerCheckFn = saved }()
	body := &machineUnreadBody{}
	hr := httptest.NewRequest("POST", "/minigw/v1/projects/fakture/graph/imports", nil)
	hr.Body = body
	hr.Header.Set("Authorization", "MinigwMachine x")
	hr = hr.WithContext(context.WithValue(hr.Context(), connKey{}, &serveConn{peer: "127.0.0.1"}))
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, hr)
	if w.Code != 403 || body.reads != 0 {
		t.Fatal(w.Code, body.reads)
	}
}
