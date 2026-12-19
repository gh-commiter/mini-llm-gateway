package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectArticleKeyCreateIdempotencyDistinguishesRemoval(t *testing.T) {
	for _, clearFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(clearFirst), func(t *testing.T) {
			f := newFx(t)
			in := NoteInput{Class: Structure, Title: "Act:1@v1", Body: "article", ArticleKeySet: clearFirst}
			_, _, e := f.CreateNote(ctx, f.p("ana"), f.pid["fakture"], "create", in)
			f.ok(e)
			in.ArticleKeySet = !clearFirst
			if _, _, e = f.CreateNote(ctx, f.p("ana"), f.pid["fakture"], "create", in); e != ErrIdempotency {
				t.Fatal("omitted and cleared key replayed", e)
			}
		})
	}
}

func TestGraphArticleDirectWrites(t *testing.T) {
	f := newFx(t)
	project := f.pid["fakture"]
	key := "ZZavar-1:543b.2@NPB3"
	in := NoteInput{Class: Structure, Title: "Article heading", Body: "first body", ArticleKey: key}
	n, _, e := f.CreateNote(ctx, f.p("ana"), project, "direct", in)
	f.ok(e)
	data := strings.Replace(graphFixture(t), `"key":"repo:one","kind":"class"`, `"key":"`+key+`","kind":"article"`, 1)
	data = strings.ReplaceAll(data, `"repo:one"`, `"`+key+`"`)
	_, e = f.ImportGraph(ctx, project, "r1", strings.NewReader(data))
	f.ok(e)
	check := func(status, body string) {
		t.Helper()
		r, e := f.GraphQuery(ctx, f.p("ana"), project, "entity", key, "")
		f.ok(e)
		if r.Article == nil || r.Article.Status != status {
			t.Fatalf("article: %+v", r.Article)
		}
		if status == "resolved" && (len(r.Article.Notes) != 1 || r.Article.Notes[0].ID != n.ID || r.Article.Notes[0].Revision != n.Revision || r.Article.Notes[0].Body != body) {
			t.Fatalf("stale binding: %+v", r.Article)
		}
	}
	check("resolved", in.Body)
	if _, _, e = f.CreateNote(ctx, f.p("ana"), project, "conflict", in); e == nil {
		t.Fatal("conflicting create succeeded")
	}
	other, _, e := f.CreateNote(ctx, f.p("ana"), project, "other", NoteInput{Class: Structure, Title: "Other", Body: "other"})
	f.ok(e)
	if _, e = f.UpdateNote(ctx, f.p("ana"), project, other.ID, other.Revision, in); e == nil {
		t.Fatal("conflicting edit succeeded")
	}
	unchanged, e := f.GetNote(ctx, f.p("ana"), project, other.ID)
	f.ok(e)
	if unchanged.Revision != other.Revision || unchanged.Body != other.Body || unchanged.ArticleKey != "" {
		t.Fatal("conflicting edit was not rolled back", unchanged)
	}
	in.ArticleKey, in.Body = "", "second body" // An older editor preserves the key.
	n, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, in)
	f.ok(e)
	check("resolved", in.Body)
	in.ArticleKeySet, in.Title = true, key // Explicit removal overrides even an exact-key title.
	n, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, in)
	f.ok(e)
	check("not_found", "")
	in.ArticleKey = key
	n, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, in)
	f.ok(e)
	check("resolved", in.Body)
	in.Class, in.ArticleKey = Data, ""
	n, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, in)
	f.ok(e)
	if n.ArticleKey != "" {
		t.Fatal("class change retained key", n)
	}
	check("not_found", "")
	in.Class, in.ArticleKey = Structure, key
	if _, _, e = f.CreateNote(ctx, f.p("eva"), project, "reader", in); e != ErrForbidden {
		t.Fatal("reader bound a key directly", e)
	}
	if _, e = f.UpdateNote(ctx, f.p("eva"), project, other.ID, other.Revision, in); e != ErrForbidden {
		t.Fatal("reader edited a binding directly", e)
	}
	if _, e = f.UpdateNote(ctx, f.p("bor"), project, other.ID, other.Revision, in); e != ErrForbidden {
		t.Fatal("developer bound a key on a colleague's note", e)
	}
}

func TestGraphArticleReviewedMembershipAndInvalidation(t *testing.T) {
	for _, key := range []string{"ZZavar-1:545.2@NPB3", "ZZavar-1:543b.2@NPB3"} {
		t.Run(key, func(t *testing.T) {
			for _, explicit := range []bool{false, true} {
				t.Run(fmt.Sprint(explicit), func(t *testing.T) {
					testGraphArticleReviewedMembershipAndInvalidation(t, key, explicit)
				})
			}
		})
	}
}

func TestGraphArticleExplicitValidationAndReviewVersion(t *testing.T) {
	f := newFx(t)
	project := f.pid["fakture"]
	in := NoteInput{Class: Structure, Title: "ZZavar-1 545 Heading", Body: "article", ArticleKey: "ZZavar-1:543b.2@NPB3"}
	for i, bad := range []NoteInput{
		{Class: Data, Title: in.Title, Body: in.Body, ArticleKey: in.ArticleKey},
		{Class: Private, Title: in.Title, Body: in.Body, ArticleKey: in.ArticleKey},
		{Class: Structure, Title: in.Title, Body: in.Body, ArticleKey: "not a key"},
		{Class: Structure, Title: in.Title, Body: in.Body, ArticleKey: "Act:1@" + strings.Repeat("v", 512)},
	} {
		if _, _, e := f.CreateNote(ctx, f.p("ana"), project, fmt.Sprint("bad", i), bad); e == nil {
			t.Fatal("created invalid article", bad)
		}
		if _, _, e := f.Submit(ctx, f.p("ana"), project, fmt.Sprint("bad", i), SubmissionInput{NoteInput: bad}); e == nil {
			t.Fatal("submitted invalid article", bad)
		}
	}
	n, _, e := f.CreateNote(ctx, f.p("ana"), project, "direct", in)
	f.ok(e)
	if n.ArticleKey != in.ArticleKey {
		t.Fatal("lost article metadata", n)
	}
	changed := in
	changed.ArticleKey = "ZZavar-1:545@NPB3"
	if _, _, e = f.CreateNote(ctx, f.p("ana"), project, "direct", changed); e != ErrIdempotency {
		t.Fatal("article metadata escaped idempotency hash", e)
	}
	r, e := f.resolveGraphArticle(ctx, f.p("ana"), in.ArticleKey)
	f.ok(e)
	if r.Status != "resolved" {
		t.Fatal("direct binding missing", r)
	}
	v, _, e := f.Submit(ctx, f.p("ana"), project, "review-key", SubmissionInput{NoteInput: in, Replaces: n.ID, Revision: n.Revision})
	f.ok(e)
	seen := f.seen(v.ID)
	if _, e = f.db.Exec(`UPDATE kb_submissions SET article_key=? WHERE id=?`, "ZZavar-1:545@NPB3", v.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = f.ReviewSubmission(ctx, v.ID, true, "", seen); e != ErrSubmissionChanged {
		t.Fatal("article metadata escaped review hash", e)
	}
	v, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
	f.ok(e)
	in.ArticleKey, in.ArticleKeySet = "", true
	n, e = f.UpdateNote(ctx, f.p("ana"), project, v.NoteID, n.Revision+1, in)
	f.ok(e)
	var bindings int
	f.ok(f.DB().QueryRow(`SELECT count(*) FROM kb_article_keys WHERE note_id=?`, n.ID).Scan(&bindings))
	if bindings != 0 || n.ArticleKey != "" {
		t.Fatal("key removal kept a binding", bindings, n)
	}
}

func TestGraphArticleExplicitPrecedenceAndReviewedKeyRemoval(t *testing.T) {
	f := newFx(t)
	project := f.pid["fakture"]
	in := SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: "Alias:1@v1", ArticleKey: "Act:8a@v1", Body: "article"}}
	v, _, e := f.Submit(ctx, f.p("ana"), project, "explicit", in)
	f.ok(e)
	v, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
	f.ok(e)
	for key, status := range map[string]string{in.ArticleKey: "resolved", in.Title: "not_found"} {
		r, e := f.resolveGraphArticle(ctx, f.p("ana"), key)
		f.ok(e)
		if r.Status != status {
			t.Fatal(key, r)
		}
	}
	in.Replaces, in.Revision = v.NoteID, 1
	in.ArticleKey, in.Title, in.ArticleKeySet = "", "Human heading", true
	v, _, e = f.Submit(ctx, f.p("ana"), project, "remove-key", in)
	f.ok(e)
	v, e = f.ReviewSubmission(ctx, v.ID, true, "", f.seen(v.ID))
	f.ok(e)
	r, e := f.resolveGraphArticle(ctx, f.p("ana"), "Act:8a@v1")
	f.ok(e)
	var bindings int
	f.ok(f.DB().QueryRow(`SELECT count(*) FROM kb_article_keys WHERE note_id=?`, v.NoteID).Scan(&bindings))
	if r.Status != "not_found" || bindings != 0 {
		t.Fatal("reviewed removal kept a binding", r, bindings)
	}
}

func testGraphArticleReviewedMembershipAndInvalidation(t *testing.T, key string, explicit bool) {
	f := newFx(t)
	project := f.pid["fakture"]
	in := SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: key, Body: "reviewed article"}}
	if explicit {
		in.Title, in.ArticleKey = "ZZavar-1 545 Heading", key
	}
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
	// An authorized direct edit refreshes the binding.
	n, e := f.GetNote(ctx, f.p("ana"), project, v.NoteID)
	f.ok(e)
	_, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, NoteInput{Class: Structure, Title: key, Body: "direct edit"})
	f.ok(e)
	r, e = f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "resolved" {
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
	withdrawal.ArticleKey = ""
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

// Catches: a retry of an identical replacement being refused after the replaced note's key changed (the inherited key is not part of the request).
func TestSubmitRetryIgnoresInheritedArticleKey(t *testing.T) {
	f := newFx(t)
	project := f.pid["fakture"]
	n, _, e := f.CreateNote(ctx, f.p("ana"), project, "n", NoteInput{Class: Structure, Title: "Heading", Body: "article", ArticleKey: "Act:1@v1"})
	f.ok(e)
	req := SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: "Heading", Body: "changed"}, Replaces: n.ID, Revision: n.Revision}
	v, _, e := f.Submit(ctx, f.p("ana"), project, "retry", req)
	f.ok(e)
	if v.ArticleKey != "Act:1@v1" {
		t.Fatal("key not inherited", v.ArticleKey)
	}
	n = f.edit("ana", project, n, "edited")
	if _, e = f.db.Exec(`UPDATE notes SET article_key='Act:2@v1' WHERE id=?`, n.ID); e != nil {
		t.Fatal(e)
	}
	again, replay, e := f.Submit(ctx, f.p("ana"), project, "retry", req)
	if e != nil || !replay || again.ID != v.ID {
		t.Fatal("retry not replayed", e, replay)
	}
}

// Catches: an omitted article key and an explicit empty one (which clears) hashing alike under one idempotency key.
func TestSubmitIdempotencyDistinguishesOmittedAndEmptyArticleKey(t *testing.T) {
	for _, emptyFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("emptyFirst=", emptyFirst), func(t *testing.T) {
			f := newFx(t)
			project := f.pid["fakture"]
			n, _, e := f.CreateNote(ctx, f.p("ana"), project, "n", NoteInput{Class: Structure, Title: "Heading", Body: "article"})
			f.ok(e)
			omitted := SubmissionInput{NoteInput: NoteInput{Class: Structure, Title: "Heading", Body: "changed"}, Replaces: n.ID, Revision: n.Revision}
			empty := omitted
			empty.ArticleKeySet = true
			first, second := omitted, empty
			if emptyFirst {
				first, second = empty, omitted
			}
			v, _, e := f.Submit(ctx, f.p("ana"), project, "k", first)
			f.ok(e)
			if _, _, e = f.Submit(ctx, f.p("ana"), project, "k", second); e != ErrIdempotency {
				t.Fatal("changed payload not refused", e)
			}
			again, replay, e := f.Submit(ctx, f.p("ana"), project, "k", first)
			if e != nil || !replay || again.ID != v.ID {
				t.Fatal("identical retry not replayed", e, replay)
			}
		})
	}
}

func TestBundleCarriesArticleKey(t *testing.T) {
	key := "ZZavar-1:543b.2@NPB3"
	src := newFx(t)
	team, e := src.CreateTeam(ctx, "Team")
	src.ok(e)
	src.ok(src.AddTeamProject(ctx, team.ID, src.pid["fakture"]))
	_, _, e = src.CreateNote(ctx, src.p("ana"), src.pid["fakture"], "k", NoteInput{Class: Structure, Title: "Heading", Body: "article body", ArticleKey: key})
	src.ok(e)
	file := filepath.Join(t.TempDir(), "bundle.zip")
	src.ok(src.ExportBundle(ctx, BundleExport{Team: "team", Path: file}))
	for _, conflict := range []bool{false, true} {
		dst := newFx(t)
		var holder Note
		if conflict {
			holder, _, e = dst.CreateNote(ctx, dst.p("ana"), dst.pid["fakture"], "h", NoteInput{Class: Structure, Title: "Holder", Body: "mine", ArticleKey: key})
			dst.ok(e)
		}
		rep, e := dst.ImportBundle(ctx, BundleImport{Path: file, Source: "remote", Adopt: adoptExisting(t, dst.Store, file)})
		dst.ok(e)
		var id int64
		var got string
		dst.ok(dst.DB().QueryRow(`SELECT id,article_key FROM notes WHERE title='Heading'`).Scan(&id, &got))
		r, e := dst.resolveGraphArticle(ctx, dst.p("ana"), key)
		dst.ok(e)
		if !conflict {
			if got != key || r.Status != "resolved" || len(r.Notes) != 1 || r.Notes[0].ID != id {
				t.Fatal("key not carried", got, r)
			}
			continue
		}
		if got != "" || r.Status != "resolved" || len(r.Notes) != 1 || r.Notes[0].ID != holder.ID || !strings.Contains(strings.Join(rep.Lines, "\n"), "conflict") {
			t.Fatal("conflict took over or was silent", got, r, rep.Lines)
		}
	}
}

func TestRestoreKeepsArticleKeyReserved(t *testing.T) {
	f := newFx(t)
	project := f.pid["fakture"]
	key := "ZZavar-1:543b.2@NPB3"
	n, _, e := f.CreateNote(ctx, f.p("ana"), project, "k", NoteInput{Class: Structure, Title: "Heading", Body: "first", ArticleKey: key})
	f.ok(e)
	n, e = f.UpdateNote(ctx, f.p("ana"), project, n.ID, n.Revision, NoteInput{Class: Structure, Title: "Heading", Body: "second"})
	f.ok(e)
	admin := f.p("fani")
	_, e = f.RestoreNote(ctx, &admin, project, n.ID, 1, n.Revision, Structure)
	f.ok(e)
	if _, _, e = f.CreateNote(ctx, f.p("bor"), project, "steal", NoteInput{Class: Structure, Title: "Thief", Body: "x", ArticleKey: key}); e == nil {
		t.Fatal("restore freed the key")
	}
	r, e := f.resolveGraphArticle(ctx, f.p("ana"), key)
	f.ok(e)
	if r.Status != "resolved" || len(r.Notes) != 1 || r.Notes[0].ID != n.ID || r.Notes[0].Body != "first" {
		t.Fatal(r)
	}
}

func TestMarkdownRoundTripKeepsArticleKey(t *testing.T) {
	f := newFx(t)
	key := "ZZavar-1:543b.2@NPB3"
	n, _, e := f.CreateNote(ctx, f.p("ana"), f.pid["fakture"], "k", NoteInput{Class: Structure, Title: "Heading", Body: "first", ArticleKey: key})
	f.ok(e)
	n, e = f.GetNote(ctx, f.p("ana"), f.pid["fakture"], n.ID)
	f.ok(e)
	md := string(Markdown(n, ""))
	res, e := f.ImportMarkdown(ctx, f.p("cene"), f.pid["eureko"], MarkdownInput{Markdown: md, Path: "a.md"})
	f.ok(e)
	check := func(body string) {
		t.Helper()
		got, e := f.GetNote(ctx, f.p("cene"), f.pid["eureko"], res.NoteID)
		f.ok(e)
		r, e := f.resolveGraphArticle(ctx, f.p("cene"), key)
		f.ok(e)
		if got.ArticleKey != key || r.Status != "resolved" || len(r.Notes) != 1 || r.Notes[0].ID != res.NoteID || r.Notes[0].Body != body {
			t.Fatal("key lost", got.ArticleKey, r)
		}
	}
	check("first")
	// A later import of the same entry without the key keeps it, as an edit does.
	res2, e := f.ImportMarkdown(ctx, f.p("cene"), f.pid["eureko"], MarkdownInput{Markdown: strings.TrimSuffix(strings.Replace(md, "article_key: \""+key+"\"\n", "", 1), "first") + "changed", Path: "a.md"})
	f.ok(e)
	if res2.NoteID != res.NoteID || res2.Action != "merge" {
		t.Fatal(res2)
	}
	check("changed")
}

func TestArticleKeyRefusesControlAndInvisibleCharacters(t *testing.T) {
	f := newFx(t)
	for _, key := range []string{"ZZavar-1:5@N\x1bPB3", "ZZavar-1:5@N‮PB3", "ZZavar-1:5@N\u0085PB3", "ZZavar-1:5@N​PB3"} {
		_, _, e := f.CreateNote(ctx, f.p("ana"), f.pid["fakture"], "k", NoteInput{Class: Structure, Title: "H", Body: "b", ArticleKey: key})
		var inv ErrInvalid
		if !errors.As(e, &inv) {
			t.Fatalf("%q accepted: %v", key, e)
		}
	}
}

func TestSubmitImportReplacementKeepsArticleKey(t *testing.T) {
	f := newFx(t)
	key := "ZZavar-1:543b.2@NPB3"
	n, _, e := f.CreateNote(ctx, f.p("ana"), f.pid["fakture"], "k", NoteInput{Class: Structure, Title: "Heading", Body: "first", ArticleKey: key})
	f.ok(e)
	n, e = f.GetNote(ctx, f.p("ana"), f.pid["fakture"], n.ID)
	f.ok(e)
	md := string(Markdown(n, ""))
	res, e := f.ImportMarkdown(ctx, f.p("cene"), f.pid["eureko"], MarkdownInput{Markdown: md, Path: "a.md"})
	f.ok(e)
	changed := strings.TrimSuffix(strings.Replace(md, "article_key: \""+key+"\"\n", "", 1), "first") + "changed"
	sub, e := f.ImportMarkdown(ctx, f.p("cene"), f.pid["eureko"], MarkdownInput{Markdown: changed, Path: "a.md", Submit: true})
	f.ok(e)
	if sub.SubmissionID == 0 {
		t.Fatal(sub)
	}
	var stored string
	f.ok(f.DB().QueryRow(`SELECT article_key FROM kb_submissions WHERE id=?`, sub.SubmissionID).Scan(&stored))
	if stored != key {
		t.Fatal("submission lost the key", stored)
	}
	// Editing the submission by a second import keeps it as well.
	sub, e = f.ImportMarkdown(ctx, f.p("cene"), f.pid["eureko"], MarkdownInput{Markdown: changed + "!", Path: "a.md", Submit: true})
	f.ok(e)
	f.ok(f.DB().QueryRow(`SELECT article_key FROM kb_submissions WHERE id=?`, sub.SubmissionID).Scan(&stored))
	if stored != key {
		t.Fatal("merged submission lost the key", stored)
	}
	_, e = f.ReviewSubmission(ctx, sub.SubmissionID, true, "", f.seen(sub.SubmissionID))
	f.ok(e)
	got, e := f.GetNote(ctx, f.p("cene"), f.pid["eureko"], res.NoteID)
	f.ok(e)
	r, e := f.resolveGraphArticle(ctx, f.p("cene"), key)
	f.ok(e)
	if got.ArticleKey != key || r.Status != "resolved" || len(r.Notes) != 1 || r.Notes[0].ID != res.NoteID || r.Notes[0].Body != "changed!" {
		t.Fatal("key lost", got.ArticleKey, r)
	}
	if _, _, e = f.CreateNote(ctx, f.p("cene"), f.pid["eureko"], "steal", NoteInput{Class: Structure, Title: "Thief", Body: "x", ArticleKey: key}); e == nil {
		t.Fatal("key was free")
	}
}
