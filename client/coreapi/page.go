package coreapi

// The knowledge-base page (#197): a member reads ONE project's notes in a browser. The browser never talks to the gateway: the
// member's own minigw runs a relay on 127.0.0.1 (kb_open.go) that holds the browser session and asks these member routes over
// its encrypted channel, with its device key and token, like every other member command. So every page is one more member
// request: the device, its approval, its user and that user's rights on the project are checked again each time, through
// the same core reads the CLI uses (kb search, note list, note read, note history), and they count against the same read limit.
//
//	GET /minigw/v1/projects/{id}/kb/page[?q=…|?after=…]       the note list, or the search results for q
//	GET /minigw/v1/projects/{id}/kb/page/notes/{note}[?rev=n] one note (or one saved revision) and its history
//
// The relay sends X-Minigw-Page-Nonce (the style nonce of its CSP), X-Minigw-Page-Token (its logout token) and
// X-Minigw-Page-Lang (sl or en); they are only echoed into the page. Everything a member or a model wrote is escaped by
// html/template and shown as plain text, without hidden or control characters.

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
	"unicode"

	"minigw/core"
)

var (
	KBPagePath   = regexp.MustCompile(`^/minigw/v1/projects/([1-9][0-9]{0,17})/kb/page(?:/notes/([1-9][0-9]{0,17})|/graph/(entity|search|impact|trace))?$`)
	kbPageSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)
)

const (
	kbPageNonceHeader = "X-Minigw-Page-Nonce"
	kbPageTokenHeader = "X-Minigw-Page-Token"
	kbPageLangHeader  = "X-Minigw-Page-Lang"
	// PageAuthorizedHeader: set on a page response once the member's rights on the project are proven (also when a later read
	// fails); the adapters record the page's link or session history event on it and strip it before the client sees it.
	PageAuthorizedHeader = "X-Minigw-Page-Authorized"
)

// PageCSP: nothing but the page's own style; forms only to the relay itself; sandboxed (no meta refresh, no scripts).
func PageCSP(nonce string) string {
	return "default-src 'none'; style-src 'nonce-" + nonce + "'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'; sandbox allow-forms allow-same-origin"
}

type kbPageNote struct {
	ID                                         int64
	Href, Title, Class, Kind, From, When, Text string
}

type kbPageData struct {
	L                                    map[string]string
	Lang, Nonce, Token, Home, Logout     string
	Project, Slug, User, Query           string
	Notes                                []kbPageNote
	Next, Info, Error                    string
	Note                                 *kbPageNote
	Author, Revision, Hidden             string
	History                              []kbPageNote
	Search, NoteView, ShowsOlder, Mirror bool
	Graph, GraphCapable                  bool
	GraphKind, GraphValue, GraphRevision string
	GraphLabel                           string
	GraphDepth                           int
	Nodes                                []pageGraphNode
	Edges                                []pageGraphEdge
	LeftOut                              int
	GraphRows                            []string
}

// kbClean: one line of text from a member, a model or another gateway, as the page shows it (no hidden or control characters).
func kbClean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' {
			return ' '
		}
		if r < 0x20 || r >= 0x7f && r <= 0x9f || r == 0x2028 || r == 0x2029 || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	return core.ReviewText(s)
}

func kbWhen(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// kbPageHTTP serves the page routes; it runs after projectHTTP's token, run-port and agent-peer checks.
func (a *API) kbPageHTTP(w http.ResponseWriter, r *http.Request, c Context, m []string) int {
	nonce, token := r.Header.Get(kbPageNonceHeader), r.Header.Get(kbPageTokenHeader)
	if r.Method != "GET" || !kbPageSecret.MatchString(nonce) || !kbPageSecret.MatchString(token) {
		return pageAPI(w, Response{Status: 400, Header: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"error":{"message":"the page is only served to minigw kb open","type":"invalid"}}`)})
	}
	lang := "en"
	if r.Header.Get(kbPageLangHeader) == "sl" {
		lang = "sl"
	}
	ctx := r.Context()
	pid, nid := m[1], m[2]
	graph := m[3] != ""
	base := projectsPrefix + "/" + pid
	d := kbPageData{GraphCapable: r.Header.Get("X-Minigw-Page-Graph") == "1", Graph: graph, L: PageText(lang), Lang: lang, Nonce: nonce, Token: token, Home: "kb", Logout: "logout", NoteView: nid != ""}
	if d.NoteView || graph {
		d.Home, d.Logout = "../../kb", "../../logout"
	}
	get := func(path, query string, v any) int {
		res := a.Handle(ctx, c, Request{Method: "GET", Path: path, RawQuery: query, Header: http.Header{}})
		if res.Status == 200 && json.Unmarshal(res.Body, v) != nil {
			return 500
		}
		if res.Status == 429 {
			w.Header().Set("Retry-After", res.Header.Get("Retry-After"))
		}
		return res.Status
	}
	// The project first, on every page: membership, device and user are checked here; an archived project closes the page.
	var pr ProjectJSON
	if st := get(base, "", &pr); st != 200 {
		if graph && st == 404 {
			st = 403
		}
		return a.kbPageError(w, d, st)
	}
	if graph && pr.Role == "" {
		return a.kbPageError(w, d, 403)
	}
	if pr.Archived {
		return a.kbPageError(w, d, 410)
	}
	w.Header().Set(PageAuthorizedHeader, "1")
	d.Project, d.Slug, d.User = kbClean(pr.Name), kbClean(pr.Slug), a.kbPageUser(r.Context(), c.DeviceID)
	if graph && !d.GraphCapable {
		return kbPageWrite(w, 200, d)
	}
	q := r.URL.Query()
	switch {
	case graph:
		d.Graph, d.GraphKind = true, m[3]
		var result core.GraphResult
		if st := get(base+"/graph/"+m[3], r.URL.RawQuery, &result); st != 200 {
			return a.kbPageError(w, d, st)
		}
		d.GraphRevision = result.Revision.ID
		d.GraphValue = q.Get("key")
		if m[3] == "search" {
			d.GraphValue = q.Get("text")
		}
		d.GraphLabel = kbClean(d.GraphValue)
		d.GraphDepth = result.Depth
		fillPageGraph(&d, result)
	case d.NoteView:
		var n NoteJSON
		if st := get(base+"/notes/"+nid, "", &n); st != 200 {
			return a.kbPageError(w, d, st)
		}
		body := ""
		if n.Body != nil {
			body = *n.Body
		}
		d.Mirror = n.Upstream != ""
		d.Note = &kbPageNote{ID: n.ID, Title: n.Title, Class: kbClean(string(n.Class)), Kind: kbClean(n.EntryKind), From: noteFrom(n.Team, n.From, n.Upstream), When: kbWhen(n.Updated), Text: body}
		d.Author, d.Revision = kbClean(n.Author), strconv.FormatInt(n.Revision, 10)
		if n.Editor != "" {
			d.Author += " (" + fmt.Sprintf(d.L["editedBy"], kbClean(n.Editor)) + ")"
		}
		var h core.NoteHistory
		if !d.Mirror && get(base+"/notes/"+nid+"/history", "", &h) == 200 {
			for _, v := range h.History {
				d.History = append(d.History, kbPageNote{Href: "?rev=" + strconv.FormatInt(v.Revision, 10), Title: kbClean(v.Title), Class: kbClean(string(v.Class)),
					Kind: d.L["revision"] + " " + strconv.FormatInt(v.Revision, 10), From: kbClean(v.WrittenBy), When: kbWhen(v.Updated)})
			}
		}
		if rev := q.Get("rev"); rev != "" {
			if _, err := strconv.ParseUint(rev, 10, 53); err != nil {
				return a.kbPageError(w, d, 404)
			}
			var v core.NoteVersion
			if st := get(base+"/notes/"+nid+"/history/"+rev, "", &v); st != 200 {
				return a.kbPageError(w, d, st)
			}
			text := ""
			if v.Body != nil {
				text = *v.Body
			}
			d.ShowsOlder = true
			d.Note.Title, d.Note.Class, d.Note.Kind, d.Note.When, d.Note.Text = v.Title, kbClean(string(v.Class)), kbClean(v.EntryKind), kbWhen(v.Updated), text
			d.Author, d.Revision = kbClean(v.WrittenBy), fmt.Sprintf(d.L["olderOf"], rev, d.Revision)
		}
		clean := core.ReviewText(d.Note.Text)
		if gone := len([]rune(d.Note.Text)) - len([]rune(clean)); gone > 0 {
			d.Hidden = fmt.Sprintf(d.L["hidden"], gone)
		}
		d.Note.Text, d.Note.Title = clean, kbClean(d.Note.Title)
	case q.Get("q") != "":
		d.Search, d.Query = true, q.Get("q")
		var pg core.SearchPage
		if st := get(base+"/kb/search", "q="+url.QueryEscape(d.Query), &pg); st != 200 {
			return a.kbPageError(w, d, st)
		}
		for _, v := range pg.Hits {
			d.Notes = append(d.Notes, kbPageNote{ID: v.ID, Href: "kb/notes/" + strconv.FormatInt(v.ID, 10), Title: kbClean(v.Title), Class: kbClean(string(v.Class)),
				Kind: kbClean(v.EntryKind), From: noteFrom(v.Team, v.From, v.Upstream), When: kbWhen(v.Updated), Text: core.ReviewText(v.Snippet)})
		}
		d.Info = core.ReviewText(pg.Note)
	default:
		var pg struct {
			Notes []NoteJSON
			Next  string
		}
		query := ""
		if after := q.Get("after"); after != "" {
			query = "after=" + url.QueryEscape(after)
		}
		if st := get(base+"/notes", query, &pg); st != 200 {
			return a.kbPageError(w, d, st)
		}
		for _, n := range pg.Notes {
			d.Notes = append(d.Notes, kbPageNote{ID: n.ID, Href: "kb/notes/" + strconv.FormatInt(n.ID, 10), Title: kbClean(n.Title), Class: kbClean(string(n.Class)),
				Kind: kbClean(n.EntryKind), From: noteFrom(n.Team, n.From, n.Upstream), When: kbWhen(n.Updated)})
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
		return kbClean(from)
	case team != "":
		return "team:" + kbClean(team)
	case upstream != "":
		return "hub:" + kbClean(upstream)
	}
	return ""
}

// kbPageUser: the member's own name, for the header only (asked after a core read let the request through).
func (a *API) kbPageUser(ctx context.Context, device string) string {
	st := a.store()
	if st == nil {
		return ""
	}
	uid, _ := st.BoundUser(ctx, device)
	name, err := st.UserName(ctx, uid)
	if err != nil {
		return ""
	}
	return kbClean(name)
}

func (a *API) kbPageError(w http.ResponseWriter, d kbPageData, status int) int {
	switch status {
	case 403:
		d.Error = d.L["err403"]
	case 404:
		d.Error = d.L["err404"]
	case 410:
		status, d.Error = 403, d.L["errArchived"]
	case 429:
		d.Error = fmt.Sprintf(d.L["err429"], w.Header().Get("Retry-After"))
	case 503:
		d.Error = d.L["err503"]
	default:
		d.Error = fmt.Sprintf(d.L["errOther"], status)
	}
	d.Notes, d.Note, d.History = nil, nil, nil
	d.Nodes, d.Edges, d.GraphRows = nil, nil, nil
	return kbPageWrite(w, status, d)
}

func kbPageWrite(w http.ResponseWriter, status int, d kbPageData) int {
	var b strings.Builder
	if err := kbPageTemplate.Execute(&b, d); err != nil {
		return pageAPI(w, jsonErr(500, "internal", "Page rendering failed"))
	}
	h := w.Header()
	h.Set("Content-Security-Policy", PageCSP(d.Nonce))
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	return pageAPI(w, Response{Status: status, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}}, Body: []byte(b.String())})
}

var kbPageTemplate = template.Must(template.New("kb").Funcs(template.FuncMap{"graphHeight": func(n []pageGraphNode) int { return 40 + len(n)*28 }}).Parse(`<!doctype html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="same-origin"><title>{{.L.title}}: {{.Slug}}</title>
<style nonce="{{.Nonce}}">
body{font:15px/1.5 system-ui,sans-serif;margin:0 auto;max-width:60rem;padding:0 1rem 3rem;color:#1d1d1f;background:#fff}
@media (prefers-color-scheme:dark){body{color:#e8e8ed;background:#1c1c1e}a{color:#6cb4ff}.m{color:#a1a1a6}pre{background:#2c2c2e}}
header{display:flex;flex-wrap:wrap;align-items:baseline;justify-content:space-between;gap:.5rem;border-bottom:1px solid #8884;padding:.75rem 0}
h1{font-size:1.3rem;margin:0}h2{font-size:1.15rem;margin:1rem 0 .25rem}.m{color:#6e6e73;font-size:.9em}
ul{list-style:none;padding:0}li{padding:.5rem 0;border-bottom:1px solid #8882}
pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#f5f5f7;padding:.75rem;border-radius:6px;font:14px/1.45 ui-monospace,monospace}
form{margin:.75rem 0}input[type=search]{width:min(30rem,70%)}.e{color:#c00;font-weight:600}.w{color:#a60}
</style></head><body>
<header><div><h1>{{.Project}}</h1><span class="m">{{.Slug}} · {{.L.readOnly}}{{if .User}} · {{.L.signedInAs}} {{.User}}{{end}}</span></div>
<form method="post" action="{{.Logout}}"><input type="hidden" name="token" value="{{.Token}}"><button type="submit">{{.L.signOut}}</button></form></header>
{{if .GraphCapable}}<form method="get" action="{{.Home}}/graph/search"><input type="search" name="text" maxlength="256" placeholder="{{.L.searchGraph}}"> <button type="submit">{{.L.graph}}</button></form>{{else}}<p class="m">graph views need minigw 0.12.3 or newer</p>{{end}}
<form method="get" action="{{.Home}}"><input type="search" name="q" value="{{.Query}}" maxlength="256" placeholder="{{.L.searchHint}}"> <button type="submit">{{.L.search}}</button>{{if or .Search .NoteView .Graph}} <a href="{{.Home}}">{{.L.allNotes}}</a>{{end}}</form>
{{if .Error}}<p class="e">{{.Error}}</p>{{end}}
{{with .Note}}<article><h2>{{.Title}}</h2>
<p class="m">{{.Class}}{{if .Kind}} · {{.Kind}}{{end}} · {{$.L.by}} {{$.Author}} · {{.When}} · {{$.L.revision}} {{$.Revision}}{{if .From}} · {{$.L.from}} {{.From}}{{end}}</p>
{{if $.Mirror}}<p class="w">{{$.L.mirror}}</p>{{end}}{{if $.Hidden}}<p class="w">{{$.Hidden}}</p>{{end}}{{if $.ShowsOlder}}<p class="w">{{$.L.olderRevision}} <a href="?">{{$.L.showCurrent}}</a></p>{{end}}
<pre>{{.Text}}</pre></article>
{{if $.History}}<h2>{{$.L.earlier}}</h2><ul>{{range $.History}}<li><a href="{{.Href}}">{{.Kind}}</a> <span class="m">{{.When}} · {{.Class}} · {{$.L.writtenBy}} {{.From}}</span><br>{{.Title}}</li>{{end}}</ul>{{end}}
{{end}}
{{if and (not .NoteView) (not .Graph)}}{{if not .Error}}{{if .Search}}<h2>{{.L.resultsFor}} “{{.Query}}”</h2>{{else}}<h2>{{.L.notes}}</h2>{{end}}
{{if .Notes}}<ul>{{range .Notes}}<li><a href="{{.Href}}">{{.Title}}</a> <span class="m">#{{.ID}} · {{.Class}}{{if .Kind}} · {{.Kind}}{{end}} · {{.When}}{{if .From}} · {{$.L.from}} {{.From}}{{end}}</span>{{if .Text}}<br><span>{{.Text}}</span>{{end}}</li>{{end}}</ul>
{{else}}<p class="m">{{if .Search}}{{.L.noHits}}{{else}}{{.L.noNotes}}{{end}}</p>{{end}}
{{if .Info}}<p class="m">{{.Info}}</p>{{end}}{{if .Next}}<p><a href="{{.Next}}">{{.L.more}}</a></p>{{end}}{{end}}{{end}}
{{if and .Graph .GraphCapable}}{{if not .Error}}
<h2>{{.GraphKind}}: {{.GraphLabel}}</h2><p class="m">{{.L.revision}} {{.GraphRevision}}</p>
{{if ne .GraphKind "search"}}<p><a href="entity?key={{.GraphValue}}&revision={{.GraphRevision}}">{{.L.entity}}</a> · <a href="impact?key={{.GraphValue}}&revision={{.GraphRevision}}{{if .GraphDepth}}&depth={{.GraphDepth}}{{end}}">{{.L.impact}}</a> · <a href="trace?key={{.GraphValue}}&revision={{.GraphRevision}}{{if .GraphDepth}}&depth={{.GraphDepth}}{{end}}">{{.L.trace}}</a></p>{{end}}
<svg xmlns="http://www.w3.org/2000/svg" width="900" height="{{graphHeight .Nodes}}" role="img" aria-label="Graph">
{{range .Edges}}<line x1="30" y1="{{.Y1}}" x2="60" y2="{{.Y2}}" stroke="gray"/>{{end}}
{{range .Nodes}}<a href="{{.Href}}"><text x="70" y="{{.Y}}" fill="currentColor">{{.Label}}</text></a>{{end}}
</svg>
<p class="m">{{.LeftOut}} {{.L.leftOut}}</p>
{{range .GraphRows}}<pre>{{.}}</pre>{{end}}
{{end}}{{end}}
</body></html>
`))

// pageBuffer collects the renderer response before enforcing the helper frame budget.
type pageBuffer struct {
	header http.Header
	body   []byte
	status int
}

func (w *pageBuffer) Header() http.Header         { return w.header }
func (w *pageBuffer) WriteHeader(s int)           { w.status = s }
func (w *pageBuffer) Write(b []byte) (int, error) { w.body = append(w.body, b...); return len(b), nil }
func pageAPI(w http.ResponseWriter, r Response) int {
	for k, vs := range r.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(r.Status)
	_, _ = w.Write(r.Body)
	return r.Status
}
func (a *API) page(ctx context.Context, c Context, q Request, m []string) Response {
	r := &http.Request{Method: q.Method, Header: q.Header, URL: &url.URL{Path: q.Path, RawQuery: q.RawQuery}}
	r = r.WithContext(ctx)
	w := &pageBuffer{header: http.Header{}}
	a.kbPageHTTP(w, r, c, m)
	out := Response{Status: w.status, Header: w.header, Body: w.body}
	return a.pageResponse(out, q, m)
}

func (a *API) pageResponse(out Response, q Request, m []string) Response {
	// Body is base64 in the wire response; include headers and the largest request ID.
	b, err := json.Marshal(wireResponse{V: ProtocolVersion, ID: ^uint64(0), Response: out})
	if err != nil || len(b) > MaxFrame {
		w := &pageBuffer{header: http.Header{}}
		lang := "en"
		if q.Header.Get(kbPageLangHeader) == "sl" {
			lang = "sl"
		}
		d := kbPageData{GraphCapable: q.Header.Get("X-Minigw-Page-Graph") == "1", L: PageText(lang), Lang: lang, Nonce: q.Header.Get(kbPageNonceHeader), Token: q.Header.Get(kbPageTokenHeader), Home: "kb", Logout: "logout"}
		if m[2] != "" || m[3] != "" {
			d.Home, d.Logout = "../../kb", "../../logout"
		}
		a.kbPageError(w, d, 413)
		if out.Header.Get(PageAuthorizedHeader) != "" {
			w.Header().Set(PageAuthorizedHeader, "1")
		}
		return Response{Status: w.status, Header: w.header, Body: w.body}
	}
	return out
}
