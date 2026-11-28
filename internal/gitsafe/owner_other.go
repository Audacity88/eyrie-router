//go:build !unix

package gitsafe

import "os"

// Exec is refused off unix before any marker is made.
func ownedByMe(os.FileInfo) bool { return false }
