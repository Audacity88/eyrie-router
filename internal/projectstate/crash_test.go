package projectstate

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCrashHeaderWALStaleSHM(t *testing.T) {
	f, err := os.Open("testdata/crash-header-wal-stale-shm.tgz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	dir := t.TempDir()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		name := filepath.Base(h.Name)
		switch name {
		case "state.db", "state.db-wal", "state.db-shm", "state.db.created":
		default:
			t.Fatalf("unexpected fixture entry %q", h.Name)
		}
		out, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			t.Fatal(copyErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
	}
	start := time.Now()
	s, err := Open(filepath.Join(dir, "state.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("crash recovery took %v", elapsed)
	}
	v, _, err := s.Version(ctx, "p")
	if err != nil || v != 505 {
		t.Fatalf("version = %d, %v", v, err)
	}
	// Open runs full consistency validation. A new write must also succeed.
	r := mustGet(t, s, "p")
	var based uint64
	for _, sec := range r.Sections {
		if sec.Name == "state" {
			based = sec.Version
		}
	}
	if _, _, err := s.PutSection(ctx, PutRequest{ProjectID: "p", Section: "state", Body: "after crash recovery", Summary: "recovered", Actor: "operator", BasedOn: based}); err != nil {
		t.Fatal(err)
	}
}
