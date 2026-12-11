package main

import (
	"bytes"
	"encoding/json"
	"io"
	"minigw/core"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type reasoningCase struct {
	Name, Header, Path string
	Input, Expected    map[string]json.RawMessage
	Applied            bool
}

func reasoningCases(t *testing.T) []reasoningCase {
	t.Helper()
	var cases []reasoningCase
	if err := json.Unmarshal(srcFile(t, "testdata/provider-reasoning.json"), &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no reasoning cases")
	}
	return cases
}

func canonicalReasoning(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var result any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestProviderReasoningSharedCases(t *testing.T) {
	for _, c := range reasoningCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			raw, _ := json.Marshal(c.Input)
			var body map[string]json.RawMessage
			json.Unmarshal(raw, &body)
			if got := applyReasoning(c.Path, c.Header, body); got != c.Applied {
				t.Fatalf("applied=%v", got)
			}
			if !reflect.DeepEqual(canonicalReasoning(t, body), canonicalReasoning(t, c.Expected)) {
				t.Fatalf("body=%s", mustReasoningJSON(body))
			}
			if !c.Applied && !bytes.Equal(raw, mustReasoningJSON(body)) {
				t.Fatal("default changed bytes")
			}
			applyReasoning(c.Path, c.Header, body)
			if !reflect.DeepEqual(canonicalReasoning(t, body), canonicalReasoning(t, c.Expected)) {
				t.Fatal("not idempotent")
			}
		})
	}
}
func mustReasoningJSON(value any) []byte { raw, _ := json.Marshal(value); return raw }

func TestTakeReasoning(t *testing.T) {
	for _, c := range []struct {
		env  string
		args []string
		want string
		ok   bool
	}{
		{"", nil, "", true}, {"off", nil, "off", true}, {"default", nil, "default", true},
		{"low", nil, "low", false}, {"off\r\nx-bad: 1", nil, "off\r\nx-bad: 1", false},
		{"off\n", nil, "off\n", false}, {" off", nil, " off", false},
		{"off", []string{"--minigw-reasoning=default"}, "default", true},
		{"bad", []string{"--minigw-reasoning", "off"}, "off", true},
		{"default", []string{"--minigw-reasoning", "default", "--minigw-reasoning=off"}, "off", true},
		{"off", []string{"--minigw-reasoning=off", "--minigw-reasoning", "default"}, "default", true},
		{"", []string{"--minigw-reasoning"}, "", false}, {"", []string{"--minigw-reasoning="}, "", false},
		{"", []string{"--minigw-reasoning", "high"}, "high", false},
		{"", []string{"--minigw-reasoning", "OFF"}, "OFF", false},
	} {
		args := append([]string{"-p", "hello"}, c.args...)
		value, rest, ok := takeReasoning(args, c.env)
		if value != c.want || ok != c.ok || !slices.Equal(rest, []string{"-p", "hello"}) {
			t.Errorf("%q %v -> %q %v %v", c.env, c.args, value, rest, ok)
		}
	}
}

func TestTakeReasoningStopsAtDoubleDash(t *testing.T) {
	args := []string{"-p", "--minigw-reasoning", "off", "--", "--minigw-reasoning=off", "--minigw-reasoning"}
	value, rest, ok := takeReasoning(args, "")
	if value != "off" || !ok || !slices.Equal(rest, []string{"-p", "--", "--minigw-reasoning=off", "--minigw-reasoning"}) {
		t.Fatalf("%q %v %v", value, rest, ok)
	}
	value, rest, ok = takeReasoning([]string{"-p", "--model", "M", "--", "--minigw-reasoning=off"}, "")
	if value != "" || !ok || !slices.Equal(rest, []string{"-p", "--model", "M", "--", "--minigw-reasoning=off"}) {
		t.Fatalf("%q %v %v", value, rest, ok)
	}
}

type reasoningByteCase struct {
	Name     string
	Header   *string
	Body     string
	Contains []string
	Absent   []string
}

func TestProviderReasoningBytes(t *testing.T) {
	var cases []reasoningByteCase
	if err := json.Unmarshal(srcFile(t, "testdata/provider-reasoning-bytes.json"), &cases); err != nil || len(cases) == 0 {
		t.Fatal(err)
	}
	keys := fakeKeys(t)
	keys["reasoning"] = gwKey
	got := make(chan []byte, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got <- data
		io.WriteString(w, `{"content":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer up.Close()
	s, _ := testServer(t, nil)
	g := serveGateway{Name: "reasoning", BaseURL: up.URL, Insecure: true}
	sent := map[string][]byte{}
	for _, c := range cases {
		raw := []byte(c.Body)
		request := httptest.NewRequest("POST", "http://127.0.0.1/v1/messages", bytes.NewReader(raw))
		if c.Header != nil {
			request.Header.Set("x-claude-mini-reasoning", *c.Header)
		}
		r := &req{Request: request, body: raw, rid: "reasoning", event: &core.UsageEvent{}}
		if status := s.passthrough(httptest.NewRecorder(), r, g, gwModel{id: "provider-model"}); status != 200 {
			t.Fatalf("%s: %d", c.Name, status)
		}
		out := <-got
		sent[c.Name] = out
		for _, want := range c.Contains {
			if !bytes.Contains(out, []byte(want)) {
				t.Errorf("%s: missing %q in %s", c.Name, want, out)
			}
		}
		for _, bad := range c.Absent {
			if bytes.Contains(out, []byte(bad)) {
				t.Errorf("%s: unexpected %q in %s", c.Name, bad, out)
			}
		}
		if c.Header == nil || *c.Header == "default" { // the same bytes as the plain normalisation
			var body map[string]json.RawMessage
			json.Unmarshal(raw, &body)
			body["model"] = json.RawMessage(`"provider-model"`)
			if want := mustReasoningJSON(body); !bytes.Equal(out, want) {
				t.Errorf("%s: bytes changed:\n%s\n%s", c.Name, out, want)
			}
		}
	}
	if !bytes.Equal(sent["absent header keeps everything"], sent["default keeps everything"]) {
		t.Error("absent header and default differ")
	}
}

func TestClaudeEnvOutputCap(t *testing.T) {
	for _, value := range []string{"1", "8192", "0001", "0", "-1", "+1", "1.5", "", "1\n", "1\r\nX=1", " 1", "999999999999999999999999"} {
		entry := "CLAUDE_CODE_MAX_OUTPUT_TOKENS=" + value
		got := claudeEnv([]string{entry, "CLAUDE_CODE_EXTRA_BODY={}", "CLAUDE_CODE_OAUTH_TOKEN=secret", "ANTHROPIC_BASE_URL=bad", "PATH=ok"}, nil)
		want := []string{"PATH=ok"}
		if value == "1" || value == "8192" || value == "0001" {
			want = append([]string{entry}, want...)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v", value, got)
		}
	}
	if got := claudeEnv([]string{"claude_code_max_output_tokens=42"}, nil); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestServeGatewayReasoningPassthrough(t *testing.T) {
	keys := fakeKeys(t)
	keys["reasoning"] = gwKey
	got := make(chan []byte, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-claude-mini-reasoning") != "" {
			t.Error("request option leaked")
		}
		data, _ := io.ReadAll(r.Body)
		got <- data
		io.WriteString(w, `{"content":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer up.Close()
	s, _ := testServer(t, nil)
	g := serveGateway{Name: "reasoning", BaseURL: up.URL, Insecure: true}
	for _, c := range reasoningCases(t) {
		raw := mustReasoningJSON(c.Input)
		request := httptest.NewRequest("POST", "http://127.0.0.1"+c.Path, bytes.NewReader(raw))
		request.Header.Set("x-claude-mini-reasoning", c.Header)
		r := &req{Request: request, body: raw, rid: "reasoning", event: &core.UsageEvent{}}
		w := httptest.NewRecorder()
		status := s.passthrough(w, r, g, gwModel{id: "provider-model"})
		if status != 200 {
			t.Fatalf("%s: %d %s", c.Name, status, w.Body.String())
		}
		expected := map[string]json.RawMessage{}
		for k, v := range c.Expected {
			expected[k] = v
		}
		expected["model"] = json.RawMessage(`"provider-model"`)
		var sent any
		if err := json.Unmarshal(<-got, &sent); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(sent, canonicalReasoning(t, expected)) {
			t.Fatalf("%s: %v", c.Name, sent)
		}
		want := ""
		if c.Applied {
			want = "off"
		}
		if r.event.Reasoning != want {
			t.Fatalf("usage reasoning=%q", r.event.Reasoning)
		}
		if r.reasoning != want {
			t.Fatalf("record=%q want %q", r.reasoning, want)
		}
	}
}

func TestReasoningSessionCompatibility(t *testing.T) {
	var old sessionRecord
	if err := json.Unmarshal([]byte(`{"id":"old","models":[]}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Reasoning != "" || bytes.Contains(mustReasoningJSON(old), []byte(`"reasoning"`)) {
		t.Fatal("old session gained reasoning")
	}
	state := &gwState{}
	use := sessionUse{session: "reasoning-session", model: "provider", reasoning: "off"}
	state.record(use, time.Now())
	if got := state.sessions("", ""); len(got) != 1 || got[0].Reasoning != "off" {
		t.Fatalf("sessions=%v", got)
	}
	use.reasoning = ""
	state.record(use, time.Now())
	if got := state.sessions("", ""); len(got) != 1 || got[0].Reasoning != "" {
		t.Fatal("latest default kept off")
	}
}

func TestMinigwReasoningInvalidBeforeClaude(t *testing.T) {
	dir, log := fakeClaudeDir(t)
	home := t.TempDir()
	cmd := minigwCmd(dir, log, []string{"HOME=" + home, "MINIGW_AGENT_URL=", "MINIGW_REASONING=off\r\nx-bad: 1"}, "-p", "hello")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "--minigw-reasoning: expected off or default") {
		t.Fatalf("%v %s", err, out)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("Claude started: %v", err)
	}
}

func TestNestedReasoningHeader(t *testing.T) {
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("x-claude-mini-reasoning")
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {}\n\n")
	}))
	defer up.Close()
	home := t.TempDir()
	auth := filepath.Join(home, "auth")
	if err := os.WriteFile(auth, []byte("rt"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ env, flag, want string }{
		{"default", "off", "off"}, {"off", "default", "default"}, {"off", "", "off"},
	} {
		args := []string{"-p", "--model", "provider", "question"}
		if c.flag != "" {
			args = append(args, "--minigw-reasoning="+c.flag)
		}
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = append(os.Environ(), "MGTEST_MAIN=1", "HOME="+home, "MINIGW_AGENT_URL="+up.URL, "MINIGW_AGENT_AUTH_FILE="+auth, "MINIGW_REASONING="+c.env, "HTTP_PROXY=", "http_proxy=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		select {
		case value := <-got:
			if value != c.want {
				t.Fatalf("header=%q want %q", value, c.want)
			}
		default:
			t.Fatal("no nested provider request")
		}
	}
}
