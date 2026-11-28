//go:build unix

package project

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestProbeBindingWriteWithFIFOConfigPathBlocksStore(t *testing.T) {
	for _, writer := range []string{"SetTargetBindings", "Save"} {
		t.Run(writer, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "fifo-config"})
			if err != nil {
				t.Fatal(err)
			}
			fifo := filepath.Join(t.TempDir(), "config.fifo")
			if err := unix.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			b := targetFixture()
			b.ProjectID, b.ConfigPath = p.ID, fifo
			b.CodexRuntimeIdentity = "caller-forged"
			done := make(chan error, 1)
			go func() {
				if writer == "Save" {
					p.TargetBindings = []TargetBinding{b}
					done <- s.Save(*p)
				} else {
					_, err := s.SetTargetBindings(p.ID, p.Revision, []TargetBinding{b}, nil)
					done <- err
				}
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				// Release the baseline's blocked reader before failing, so the
				// reproducer cannot leave a goroutine holding the store lock.
				fd, err := unix.Open(fifo, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				f := os.NewFile(uintptr(fd), fifo)
				_, _ = f.Write([]byte("{}"))
				_ = f.Close()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("FIFO reader did not exit after release")
				}
				t.Fatal("binding write blocked on caller-supplied FIFO config path")
			}
			read := make(chan error, 1)
			go func() {
				got, err := s.Get(p.ID)
				if err == nil && got.TargetBindings[0].CodexRuntimeIdentity != "" {
					err = os.ErrInvalid
				}
				if err == nil {
					_, err = s.List()
				}
				read <- err
			}()
			select {
			case err := <-read:
				if err != nil {
					t.Fatalf("unresolved identity or store read: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("FIFO config blocked project Get/List")
			}
		})
	}
}
