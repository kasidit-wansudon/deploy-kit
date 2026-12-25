package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	origin := filepath.Join(dir, "origin")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", origin}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	if out, err := exec.Command("git", "init", "-q", "-b", "main", origin).CombinedOutput(); err != nil {
		t.Fatalf("git: %v: %s", err, out)
	}
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	config := filepath.Join(dir, "deploy.yaml")
	writeConfig := func(extra string) {
		data := fmt.Sprintf("project: shop\nenvironments:\n  test:\n    servers: [{host: local}]\n    deploy_path: %s/app\n    repo: %s\n%s", dir, origin, extra)
		if err := os.WriteFile(config, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("")
	var out string
	call := func(want int, args ...string) {
		t.Helper()
		var b bytes.Buffer
		if got := run(context.Background(), append(args, "--config", config), &b, &b); got != want {
			t.Errorf("%v: exit status %d, want %d\n%s", args, got, want, b.String())
		}
		out = b.String()
	}
	contains := func(pattern string) {
		t.Helper()
		if !regexp.MustCompile(pattern).MatchString(out) {
			t.Errorf("%q not found in:\n%s", pattern, out)
		}
	}

	call(0, "config", "validate")
	contains("warning: test: no health_check")
	call(0, "status")
	contains(`local +- +- +nothing is live`)
	call(0, "run", "--env", "test")
	first := regexp.MustCompile(`\d{8}_\d{6} is live`).FindString(out)[:15]
	time.Sleep(time.Second)
	call(0, "run")
	call(0, "releases")
	contains(first + ` +[0-9a-f]{10} +healthy\n`)
	contains(`live, healthy`)
	call(0, "rollback")
	call(0, "status")
	contains(first + ` +[0-9a-f]{10} +live, healthy\n$`)
	call(1, "rollback", "--to", "nonsense")

	writeConfig("    after_switch: ['false']\n")
	call(1, "run", "--rollback-on-fail=false")
	contains("stays live although it failed")
	call(0, "status")
	contains("live, failed")
	call(1, "run", "--env", "prod")
	contains(`no environment "prod", there is: test`)
}

func TestWrongUsage(t *testing.T) {
	for _, line := range []string{"", "ship", "run now", "run --force", "status --to 1", "run --env x extra"} {
		var b bytes.Buffer
		if got := run(context.Background(), strings.Fields(line), &b, &b); got != 2 || !strings.Contains(b.String(), "deploy rollback") {
			t.Errorf("%q: exit status %d\n%s", line, got, b.String())
		}
	}
	for _, line := range []string{"--help", "help", "run --help"} {
		var b bytes.Buffer
		if got := run(context.Background(), strings.Fields(line), &b, &b); got != 0 {
			t.Errorf("%q: exit status %d", line, got)
		}
	}
}
