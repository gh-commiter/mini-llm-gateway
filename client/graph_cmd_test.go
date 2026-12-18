package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minigw/coreapi"
)

func TestGraphPublishMachineClient(t *testing.T) {
	f := newCoreFx(t, nil)
	_, credential, e := f.s.core.IssueMachineToken(t0, f.pid["fakture"])
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	if e = protectDir(dir); e != nil {
		t.Fatal(e)
	}
	token := filepath.Join(dir, "machine-token")
	if e = os.WriteFile(token, []byte(credential+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	var calls []string
	request := func(address string, key []byte, given, method, path string, body any) (int, []byte, error) {
		if address != "http://127.0.0.1:8765" || !bytes.Equal(key, f.key.PublicKey().Bytes()) || given != credential {
			t.Fatal("wrong publisher identity")
		}
		calls = append(calls, method+" "+path)
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		r := f.s.api.Handle(t0, coreapi.Context{Kind: coreapi.KindMachine, Encrypted: true}, coreapi.Request{Method: method, Path: path, Header: http.Header{"Authorization": {"MinigwMachine " + given}}, Body: b})
		return r.Status, r.Body, nil
	}
	fixture := filepath.Join(t.TempDir(), "import.ndjson")
	if e = os.WriteFile(fixture, srcFile(t, "testdata/graph/import.ndjson"), 0o600); e != nil {
		t.Fatal(e)
	}
	args := []string{fmt.Sprint(f.pid["fakture"]), fixture, "--revision", "r1", "--token-file", token, "--gateway", "http://127.0.0.1:8765", "--gateway-key", base64url(f.key.PublicKey().Bytes())}
	for _, label := range []string{"other", "INVALID"} {
		invalid := append([]string{}, args...)
		invalid[3] = label
		err := graphPublishWith(invalid, &out, func(string, []byte, string, string, string, any) (int, []byte, error) {
			t.Fatal("invalid revision contacted gateway")
			return 500, nil, nil
		})
		if err == nil || !strings.Contains(err.Error(), "r1") || !strings.Contains(err.Error(), "^[a-z0-9][a-z0-9._-]{0,63}$") {
			t.Fatal(label, err)
		}
	}
	if e = graphPublishWith(args, &out, request); e != nil {
		t.Fatal(e)
	}
	if len(calls) < 3 || !strings.Contains(calls[0], "/graph/imports") || !strings.HasSuffix(calls[len(calls)-1], "/commit") {
		t.Fatal(calls)
	}
	if strings.Contains(out.String(), credential) || !strings.Contains(out.String(), "sha256") {
		t.Fatal("unsafe or missing publication result")
	}
	inherited, e := os.Open(token)
	if e != nil {
		t.Fatal(e)
	}
	fdArgs := append([]string{}, args[:2]...)
	fdArgs = append(fdArgs, "--token-fd", fmt.Sprint(inherited.Fd()))
	fdArgs = append(fdArgs, args[6:]...)
	e = graphPublishWith(fdArgs, &out, request)
	inherited.Close()
	if e != nil {
		t.Fatal("inherited descriptor", e)
	}
	for _, args := range [][]string{
		{"publish", "1", "x", "--revision", "r1", "--token-file", token},
		{"publish", "1", "x", "--revision", "r1", "--token-file", token, "--gateway", "http://127.0.0.1:8765"},
		{"publish", "1", "x", "--revision", "r1", "--token", credential},
	} {
		env := &projectEnv{out: &out, connect: func() (connection, string) { t.Fatal("machine publisher routed as a member"); return connection{}, "" }}
		if e = env.projectGraph(args); e == nil {
			t.Fatal("missing pin/address or command-line secret accepted")
		}
	}
}

func TestGraphOwnerCLIChunks(t *testing.T) {
	raw := srcFile(t, "testdata/graph/import.ndjson")
	var e error
	path := filepath.Join(t.TempDir(), "graph.ndjson")
	if e = os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	var calls []string
	a := &adminClient{fake: func(method, path string, body []byte) (int, []byte) {
		calls = append(calls, method+" "+path)
		switch path {
		case "/projects":
			return 200, []byte(`{"projects":[{"id":7,"slug":"example"}]}`)
		case "/projects/7/graph/imports":
			var b struct {
				Revision string
				Size     int
			}
			if e = json.Unmarshal(body, &b); e != nil || b.Revision != "r1" || b.Size != len(raw) {
				t.Fatal(string(body), e)
			}
			return 200, []byte(`{"id":"upload"}`)
		case "/projects/7/graph/imports/upload/chunks/0":
			var b struct{ Data []byte }
			if e = json.Unmarshal(body, &b); e != nil || !bytes.Equal(b.Data, raw) {
				t.Fatal(e)
			}
			return 200, []byte(`{"ok":true}`)
		case "/projects/7/graph/imports/upload/commit":
			return 202, []byte(`{"id":"upload","status":"building"}`)
		case "/projects/7/graph/imports/upload":
			return 200, []byte(`{"id":"revision"}`)
		case "/projects/7/graph":
			return 200, []byte(`[]`)
		}
		t.Fatal(method, path)
		return 500, nil
	}}
	var out bytes.Buffer
	if e = graphAdmin(a, []string{"import", "example", path}, "", &out); e != nil {
		t.Fatal(e)
	}
	if len(calls) != 5 || !strings.Contains(out.String(), "revision") {
		t.Fatal(calls, out.String())
	}
	if e = graphAdmin(a, []string{"list", "example"}, "", &out); e != nil {
		t.Fatal(e)
	}
}
func TestGraphMemberCLIQueryValues(t *testing.T) {
	for _, op := range []string{"search", "entity", "impact", "trace"} {
		t.Run(op, func(t *testing.T) {
			var out bytes.Buffer
			calls := 0
			text := "ZZavar-1:545.2@NPB3 & ?"
			e := &projectEnv{out: &out, connect: func() (connection, string) { return connection{}, "" }, do: func(_ connection, method, path string, _ map[string]string, _ []byte) (int, []byte, http.Header) {
				calls++
				if calls == 1 {
					return 200, []byte(`{"id":7}`), nil
				}
				u, err := url.Parse(path)
				if err != nil {
					t.Fatal(err)
				}
				field := "text"
				if op != "search" {
					field = "key"
				}
				if (op == "impact" || op == "trace") && u.Query().Get("depth") != "3" {
					t.Fatal(path)
				}
				if u.Path != fmt.Sprintf("/minigw/v1/projects/7/graph/%s", op) || u.Query().Get(field) != text || u.Query().Get("revision") != "1234567890abcdef" {
					t.Fatal(path)
				}
				return 200, []byte(`{"rows":[]}`), nil
			}}
			if err := e.project([]string{"graph", op, "example", text, "--revision", "1234567890abcdef"}); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || out.String() != "{\"rows\":[]}\n" {
				t.Fatal(calls, out.String())
			}
		})
	}
}

func TestGraphOwnerCLIAbortsFailedChunk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.ndjson")
	if e := os.WriteFile(path, srcFile(t, "testdata/graph/import.ndjson"), 0600); e != nil {
		t.Fatal(e)
	}
	aborted := false
	a := &adminClient{fake: func(method, path string, _ []byte) (int, []byte) {
		switch {
		case path == "/projects":
			return 200, []byte(`{"projects":[{"id":7,"slug":"example"}]}`)
		case method == "DELETE":
			aborted = true
			return 200, []byte(`{}`)
		case method == "PUT":
			return 400, []byte(`{"error":{"message":"chunk failed"}}`)
		default:
			return 200, []byte(`{"id":"upload"}`)
		}
	}}
	var out bytes.Buffer
	if e := graphAdmin(a, []string{"import", "example", path}, "r1", &out); e == nil || !aborted {
		t.Fatal("upload not aborted", e, aborted)
	}
}

func TestGraphOwnerCLIFailedFinalStatusAborts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.ndjson")
	if e := os.WriteFile(path, srcFile(t, "testdata/graph/import.ndjson"), 0600); e != nil {
		t.Fatal(e)
	}
	aborted, polled := false, false
	a := &adminClient{fake: func(method, path string, _ []byte) (int, []byte) {
		switch {
		case path == "/projects":
			return 200, []byte(`{"projects":[{"id":7,"slug":"example"}]}`)
		case method == "DELETE":
			aborted = true
			return 200, []byte(`{}`)
		case strings.HasSuffix(path, "/commit"):
			return 202, []byte(`{"status":"building"}`)
		case method == "GET":
			polled = true
			return 400, []byte(`{"error":{"message":"invalid graph"}}`)
		default:
			return 200, []byte(`{"id":"upload"}`)
		}
	}}
	var out bytes.Buffer
	if e := graphAdmin(a, []string{"import", "example", path}, "r1", &out); e == nil || !aborted || !polled {
		t.Fatal(e, aborted, polled)
	}
}

func TestGraphImportRevisionErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.ndjson")
	if e := os.WriteFile(path, srcFile(t, "testdata/graph/import.ndjson"), 0600); e != nil {
		t.Fatal(e)
	}
	a := &adminClient{fake: func(string, string, []byte) (int, []byte) {
		t.Fatal("invalid import contacted gateway")
		return 500, nil
	}}
	for _, label := range []string{"other", "INVALID"} {
		e := graphAdmin(a, []string{"import", "7", path}, label, &bytes.Buffer{})
		if e == nil || !strings.Contains(e.Error(), "r1") || !strings.Contains(e.Error(), "^[a-z0-9][a-z0-9._-]{0,63}$") {
			t.Fatal(label, e)
		}
	}
	e := graphAdmin(a, []string{"import", "7", filepath.Dir(path)}, "", &bytes.Buffer{})
	if e == nil || !strings.Contains(e.Error(), "regular") {
		t.Fatal(e)
	}
}
