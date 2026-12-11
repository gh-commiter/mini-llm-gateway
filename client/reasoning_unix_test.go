//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMinigwReasoningReachesClaudeHeader(t *testing.T) {
	for _, c := range []struct {
		env   string
		flags []string
		want  string
	}{
		{"", nil, ""},
		{"off", nil, "off"},
		{"off", []string{"--minigw-reasoning=default"}, "default"},
		{"default", []string{"--minigw-reasoning", "default", "--minigw-reasoning=off"}, "off"},
	} {
		t.Run(c.env+strings.Join(c.flags, " "), func(t *testing.T) {
			dir, log := fakeClaudeDir(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			if err := os.MkdirAll(filepath.Dir(storePath()), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(storePath(), []byte(`{"url":"http://127.0.0.1:1","token":"t","device":"dev"}`), 0600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"-p"}, c.flags...)
			args = append(args, "hello")
			cmd := minigwCmd(dir, log, []string{"HOME=" + home, "MINIGW_SHARE=0", "MINIGW_AGENT_URL=", "MINIGW_REASONING=" + c.env}, args...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			raw, err := os.ReadFile(log + ".headers")
			if err != nil {
				t.Fatal(err)
			}
			header := "x-claude-mini-reasoning:"
			if c.want == "" {
				if strings.Contains(string(raw), header) {
					t.Fatalf("unexpected reasoning: %s", raw)
				}
			} else if !strings.Contains(string(raw), header+" "+c.want) {
				t.Fatalf("missing reasoning: %s", raw)
			}
			raw, err = os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "--minigw-reasoning") || !strings.HasSuffix(string(raw), "-p hello") {
				t.Fatalf("Claude args=%s", raw)
			}
		})
	}
}
