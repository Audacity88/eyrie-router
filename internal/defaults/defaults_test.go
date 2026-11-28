package defaults

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFRUNSetupCatalogCopiesMatchRoot(t *testing.T) {
	for name, embedded := range map[string]string{
		"registry.json": RegistryJSON,
		"personas.json": PersonasJSON,
	} {
		t.Run(name, func(t *testing.T) {
			root, err := os.ReadFile(filepath.Join("..", "..", name))
			if err != nil {
				t.Fatal(err)
			}
			if string(root) != embedded {
				t.Fatalf("embedded %s differs from the repository root; update both copies", name)
			}
		})
	}
}
