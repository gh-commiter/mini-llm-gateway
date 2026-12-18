package main

// minigw kb open (#197): one project's knowledge base in the member's browser. The gateway renders the page (serve_kbpage.go)
// on member routes; the browser never reaches the gateway. This relay listens on 127.0.0.1 only, holds the one browser
// session and asks the gateway over the member's own encrypted channel (e.do, the same transport as every project command).
//
// Local attackers are the threat here: other users and processes on this computer, and web pages in this browser. So:
//   - the browser is started on a private file (0600 in a fresh 0700 folder) that forwards to the link, so neither the
//     secret nor the path prefix is ever in a process's arguments; the file goes after the sign-in, at expiry, at exit and on
//     Ctrl-C, SIGTERM or SIGHUP (on Linux it lives under $XDG_RUNTIME_DIR when that is set);
//   - one random path prefix per run: the session cookie is scoped to it. Web pages do not know it, and that matters: the
//     static sign-in page GET <prefix>/ is the one request accepted cross-site (the browser comes to it from the file), so a
//     page that knew port and prefix could make the sign-in script end the relay. Local processes of the same user can read it
//     (browser history); they can end the command anyway;
//   - the exact Host 127.0.0.1:<port> (DNS rebinding), no CORS headers, cross-origin requests refused (Origin), cross-site ones
//     too (Sec-Fetch-Site) except that sign-in page;
//   - a one-time secret in the link's fragment (never in a request line or a log), 60 s, compared in constant time; a second
//     sign-in (a used or wrong secret) ends the relay and the command says someone else may have used the link;
//   - without the session cookie nothing but the sign-in page and the exchange; with it only GET of the page routes of
//     this ONE project (the project is fixed when the relay starts) and the logout POST with its per-session token;
//   - at most 16 connections at once, 3 s to send the headers (a local user holding all 16 can still starve the page: availability
//     only); idle 30 min, absolute 8 h, then the relay ends; logout ends it at once.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	kbOpenMin              = "0.11.3" // the first minigw serve with the page
	kbOpenLinkTTL          = 60 * time.Second
	kbOpenIdle             = 30 * time.Minute
	kbOpenAbsolute         = 8 * time.Hour
	kbOpenMaxConns         = 16
	kbOpenCookie           = "minigw-kb"
	kbOpenUsage            = "usage: minigw kb open [<project>] [--print]"
	kbOpenOlderText        = "this gateway (%s) does not offer the knowledge-base page: minigw serve has it from %s (update it there: /minigw:gw update); the Mac app gateway does not have it yet"
	kbOpenMacText          = "this gateway does not offer the knowledge-base page: the Mac app gateway does not have it yet (minigw serve " + kbOpenMin + " or newer does)"
	kbOpenRunningText      = "The page stays available while this command runs: it ends when you sign out, after 30 idle minutes (8 hours at most) or with Ctrl-C."
	kbOpenUnusedText       = "the link was not opened within 60 seconds: if no browser page appeared, run minigw kb open --print and paste the link into your browser"
	kbOpenStolenText       = "a second sign-in with this page's link was refused and the page has ended: someone else on this computer may have used the link; run minigw kb open again"
	kbOpenPrintRefusedText = "minigw kb open --print is refused inside Claude Code when its output is not a terminal (the secret link would land in the transcript): run minigw kb open without --print, or --print in your own terminal"
	kbOpenPrintText        = "The link below is a secret for 60 seconds: open it once, in a browser on THIS computer (it is local to it), and show it to nobody:"
)

// kbOpenerCmd: the command that opens a local file in the default browser (never the link itself: argv is visible to others).
func kbOpenerCmd(file string) *exec.Cmd {
	switch runtime.GOOS {
	case "darwin":
		return command("open", file)
	case "windows":
		return command("rundll32", "url.dll,FileProtocolHandler", file)
	}
	return command("xdg-open", file)
}

// kbOpener opens the forwarding file (tests replace it).
var kbOpener = func(file string) error {
	c := kbOpenerCmd(file)
	if err := c.Start(); err != nil {
		return err
	}
	go c.Wait() // reaped, not waited for: the browser may keep running
	return nil
}

// kbOpenFile writes the private file that forwards the browser to the link: 0600 in a fresh 0700 folder of this user.
func kbOpenFile(link, lang string) (string, error) {
	base := ""
	if runtime.GOOS == "linux" { // a sandboxed (Snap, Flatpak) browser may read the runtime folder but not /tmp
		base = os.Getenv("XDG_RUNTIME_DIR")
	}
	dir, err := os.MkdirTemp(base, "minigw-kb-")
	if err != nil {
		return "", err
	}
	if err = os.Chmod(dir, 0o700); err != nil {
		os.Remove(dir)
		return "", err
	}
	l := html.EscapeString(link)
	page := `<!doctype html><html lang="` + lang + `"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer">` +
		`<meta http-equiv="refresh" content="0;url=` + l + `"><title>` + kbText(lang)["title"] + `</title></head>` +
		`<body><p><a href="` + l + `">` + kbText(lang)["openLink"] + `</a></p></body></html>`
	file := filepath.Join(dir, "open.html")
	if err = os.WriteFile(file, []byte(page), 0o600); err != nil {
		os.Remove(dir)
		return "", err
	}
	return file, nil
}

// kbOpenNow: the relay's clock (tests step it).
var kbOpenNow = time.Now

func (e *projectEnv) kbOpen(args []string) error {
	fs := flag.NewFlagSet("kb open", flag.ContinueOnError)
	printLink := fs.Bool("print", false, "")
	pos, err := parseFlags(fs, args)
	if err != nil || len(pos) > 1 {
		return errors.New(kbOpenUsage)
	}
	if e.agent || e.runConn != nil {
		return errors.New(agentRefusal)
	}
	if *printLink && os.Getenv("CLAUDECODE") != "" { // a model calling --print would put the live link into its transcript
		if f, ok := e.out.(*os.File); !ok || !isTerminal(f) {
			return errors.New(kbOpenPrintRefusedText)
		}
	}
	var c connection
	var pid int64
	if len(pos) == 1 {
		c, _ = e.connect() // the second value is the gateway's identity, not an error (connect ends the command when not connected)
		if pid, err = e.projectIDOf(c, pos[0]); err != nil {
			return err
		}
	} else {
		cc, link, err := e.linkedProject("")
		if err != nil {
			return err
		}
		c, pid = cc, link.Project
	}
	rl := newKBRelay(fmt.Sprintf("%s/%d/kb/page", apiProjects, pid), func(path string, h map[string]string) (int, []byte, http.Header) {
		return e.do(c, "GET", path, h, nil)
	})
	// The probe: the gateway has the page, and this member may read the project now (the "link issued" row of its history).
	st, b, h, _ := rl.fetch("", "link", "en")
	if st != 200 {
		return e.kbOpenRefusal(c, st, b, h)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	link := rl.start(ln)
	defer rl.removeFile()
	srv := &http.Server{Handler: rl, ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 30 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	go srv.Serve(limitListener(ln, kbOpenMaxConns))
	defer srv.Close()
	if *printLink {
		e.say(kbOpenPrintText + "\n  " + link)
	} else {
		file, err := kbOpenFile(link, "en")
		if err == nil {
			rl.setFile(file)
			err = kbOpener(file)
		}
		if err != nil {
			return errors.New("could not start a browser: run minigw kb open --print and open the link yourself")
		}
		e.say("The browser was asked to open the knowledge-base page (if no page appears within a minute, run minigw kb open --print in your terminal).")
	}
	e.say(kbOpenRunningText)
	sig := make(chan os.Signal, 1) // Ctrl-C, kill, a closed terminal or session: the same end as a sign-out (the file goes)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	go func() {
		if _, ok := <-sig; ok {
			rl.mu.Lock()
			rl.finish(0)
			rl.mu.Unlock()
		}
	}()
	switch rl.wait() {
	case 1:
		return errors.New(kbOpenUnusedText)
	case 2:
		return errors.New(kbOpenStolenText)
	}
	e.say("The knowledge-base page has ended.")
	return nil
}

// kbOpenRefusal: the probe's refusal as one line. A JSON 404 is a gateway without the page (the page's own 404 is HTML).
func (e *projectEnv) kbOpenRefusal(c connection, st int, b []byte, h http.Header) error {
	if st == 404 && !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
		hs, hd, _ := e.do(c, "GET", "/health/ready", nil, nil)
		var r struct{ Version string }
		if hs == 200 && json.Unmarshal(hd, &r) == nil && strings.Trim(r.Version, "0123456789.") == "" && r.Version != "" && versionLess(r.Version, kbOpenMin) {
			return fmt.Errorf(kbOpenOlderText, r.Version, kbOpenMin)
		}
		return errors.New(kbOpenMacText)
	}
	if strings.HasPrefix(h.Get("Content-Type"), "text/html") {
		b = nil // the page's own refusal: the short sentence for its status
	}
	if st == 403 && b == nil {
		return errors.New("no access to this project's knowledge base now (not a member, the device is not approved, or the project is archived)")
	}
	return gatewayError(st, b, h)
}

type kbRelay struct {
	mu       sync.Mutex
	gw       string // the gateway's page route of the one project
	ask      func(path string, h map[string]string) (int, []byte, http.Header)
	prefix   string // "/<random>": every path of this run, and the cookie's path
	host     string // "127.0.0.1:<port>"
	secret   string // the link's one-time secret ("" once used)
	expires  time.Time
	session  string // the cookie's value ("" = none yet)
	token    string // the logout form's token
	created  time.Time
	used     time.Time
	fresh    bool     // the next page read records the session start
	file     string   // the forwarding file the browser was started on ("" = none or removed)
	done     chan int // 0: signed out or timed out; 1: the link was never used; 2: a second sign-in
	finished bool
}

func newKBRelay(gw string, ask func(string, map[string]string) (int, []byte, http.Header)) *kbRelay {
	return &kbRelay{gw: gw, ask: ask, done: make(chan int, 1)}
}

// start: the link of this run (the secret only in the fragment); the timer ends the relay when it is not used or idle.
func (rl *kbRelay) start(ln net.Listener) string {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.host = ln.Addr().String()
	rl.prefix = "/" + randomToken()[:22]
	rl.secret = randomToken()
	rl.expires = kbOpenNow().Add(kbOpenLinkTTL)
	go func() {
		for range time.Tick(time.Second) {
			rl.mu.Lock()
			rl.expire(kbOpenNow())
			end := rl.finished
			rl.mu.Unlock()
			if end {
				return
			}
		}
	}()
	return "http://" + rl.host + rl.prefix + "/#" + rl.secret
}

func (rl *kbRelay) wait() int { return <-rl.done }

func (rl *kbRelay) setFile(f string) { rl.mu.Lock(); rl.file = f; rl.mu.Unlock() }

func (rl *kbRelay) removeFile() { rl.mu.Lock(); rl.dropFile(); rl.mu.Unlock() }

// dropFile (under mu): the forwarding file and its folder go.
func (rl *kbRelay) dropFile() {
	if rl.file != "" {
		os.Remove(rl.file)
		os.Remove(filepath.Dir(rl.file))
		rl.file = ""
	}
}

// finish ends the relay once (under mu).
func (rl *kbRelay) finish(code int) {
	rl.dropFile()
	if !rl.finished {
		rl.finished, rl.session, rl.secret = true, "", ""
		rl.done <- code
	}
}

// expire (under mu): an unused link after 60 s, a session idle 30 min or older than 8 h ends the relay.
func (rl *kbRelay) expire(now time.Time) {
	switch {
	case rl.session == "" && rl.secret != "" && now.After(rl.expires):
		rl.finish(1)
	case rl.session != "" && (now.Sub(rl.used) >= kbOpenIdle || now.Sub(rl.created) >= kbOpenAbsolute):
		rl.finish(0)
	}
}

// signedIn (under mu): the request carries this run's session cookie (any copy of the name may be the right one).
func (rl *kbRelay) signedIn(r *http.Request, now time.Time) bool {
	rl.expire(now)
	if rl.session == "" {
		return false
	}
	ok := false
	for _, c := range r.Cookies() {
		if c.Name == kbOpenCookie && subtle.ConstantTimeCompare([]byte(c.Value), []byte(rl.session)) == 1 {
			ok = true
		}
	}
	if ok {
		rl.used = now
	}
	return ok
}

// fetch asks the gateway for one page: rest is "" (the list) or "/notes/<id>", query is already checked and re-encoded.
// nonce is the style nonce the page was made with (the relay's CSP names it).
func (rl *kbRelay) fetch(restQuery, event, lang string) (st int, b []byte, hd http.Header, nonce string) {
	nonce = randomToken()
	h := map[string]string{kbPageGraphHeader: "1", kbPageNonceHeader: nonce, kbPageTokenHeader: randomToken(), kbPageLangHeader: lang}
	rl.mu.Lock()
	if rl.token != "" {
		h[kbPageTokenHeader] = rl.token
	}
	if event == "" && rl.fresh {
		event, rl.fresh = "session", false
	}
	rl.mu.Unlock()
	if event != "" {
		h[kbPageEventHeader] = event
	}
	st, b, hd = rl.ask(rl.gw+restQuery, h)
	if hd == nil {
		hd = http.Header{}
	}
	return st, b, hd, nonce
}

var (
	kbGraphPath = regexp.MustCompile(`^/kb/graph/(entity|search|impact|trace)$`)
	kbNotePath  = regexp.MustCompile(`^/kb/notes/([1-9][0-9]{0,17})$`)
	kbRevision  = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)
)

// pageQuery: only the parameters each page knows, re-encoded; ok=false for anything else.
func pageQuery(note bool, q url.Values) (string, bool) {
	out := url.Values{}
	for k, v := range q {
		if len(v) != 1 {
			return "", false
		}
		switch {
		case note && k == "rev" && kbRevision.MatchString(v[0]):
		case !note && k == "q" && len(v[0]) <= 256 && len(q) == 1:
		case !note && k == "after" && len(v[0]) <= 512 && len(q) == 1:
		default:
			return "", false
		}
		out.Set(k, v[0])
	}
	if len(out) == 0 {
		return "", true
	}
	return "?" + out.Encode(), true
}

// kbPageStatus: the statuses the page uses pass; anything else from the gateway is a 502.
func kbPageStatus(st int) bool {
	return st == 200 || st == 400 || st == 403 || st == 404 || st == 413 || st == 429 || st >= 500 && st <= 599
}

func (rl *kbRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "same-origin")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; sandbox")
	lang := kbPageLang(r.Header.Get("Accept-Language"))
	t := kbText(lang)
	plain := func(status int, msg string) { writeStatus(w, status, "text/plain; charset=utf-8", []byte(msg+"\n")) }
	rl.mu.Lock()
	host, prefix, origin := rl.host, rl.prefix, "http://"+rl.host
	rl.mu.Unlock()
	if r.Host != host { // DNS rebinding: only the exact address this relay printed
		plain(421, "wrong host")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, prefix)
	logout := ok && rest == "/logout" && r.Method == "POST"
	// A form POST may carry "Origin: null" (an older referrer policy, a privacy setting): only the logout accepts it, and
	// only with the session cookie and the page's token.
	if v := r.Header.Values("Origin"); len(v) > 1 || len(v) == 1 && v[0] != origin && !(logout && v[0] == "null") {
		plain(403, "cross-origin request refused")
		return
	}
	// The sign-in page (static, no secret: that stays in the fragment) is reached from the forwarding file, a cross-site
	// navigation; everything else must come from the relay's own pages or be typed.
	signInPage := ok && rest == "/" && r.Method == "GET"
	if v := r.Header.Get("Sec-Fetch-Site"); v != "" && v != "same-origin" && v != "none" && !signInPage {
		plain(403, "cross-site request refused")
		return
	}
	if !ok || r.URL.RawPath != "" {
		plain(404, "not found")
		return
	}
	now := kbOpenNow()
	switch {
	case signInPage:
		rl.mu.Lock()
		in := rl.signedIn(r, now)
		rl.mu.Unlock()
		if in && r.Header.Get("Sec-Fetch-Site") != "cross-site" {
			http.Redirect(w, r, "kb", http.StatusSeeOther)
			return
		}
		nonce := randomToken()
		hd.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; sandbox allow-scripts allow-same-origin")
		writeStatus(w, 200, "text/html; charset=utf-8", []byte(kbSignInPage(nonce, lang)))
	case rest == "/login" && r.Method == "POST":
		rl.login(w, r, now, plain, t)
	case logout:
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		form := r.PostFormValue("token")
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if o := r.Header.Get("Origin"); o != origin && o != "null" || !rl.signedIn(r, now) || subtle.ConstantTimeCompare([]byte(form), []byte(rl.token)) != 1 {
			plain(403, "sign-out refused")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: kbOpenCookie, Value: "", Path: prefix, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		plain(200, t["signedOut"])
		rl.finish(0)
	case (rest == "/kb" || kbNotePath.MatchString(rest) || kbGraphPath.MatchString(rest)) && r.Method == "GET":
		rl.mu.Lock()
		in := rl.signedIn(r, now)
		rl.mu.Unlock()
		if !in {
			plain(401, t["notSignedIn"])
			return
		}
		query, ok := pageQuery(rest != "/kb", r.URL.Query())
		if m := kbGraphPath.FindStringSubmatch(rest); m != nil {
			query, ok = graphPageQuery(m[1], r.URL.Query())
		}
		if !ok {
			plain(400, "unknown parameter")
			return
		}
		st, b, gh, nonce := rl.fetch(strings.TrimPrefix(rest, "/kb")+query, "", lang)
		if st == 0 {
			plain(502, t["noAnswer"])
			return
		}
		if !kbPageStatus(st) || !strings.HasPrefix(gh.Get("Content-Type"), "text/html") {
			plain(502, fmt.Sprintf(t["badAnswer"], st))
			return
		}
		hd.Set("Content-Security-Policy", kbPageCSP(nonce))
		if v := gh.Get("Retry-After"); v != "" && st == 429 {
			hd.Set("Retry-After", v)
		}
		writeStatus(w, st, "text/html; charset=utf-8", b)
	case rest == "/" || rest == "/login" || rest == "/logout" || rest == "/kb" || kbNotePath.MatchString(rest) || kbGraphPath.MatchString(rest):
		plain(405, "method not allowed")
	default:
		plain(404, "not found")
	}
}

func (rl *kbRelay) login(w http.ResponseWriter, r *http.Request, now time.Time, plain func(int, string), t map[string]string) {
	if ct := r.Header.Get("Content-Type"); ct != "application/json" || r.Header.Get("Origin") != "http://"+r.Host {
		plain(403, "sign-in refused")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
	var b struct {
		T string `json:"t"`
	}
	if err != nil || json.Unmarshal(data, &b) != nil {
		plain(400, "bad request")
		return
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.expire(now)
	if rl.finished {
		plain(401, t["linkExpired"])
		return
	}
	if rl.secret == "" || rl.session != "" || subtle.ConstantTimeCompare([]byte(b.T), []byte(rl.secret)) != 1 {
		plain(401, t["linkExpired"])
		rl.finish(2) // a used or a wrong secret: somebody else may hold the session; end it
		return
	}
	rl.secret, rl.session, rl.token = "", randomToken(), randomToken()
	rl.created, rl.used, rl.fresh = now, now, true
	rl.dropFile()
	http.SetCookie(w, &http.Cookie{Name: kbOpenCookie, Value: rl.session, Path: rl.prefix, HttpOnly: true, SameSite: http.SameSiteStrictMode}) // a session cookie: the 8 h limit is expire()'s
	plain(200, "ok")
}

// kbSignInPage: reads the secret from the fragment, removes it from the address bar and history, exchanges it once.
func kbSignInPage(nonce, lang string) string {
	t := kbText(lang)
	js := func(k string) string { b, _ := json.Marshal(t[k]); return string(b) }
	return `<!doctype html>
<html lang="` + lang + `"><head><meta charset="utf-8"><meta name="referrer" content="same-origin"><title>` + html.EscapeString(t["title"]) + `</title></head>
<body><p id="m">` + html.EscapeString(t["signingIn"]) + `</p><noscript>` + html.EscapeString(t["noScript"]) + `</noscript>
<script nonce="` + nonce + `">
(function () {
  var t = location.hash.slice(1), m = document.getElementById("m");
  history.replaceState(null, "", location.pathname);
  if (!t) { m.textContent = ` + js("linkIncomplete") + `; return; }
  fetch("login", {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify({t: t}), credentials: "same-origin"})
    .then(function (r) { if (r.ok) { location.replace("kb"); } else { m.textContent = ` + js("linkExpired") + `; } },
          function () { m.textContent = ` + js("relayGone") + `; });
})();
</script></body></html>
`
}

// Graph pages accept exactly the fixed JSON query parameters.
var kbGraphRevision = regexp.MustCompile(`^[0-9a-f]{16}$`)

func graphPageQuery(kind string, q url.Values) (string, bool) {
	field := "key"
	if kind == "search" {
		field = "text"
	}
	for k, v := range q {
		if len(v) != 1 || len(v[0]) > 512 {
			return "", false
		}
		switch k {
		case field:
		case "revision":
			if !kbGraphRevision.MatchString(v[0]) {
				return "", false
			}
		case "depth":
			if (kind != "impact" && kind != "trace") || len(v[0]) != 1 || v[0] < "1" || v[0] > "6" {
				return "", false
			}
		default:
			return "", false
		}
	}
	if q.Get(field) == "" {
		return "", false
	}
	return "?" + q.Encode(), true
}
