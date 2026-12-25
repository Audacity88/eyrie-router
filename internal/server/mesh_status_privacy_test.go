package server

import (
	"path/filepath"
	"testing"
)

func TestFRUNPrivacyCommanderRefsUseAnyAbsoluteRoot(t *testing.T) {
	root := t.TempDir()
	// Referenced files do not exist. Reference extraction must not open them.
	first := filepath.Join(root, "Private Commander", "Shared", "notices", "inbox.yaml")
	second := "/srv/team/Shared/notices/another.yaml"
	third := "/Shared/notices/root.yaml"
	ignored := "`relative/Shared/notices/ignored.yaml` and https://example.test/Shared/notices/ignored.yaml"
	writeTestFile(t, filepath.Join(root, "report.md"), "See `"+first+"`: `request-1`.\nBare "+second+"\n`"+third+"`\n"+ignored)
	writeTestFile(t, filepath.Join(root, "inbox.yaml"), "response: '`"+first+"`: `request-1`'\n")
	refs, err := readCommanderRefs(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 3 {
		t.Fatalf("refs = %#v; want three distinct absolute references", refs)
	}
	want := map[string]string{first: "request-1", second: "", third: ""}
	for _, ref := range refs {
		notice, ok := want[ref.Path]
		if !ok || notice != ref.Notice || ref.Source == "" {
			t.Fatalf("unexpected ref: %#v", ref)
		}
		delete(want, ref.Path)
	}
}
