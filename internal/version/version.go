// Package version is the SINGLE SOURCE OF TRUTH for the freerouter version.
//
// The canonical version string lives in the sibling file internal/version/VERSION
// and is embedded into the binary at build time. Nothing else — no script, no
// Makefile, no CI job, no other Go literal — may hard-code the version. Release
// machinery reads the same file (`cat internal/version/VERSION`) so the binary and
// the release artifact can never disagree. To bump the version, edit that one file.
package version

import (
	_ "embed"
	"strings"
)

// Name is the product identity. This is not the version — it is a stable label
// and is deliberately allowed to be a constant.
const Name = "freerouter"

//go:embed VERSION
var raw string

// Version returns the semantic version of this build, read from the embedded
// canonical VERSION file with surrounding whitespace trimmed.
func Version() string {
	return strings.TrimSpace(raw)
}
