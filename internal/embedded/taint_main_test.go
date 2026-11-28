package embedded

import (
	"os"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// TestMain keeps exec taint records written by tests (and by the ZeroClaw
// probe harness dropped into this package) out of the real ~/.eyrie.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "eyrie-taint-test-")
	if err != nil {
		panic(err)
	}
	restore := gitsafe.SetTaintDirForTesting(dir)
	code := m.Run()
	restore()
	os.RemoveAll(dir)
	os.Exit(code)
}
