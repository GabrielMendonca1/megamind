// Package release says who releases this mm. A fork changes the two files next
// to this one and runs apply.sh, which writes them into the installers
// (docs/mm-releases.md):
//
//	origin        the releases address of its GitHub repository
//	key.pub.pem   the public half of its RSA-3072 signing key
package release

import (
	_ "embed"
	"strings"
)

//go:embed origin
var origin string

// Key is the public release key (PEM).
//
//go:embed key.pub.pem
var Key []byte

// Origin is where mm looks for releases, without a trailing slash.
func Origin() string { return strings.TrimSpace(origin) }
