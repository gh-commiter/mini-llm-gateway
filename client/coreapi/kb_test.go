package coreapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"minigw/core"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestArticleKeyAcceptAcknowledgement(t *testing.T) {
	for _, helper := range []bool{false, true} {
		for _, owner := range []bool{false, true} {
			t.Run(fmt.Sprintf("helper=%v/owner=%v", helper, owner), func(t *testing.T) {
				f := newFixture(t)
				key := "Act:8a@v1"
				p := core.Principal{UserID: f.uid["ana"], DeviceID: "dev-ana"}
				v, _, e := f.st.Submit(bg, p, f.pid["fakture"], "keyed", core.SubmissionInput{NoteInput: core.NoteInput{Class: core.Structure, Title: "Article", Body: "text", ArticleKey: key}})
				if e != nil {
					t.Fatal(e)
				}
				cx, path := member("dev-fani"), fmt.Sprintf("/minigw/v1/projects/0/kb/review/%d/accept", v.ID)
				if owner {
					cx, path = Context{Kind: KindAdmin}, fmt.Sprintf("/kb/submissions/%d/accept", v.ID)
				}
				call := func(body []byte) Response {
					return f.api.Handle(bg, cx, Request{Method: "POST", Path: path, Body: body})
				}
				if helper {
					cli, srv := net.Pipe()
					defer cli.Close()
					go f.api.Serve(bg, srv)
					wire := NewClient(cli)
					call = func(body []byte) Response {
						r, e := wire.Do(bg, cx, Request{Method: "POST", Path: path, Body: body})
						if e != nil {
							t.Fatal(e)
						}
						return r
					}
				}
				fields := map[string]any{"reviewHash": seenHash(f.st, v.ID)}
				for _, ack := range []any{nil, "", "Act:8a@V1", "Act:9@v1"} {
					if ack != nil {
						fields["articleKey"] = ack
					}
					body, _ := json.Marshal(fields)
					r := call(body)
					if r.Status != 400 || !strings.Contains(string(r.Body), "this submission binds article "+key+"; update minigw to 0.12.3 or newer to accept it") {
						t.Fatalf("old/wrong acknowledgement: %d %s", r.Status, r.Body)
					}
					pending, e := f.st.PeekSubmission(bg, v.ID)
					if e != nil || pending.State != "pending" || pending.NoteID != 0 {
						t.Fatal("refusal mutated submission", pending, e)
					}
				}
				fields["articleKey"] = key
				body, _ := json.Marshal(fields)
				if r := call(body); r.Status != 200 {
					t.Fatalf("acknowledged accept: %d %s", r.Status, r.Body)
				}
			})
		}
	}
}

func TestArticleKeyNoteAndSubmissionBodies(t *testing.T) {
	f := newFixture(t)
	base := fmt.Sprintf("/minigw/v1/projects/%d", f.pid["fakture"])
	key := "ZZavar-1:543b.2@NPB3"
	call := func(method, path, body, idem string) Response {
		return f.api.Handle(bg, member("dev-ana"), Request{Method: method, Path: path, Body: []byte(body), Header: http.Header{"Idempotency-Key": {idem}}})
	}
	body := `{"class":"structure","title":"ZZavar-1 545 Heading","body":"article","articleKey":"` + key + `"}`
	r := call("POST", base+"/notes", body, "article")
	var n NoteJSON
	if r.Status != 201 || json.Unmarshal(r.Body, &n) != nil || n.ArticleKey != key {
		t.Fatal(r.Status, string(r.Body))
	}
	path := fmt.Sprintf("%s/notes/%d", base, n.ID)
	r = call("GET", path, "", "")
	if r.Status != 200 || !strings.Contains(string(r.Body), `"articleKey":"`+key+`"`) {
		t.Fatal(r.Status, string(r.Body))
	}
	r = call("PUT", path, `{"class":"structure","title":"Heading edited","body":"article edited","revision":1,"articleKey":"Act:8a@v1"}`, "")
	if r.Status != 200 || json.Unmarshal(r.Body, &n) != nil || n.ArticleKey != "Act:8a@v1" {
		t.Fatal(r.Status, string(r.Body))
	}
	// An older client omits the field on edits and replacement submissions.
	r = call("PUT", path, `{"class":"structure","title":"Older client heading","body":"article edited","revision":2}`, "")
	if r.Status != 200 || json.Unmarshal(r.Body, &n) != nil || n.ArticleKey != "Act:8a@v1" {
		t.Fatal(r.Status, string(r.Body))
	}
	replacement := fmt.Sprintf(`{"class":"structure","title":"Replacement","body":"article","replaces":%d,"revision":3}`, n.ID)
	r = call("POST", base+"/kb/submissions", replacement, "older-replacement")
	var replacementNote core.Submission
	if r.Status != 201 || json.Unmarshal(r.Body, &replacementNote) != nil || replacementNote.ArticleKey != "Act:8a@v1" {
		t.Fatal(r.Status, string(r.Body))
	}
	replacement = strings.TrimSuffix(replacement, "}") + `,"articleKey":""}`
	r = call("POST", base+"/kb/submissions", replacement, "clear-replacement")
	replacementNote = core.Submission{}
	if r.Status != 201 || json.Unmarshal(r.Body, &replacementNote) != nil || replacementNote.ArticleKey != "" {
		t.Fatal(r.Status, string(r.Body))
	}
	for _, suffix := range []string{"/notes", "/kb/submissions"} {
		for i, bad := range []string{
			strings.Replace(body, `"structure"`, `"data"`, 1),
			strings.Replace(body, key, "bad", 1),
		} {
			r = call("POST", base+suffix, bad, fmt.Sprint("bad", i))
			if r.Status != 400 {
				t.Fatal(r.Status, string(r.Body))
			}
		}
	}
	r = call("POST", base+"/kb/submissions", body, "article-submission")
	var v core.Submission
	if r.Status != 201 || json.Unmarshal(r.Body, &v) != nil || v.ArticleKey != key {
		t.Fatal(r.Status, string(r.Body))
	}
	// A queue row does not show the key: the panel offers no accept for a keyed submission, and the detail read carries the key.
	r = f.api.Handle(bg, Context{Kind: KindAdmin}, get(fmt.Sprintf("/kb/submissions/%d", v.ID)))
	var adm struct {
		ArticleKey    string
		AcceptInPanel bool
	}
	if r.Status != 200 || json.Unmarshal(r.Body, &adm) != nil || adm.ArticleKey != key || adm.AcceptInPanel {
		t.Fatal("keyed submission offered in a row or key hidden", r.Status, string(r.Body))
	}
	shown, e := f.st.GetSubmission(bg, core.Principal{}, 0, v.ID, true)
	if e != nil {
		t.Fatal(e)
	}
	v, e = f.st.ReviewSubmission(bg, v.ID, true, "", shown.ReviewHash)
	if e != nil {
		t.Fatal(e)
	}
	r = call("GET", fmt.Sprintf("%s/notes/%d", base, v.NoteID), "", "")
	if r.Status != 200 || json.Unmarshal(r.Body, &n) != nil || n.ArticleKey != key || n.Title != "ZZavar-1 545 Heading" {
		t.Fatal(r.Status, string(r.Body))
	}
	// An invalid key on an unreadable note must not reveal it through validation.
	r = f.api.Handle(bg, member("dev-cene"), Request{Method: "PUT", Path: fmt.Sprintf("%s/notes/%d", base, f.nid["private"]), Body: []byte(`{"revision":2,"class":"data","articleKey":"bad"}`)})
	missing := f.api.Handle(bg, member("dev-cene"), Request{Method: "PUT", Path: base + "/notes/999999", Body: []byte(`{"revision":2,"class":"data","articleKey":"bad"}`)})
	if r.Status != 404 || missing.Status != r.Status || string(missing.Body) != string(r.Body) {
		t.Fatal("validation revealed note", r, missing)
	}
}

func TestKBAdminPreservesIntegerIDs(t *testing.T) {
	dir := t.TempDir()
	f := newFixtureIn(t, dir)
	v, _, err := f.st.Submit(bg, core.Principal{UserID: f.uid["ana"], DeviceID: "dev-ana"}, f.pid["fakture"], "large", core.SubmissionInput{NoteInput: core.NoteInput{Class: core.Data, Title: "Proposal", Body: "body"}})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	const id int64 = 9007199254740993
	_, err = db.Exec(`UPDATE kb_submissions SET id=? WHERE id=?`, id, v.ID)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	r := f.api.Handle(bg, Context{Kind: KindAdmin}, get(fmt.Sprintf("/kb/submissions/%d", id)))
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	if err = json.Unmarshal(r.Body, &v); err != nil {
		t.Fatal(err)
	}
	if v.ID != id {
		t.Fatal("submission ID rounded", string(r.Body))
	}
}

func TestKBIdentityRoutesAndReplay(t *testing.T) {
	f := newFixture(t)
	path := fmt.Sprintf("/minigw/v1/projects/%d/kb/submissions", f.pid["fakture"])
	payload := `{"class":"structure","title":"Proposal","body":"pending body"}`
	req := Request{Method: "POST", Path: path, Header: http.Header{"Idempotency-Key": {"k"}}, Body: []byte(payload)}
	for _, field := range []string{`"author":"fani"`, `"user":999`, `"device":"dev-fani"`, `"project":999`, `"provenance":{"actorKind":"gateway service"}`} {
		for _, suffix := range []string{"/kb/submissions", "/notes"} {
			spoof := req
			spoof.Path = fmt.Sprintf("/minigw/v1/projects/%d%s", f.pid["fakture"], suffix)
			spoof.Body = []byte(payload[:len(payload)-1] + "," + field + "}")
			r := f.api.Handle(bg, member("dev-ana"), spoof)
			if r.Status != 400 {
				t.Fatalf("spoof %s: %d %s", field, r.Status, r.Body)
			}
		}
	}
	for _, c := range []Context{member("dev-eva"), member("dev-cene"), {Kind: KindMember, DeviceID: "dev-ana", Approved: true, AgentPeer: true}} {
		r := f.api.Handle(bg, c, req)
		if r.Status != 403 {
			t.Fatal(r.Status, string(r.Body))
		}
	}
	r := f.api.Handle(bg, member("dev-ana"), req)
	if r.Status != 201 {
		t.Fatal(r.Status, string(r.Body))
	}
	var v core.Submission
	if e := json.Unmarshal(r.Body, &v); e != nil {
		t.Fatal(e)
	}
	if v.User != f.uid["ana"] || v.Provenance.Device != "dev-ana" || v.Project != f.pid["fakture"] {
		t.Fatal(v)
	}
	r = f.api.Handle(bg, member("dev-ana"), req)
	if r.Status != 201 || r.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal(r)
	}
	own := get(fmt.Sprintf("%s/%d", path, v.ID))
	if r = f.api.Handle(bg, member("dev-fani"), own); r.Status != 404 {
		t.Fatal("project admin saw pending", r)
	}
	if r = f.api.Handle(bg, member("dev-ana"), own); r.Status != 200 {
		t.Fatal(r)
	}
	for _, agent := range []Context{{Kind: KindRun}, {Kind: KindMember, Approved: true, DeviceID: "dev-ana", AgentPeer: true}} {
		r = f.api.Handle(bg, agent, get(path))
		if r.Status != 403 && r.Status != 404 {
			t.Fatal("agent access", r)
		}
	}
	admin := Context{Kind: KindAdmin}
	r = f.api.Handle(bg, admin, Request{Method: "GET", Path: "/kb/submissions", RawQuery: "project=0"})
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	action := Request{Method: "POST", Path: fmt.Sprintf("/kb/submissions/%d/accept", v.ID), Body: []byte(`{"reviewHash":"` + seenHash(f.st, v.ID) + `"}`)}
	for i := 0; i < 2; i++ {
		r = f.api.Handle(bg, admin, action)
		if r.Status != 200 {
			t.Fatal(r.Status, string(r.Body))
		}
	}
	r = f.api.Handle(bg, member("dev-ana"), get(fmt.Sprintf("/minigw/v1/projects/%d/notes/%d", v.Project, 4)))
	if r.Status != 200 {
		t.Fatal(r.Status, string(r.Body))
	}
	var n NoteJSON
	if e := json.Unmarshal(r.Body, &n); e != nil {
		t.Fatal(e)
	}
	if n.Provenance == nil || n.Provenance.User != v.User || n.Provenance.Reviewer != "owner" {
		t.Fatal(string(r.Body))
	}
}

func TestMemberReviewRoutes(t *testing.T) {
	f := newFixture(t)
	pid := f.pid["fakture"]
	v, _, err := f.st.Submit(bg, core.Principal{UserID: f.uid["ana"], DeviceID: "dev-ana"}, pid, "k1", core.SubmissionInput{NoteInput: core.NoteInput{Class: core.Data, Title: "Proposal", Body: "body"}})
	if err != nil {
		t.Fatal(err)
	}
	list := get(fmt.Sprintf("/minigw/v1/projects/%d/kb/review", pid))
	one := get(fmt.Sprintf("/minigw/v1/projects/0/kb/review/%d", v.ID))
	accept := Request{Method: "POST", Path: fmt.Sprintf("/minigw/v1/projects/0/kb/review/%d/accept", v.ID), Body: []byte(`{"reason":"","reviewHash":"` + seenHash(f.st, v.ID) + `"}`)}
	for _, dev := range []string{"dev-ana", "dev-eva", "dev-cene"} { // not an admin of the project: as if unseen
		for _, req := range []Request{list, one, accept} {
			if r := f.api.Handle(bg, member(dev), req); r.Status != 404 {
				t.Fatal(dev, req.Path, r.Status, string(r.Body))
			}
		}
	}
	if r := f.api.Handle(bg, Context{Kind: KindAdmin}, get(fmt.Sprintf("/kb/submissions/%d/versions/%s", v.ID, seenHash(f.st, v.ID)))); r.Status != 200 || !strings.Contains(string(r.Body), `"body":"body"`) {
		t.Fatal("the owner's versioned read", r.Status, string(r.Body))
	}
	if r := f.api.Handle(bg, Context{Kind: KindAdmin}, get(fmt.Sprintf("/kb/submissions/%d/versions/%s", v.ID, strings.Repeat("0", 64)))); r.Status != 400 || !strings.Contains(string(r.Body), "changed since you read it") {
		t.Fatal("another version must not be shown", r.Status, string(r.Body))
	}
	if r := f.api.Handle(bg, Context{Kind: KindAdmin}, accept); r.Status == 200 { // a member path is never an admin route
		t.Fatal("admin context served a member path", r.Status)
	}
	r := f.api.Handle(bg, member("dev-fani"), get("/minigw/v1/projects"))
	if r.Status != 200 || !strings.Contains(string(r.Body), `"pendingReview":1`) {
		t.Fatal(r.Status, string(r.Body))
	}
	if r = f.api.Handle(bg, member("dev-ana"), get("/minigw/v1/projects")); strings.Contains(string(r.Body), "pendingReview") {
		t.Fatal("count shown to a developer", string(r.Body))
	}
	if r = f.api.Handle(bg, member("dev-fani"), list); r.Status != 200 || !strings.Contains(string(r.Body), `"title":"Proposal"`) {
		t.Fatal(r.Status, string(r.Body))
	}
	if r = f.api.Handle(bg, member("dev-fani"), one); r.Status != 200 || !strings.Contains(string(r.Body), `"body":"body"`) {
		t.Fatal(r.Status, string(r.Body))
	}
	if r = f.api.Handle(bg, member("dev-fani"), accept); r.Status != 200 || !strings.Contains(string(r.Body), `"state":"accepted"`) {
		t.Fatal(r.Status, string(r.Body))
	}
	own, _, err := f.st.Submit(bg, core.Principal{UserID: f.uid["fani"], DeviceID: "dev-fani"}, pid, "k2", core.SubmissionInput{NoteInput: core.NoteInput{Class: core.Data, Title: "Mine", Body: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	r = f.api.Handle(bg, member("dev-fani"), Request{Method: "POST", Path: fmt.Sprintf("/minigw/v1/projects/%d/kb/review/%d/reject", pid, own.ID), Body: []byte(`{"reason":"x"}`)})
	if r.Status != 400 || !strings.Contains(string(r.Body), "your own submission") {
		t.Fatal(r.Status, string(r.Body))
	}
	// a stale version is refused; the writer's lost access is its own 409, never the reviewer's 403
	w, _, err := f.st.Submit(bg, core.Principal{UserID: f.uid["ana"], DeviceID: "dev-ana"}, pid, "k3", core.SubmissionInput{NoteInput: core.NoteInput{Class: core.Data, Title: "Late", Body: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/minigw/v1/projects/0/kb/review/%d/accept", w.ID)
	r = f.api.Handle(bg, member("dev-fani"), Request{Method: "POST", Path: path, Body: []byte(`{"reason":"","reviewHash":"stale"}`)})
	if r.Status != 400 || !strings.Contains(string(r.Body), "changed since you read it") {
		t.Fatal(r.Status, string(r.Body))
	}
	if err = f.st.RemoveBinding(bg, "dev-ana"); err != nil {
		t.Fatal(err)
	}
	r = f.api.Handle(bg, member("dev-fani"), Request{Method: "POST", Path: path, Body: []byte(`{"reason":"","reviewHash":"` + seenHash(f.st, w.ID) + `"}`)})
	if r.Status != 409 || !strings.Contains(string(r.Body), "writer_lost") {
		t.Fatal(r.Status, string(r.Body))
	}
}
