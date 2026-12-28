package web

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The page's own files must be in the build, and in git: an ignore rule once left one out.
func TestThePageHasItsFiles(t *testing.T) {
	page, err := Files.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`(?:src|href)="([\w./-]+\.(?:js|css))"`).FindAllStringSubmatch(string(page), -1)
	if len(found) < 3 {
		t.Fatalf("only %d files in the page", len(found))
	}
	for _, m := range found {
		if _, err := Files.ReadFile("dist/" + strings.TrimPrefix(m[1], "./")); err != nil {
			t.Error(err)
		}
	}
	if out, err := exec.Command("git", "status", "--short", "--ignored", "--untracked-files=all", "dist").Output(); err == nil && strings.Contains(string(out), "!!") {
		t.Errorf("git ignores files of the page:\n%s", out)
	}
}
