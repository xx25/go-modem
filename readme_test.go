package modem

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestReadmeUsageCompiles builds the program in README.md's Usage
// section against this checkout, so the documented API cannot drift
// from the real one.
func TestReadmeUsageCompiles(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain on PATH")
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(readme), "```go\n")
	if !found {
		t.Fatal("README.md has no go code block")
	}
	src, _, found := strings.Cut(rest, "\n```")
	if !found {
		t.Fatal("README.md go code block is not closed")
	}
	here, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gomod := "module readmeusage\n\ngo 1.25\n\nrequire github.com/xx25/go-modem v0.0.0\n\nreplace github.com/xx25/go-modem => " + strconv.Quote(here) + "\n"
	// A replace in this module's own go.mod (a dependency worked on in a
	// sibling checkout) is not inherited by a module that requires it,
	// so it is repeated here with its path made absolute.
	own, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(own), "\n") {
		mod, target, ok := strings.Cut(strings.TrimPrefix(line, "replace "), " => ")
		if !ok || !strings.HasPrefix(line, "replace ") || !strings.HasPrefix(target, ".") {
			continue
		}
		gomod += "replace " + mod + " => " + strconv.Quote(filepath.Join(here, target)) + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	// The module has one dependency: its checksums come along so the
	// build needs no network.
	sums, err := os.ReadFile("go.sum")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sums, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(goBin, "vet", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("README usage does not compile: %v\n%s", err, out)
	}
}
