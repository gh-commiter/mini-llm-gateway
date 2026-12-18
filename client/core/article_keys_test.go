package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestGraphArticleReviewedMembershipAndInvalidation(t *testing.T) {
	for _, key := range []string{"ZZavar-1:545.2@NPB3", "ZZavar-1:543b.2@NPB3"} {
		t.Run(key, func(t *testing.T) {
			testGraphArticleReviewedMembershipAndInvalidation(t, key)
		})
	}
}

func testGraphArticleReviewedMembershipAndInvalidation(t *testing.T, key string) {
	f := newFx(t)
	project := f.pid["fakture"]
	in := SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: key, Body: "reviewed article"}}
	v, _, e := f.Submit(ctx, f.p("ana"), project, "article", in)
	f.ok(e)
	r, e := f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "not_found" {
		t.Fatal("pending resolution", r)
	}
	v, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
	f.ok(e)
	for _, user := range []string{"ana", "eva"} {
		r, e = f.resolveGraphArticle(ctx, f.p(user), key)
		f.ok(e)
		if r.Status != "resolved" || len(r.Notes) != 1 || r.Notes[0].ID != v.NoteID {
			t.Fatal(user, r)
		}
	}
	// cene can read these notes through a grant, but has no membership in their project.
	for _, user := range []string{"cene", "dana"} {
		r, e = f.resolveGraphArticle(ctx, f.p(user), key)
		f.ok(e)
		missing, e := f.resolveGraphArticle(ctx, f.p(user), "Missing:1@v1")
		f.ok(e)
		a, _ := json.Marshal(r)
		b, _ := json.Marshal(missing)
		if string(a) != string(b) {
			t.Fatalf("hidden note leak: %s %s", a, b)
		}
	}
	duplicate, _, e := f.Submit(ctx, f.p("ana"), project, "duplicate", in)
	f.ok(e)
	if _, e = f.ReviewSubmission(ctx, duplicate.ID, true, "", f.seen(duplicate.ID)); e == nil {
		t.Fatal("conflicting binding")
	}
	team, e := f.CreateTeam(ctx, "Article readers")
	f.ok(e)
	f.ok(f.AddTeamMember(ctx, team.ID, f.uid["cene"]))
	f.ok(f.AddTeamProject(ctx, team.ID, project))
	f.ok(f.SetTeamAssignment(ctx, team.ID, project, f.uid["cene"], Reader))
	r, e = f.resolveGraphArticle(ctx, f.p("cene"), key)
	f.ok(e)
	if r.Status != "resolved" {
		t.Fatal(r)
	}
	f.ok(f.RemoveTeamMember(ctx, team.ID, f.uid["cene"]))
	r, e = f.resolveGraphArticle(ctx, f.p("cene"), key)
	f.ok(e)
	if r.Status != "not_found" {
		t.Fatal(r)
	}
	// Direct writes cannot create or refresh a reviewed binding.
	n, e := f.GetNote(ctx, f.p("ana"), project, v.NoteID)
	f.ok(e)
	_, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, NoteInput{Class: Structure, Title: key, Body: "unreviewed edit"})
	f.ok(e)
	r, e = f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "not_found" {
		t.Fatal(r)
	}
	replacement := in
	replacement.Replaces = n.ID
	replacement.Revision = n.Revision + 1
	v, _, e = f.Submit(ctx, f.p("ana"), project, "refresh", replacement)
	f.ok(e)
	v, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
	f.ok(e)
	r, e = f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "resolved" {
		t.Fatal(r)
	}
	r, e = f.resolveGraphArticle(ctx, f.p("ana"), strings.Replace(key, "NPB3", "npb3", 1))
	f.ok(e)
	if r.Status != "not_found" {
		t.Fatal("version case folded", r)
	}
	withdrawal := in
	withdrawal.Class = Data
	withdrawal.Replaces, withdrawal.Revision = v.NoteID, n.Revision+2
	withdrawn, _, e := f.Submit(ctx, f.p("ana"), project, "withdraw", withdrawal)
	f.ok(e)
	_, e = f.ReviewSubmission(ctx, withdrawn.ID, true, "", f.seen(withdrawn.ID))
	f.ok(e)
	r, e = f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "not_found" {
		t.Fatal("withdrawn structure binding", r)
	}
	f.ok(f.DeleteNote(ctx, f.p("ana"), project, v.NoteID, n.Revision+3))
	r, e = f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "not_found" {
		t.Fatal(r)
	}
}

func TestGraphArticleAuthorizedResultBounds(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(fmt.Sprint(large), func(t *testing.T) {
			f := newFx(t)
			count, body := 21, "reviewed"
			if large {
				count, body = 9, strings.Repeat("a", 64<<10)
			}
			for i := 0; i < count; i++ {
				slug := fmt.Sprintf("articles-%d", i)
				f.project(slug)
				project := f.pid[slug]
				f.ok(f.SetMember(ctx, project, f.uid["ana"], Developer))
				v, _, e := f.Submit(ctx, f.p("ana"), project, "article", SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: "Act:1@v1", Body: body}})
				f.ok(e)
				_, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
				f.ok(e)
			}
			r, e := f.resolveGraphArticle(ctx, f.p("ana"), "Act:1@v1")
			f.ok(e)
			if r.Status != "resolved" || !r.Truncated || len(r.Notes) >= count || len(r.Notes) > 20 {
				t.Fatal(r)
			}
			bytes := 0
			for _, n := range r.Notes {
				raw, _ := json.Marshal(n)
				bytes += len(raw)
			}
			if bytes > graphResultBytes/2 {
				t.Fatal("article byte bound", bytes)
			}
		})
	}
}

func TestGraphArticleEntityResolution(t *testing.T) {
	s, p, member := graphWorld(t)
	data := strings.Replace(graphFixture(t), `"key":"repo:one","kind":"class"`, `"key":"ZZavar-1:545.2@NPB3","kind":"article"`, 1)
	data = strings.ReplaceAll(data, `"repo:one"`, `"ZZavar-1:545.2@NPB3"`)
	if _, e := s.ImportGraph(ctx, p, "r1", strings.NewReader(data)); e != nil {
		t.Fatal(e)
	}
	r, e := s.GraphQuery(ctx, member, p, "entity", "ZZavar-1:545.2@NPB3", "")
	if e != nil || r.Article == nil || r.Article.Status != "not_found" {
		t.Fatal(r, e)
	}
}

func TestGraphArticleMembershipRemovedBeforeNoteLoading(t *testing.T) {
	for _, teamMember := range []bool{false, true} {
		t.Run(fmt.Sprint(teamMember), func(t *testing.T) {
			f := newFx(t)
			project := f.pid["fakture"]
			key := "Act:1@v1"
			v, _, e := f.Submit(ctx, f.p("ana"), project, "article", SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: key, Body: "private article"}})
			f.ok(e)
			_, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
			f.ok(e)
			f.project("article-graph")
			graph := f.pid["article-graph"]
			f.ok(f.SetMember(ctx, graph, f.uid["cene"], Reader))
			var revoke func()
			if teamMember {
				team, e := f.CreateTeam(ctx, "Article readers")
				f.ok(e)
				f.ok(f.AddTeamMember(ctx, team.ID, f.uid["cene"]))
				f.ok(f.AddTeamProject(ctx, team.ID, project))
				f.ok(f.SetTeamAssignment(ctx, team.ID, project, f.uid["cene"], Reader))
				revoke = func() { f.ok(f.RemoveTeamMember(ctx, team.ID, f.uid["cene"])) }
			} else {
				f.ok(f.SetMember(ctx, project, f.uid["cene"], Reader))
				revoke = func() { f.ok(f.RemoveMember(ctx, project, f.uid["cene"])) }
			}
			data := strings.Replace(graphFixture(t), `"key":"repo:one","kind":"class"`, `"key":"Act:1@v1","kind":"article"`, 1)
			data = strings.ReplaceAll(data, `"repo:one"`, `"Act:1@v1"`)
			_, e = f.ImportGraph(ctx, graph, "r1", strings.NewReader(data))
			f.ok(e)
			before, e := f.GraphQuery(ctx, f.p("cene"), graph, "entity", key, "")
			f.ok(e)
			if before.Article == nil || len(before.Article.Notes) != 1 {
				t.Fatal(before)
			}
			called := false
			f.graphArticleBindingsLoaded = func() {
				called = true
				revoke()
			}
			after, e := f.GraphQuery(ctx, f.p("cene"), graph, "entity", key, "")
			f.ok(e)
			f.graphArticleBindingsLoaded = nil
			missing, e := f.resolveGraphArticle(ctx, f.p("cene"), "Missing:1@v1")
			f.ok(e)
			a, _ := json.Marshal(after.Article)
			b, _ := json.Marshal(missing)
			if !called || string(a) != string(b) {
				t.Fatalf("revoked article leaked: %s, missing: %s", a, b)
			}
		})
	}
}
