package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestCurrentVersionFromGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	t.Chdir(t.TempDir())
	t.Setenv("GOMODCACHE", t.TempDir())
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	commit := func() {
		git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--allow-empty", "--no-gpg-sign", "-m", "test")
	}
	git("init")
	commit()
	if got, want := currentVersion(), git("rev-parse", "--short", "HEAD"); got != want {
		t.Fatalf("untagged build version = %q, want %q", got, want)
	}
	git("tag", "--no-sign", "v1.2.3")
	if got := currentVersion(); got != "v1.2.3" {
		t.Fatalf("release build version = %q, want v1.2.3", got)
	}
	commit()
	if got := currentVersion(); !strings.HasPrefix(got, "v1.2.3-1-g") {
		t.Fatalf("post-release build version = %q, want v1.2.3-1-g<commit>", got)
	}
}
