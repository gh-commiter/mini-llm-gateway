package coreapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"minigw/core"
)

func pageRequest(path, query string) Request {
	return Request{Method: "GET", Path: path, RawQuery: query, Header: http.Header{
		kbPageNonceHeader:     {"abcdefghijklmnopqrstuv"},
		kbPageTokenHeader:     {"zyxwvutsrqponmlkjihgfe"},
		kbPageLangHeader:      {"sl"},
		"X-Minigw-Page-Graph": {"1"},
	}}
}

func TestPageGraphRelayCapability(t *testing.T) {
	f := newFixture(t)
	cli, srv := net.Pipe()
	defer cli.Close()
	go f.api.Serve(bg, srv)
	wire := NewClient(cli)
	for _, capability := range []string{"", "0", "1"} {
		for _, suffix := range []string{"", fmt.Sprintf("/notes/%d", f.nid["structure"]), "/graph/search"} {
			if capability == "1" && suffix == "/graph/search" {
				continue // Graph data is covered by TestPagesSharedWireAndAuthorization.
			}
			q := pageRequest(fmt.Sprintf("/minigw/v1/projects/%d/kb/page", f.pid["fakture"]), "")
			q.Path += suffix
			q.Header.Del("X-Minigw-Page-Graph")
			if capability != "" {
				q.Header.Set("X-Minigw-Page-Graph", capability)
			}
			want := f.api.Handle(bg, member("dev-ana"), q)
			got, e := wire.Do(bg, member("dev-ana"), q)
			if e != nil || got.Status != 200 || !reflect.DeepEqual(got, want) {
				t.Fatal("capability wire parity", capability, got.Status, e)
			}
			body := string(got.Body)
			if strings.Contains(body, "/graph/") != (capability == "1") || strings.Contains(body, "graph views need minigw 0.12.3 or newer") != (capability != "1") {
				t.Fatal("incorrect graph controls", capability, body)
			}
		}
	}
}

func TestPagesSharedWireAndAuthorization(t *testing.T) {
	f := newFixture(t)
	input, err := os.ReadFile("../testdata/graph/pages.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.ImportGraph(bg, f.pid["fakture"], "r1", bytes.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	cli, srv := net.Pipe()
	defer cli.Close()
	go f.api.Serve(bg, srv)
	wire := NewClient(cli)
	base := fmt.Sprintf("/minigw/v1/projects/%d/kb/page", f.pid["fakture"])
	paths := []struct{ path, query string }{
		{base, ""}, {fmt.Sprintf("%s/notes/%d", base, f.nid["structure"]), ""},
		{base + "/graph/search", "text=class"}, {base + "/graph/entity", "key=repo%3Aone"},
		{base + "/graph/impact", "key=repo%3Atwo"}, {base + "/graph/trace", "key=repo%3Aone&depth=2"},
	}
	for _, tc := range paths {
		q := pageRequest(tc.path, tc.query)
		want := f.api.Handle(bg, member("dev-ana"), q)
		got, err := wire.Do(bg, member("dev-ana"), q)
		if err != nil {
			t.Fatal(err)
		}
		if want.Status != 200 || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: wire %d, direct %d: %s (%v)", tc.path, got.Status, want.Status, want.Body, err)
		}
		body := string(got.Body)
		if strings.Contains(tc.query, "depth=2") && !strings.Contains(body, "depth=2") {
			t.Fatal("depth lost")
		}
		if strings.Contains(tc.path, "graph/search") && strings.Contains(body, "entity?key=class") {
			t.Fatal("search text used as entity key")
		}
		if strings.Contains(tc.path, "graph/search") && !strings.Contains(body, "26 izpuščenih") {
			t.Fatal("search node budget missing")
		}
		if strings.Contains(tc.path, "graph/entity") && !strings.Contains(body, "&lt;script&gt;") {
			t.Fatal("SVG label is not escaped")
		}
		for _, bad := range []string{"<script>", "</text><svg", "<foreignObject"} {
			if strings.Contains(body, bad) {
				t.Fatalf("active label: %s", bad)
			}
		}
		if !strings.Contains(body, "lang=\"sl\"") || got.Header.Get("Content-Security-Policy") != PageCSP(q.Header.Get(kbPageNonceHeader)) {
			t.Fatal("page context lost")
		}
	}
	for _, device := range []string{"dev-cene", "", "unbound"} {
		for _, tc := range paths[2:] {
			got := f.api.Handle(bg, member(device), pageRequest(tc.path, tc.query))
			if got.Status == 200 || strings.Contains(string(got.Body), "First class") || strings.Contains(string(got.Body), "repo:one") {
				t.Fatalf("graph leaked to %s: %d", device, got.Status)
			}
		}
	}
	q := pageRequest(base+"/graph/entity", "key=repo%3Aone")
	q.Header.Set("Authorization", "MinigwMachine invalid")
	if got := f.api.Handle(bg, Context{Kind: KindMachine, Encrypted: true}, q); got.Status != 403 {
		t.Fatalf("machine page: %d", got.Status)
	}
	for _, cx := range []Context{{Kind: KindMember, DeviceID: "dev-ana", Approved: true, AgentPeer: true}, {Kind: KindMember, DeviceID: "dev-ana"}} {
		if got := f.api.Handle(bg, cx, q); got.Status != 403 {
			t.Fatalf("untrusted page: %d", got.Status)
		}
	}
	if err = f.st.SetProjectArchived(bg, f.pid["fakture"], true); err != nil {
		t.Fatal(err)
	}
	for _, tc := range paths {
		got := f.api.Handle(bg, member("dev-ana"), pageRequest(tc.path, tc.query))
		if got.Status != 403 || !strings.Contains(string(got.Body), PageText("sl")["errArchived"]) {
			t.Fatalf("archived page: %d %s", got.Status, got.Body)
		}
	}
}

func TestGraphPageBoundsAndTextEscaping(t *testing.T) {
	r := core.GraphResult{}
	for i := 0; i < 100; i++ {
		raw, _ := json.Marshal(map[string]string{"type": "entity", "key": fmt.Sprint(i), "label": "</text><script>x</script><svg onload=x>javascript:"})
		r.Rows = append(r.Rows, raw)
	}
	d := kbPageData{L: PageText("en"), Graph: true, GraphCapable: true}
	fillPageGraph(&d, r)
	if len(d.Nodes) != pageGraphNodes || d.LeftOut != 60 {
		t.Fatalf("node budget: %d %d", len(d.Nodes), d.LeftOut)
	}
	var b bytes.Buffer
	if err := kbPageTemplate.Execute(&b, d); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "<script>") || !strings.Contains(b.String(), "&lt;/text&gt;") || !strings.Contains(b.String(), "60 left out") {
		t.Fatal("unsafe or missing SVG text")
	}
	r.Rows = nil
	for i := 0; i < 100; i++ {
		raw, _ := json.Marshal(map[string]string{"type": "edge", "source": "a", "target": "b"})
		r.Rows = append(r.Rows, raw)
	}
	d = kbPageData{}
	fillPageGraph(&d, r)
	if len(d.Edges) != pageGraphEdges || d.LeftOut != 40 {
		t.Fatalf("edge budget: %d %d", len(d.Edges), d.LeftOut)
	}
}

func TestPageFrameBudget(t *testing.T) {
	a := New(Options{})
	q := pageRequest("/minigw/v1/projects/1/kb/page", "")
	m := KBPagePath.FindStringSubmatch(q.Path)
	// Base64 alone fills MaxFrame; the wire envelope must fit too.
	out := Response{Status: 200, Header: http.Header{"Content-Type": {"text/html"}}, Body: bytes.Repeat([]byte("x"), MaxFrame*3/4)}
	got := a.pageResponse(out, q, m)
	if got.Status != 413 || !strings.Contains(string(got.Body), "<html") || got.Header.Get("Content-Security-Policy") != PageCSP(q.Header.Get(kbPageNonceHeader)) {
		t.Fatalf("oversized page: %d", got.Status)
	}
	if strings.Contains(string(got.Body), "graph views need minigw") || !strings.Contains(string(got.Body), "/graph/search") {
		t.Fatal("fallback lost relay capability")
	}
	b, err := json.Marshal(wireResponse{V: ProtocolVersion, ID: ^uint64(0), Response: got})
	if err != nil || len(b) > MaxFrame {
		t.Fatal("fallback exceeds budget")
	}
	out.Body = out.Body[:MaxFrame/2]
	if got = a.pageResponse(out, q, m); got.Status != 200 {
		t.Fatal("bounded page refused")
	}
}

func TestGraphPageSeedsRequestedEntity(t *testing.T) {
	d := kbPageData{L: PageText("en"), Graph: true, GraphKind: "impact", GraphValue: "repo:alone"}
	fillPageGraph(&d, core.GraphResult{})
	if len(d.Nodes) != 1 || d.Nodes[0].Key != "repo:alone" {
		t.Fatalf("isolated entity not drawn: %+v", d.Nodes)
	}
	d = kbPageData{L: PageText("en"), Graph: true, GraphKind: "search", GraphValue: "text"}
	fillPageGraph(&d, core.GraphResult{})
	if len(d.Nodes) != 0 {
		t.Fatalf("a search text is not an entity: %+v", d.Nodes)
	}
}
