//go:build !unix

package adapter

import "os"

func openWorkerRegularFile(string) (*os.File, error) {
	return nil, execUnsupported("safe configuration reads are unavailable on this platform")
}

func (a *CodexExec) RuntimeIdentity() (string, error) {
	return "", execUnsupported("physical runtime identity unavailable on this platform")
}
