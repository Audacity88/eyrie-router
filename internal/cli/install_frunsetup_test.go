package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/registry"
)

func TestFRUNSetupInstallDescription(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	client, err := registry.NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := os.Stdout
	os.Stdout = w
	err = listFrameworks(context.Background(), client)
	os.Stdout = old
	if closeErr := w.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "Description:") {
		t.Fatalf("missing description label: %s", out)
	}
}
