package coreapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minigw/core"
)

func TestGraphSharedQueriesAndOwnerImport(t *testing.T) {
	f := newFixture(t)
	project := f.pid["fakture"]
	input, e := os.ReadFile("../testdata/graph/import.ndjson")
	if e != nil {
		t.Fatal(e)
	}
	stranger, e := f.st.CreateUser(bg, "stranger")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.st.SetBinding(bg, "dev-stranger", stranger.ID); e != nil {
		t.Fatal(e)
	}
	teamUser, e := f.st.CreateUser(bg, "team reader")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.st.SetBinding(bg, "dev-team", teamUser.ID); e != nil {
		t.Fatal(e)
	}
	team, e := f.st.CreateTeam(bg, "Graph team")
	if e != nil {
		t.Fatal(e)
	}
	for _, e := range []error{f.st.AddTeamMember(bg, team.ID, teamUser.ID), f.st.AddTeamProject(bg, team.ID, project), f.st.SetTeamAssignment(bg, team.ID, project, teamUser.ID, core.Reader)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	base := fmt.Sprintf("/projects/%d/graph", project)
	call := func(method, path string, body any) Response {
		b, _ := json.Marshal(body)
		return f.api.Handle(bg, Context{Kind: KindAdmin}, Request{Method: method, Path: path, Body: b})
	}
	r := call("POST", base+"/imports", map[string]any{"revision": "r1", "size": len(input)})
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	var upload struct{ ID string }
	json.Unmarshal(r.Body, &upload)
	path := base + "/imports/" + upload.ID
	r = call("PUT", path+"/chunks/0", map[string]any{"data": input})
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	r = call("POST", path+"/commit", nil)
	if r.Status != 202 {
		t.Fatal(r.Status, string(r.Body))
	}
	end := time.Now().Add(10 * time.Second)
	for r.Status == 202 && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
		r = call("GET", path, nil)
	}
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	r = call("GET", base, nil)
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	var cases []struct {
		Device                   string
		Kind                     Kind
		Method, Query, Operation string
		Status                   int
	}
	b, e := os.ReadFile("testdata/graph_queries.json")
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(b, &cases); e != nil {
		t.Fatal(e)
	}
	for _, tc := range cases {
		t.Run(tc.Device+tc.Query, func(t *testing.T) {
			r := f.api.Handle(bg, Context{Kind: tc.Kind, DeviceID: tc.Device, Approved: true}, Request{Method: tc.Method, Path: fmt.Sprintf("/minigw/v1/projects/%d/graph/%s", project, tc.Operation), RawQuery: tc.Query})
			if r.Status != tc.Status {
				t.Fatalf("%d want %d: %s", r.Status, tc.Status, r.Body)
			}
		})
	}
	req := Request{Method: "GET", Path: fmt.Sprintf("/minigw/v1/projects/%d/graph/search", project), RawQuery: "text=class"}
	forbidden := f.api.Handle(bg, member("dev-cene"), req)
	req.Path = "/minigw/v1/projects/999999/graph/search"
	missing := f.api.Handle(bg, member("dev-cene"), req)
	if forbidden.Status != missing.Status || string(forbidden.Body) != string(missing.Body) {
		t.Fatal("existence leak", forbidden, missing)
	}
	req.Path = fmt.Sprintf("/minigw/v1/projects/%d/graph/search", project)
	for _, op := range []string{"search", "entity", "trace", "impact"} {
		query := req
		query.Path = fmt.Sprintf("/minigw/v1/projects/%d/graph/%s", project, op)
		if op != "search" {
			query.RawQuery = "key=repo%3Aone"
		}
		for _, c := range []Context{{Kind: KindMember, DeviceID: "dev-ana", Approved: true, AgentPeer: true}, {Kind: KindMember, DeviceID: "dev-ana"}, {Kind: KindRun}} {
			r = f.api.Handle(bg, c, query)
			if r.Status == 200 {
				t.Fatal("untrusted caller allowed", op)
			}
		}
	}
	if e = f.st.RemoveTeamMember(bg, team.ID, teamUser.ID); e != nil {
		t.Fatal(e)
	}
	if r = f.api.Handle(bg, member("dev-team"), req); r.Status != 403 {
		t.Fatal("removed team member", r)
	}
	if e = f.st.RemoveMember(bg, project, f.uid["ana"]); e != nil {
		t.Fatal(e)
	}
	if r = f.api.Handle(bg, member("dev-ana"), req); r.Status != 403 {
		t.Fatal("removed direct member", r)
	}
	r = f.api.Handle(bg, member("dev-fani"), Request{Method: "POST", Path: base + "/imports", Body: []byte(`{"revision":"x","size":1}`)})
	if r.Status == 200 {
		t.Fatal("member reached owner import")
	}
	// The helper uses this same API; the admin route also rejects ambiguous path encodings.
	r = call("GET", strings.Replace(base, "/graph", "/%67raph", 1), nil)
	if r.Status == 200 {
		t.Fatal("encoded owner path")
	}
}

func TestGraphCorruptionReturnsUnavailable(t *testing.T) {
	dir := t.TempDir()
	f := newFixtureIn(t, dir)
	p := f.pid["fakture"]
	data, e := os.ReadFile("../testdata/graph/import.ndjson")
	if e != nil {
		t.Fatal(e)
	}
	revision, e := f.st.ImportGraph(bg, p, "r1", bytes.NewReader(data))
	if e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(dir, "graph-"+revision.ID+".db")
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	changed := bytes.ReplaceAll(raw, []byte("First class"), []byte("Other class"))
	if bytes.Equal(raw, changed) {
		t.Fatal("no mutation")
	}
	if e = os.WriteFile(path, changed, 0600); e != nil {
		t.Fatal(e)
	}
	r := f.api.Handle(bg, member("dev-ana"), Request{Method: "GET", Path: fmt.Sprintf("/minigw/v1/projects/%d/graph/search", p), RawQuery: "text=class"})
	if r.Status != 503 || !strings.Contains(string(r.Body), "graph_unavailable") || !strings.Contains(string(r.Body), "SHA256") {
		t.Fatal(r.Status, string(r.Body))
	}
}

func TestGraphArticleForeignNoteMatchesMissingResponse(t *testing.T) {
	f := newFixture(t)
	project := f.pid["fakture"]
	foreign := f.pid["eureko"]
	key := "ZZavar-1:545.2@NPB3"
	data, e := os.ReadFile("../testdata/graph/import.ndjson")
	if e != nil {
		t.Fatal(e)
	}
	input := strings.Replace(string(data), `"key":"repo:one","kind":"class"`, `"key":"ZZavar-1:545.2@NPB3","kind":"article"`, 1)
	input = strings.ReplaceAll(input, `"repo:one"`, `"ZZavar-1:545.2@NPB3"`)
	if _, e = f.st.ImportGraph(bg, project, "r1", strings.NewReader(input)); e != nil {
		t.Fatal(e)
	}
	req := Request{Method: "GET", Path: fmt.Sprintf("/minigw/v1/projects/%d/graph/entity", project), RawQuery: url.Values{"key": {key}}.Encode()}
	call := func() Response { return f.api.Handle(bg, member("dev-ana"), req) }
	missing := call()
	if missing.Status != 200 || !bytes.Contains(missing.Body, []byte(`"status":"not_found"`)) {
		t.Fatal(missing)
	}
	writer, e := f.st.Principal(bg, "dev-cene", true)
	if e != nil {
		t.Fatal(e)
	}
	v, _, e := f.st.Submit(bg, writer, foreign, "article", core.SubmissionInput{NoteInput: core.NoteInput{Class: core.Structure, Title: "ZZavar-1 545 Heading", Body: "foreign secret article", ArticleKey: key}})
	if e != nil {
		t.Fatal(e)
	}
	shown, e := f.st.GetSubmission(bg, core.Principal{}, 0, v.ID, true)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.st.ReviewSubmission(bg, v.ID, true, "", shown.ReviewHash); e != nil {
		t.Fatal(e)
	}
	assertHidden := func() {
		t.Helper()
		forbidden := call()
		if missing.Status != forbidden.Status || !bytes.Equal(missing.Body, forbidden.Body) {
			t.Fatalf("missing/forbidden differ: %s / %s", missing.Body, forbidden.Body)
		}
	}
	assertHidden()
	if e = f.st.AddGrant(bg, foreign, project, core.Structure); e != nil {
		t.Fatal(e)
	}
	assertHidden()
	team, e := f.st.CreateTeam(bg, "Article readers")
	if e != nil {
		t.Fatal(e)
	}
	for _, e := range []error{f.st.AddTeamMember(bg, team.ID, f.uid["ana"]), f.st.AddTeamProject(bg, team.ID, foreign), f.st.SetTeamAssignment(bg, team.ID, foreign, f.uid["ana"], core.Reader)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	allowed := call()
	if allowed.Status != 200 || !bytes.Contains(allowed.Body, []byte("foreign secret article")) {
		t.Fatal(allowed.Status, string(allowed.Body))
	}
	if e = f.st.RemoveTeamMember(bg, team.ID, f.uid["ana"]); e != nil {
		t.Fatal(e)
	}
	assertHidden()
}
