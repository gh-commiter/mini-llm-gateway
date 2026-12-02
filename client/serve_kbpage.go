package main

// The knowledge-base page (#197): a member reads ONE project's notes in a browser. The browser never talks to the gateway: the
// member's own minigw runs a relay on 127.0.0.1 (kb_open.go) that holds the browser session and asks these member routes over
// its encrypted channel, with its device key and token, like every other member command. So every page is one more member
// request: the device, its approval, its user and that user's rights on the project are checked again each time, through
// the same core reads the CLI uses (kb search, note list, note read, note history), and they count against the same read limit.
//
//	GET /minigw/v1/projects/{id}/kb/page[?q=…|?after=…]       the note list, or the search results for q
//	GET /minigw/v1/projects/{id}/kb/page/notes/{note}[?rev=n] one note (or one saved revision) and its history
//
// The relay sends X-Minigw-Page-Nonce (the style nonce of its CSP) and X-Minigw-Page-Token (its logout token); both are
// only echoed into the page. Everything a member or a model wrote is escaped by html/template and shown as plain text.

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"minigw/core"
	"minigw/coreapi"
)

var (
	kbPagePath   = regexp.MustCompile(`^/minigw/v1/projects/([1-9][0-9]{0,17})/kb/page(?:/notes/([1-9][0-9]{0,17}))?$`)
	kbPageSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)
)

const (
	kbPageNonceHeader = "X-Minigw-Page-Nonce"
	kbPageTokenHeader = "X-Minigw-Page-Token"
	kbPageEventHeader = "X-Minigw-Page-Event" // "link" (the relay started) or "session" (the browser signed in): one history row each
)

// kbPageCSP: nothing but the page's own style; forms only to the relay itself.
func kbPageCSP(nonce string) string {
	return "default-src 'none'; style-src 'nonce-" + nonce + "'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
}

type kbPageNote struct {
	ID                                         int64
	Href, Title, Class, Kind, From, When, Text string
}

type kbPageData struct {
	Nonce, Token, Home, Logout   string
	Project, Slug, User, Query   string
	Notes                        []kbPageNote
	Next, Info, Error            string
	Note                         *kbPageNote
	Author, Revision, Hidden     string
	History                      []kbPageNote
	Search, NoteView, ShowsOlder bool
}

// kbPageHTTP serves the page routes; it runs after projectHTTP's token, run-port and agent-peer checks.
func (s *server) kbPageHTTP(w http.ResponseWriter, r *req, c coreapi.Context, m []string) int {
	nonce, token := r.h(kbPageNonceHeader), r.h(kbPageTokenHeader)
	if r.Method != "GET" || !kbPageSecret.MatchString(nonce) || !kbPageSecret.MatchString(token) {
		return writeAPI(w, r.rid, coreapi.Response{Status: 400, Header: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"error":{"message":"the page is only served to minigw kb open","type":"invalid"}}`)})
	}
	ctx := context.WithValue(r.Context(), reqCtxKey{}, r)
	pid, nid := m[1], m[2]
	base := projectsPrefix + "/" + pid
	d := kbPageData{Nonce: nonce, Token: token, Home: "kb", Logout: "logout", NoteView: nid != ""}
	if d.NoteView {
		d.Home, d.Logout = "../../kb", "../../logout"
	}
	get := func(path, query string, v any) int {
		res := s.api.Handle(ctx, c, coreapi.Request{Method: "GET", Path: path, RawQuery: query, Header: http.Header{}})
		if res.Status == 200 && json.Unmarshal(res.Body, v) != nil {
			return 500
		}
		if res.Status == 429 {
			w.Header().Set("Retry-After", res.Header.Get("Retry-After"))
		}
		return res.Status
	}
	// The project first, on every page: membership, device and user are checked here; an archived project closes the page.
	var pr coreapi.ProjectJSON
	if st := get(base, "", &pr); st != 200 {
		return s.kbPageError(w, r, d, st)
	}
	if pr.Archived {
		return s.kbPageError(w, r, d, 410)
	}
	d.Project, d.Slug, d.User = core.ReviewText(oneLine(pr.Name)), pr.Slug, s.kbPageUser(r.Context(), c.DeviceID)
	if ev := r.h(kbPageEventHeader); ev == "link" || ev == "session" {
		if dev := r.conn.device; dev != nil {
			s.state.mark(dev.ID, r.conn.peer, "kb page "+ev+", project "+pid, time.Now()) // never the link, never a note
		}
	}
	q := r.URL.Query()
	switch {
	case d.NoteView:
		var n coreapi.NoteJSON
		if st := get(base+"/notes/"+nid, "", &n); st != 200 {
			return s.kbPageError(w, r, d, st)
		}
		body := ""
		if n.Body != nil {
			body = *n.Body
		}
		d.Note = &kbPageNote{ID: n.ID, Title: n.Title, Class: string(n.Class), Kind: n.EntryKind, From: noteFrom(n.Team, n.From, n.Upstream), When: n.Updated.UTC().Format("2006-01-02 15:04 UTC"), Text: body}
		d.Author, d.Revision = n.Author, strconv.FormatInt(n.Revision, 10)
		if n.Editor != "" {
			d.Author += " (last edited by " + n.Editor + ")"
		}
		var h core.NoteHistory
		if get(base+"/notes/"+nid+"/history", "", &h) == 200 {
			for _, v := range h.History {
				d.History = append(d.History, kbPageNote{Href: "?rev=" + strconv.FormatInt(v.Revision, 10), Title: v.Title, Class: string(v.Class),
					Kind: "revision " + strconv.FormatInt(v.Revision, 10), From: v.WrittenBy, When: v.Updated.UTC().Format("2006-01-02 15:04 UTC")})
			}
		}
		if rev := q.Get("rev"); rev != "" {
			if _, err := strconv.ParseUint(rev, 10, 53); err != nil {
				return s.kbPageError(w, r, d, 404)
			}
			var v core.NoteVersion
			if st := get(base+"/notes/"+nid+"/history/"+rev, "", &v); st != 200 {
				return s.kbPageError(w, r, d, st)
			}
			text := ""
			if v.Body != nil {
				text = *v.Body
			}
			d.ShowsOlder = true
			d.Note.Title, d.Note.Class, d.Note.When, d.Note.Text = v.Title, string(v.Class), v.Updated.UTC().Format("2006-01-02 15:04 UTC"), text
			d.Author, d.Revision = v.WrittenBy, rev+" (an older revision; the current one is "+d.Revision+")"
		}
		clean := core.ReviewText(d.Note.Text)
		if gone := len([]rune(d.Note.Text)) - len([]rune(clean)); gone > 0 {
			d.Hidden = fmt.Sprintf("%d hidden or control characters were removed from this text.", gone)
		}
		d.Note.Text, d.Note.Title = clean, core.ReviewText(oneLine(d.Note.Title))
	case q.Get("q") != "":
		d.Search, d.Query = true, q.Get("q")
		var pg core.SearchPage
		if st := get(base+"/kb/search", "q="+url.QueryEscape(d.Query), &pg); st != 200 {
			return s.kbPageError(w, r, d, st)
		}
		for _, v := range pg.Hits {
			d.Notes = append(d.Notes, kbPageNote{ID: v.ID, Href: "kb/notes/" + strconv.FormatInt(v.ID, 10), Title: core.ReviewText(oneLine(v.Title)), Class: string(v.Class),
				Kind: v.EntryKind, From: noteFrom(v.Team, v.From, ""), When: v.Updated.UTC().Format("2006-01-02 15:04 UTC"), Text: core.ReviewText(v.Snippet)})
		}
		d.Info = core.ReviewText(pg.Note)
	default:
		var pg struct {
			Notes []coreapi.NoteJSON
			Next  string
		}
		query := ""
		if after := q.Get("after"); after != "" {
			query = "after=" + url.QueryEscape(after)
		}
		if st := get(base+"/notes", query, &pg); st != 200 {
			return s.kbPageError(w, r, d, st)
		}
		for _, n := range pg.Notes {
			d.Notes = append(d.Notes, kbPageNote{ID: n.ID, Href: "kb/notes/" + strconv.FormatInt(n.ID, 10), Title: core.ReviewText(oneLine(n.Title)), Class: string(n.Class),
				Kind: n.EntryKind, From: noteFrom(n.Team, n.From, n.Upstream), When: n.Updated.UTC().Format("2006-01-02 15:04 UTC")})
		}
		if pg.Next != "" {
			d.Next = "kb?after=" + url.QueryEscape(pg.Next)
		}
	}
	return kbPageWrite(w, 200, d)
}

// noteFrom: where a note or hit lives when it is not the project itself (a team's notes, a project depended on, a mirror).
func noteFrom(team, from, upstream string) string {
	switch {
	case from != "":
		return core.ReviewText(oneLine(from))
	case team != "":
		return "team:" + core.ReviewText(oneLine(team))
	case upstream != "":
		return "hub:" + core.ReviewText(oneLine(upstream))
	}
	return ""
}

// kbPageUser: the member's name, for the header only (asked after a core read let the request through).
func (s *server) kbPageUser(ctx context.Context, device string) string {
	st := s.core
	if st == nil {
		return ""
	}
	uid, _ := st.BoundUser(ctx, device)
	us, _ := st.ListUsers(ctx)
	for _, u := range us {
		if u.ID == uid {
			return core.ReviewText(oneLine(u.Name))
		}
	}
	return ""
}

func (s *server) kbPageError(w http.ResponseWriter, r *req, d kbPageData, status int) int {
	switch status {
	case 403:
		d.Error = "You have no access to this project now (your membership, your device or your user changed). Sign out and ask the project's admin."
	case 404:
		d.Error = "Not found, or not visible to you."
	case 410:
		status, d.Error = 403, "The project is archived: its knowledge-base page is closed."
	case 429:
		d.Error = "Too many reads in a short time: wait " + w.Header().Get("Retry-After") + " seconds and reload."
	case 503:
		d.Error = "The gateway's project store is not available."
	default:
		d.Error = "The gateway could not answer this page (HTTP " + strconv.Itoa(status) + ")."
	}
	d.Notes, d.Note, d.History = nil, nil, nil
	return kbPageWrite(w, status, d)
}

func kbPageWrite(w http.ResponseWriter, status int, d kbPageData) int {
	var b strings.Builder
	if err := kbPageTemplate.Execute(&b, d); err != nil {
		return writeError(w, "", 500, "page")
	}
	h := w.Header()
	h.Set("Content-Security-Policy", kbPageCSP(d.Nonce))
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	return writeStatus(w, status, "text/html; charset=utf-8", []byte(b.String()))
}

var kbPageTemplate = template.Must(template.New("kb").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer"><title>Knowledge base: {{.Slug}}</title>
<style nonce="{{.Nonce}}">
body{font:15px/1.5 system-ui,sans-serif;margin:0 auto;max-width:60rem;padding:0 1rem 3rem;color:#1d1d1f;background:#fff}
@media (prefers-color-scheme:dark){body{color:#e8e8ed;background:#1c1c1e}a{color:#6cb4ff}.m{color:#a1a1a6}pre{background:#2c2c2e}}
header{display:flex;flex-wrap:wrap;align-items:baseline;justify-content:space-between;gap:.5rem;border-bottom:1px solid #8884;padding:.75rem 0}
h1{font-size:1.3rem;margin:0}h2{font-size:1.15rem;margin:1rem 0 .25rem}.m{color:#6e6e73;font-size:.9em}
ul{list-style:none;padding:0}li{padding:.5rem 0;border-bottom:1px solid #8882}
pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#f5f5f7;padding:.75rem;border-radius:6px;font:14px/1.45 ui-monospace,monospace}
form{margin:.75rem 0}input[type=search]{width:min(30rem,70%)}.e{color:#c00;font-weight:600}.w{color:#a60}
</style></head><body>
<header><div><h1>{{.Project}}</h1><span class="m">{{.Slug}} · knowledge base, read only{{if .User}} · signed in as {{.User}}{{end}}</span></div>
<form method="post" action="{{.Logout}}"><input type="hidden" name="token" value="{{.Token}}"><button type="submit">Sign out</button></form></header>
<form method="get" action="{{.Home}}"><input type="search" name="q" value="{{.Query}}" maxlength="256" placeholder="Search the notes"> <button type="submit">Search</button>{{if or .Search .NoteView}} <a href="{{.Home}}">All notes</a>{{end}}</form>
{{if .Error}}<p class="e">{{.Error}}</p>{{end}}
{{with .Note}}<article><h2>{{.Title}}</h2>
<p class="m">{{.Class}}{{if .Kind}} · {{.Kind}}{{end}} · by {{$.Author}} · {{.When}} · revision {{$.Revision}}{{if .From}} · from {{.From}}{{end}}</p>
{{if $.Hidden}}<p class="w">{{$.Hidden}}</p>{{end}}{{if $.ShowsOlder}}<p class="w">This is an older revision. <a href="?">Show the current one</a></p>{{end}}
<pre>{{.Text}}</pre></article>
{{if $.History}}<h2>Earlier revisions</h2><ul>{{range $.History}}<li><a href="{{.Href}}">{{.Kind}}</a> <span class="m">{{.When}} · {{.Class}} · written by {{.From}}</span><br>{{.Title}}</li>{{end}}</ul>{{end}}
{{end}}
{{if not .NoteView}}{{if not .Error}}{{if .Search}}<h2>Results for “{{.Query}}”</h2>{{else}}<h2>Notes</h2>{{end}}
{{if .Notes}}<ul>{{range .Notes}}<li><a href="{{.Href}}">{{.Title}}</a> <span class="m">#{{.ID}} · {{.Class}}{{if .Kind}} · {{.Kind}}{{end}} · {{.When}}{{if .From}} · from {{.From}}{{end}}</span>{{if .Text}}<br><span>{{.Text}}</span>{{end}}</li>{{end}}</ul>
{{else}}<p class="m">{{if .Search}}No hits.{{else}}No notes yet.{{end}}</p>{{end}}
{{if .Info}}<p class="m">{{.Info}}</p>{{end}}{{if .Next}}<p><a href="{{.Next}}">More notes</a></p>{{end}}{{end}}{{end}}
</body></html>
`))
