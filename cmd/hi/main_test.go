package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestProjectSessions(t *testing.T) {
	home := t.TempDir()
	// os.UserHomeDir reads $HOME on unix and %USERPROFILE% on Windows.
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// /tmp/fake_proj.x → dash-escaping of '/', '_', '.'
	dir := "/tmp/fake_proj.x"
	projDir := filepath.Join(home, ".claude", "projects", "-tmp-fake-proj-x")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, mtime time.Time) string {
		p := filepath.Join(projDir, name)
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := write("aaa.jsonl", time.Now().Add(-time.Hour))
	newest := write("bbb.jsonl", time.Now())
	write("not-jsonl.txt", time.Now())

	got := projectSessions(dir)
	if len(got) != 2 {
		t.Fatalf("expected 2 sessions, got %d: %v", len(got), got)
	}
	if got[0] != newest || got[1] != old {
		t.Fatalf("expected newest-first order, got %v", got)
	}

	if s := projectSessions("/tmp/does-not-exist"); s != nil {
		t.Fatalf("expected nil for unknown dir, got %v", s)
	}
}

func TestDangerouslySkipPermissions(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{name: "empty", args: nil, want: false},
		{name: "other flags only", args: []string{"--backend", "deepseek", "--preserve-statusline"}, want: false},
		{name: "short -y", args: []string{"-y"}, want: true},
		{name: "long --yolo", args: []string{"--yolo"}, want: true},
		{name: "full flag", args: []string{"--dangerously-skip-permissions"}, want: true},
		{name: "mixed with backend", args: []string{"-b", "deepseek", "-y"}, want: true},
		{name: "flag value not misread", args: []string{"--log-file", "-y", "--backend", "--yolo"}, want: false},
		{name: "value skipped then flag", args: []string{"--log-file", "/tmp/hi.log", "--yolo"}, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dangerouslySkipPermissions(tc.args); got != tc.want {
				t.Errorf("dangerouslySkipPermissions(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestBuildClaudeArgs(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		resume []string
		want   []string
	}{
		{name: "none", args: nil, resume: nil, want: []string{}},
		{name: "resume only", args: nil, resume: []string{"--resume"}, want: []string{"--resume"}},
		{name: "skip permissions only", args: []string{"-y"}, resume: nil, want: []string{"--dangerously-skip-permissions"}},
		{name: "resume and yolo", args: []string{"--yolo"}, resume: []string{"--continue"}, want: []string{"--continue", "--dangerously-skip-permissions"}},
		{name: "duplicate aliases emit once", args: []string{"-y", "--yolo", "--dangerously-skip-permissions"}, resume: nil, want: []string{"--dangerously-skip-permissions"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildClaudeArgs(tc.args, tc.resume)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("buildClaudeArgs(%v, %v) = %v, want %v", tc.args, tc.resume, got, tc.want)
			}
		})
	}
}
