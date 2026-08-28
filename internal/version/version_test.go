package version

import (
	"os"
	"strings"
	"testing"
)

// TestVersionMatchesFile is a ground-source guard on the single-source invariant:
// the value the binary reports MUST equal the bytes in internal/version/VERSION.
// If this ever fails, some path is duplicating the version instead of reading it.
func TestVersionMatchesFile(t *testing.T) {
	b, err := os.ReadFile("VERSION")
	if err != nil {
		t.Fatalf("read VERSION file: %v", err)
	}
	want := strings.TrimSpace(string(b))
	if want == "" {
		t.Fatal("VERSION file is empty; the version must be single-sourced there")
	}
	if got := Version(); got != want {
		t.Fatalf("Version() = %q, VERSION file = %q; the binary must read the file, not a literal", got, want)
	}
}

func TestName(t *testing.T) {
	if Name != "freerouter" {
		t.Fatalf("Name = %q, want freerouter", Name)
	}
}
