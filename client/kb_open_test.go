package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"minigw/core"
	"minigw/coreapi"
)

// kbClock: the relay's clock, stepped by the tests (kbOpenNow).
type kbClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *kbClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *kbClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func useKBClock(t *testing.T) *kbClock {
	c := &kbClock{t: time.Now()}
	kbOpenNow = c.now
	t.Cleanup(func() { kbOpenNow = time.Now })
	return c
}

// kbRun: one running relay of user for project, asking the real gateway over its Noise tunnel.
type kbRun struct {
	t      *testing.T
	rl     *kbRelay
	link   string
	base   string // http://127.0.0.1:port/<prefix>/
	secret string
	cookie string
	host   string
}

func startKBRelay(t *testing.T, f *coreFx, user, project string) *kbRun {
	t.Helper()
	rl := newKBRelay(fmt.Sprintf("%s/%d/kb/page", apiProjects, f.pid[project]), func(path string, h map[string]string) (int, []byte, http.Header) {
		if h[kbPageGraphHeader] != "1" {
			t.Error("relay omitted graph capability", path)
		}
		var hdr []string
		for k, v := range h {
			hdr = append(hdr, k, v)
		}
		r := f.raw(f.dev[user], "tok", "GET", path, "", hdr...)
		return r.status, []byte(r.body), r.h
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: rl}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	link := rl.start(ln)
	base, secret, _ := strings.Cut(link, "#")
	return &kbRun{t: t, rl: rl, link: link, base: base, secret: secret, host: ln.Addr().String()}
}

type kbResp struct {
	status int
	body   string
	h      http.Header
}

// do sends one request to the relay; hdr pairs override the defaults (Host is the relay's own unless given).
func (k *kbRun) do(method, path, body string, hdr ...string) kbResp {
	k.t.Helper()
	rq, err := http.NewRequest(method, k.base+path, strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	if k.cookie != "" {
		rq.Header.Set("Cookie", kbOpenCookie+"="+k.cookie)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i] == "Host" {
			rq.Host = hdr[i+1]
		} else {
			rq.Header.Set(hdr[i], hdr[i+1])
		}
	}
	res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(rq)
	if err != nil {
		k.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return kbResp{res.StatusCode, string(b), res.Header}
}

func (k *kbRun) exchange(secret string) kbResp {
	k.t.Helper()
	return k.do("POST", "login", `{"t":"`+secret+`"}`, "Content-Type", "application/json", "Origin", "http://"+k.host)
}

// signIn exchanges the link's secret and keeps the cookie.
func (k *kbRun) signIn() kbResp {
	k.t.Helper()
	r := k.exchange(k.secret)
	if r.status != 200 {
		k.t.Fatalf("sign-in: %d %s", r.status, r.body)
	}
	for _, c := range (&http.Response{Header: r.h}).Cookies() {
		if c.Name == kbOpenCookie {
			k.cookie = c.Value
		}
	}
	return r
}

func (k *kbRun) page(path string) kbResp { k.t.Helper(); return k.do("GET", path, "") }

func (k *kbRun) ended() (int, bool) {
	select {
	case c := <-k.rl.done:
		return c, true
	case <-time.After(3 * time.Second):
		return 0, false
	}
}

var hrefID = regexp.MustCompile(`href="kb/notes/([0-9]+)"`)

func pageIDs(body string) []string {
	var out []string
	for _, m := range hrefID.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

func (f *coreFx) note(user, project string, class core.Class, title, body string) int64 {
	f.t.Helper()
	seq++
	n, _, err := f.s.core.CreateNote(t0, core.Principal{UserID: f.uid[user], DeviceID: devID(f.dev[user])}, f.pid[project], fmt.Sprint("kbo", seq), core.NoteInput{Class: class, Title: title, Body: body})
	f.ok(err)
	return n.ID
}

func (f *coreFx) sql(query string, args ...any) {
	f.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.s.cfgDir, "core", "core.db"))
	f.ok(err)
	defer db.Close()
	_, err = db.Exec(query, args...)
	f.ok(err)
}

// 1. The link: single use, 60 s, the project and the user it was made for, nothing for a non-member.
func TestKBOpenLinkSingleUseAndExpiry(t *testing.T) {
	clock := useKBClock(t)
	f := newCoreFx(t, nil)
	own := f.note("ana", "fakture", core.Structure, "own note", "fakture text")
	other := f.note("cene", "eureko", core.Data, "eureko data", "not for ana")
	k := startKBRelay(t, f, "ana", "fakture")
	if r := k.page("kb"); r.status != 401 || strings.Contains(r.body, "own note") {
		t.Fatalf("a page without a session: %d %s", r.status, r.body)
	}
	k.signIn()
	if r := k.page("kb"); r.status != 200 || !strings.Contains(r.body, "own note") || strings.Contains(r.body, "eureko data") {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	// Bound to the project: another project's note by id, by search, and paths outside the page.
	if r := k.page(fmt.Sprintf("kb/notes/%d", other)); r.status != 404 || strings.Contains(r.body, "not for ana") {
		t.Fatalf("another project's note: %d %s", r.status, r.body)
	}
	if r := k.page("kb?q=eureko"); r.status != 200 || strings.Contains(r.body, "not for ana") || len(pageIDs(r.body)) != 0 {
		t.Fatalf("search reached another project: %s", r.body)
	}
	if r := k.page(fmt.Sprintf("kb/notes/%d", own)); r.status != 200 || !strings.Contains(r.body, "fakture text") {
		t.Fatalf("own note: %d %s", r.status, r.body)
	}
	for _, p := range []string{"../minigw/v1/projects", "kb/notes", "kb/../../x", "kb/notes/1/history", "kb%2fnotes%2f1", "kb?project=2", "kb?q=a&after=b"} {
		if r := k.page(p); r.status == 200 {
			t.Fatalf("path %s served: %s", p, r.body)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		if r := k.do(m, "kb", "{}", "Origin", "http://"+k.host, "Content-Type", "application/json"); r.status != 405 {
			t.Fatalf("%s kb: %d", m, r.status)
		}
	}
	// Bound to the user: ana's cookie means nothing to bor's relay (another session, another run).
	b := startKBRelay(t, f, "bor", "fakture")
	b.cookie = k.cookie
	if r := b.page("kb"); r.status != 401 {
		t.Fatalf("ana's cookie on bor's relay: %d", r.status)
	}
	// A second exchange of the used secret is refused and ends the relay (code 2: someone else may have used the link).
	if r := k.exchange(k.secret); r.status != 401 {
		t.Fatalf("second exchange of the secret: %d %s", r.status, r.body)
	}
	if code, ok := k.ended(); !ok || code != 2 {
		t.Fatalf("relay after a second exchange: %d %v", code, ok)
	}
	if r := k.page("kb"); r.status != 401 {
		t.Fatalf("the session outlived a second exchange: %d", r.status)
	}
	// A wrong secret ends it too.
	wr := startKBRelay(t, f, "ana", "fakture")
	if r := wr.exchange("wrong" + wr.secret[5:]); r.status != 401 {
		t.Fatalf("a wrong secret: %d", r.status)
	}
	if code, ok := wr.ended(); !ok || code != 2 || wr.exchange(wr.secret).status != 401 {
		t.Fatalf("relay after a wrong secret: %d %v", code, ok)
	}
	// Expiry: an unused link is refused after 60 s and the relay ends with 1.
	clock.add(61 * time.Second)
	if r := b.exchange(b.secret); r.status != 401 {
		t.Fatalf("expired link: %d", r.status)
	}
	if code, ok := b.ended(); !ok || code != 1 {
		t.Fatalf("relay of an unused link: %d %v", code, ok)
	}
	// A non-member gets nothing: the probe is refused with the page's own 404.
	st, body, h, _ := newKBRelay(fmt.Sprintf("%s/%d/kb/page", apiProjects, f.pid["fakture"]), func(path string, hd map[string]string) (int, []byte, http.Header) {
		r := f.raw(f.dev["dana"], "tok", "GET", path, "", kbPageNonceHeader, hd[kbPageNonceHeader], kbPageTokenHeader, hd[kbPageTokenHeader])
		return r.status, []byte(r.body), r.h
	}).fetch("", "link", "en")
	if st != 404 || !strings.HasPrefix(h.Get("Content-Type"), "text/html") || strings.Contains(string(body), "own note") {
		t.Fatalf("non-member probe: %d %s", st, body)
	}
}

// 2. Rights follow the member on every request.
func TestKBOpenRightsFollowTheMember(t *testing.T) {
	useKBClock(t)
	for _, change := range []string{"member removed", "project archived", "device denied"} {
		t.Run(change, func(t *testing.T) {
			f := newCoreFx(t, nil)
			f.note("ana", "fakture", core.Structure, "kept-note", "x")
			k := startKBRelay(t, f, "ana", "fakture")
			k.signIn()
			if r := k.page("kb"); r.status != 200 {
				t.Fatal(r.status, r.body)
			}
			switch change {
			case "member removed":
				f.ok(f.s.core.RemoveMember(t0, f.pid["fakture"], f.uid["ana"]))
			case "project archived":
				f.ok(f.s.core.SetProjectArchived(t0, f.pid["fakture"], true))
			default:
				f.ok(f.s.update(func(c *serveConfig) error {
					c.Devices = slicesDeleteDevice(c.Devices, devID(f.dev["ana"]))
					return nil
				}))
			}
			if r := k.page("kb"); r.status != 403 && r.status != 404 || strings.Contains(r.body, "kept-note") {
				t.Fatalf("after %s: %d %s", change, r.status, r.body)
			}
		})
	}
}

func slicesDeleteDevice(ds []serveDevice, id string) []serveDevice {
	var out []serveDevice
	for _, d := range ds {
		if d.ID != id {
			out = append(out, d)
		}
	}
	return out
}

// 3. The page shows exactly what kb search and note list show that user.
func TestKBOpenVisibilityEqualsTheCLI(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	team, err := f.s.core.CreateTeam(t0, "acme")
	f.ok(err)
	f.ok(f.s.core.AddTeamMember(t0, team.ID, f.uid["ana"]))
	f.ok(f.s.core.AddTeamMember(t0, team.ID, f.uid["fani"]))
	f.ok(f.s.core.AddTeamProject(t0, team.ID, f.pid["fakture"]))
	f.ok(f.s.core.SetMember(t0, f.pid["eureko"], f.uid["ana"], core.Reader))
	f.ok(f.s.core.AddDepends(t0, f.pid["fakture"], f.pid["eureko"]))
	f.note("ana", "fakture", core.Structure, "alpha own", "alpha in the project")
	f.note("ana", "fakture", core.Private, "alpha mine", "alpha private of ana")
	f.note("bor", "fakture", core.Private, "alpha bor", "alpha private of bor")
	f.note("cene", "eureko", core.Structure, "alpha depended", "alpha of a dependency")
	seq++
	_, _, err = f.s.core.CreateNote(t0, core.Principal{UserID: f.uid["fani"], DeviceID: devID(f.dev["fani"])}, (1<<40)+team.ID, fmt.Sprint("kbo", seq), core.NoteInput{Class: core.Structure, Title: "alpha team", Body: "alpha of the team"})
	f.ok(err)
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	ids := func(body string, list string) []string {
		var v map[string][]struct{ ID int64 }
		json.Unmarshal([]byte(body), &v)
		var out []string
		for _, n := range v[list] {
			out = append(out, fmt.Sprint(n.ID))
		}
		sort.Strings(out)
		return out
	}
	cliSearch := f.call("ana", "GET", fmt.Sprintf("%s/%d/kb/search?q=alpha", projectsPrefix, f.pid["fakture"]), "")
	cliList := f.call("ana", "GET", f.notesURL("fakture"), "")
	want, got := ids(cliSearch.body, "hits"), pageIDs(k.page("kb?q=alpha").body)
	if len(want) < 4 || strings.Join(want, ",") != strings.Join(got, ",") {
		t.Fatalf("search: page %v, cli %v (%s)", got, want, cliSearch.body)
	}
	if page := k.page("kb?q=alpha").body; !strings.Contains(page, "from team:acme") || !strings.Contains(page, "from project:eureko") || strings.Contains(page, "alpha bor") {
		t.Fatalf("search page sources: %s", page)
	}
	want, got = ids(cliList.body, "notes"), pageIDs(k.page("kb").body)
	if len(want) < 2 || strings.Join(want, ",") != strings.Join(got, ",") {
		t.Fatalf("list: page %v, cli %v", got, want)
	}
	for _, id := range ids(cliSearch.body, "hits") { // every hit opens (team and dependency notes too)
		if r := k.page("kb/notes/" + id); r.status != 200 {
			t.Fatalf("hit %s: %d", id, r.status)
		}
	}
}

// 4. Text of others is served escaped, with the headers; asserted on the raw bytes.
func TestKBOpenUntrustedContentIsEscaped(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	id := f.note("ana", "fakture", core.Data, "plain", "plain")
	hostile := "<script>alert(1)</script> <img src=x onerror=alert(2)> <a href=\"javascript:alert(3)\">click</a> &amp; &lt;b&gt; zero​width bidi‮flip \x1b[31mred\x1b[0m"
	f.sql(`UPDATE notes SET title=?, body=? WHERE id=?`, "<script>t()</script>‮", hostile, id)
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	for _, path := range []string{"kb", fmt.Sprintf("kb/notes/%d", id)} {
		r := k.page(path)
		if r.status != 200 {
			t.Fatal(path, r.status, r.body)
		}
		for _, bad := range []string{"<script", "<img", "href=\"javascript", "\x1b", "‮", "​", "onerror=alert(2)>"} {
			if strings.Contains(r.body, bad) {
				t.Fatalf("%s: raw %q in the page", path, bad)
			}
		}
		if !strings.Contains(r.body, "&lt;script&gt;t()&lt;/script&gt;") {
			t.Fatalf("%s: title not escaped: %s", path, r.body)
		}
		csp := r.h.Get("Content-Security-Policy")
		for _, v := range []string{"default-src 'none'", "style-src 'nonce-", "form-action 'self'", "base-uri 'none'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, v) || strings.Contains(csp, "script-src") {
				t.Fatalf("%s: CSP %q", path, csp)
			}
		}
		for key, want := range map[string]string{"Cache-Control": "no-store", "Referrer-Policy": "same-origin", "X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Content-Type": "text/html; charset=utf-8"} {
			if r.h.Get(key) != want {
				t.Fatalf("%s: %s = %q", path, key, r.h.Get(key))
			}
		}
		if r.h.Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("CORS header")
		}
		nonce := regexp.MustCompile(`style-src 'nonce-([^']+)'`).FindStringSubmatch(csp)
		if nonce == nil || !strings.Contains(r.body, `<style nonce="`+nonce[1]+`">`) {
			t.Fatalf("%s: style nonce does not match the CSP", path)
		}
	}
	r := k.page(fmt.Sprintf("kb/notes/%d", id))
	for _, want := range []string{"&lt;img src=x onerror=alert(2)&gt;", "javascript:alert(3)", "&amp;amp; &amp;lt;b&amp;gt;", "zerowidth", "[31mred", "hidden or control characters were removed"} {
		if !strings.Contains(strings.ReplaceAll(r.body, "&#34;", "\""), want) {
			t.Fatalf("note: %q missing: %s", want, r.body)
		}
	}
}

// 5. Sessions: idle, absolute, one per link, logout, gone with the relay, cookie attributes.
func TestKBOpenSessions(t *testing.T) {
	clock := useKBClock(t)
	f := newCoreFx(t, nil)
	k := startKBRelay(t, f, "ana", "fakture")
	in := k.signIn()
	c := (&http.Response{Header: in.h}).Cookies()
	if len(c) != 1 || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode || c[0].Secure || c[0].Path != strings.TrimSuffix(strings.TrimPrefix(k.base, "http://"+k.host), "/") || c[0].MaxAge != 0 || !c[0].Expires.IsZero() || strings.Contains(in.h.Get("Set-Cookie"), "Max-Age") { // a session cookie: gone with the browser, 8 h enforced by expire()
		t.Fatalf("cookie %+v from %s", c, in.h.Get("Set-Cookie"))
	}
	clock.add(29 * time.Minute)
	if r := k.page("kb"); r.status != 200 {
		t.Fatal("within idle", r.status)
	}
	clock.add(31 * time.Minute)
	if r := k.page("kb"); r.status != 401 {
		t.Fatal("after idle", r.status)
	}
	if code, ok := k.ended(); !ok || code != 0 {
		t.Fatal("idle end", code, ok)
	}

	a := startKBRelay(t, f, "ana", "fakture") // absolute: used every 20 minutes, ends at 8 h
	a.signIn()
	for i := 0; i < 23; i++ {
		clock.add(20 * time.Minute)
		if r := a.page("kb"); r.status != 200 {
			t.Fatalf("use %d: %d", i, r.status)
		}
	}
	clock.add(20 * time.Minute)
	if r := a.page("kb"); r.status != 401 {
		t.Fatal("after 8 h", r.status)
	}

	l := startKBRelay(t, f, "ana", "fakture") // logout: a POST with the session's token, from the page's own origin
	l.signIn()
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(l.page("kb").body)
	if token == nil {
		t.Fatal("no logout token")
	}
	form := "token=" + url.QueryEscape(token[1])
	ct := "application/x-www-form-urlencoded"
	if r := l.do("POST", "logout", "token=x", "Content-Type", ct, "Origin", "http://"+l.host); r.status != 403 {
		t.Fatal("logout with a wrong token", r.status)
	}
	if r := l.do("POST", "logout", form, "Content-Type", ct, "Origin", "http://evil.example"); r.status != 403 {
		t.Fatal("cross-site logout", r.status)
	}
	if r := l.do("POST", "logout", form, "Content-Type", ct); r.status != 403 {
		t.Fatal("logout without Origin", r.status)
	}
	// "Origin: null" (what a browser may send for a form POST): only the logout takes it, and only with cookie and token.
	if r := l.do("POST", "logout", "token=x", "Content-Type", ct, "Origin", "null"); r.status != 403 {
		t.Fatal("null-origin logout with a wrong token", r.status)
	}
	if r := l.do("GET", "kb", "", "Origin", "null"); r.status != 403 {
		t.Fatal("null origin on a page", r.status)
	}
	if r := l.do("POST", "login", `{"t":"x"}`, "Content-Type", "application/json", "Origin", "null"); r.status != 403 {
		t.Fatal("null origin on the sign-in", r.status)
	}
	saved := l.cookie
	l.cookie = ""
	if r := l.do("POST", "logout", form, "Content-Type", ct, "Origin", "null"); r.status != 403 {
		t.Fatal("null-origin logout without the cookie", r.status)
	}
	l.cookie = saved
	if r := l.do("POST", "logout", form, "Content-Type", ct, "Origin", "null"); r.status != 200 {
		t.Fatal("logout with Origin: null", r.status, r.body)
	}
	if code, ok := l.ended(); !ok || code != 0 {
		t.Fatal("logout end", code)
	}
	if r := l.page("kb"); r.status != 401 {
		t.Fatal("after logout", r.status)
	}

	// The same sign-out with the page's real origin (a browser under Referrer-Policy: same-origin sends it).
	o := startKBRelay(t, f, "ana", "fakture")
	o.signIn()
	tok := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(o.page("kb").body)
	if r := o.do("POST", "logout", "token="+url.QueryEscape(tok[1]), "Content-Type", ct, "Origin", "http://"+o.host); r.status != 200 {
		t.Fatal("logout with the page's origin", r.status, r.body)
	}
	if code, ok := o.ended(); !ok || code != 0 {
		t.Fatal("logout end", code)
	}

	// A new relay (a restart) knows no earlier session.
	n := startKBRelay(t, f, "ana", "fakture")
	n.cookie = l.cookie
	if r := n.page("kb"); r.status != 401 {
		t.Fatal("old cookie on a new relay", r.status)
	}
}

// 3 (local attackers): wrong Host, cross-origin requests, nothing without the cookie.
func TestKBOpenLocalAttackers(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	f.note("ana", "fakture", core.Structure, "secret plan", "x")
	k := startKBRelay(t, f, "ana", "fakture")
	if r := k.do("POST", "login", `{"t":"`+k.secret+`"}`, "Content-Type", "application/json", "Origin", "http://evil.example"); r.status != 403 {
		t.Fatal("cross-origin exchange", r.status)
	}
	if r := k.do("POST", "login", `{"t":"`+k.secret+`"}`, "Content-Type", "text/plain", "Origin", "http://"+k.host); r.status != 403 {
		t.Fatal("simple-request exchange", r.status)
	}
	if r := k.do("POST", "login", `{"t":"`+k.secret+`"}`, "Content-Type", "application/json", "Origin", "http://"+k.host, "Host", "rebound.example:"+strings.Split(k.host, ":")[1]); r.status != 421 {
		t.Fatal("rebinding exchange", r.status)
	}
	k.signIn() // the refusals above did not use the secret up
	if r := k.page("kb"); r.status != 200 || r.h.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("own page", r.status)
	}
	if r := k.do("GET", "kb", "", "Host", "localhost:"+strings.Split(k.host, ":")[1]); r.status != 421 || strings.Contains(r.body, "secret plan") {
		t.Fatal("wrong Host", r.status)
	}
	if r := k.do("GET", "kb", "", "Origin", "http://evil.example"); r.status != 403 || strings.Contains(r.body, "secret plan") {
		t.Fatal("cross-origin fetch", r.status)
	}
	if r := k.do("GET", "kb", "", "Sec-Fetch-Site", "cross-site"); r.status != 403 {
		t.Fatal("cross-site navigation", r.status)
	}
	// The sign-in page itself is reached from the forwarding file (a cross-site navigation in a real browser); it holds no secret
	// and, cross-site, never forwards a signed-in browser.
	if r := k.do("GET", "", "", "Sec-Fetch-Site", "cross-site"); r.status != 200 || strings.Contains(r.body, "secret plan") {
		t.Fatal("sign-in page from the file", r.status)
	}
	for _, m := range []string{"POST login", "POST logout", "GET kb/notes/1"} {
		mt, p, _ := strings.Cut(m, " ")
		if r := k.do(mt, p, "", "Sec-Fetch-Site", "cross-site", "Content-Type", "application/json"); r.status != 403 {
			t.Fatal("cross-site", m, r.status)
		}
	}
	saved := k.cookie
	k.cookie = ""
	if r := k.page("kb"); r.status != 401 || strings.Contains(r.body, "secret plan") {
		t.Fatal("no cookie", r.status)
	}
	if r := k.do("GET", "kb", "", "Origin", "http://"+k.host); r.status != 401 {
		t.Fatal("same-origin without cookie", r.status)
	}
	k.cookie = saved
	other := *k
	other.base = "http://" + k.host + "/elsewhere/"
	if r := other.page("kb"); r.status != 404 {
		t.Fatal("another prefix", r.status)
	}
	if r := k.page(""); r.status != 303 { // the sign-in page of a signed-in browser goes to the notes
		t.Fatal("sign-in page", r.status)
	}
	k.cookie = ""
	if r := k.page(""); r.status != 200 || strings.Contains(r.body, k.secret) || !strings.Contains(r.h.Get("Content-Security-Policy"), "script-src 'nonce-") {
		t.Fatal("sign-in page", r.status, r.h)
	}
}

// 6. Page reads count against the member's read limit together with CLI reads.
func TestKBOpenReadsCountWithCLIReads(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	p := core.Principal{UserID: f.uid["ana"], DeviceID: devID(f.dev["ana"])}
	// The probe of startKBRelay made no read; signIn neither. 597 reads, one page (two reads), one more read: 600.
	for i := 0; i < 597; i++ {
		_, err := f.s.core.ListNotes(t0, p, f.pid["fakture"], "", "", 0)
		f.ok(err)
	}
	if r := k.page("kb"); r.status != 200 {
		t.Fatal(r.status, r.body)
	}
	_, err := f.s.core.ListNotes(t0, p, f.pid["fakture"], "", "", 0)
	f.ok(err)
	if _, err = f.s.core.ListNotes(t0, p, f.pid["fakture"], "", "", 0); err == nil {
		t.Fatal("the 601st read passed: the page's reads were not counted")
	}
	if r := k.page("kb"); r.status != 429 || r.h.Get("Retry-After") == "" || !strings.Contains(r.body, "Too many reads") {
		t.Fatal("page over the limit", r.status, r.h, r.body)
	}
}

// The gateway records the link and the session start in the device history, never the link.
func TestKBOpenHistoryRows(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	k := startKBRelay(t, f, "ana", "fakture")
	if st, _, _, _ := k.rl.fetch("", "link", "en"); st != 200 {
		t.Fatal(st)
	}
	k.signIn()
	k.page("kb")
	d, _ := f.s.state.device(devID(f.dev["ana"]))
	var rows []string
	for _, h := range d.History {
		rows = append(rows, h.Client)
	}
	all := strings.Join(rows, "|")
	pid := fmt.Sprint(f.pid["fakture"])
	if !strings.Contains(all, "kb page link, project "+pid) || !strings.Contains(all, "kb page session, project "+pid) || strings.Contains(all, k.secret) {
		t.Fatal(rows)
	}
}

// 7. The client command: the linked project, --print, the refusals of gateways without the page.
func TestKBOpenCommand(t *testing.T) {
	t.Setenv("CLAUDECODE", "") // the --print case below runs as a person would, outside Claude Code
	clock := useKBClock(t)
	f := newCoreFx(t, nil)
	f.note("ana", "fakture", core.Structure, "linked note", "x")
	root := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "projects.json")
	saveProjectState(statePath, projectState{Links: []projectLink{{Gateway: "gw1", Project: f.pid["fakture"], Slug: "fakture", Path: root}}})
	var paths []string
	var mu sync.Mutex
	env := func(out io.Writer, do func(string, map[string]string) (int, []byte, http.Header)) *projectEnv {
		return &projectEnv{connect: func() (connection, string) { return connection{}, "gw1" }, state: statePath, cwd: root, out: out, err: io.Discard,
			do: func(_ connection, m, p string, h map[string]string, _ []byte) (int, []byte, http.Header) {
				mu.Lock()
				paths = append(paths, m+" "+p)
				mu.Unlock()
				return do(p, h)
			}}
	}
	gateway := func(p string, h map[string]string) (int, []byte, http.Header) {
		var hdr []string
		for k, v := range h {
			hdr = append(hdr, k, v)
		}
		r := f.raw(f.dev["ana"], "tok", "GET", p, "", hdr...)
		return r.status, []byte(r.body), r.h
	}
	// --print in the linked folder: the link on stdout, the page through it, logout ends the command with nil.
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- env(pw, gateway).kbOpen([]string{"--print"}); pw.Close() }()
	buf := make([]byte, 4096)
	n, _ := pr.Read(buf)
	go io.Copy(io.Discard, pr)
	m := regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+/[^ \n]+`).FindString(string(buf[:n]))
	if m == "" || !strings.Contains(string(buf[:n]), "THIS computer") {
		t.Fatalf("no link printed: %q", buf[:n])
	}
	base, secret, _ := strings.Cut(m, "#")
	u, _ := url.Parse(base)
	k := &kbRun{t: t, base: base, secret: secret, host: u.Host}
	k.signIn()
	if r := k.page("kb"); !strings.Contains(r.body, "linked note") {
		t.Fatal(r.body)
	}
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(k.page("kb").body)
	k.do("POST", "logout", "token="+url.QueryEscape(token[1]), "Content-Type", "application/x-www-form-urlencoded", "Origin", "http://"+k.host)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if paths[0] != fmt.Sprintf("GET %s/%d/kb/page", apiProjects, f.pid["fakture"]) {
		t.Fatal("the linked project was not used", paths)
	}
	// Inside Claude Code with output that is not a terminal, --print is refused before any request (the link would be stored).
	t.Setenv("CLAUDECODE", "1")
	paths = nil
	if err := env(io.Discard, gateway).kbOpen([]string{"--print"}); err == nil || err.Error() != kbOpenPrintRefusedText || len(paths) != 0 {
		t.Fatal(err, paths)
	}
	t.Setenv("CLAUDECODE", "")
	// Without --print the opener gets a private file that forwards to the link: neither the secret nor the prefix is in its
	// arguments, the file is 0600 in a 0700 folder, and it is gone after the sign-in.
	opened := make(chan string, 1)
	savedOpener := kbOpener
	kbOpener = func(file string) error { opened <- file; return nil }
	t.Cleanup(func() { kbOpener = savedOpener })
	var out strings.Builder
	go func() { done <- env(&syncWriter{w: &out}, gateway).kbOpen([]string{"fakture"}) }()
	file := <-opened
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	link := regexp.MustCompile(`url=(http://127\.0\.0\.1:[0-9]+/[^"]+)"`).FindStringSubmatch(string(data))
	if link == nil {
		t.Fatalf("no link in the file: %s", data)
	}
	base, secret, _ = strings.Cut(link[1], "#")
	u, _ = url.Parse(base)
	argv := strings.Join(kbOpenerCmd(file).Args, " ")
	if strings.Contains(argv, secret) || strings.Contains(argv, strings.Trim(u.Path, "/")) || strings.Contains(argv, "127.0.0.1") {
		t.Fatalf("the opener's arguments carry the link: %s", argv)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(file)
		di, _ := os.Stat(filepath.Dir(file))
		if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
			t.Fatalf("file %v, folder %v", fi.Mode(), di.Mode())
		}
	}
	k = &kbRun{t: t, base: base, secret: secret, host: u.Host}
	k.signIn()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("the forwarding file outlived the sign-in", err)
	}
	if _, err := os.Stat(filepath.Dir(file)); !os.IsNotExist(err) {
		t.Fatal("the forwarding folder outlived the sign-in", err)
	}
	token = regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(k.page("kb").body)
	k.do("POST", "logout", "token="+url.QueryEscape(token[1]), "Content-Type", "application/x-www-form-urlencoded", "Origin", "http://"+k.host)
	if err := <-done; err != nil || strings.Contains(out.String(), secret) || !strings.Contains(out.String(), "The browser was asked to open") {
		t.Fatal(err, out.String())
	}
	// An unused link: the file goes at expiry too.
	go func() { done <- env(io.Discard, gateway).kbOpen(nil) }()
	file = <-opened
	clock.add(61 * time.Second)
	if err := <-done; err == nil || err.Error() != kbOpenUnusedText {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("the forwarding file outlived the expiry", err)
	}
	// Refusals: no linked folder, an agent, a gateway older than the page, the Mac app gateway, a non-member.
	old := func(version string) func(string, map[string]string) (int, []byte, http.Header) {
		return func(p string, _ map[string]string) (int, []byte, http.Header) {
			if p == "/health/ready" {
				return 200, []byte(`{"version":"` + version + `"}`), http.Header{}
			}
			return 404, []byte(`{"error":{"type":"not_found","message":"Not found"}}`), http.Header{"Content-Type": {"application/json"}}
		}
	}
	unlinked := env(io.Discard, gateway)
	unlinked.cwd = t.TempDir()
	for _, c := range []struct {
		e    *projectEnv
		args []string
		want string
	}{
		{env(io.Discard, old("0.11.2")), nil, fmt.Sprintf(kbOpenOlderText, "0.11.2", kbOpenMin)},
		{env(io.Discard, old("0.10.4")), nil, "the Mac app gateway does not have it yet"}, // an older Mac app is not told to update for it
		{env(io.Discard, old(kbOpenMin)), nil, kbOpenMacText},
		{&projectEnv{agent: true}, nil, agentRefusal},
		{env(io.Discard, gateway), []string{"a", "b"}, kbOpenUsage},
		{unlinked, nil, "this folder is not linked to a project"},
		{env(io.Discard, func(p string, h map[string]string) (int, []byte, http.Header) {
			var hdr []string
			for k, v := range h {
				hdr = append(hdr, k, v)
			}
			r := f.raw(f.dev["dana"], "tok", "GET", p, "", hdr...)
			return r.status, []byte(r.body), r.h
		}), nil, "not found or not visible"},
	} {
		err := c.e.kbOpen(c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// The client's texts of kb open are the shared fixture's (the Swift client reads the same file).
func TestKBOpenTextsFixture(t *testing.T) {
	var fx map[string]string
	if err := json.Unmarshal(srcFile(t, "testdata/kb-open.json"), &fx); err != nil { // srcFile: also in the suite exe (embedded testdata)
		t.Fatal(err)
	}
	for k, v := range map[string]string{"usage": kbOpenUsage, "macGateway": kbOpenMacText, "olderGateway": kbOpenOlderText, "minimum": kbOpenMin, "running": kbOpenRunningText, "unused": kbOpenUnusedText, "stolen": kbOpenStolenText, "print": kbOpenPrintText} {
		if fx[k] != v {
			t.Errorf("%s: %q, fixture %q", k, v, fx[k])
		}
	}
	if !strings.Contains(kbHelp, "minigw kb open [<project>] [--print]") || !strings.Contains(fx["help"], "minigw kb open [<project>] [--print]") || !strings.Contains(kbHelp, fx["help"]) {
		t.Error("help line")
	}
}

// Page rows of the device history: at most one per device, project and event per connectionGap, so they cannot push the
// connection rows out.
func TestKBOpenHistoryRowsDoNotFlood(t *testing.T) {
	g := &gwState{Devices: map[string]*deviceState{}}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	g.seen("dev", "10.0.0.1", "macOS, minigw", now)
	for i := 0; i < 50; i++ {
		g.mark("dev", "10.0.0.1", "kb page link, project 7", now.Add(time.Duration(i)*time.Second))
		g.mark("dev", "10.0.0.1", "kb page session, project 7", now.Add(time.Duration(i)*time.Second))
	}
	g.mark("dev", "10.0.0.1", "kb page link, project 8", now)
	d, _ := g.device("dev")
	if len(d.History) != 4 || d.History[0].Client != "macOS, minigw" {
		t.Fatalf("%+v", d.History)
	}
	g.mark("dev", "10.0.0.1", "kb page link, project 7", now.Add(connectionGap))
	if d, _ = g.device("dev"); len(d.History) != 5 || d.History[0].Client != "macOS, minigw" {
		t.Fatalf("after the gap (cap of 4 page rows): %+v", d.History)
	}
	// Many projects or a loop for hours: page rows stay at 4 of the 20; the 16 connection rows stay.
	for i := 0; i < 19; i++ {
		g.seen("dev", "10.0.0.1", "macOS, minigw", now.Add(time.Duration(i+1)*connectionGap))
	}
	for i := 0; i < 30; i++ {
		g.mark("dev", "10.0.0.1", fmt.Sprintf("kb page link, project %d", 100+i), now.Add(30*connectionGap))
	}
	d, _ = g.device("dev")
	pages := 0
	for _, h := range d.History {
		if strings.HasPrefix(h.Client, "kb page ") {
			pages++
		}
	}
	if len(d.History) != historyPerDevice || pages != kbPageRows {
		t.Fatalf("%d rows, %d page rows", len(d.History), pages)
	}
}

// Revision titles, their authors and the note's author pass the same cleaning as the text (a bidi override in an old title).
func TestKBOpenRevisionFieldsAreCleaned(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	p := core.Principal{UserID: f.uid["ana"], DeviceID: devID(f.dev["ana"])}
	id := f.note("ana", "fakture", core.Structure, "first title", "v1")
	_, err := f.s.core.UpdateNote(t0, p, f.pid["fakture"], id, 1, core.NoteInput{Class: core.Structure, Title: "second title", Body: "v2"})
	f.ok(err)
	f.sql(`UPDATE note_history SET title=? WHERE note_id=?`, "old‮title​", id)
	f.sql(`UPDATE users SET name=? WHERE id=?`, "ana‮\u001b[31m", f.uid["ana"])
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	for _, path := range []string{fmt.Sprintf("kb/notes/%d", id), fmt.Sprintf("kb/notes/%d?rev=1", id)} {
		r := k.page(path)
		if r.status != 200 || strings.ContainsAny(r.body, "‮​\x1b") || !strings.Contains(r.body, "oldtitle") {
			t.Fatalf("%s: %d %q", path, r.status, r.body)
		}
	}
}

// A hostile or broken gateway: a status the page does not use becomes 502; every page goes out with a sandboxing CSP, so a
// <meta http-equiv=refresh> in the body cannot navigate (asserted on the header; the browser's effect is not run here).
func TestKBOpenHostileGatewayAnswer(t *testing.T) {
	useKBClock(t)
	var status int
	var seen []map[string]string
	var mu sync.Mutex
	rl := newKBRelay("/minigw/v1/projects/1/kb/page", func(path string, h map[string]string) (int, []byte, http.Header) {
		mu.Lock()
		seen = append(seen, h)
		mu.Unlock()
		return status, []byte(`<meta http-equiv="refresh" content="0;url=https://evil.example/">`), http.Header{"Content-Type": {"text/html; charset=utf-8"}, "Set-Cookie": {"x=1"}, "Location": {"https://evil.example/"}}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: rl}
	go srv.Serve(limitListener(ln, kbOpenMaxConns))
	t.Cleanup(func() { srv.Close() })
	link := rl.start(ln)
	base, secret, _ := strings.Cut(link, "#")
	k := &kbRun{t: t, base: base, secret: secret, host: ln.Addr().String()}
	k.signIn()
	for _, st := range []int{42, 100, 204, 302, 418, 600} {
		status = st
		if r := k.page("kb"); r.status != 502 || strings.Contains(r.body, "evil") {
			t.Fatalf("gateway status %d: %d %s", st, r.status, r.body)
		}
	}
	status = 200
	r := k.page("kb")
	csp := r.h.Get("Content-Security-Policy")
	if r.status != 200 || !strings.Contains(csp, "sandbox allow-forms allow-same-origin") || strings.Contains(csp, "allow-top-navigation") || strings.Contains(csp, "allow-scripts") ||
		r.h.Get("Set-Cookie") != "" || r.h.Get("Location") != "" || r.h.Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("%d %v", r.status, r.h)
	}
	k.cookie = ""
	if r := k.page(""); !strings.Contains(r.h.Get("Content-Security-Policy"), "sandbox allow-scripts allow-same-origin") {
		t.Fatal("sign-in page CSP", r.h)
	}
	// Only the relay's own headers and a normalised language ever reach the gateway.
	for _, h := range seen {
		for key, v := range h {
			switch key {
			case kbPageNonceHeader, kbPageTokenHeader, kbPageEventHeader:
			case kbPageGraphHeader:
				if v != "1" {
					t.Fatal("graph capability", v)
				}
			case kbPageLangHeader:
				if v != "en" && v != "sl" {
					t.Fatal("language", v)
				}
			default:
				t.Fatal("header to the gateway", key)
			}
		}
	}
}

// English and Slovenian: the browser's Accept-Language picks the page's texts and lang; both tables have every key.
func TestKBOpenLanguages(t *testing.T) {
	for key := range kbPageText["en"] {
		if kbPageText["sl"][key] == "" {
			t.Errorf("sl lacks %s", key)
		}
	}
	for key := range kbPageText["sl"] {
		if kbPageText["en"][key] == "" {
			t.Errorf("en lacks %s", key)
		}
	}
	for in, want := range map[string]string{"": "en", "sl-SI,sl;q=0.9,en;q=0.8": "sl", "de-DE,en;q=0.5,sl;q=0.4": "en", "SL": "sl", "fr": "en", "sl\r\nX: y": "en", "slx": "en"} {
		if got := kbPageLang(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	useKBClock(t)
	f := newCoreFx(t, nil)
	id := f.note("ana", "fakture", core.Structure, "pravilnik", "x")
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	sl := k.do("GET", "kb", "", "Accept-Language", "sl-SI,sl;q=0.9")
	if !strings.Contains(sl.body, `<html lang="sl">`) || !strings.Contains(sl.body, "Odjava") || !strings.Contains(sl.body, "Zapiski") || strings.Contains(sl.body, "Sign out") {
		t.Fatal(sl.body)
	}
	if r := k.do("GET", fmt.Sprintf("kb/notes/%d", id), "", "Accept-Language", "sl"); !strings.Contains(r.body, "različica") {
		t.Fatal(r.body)
	}
	if r := k.do("GET", "kb/notes/999999", "", "Accept-Language", "sl"); r.status != 404 || !strings.Contains(r.body, kbPageText["sl"]["err404"]) {
		t.Fatal(r.status, r.body)
	}
	if r := k.do("GET", "kb", "", "Accept-Language", "en-GB"); !strings.Contains(r.body, `<html lang="en">`) || !strings.Contains(r.body, "Sign out") {
		t.Fatal(r.body)
	}
	k.cookie = ""
	if r := k.do("GET", "", "", "Accept-Language", "sl"); !strings.Contains(r.body, `<html lang="sl">`) || !strings.Contains(r.body, "Prijava") {
		t.Fatal(r.body)
	}
	if r := k.do("GET", "kb", "", "Accept-Language", "sl"); r.status != 401 || !strings.Contains(r.body, kbPageText["sl"]["notSignedIn"]) {
		t.Fatal(r.status, r.body)
	}
}

// A hit from an upstream gateway's mirror ("from hub:…") that the search shows opens through the page, marked as a copy.
func TestKBOpenMirrorHitOpens(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	fk := f.pid["fakture"]
	yes := true
	f.ok(f.s.core.AddUpstream(t0, "hub", "hub.example:8765"))
	f.ok(f.s.core.LinkUpstreamWith(t0, core.LinkSpec{Project: fk, Upstream: "hub", Remote: "shop", Read: &yes, AcceptReach: true, ReadOnly: true}))
	now := time.Now().UnixMilli()
	f.sql(`UPDATE upstream_links SET read=1,read_classes='structure,data',last_pull=?,last_pull_ok=? WHERE project_id=? AND upstream='hub'`, now, now, fk)
	f.sql(`INSERT INTO upstream_mirror(project_id,upstream,source_id,source_label,remote_note,remote_rev,class,kind,title,body,bytes,updated,fetched) VALUES(?,?,7,'project:shop',41,3,'structure','finding','orbit plan','orbit body',20,?,?)`, fk, "hub", now, now)
	f.sql(`INSERT INTO upstream_mirror_search(rowid,title,body) SELECT id,title,body FROM upstream_mirror`)
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	r := k.page("kb?q=orbit")
	ids := pageIDs(r.body)
	if len(ids) != 1 || !strings.Contains(r.body, "from hub:hub") {
		t.Fatalf("mirror hit: %s", r.body)
	}
	n := k.page("kb/notes/" + ids[0])
	if n.status != 200 || !strings.Contains(n.body, "orbit body") || !strings.Contains(n.body, kbPageText["en"]["mirror"]) {
		t.Fatalf("mirror note: %d %s", n.status, n.body)
	}
}

func TestKBGraphPageRelayAllowlist(t *testing.T) {
	for _, tc := range []struct {
		kind, query string
		ok          bool
	}{
		{"search", "text=class", true}, {"entity", "key=javascript%3Aalert%281%29", true},
		{"impact", "key=a&depth=6&revision=0123456789abcdef", true}, {"trace", "key=a&depth=0", false},
		{"search", "text=a&key=b", false}, {"entity", "key=a&key=b", false},
		{"entity", "key=a&url=https%3A%2F%2Fexample.com", false}, {"entity", "key=a&revision=bad", false},
	} {
		q, err := url.ParseQuery(tc.query)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := graphPageQuery(tc.kind, q)
		if ok != tc.ok {
			t.Fatalf("%s %s: %v", tc.kind, tc.query, ok)
		}
	}
}

func TestKBGraphPagesThroughRelay(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	input, err := os.ReadFile("testdata/graph/import.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.core.ImportGraph(t0, f.pid["fakture"], "r1", bytes.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	k := startKBRelay(t, f, "ana", "fakture")
	k.signIn()
	for _, path := range []string{"kb/graph/search?text=class", "kb/graph/entity?key=repo%3Aone", "kb/graph/impact?key=repo%3Atwo", "kb/graph/trace?key=repo%3Aone"} {
		got := k.do("GET", path, "")
		if got.status != 200 || !strings.Contains(got.body, "<svg") || !strings.Contains(got.body, "repo:") {
			t.Fatalf("%s: %d %s", path, got.status, got.body)
		}
	}
	if got := k.do("GET", "kb/graph/entity?key=a&evil=b", ""); got.status != 400 {
		t.Fatal("relay query allowlist", got.status)
	}
}

func TestKBPageHeadersAllowlist(t *testing.T) {
	r := httptest.NewRequest("GET", "http://127.0.0.1/minigw/v1/projects/1/kb/page", nil)
	for _, name := range []string{"Idempotency-Key", kbPageNonceHeader, kbPageTokenHeader, kbPageLangHeader, kbPageGraphHeader, kbPageEventHeader, "Cookie", "X-Unknown", "X-Minigw-Context"} {
		r.Header.Set(name, "value")
	}
	q := apiRequest(httptest.NewRecorder(), &req{Request: r}, r.URL.Path)
	if len(q.Header) != 5 {
		t.Fatalf("forwarded headers: %v", q.Header)
	}
	for _, name := range []string{"Idempotency-Key", kbPageNonceHeader, kbPageTokenHeader, kbPageLangHeader, kbPageGraphHeader} {
		if q.Header.Get(name) != "value" {
			t.Fatal("missing", name)
		}
	}
}

// The history row is recorded once the project is authorized, also when the page itself then fails (404 note), and the
// internal authorization header never reaches the client.
func TestKBOpenHistoryRecordedAfterAuthorizationEvenOnFailure(t *testing.T) {
	useKBClock(t)
	f := newCoreFx(t, nil)
	pid := fmt.Sprint(f.pid["fakture"])
	r := f.raw(f.dev["ana"], "tok", "GET", apiProjects+"/"+pid+"/kb/page/notes/999999", "",
		kbPageNonceHeader, randomToken(), kbPageTokenHeader, randomToken(), kbPageLangHeader, "en", kbPageEventHeader, "session")
	if r.status != 404 {
		t.Fatal(r.status, r.body)
	}
	if r.h.Get(coreapi.PageAuthorizedHeader) != "" {
		t.Fatal("internal header leaked", r.h)
	}
	d, _ := f.s.state.device(devID(f.dev["ana"]))
	found := false
	for _, h := range d.History {
		found = found || h.Client == "kb page session, project "+pid
	}
	if !found {
		t.Fatal("no history row after a 404 page", d.History)
	}
}
