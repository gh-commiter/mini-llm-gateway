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
)

func TestGraphOwnerCLIChunks(t *testing.T) {
	raw, e := os.ReadFile("testdata/graph/import.ndjson")
	if e != nil {
		t.Fatal(e)
	}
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
	if e = graphAdmin(a, []string{"import", "example", path}, "r1", &out); e != nil {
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
	if e := os.WriteFile(path, []byte("data"), 0600); e != nil {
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
	if e := os.WriteFile(path, []byte("data"), 0600); e != nil {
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
