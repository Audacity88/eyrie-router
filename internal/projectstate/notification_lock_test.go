package projectstate

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestNotifySenderProcessHelper(t *testing.T) {
	path := os.Getenv("SPS_NOTIFY_PATH")
	if path == "" {
		return
	}
	nanos, err := strconv.ParseInt(os.Getenv("SPS_NOTIFY_NOW"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, Options{Now: func() time.Time { return time.Unix(0, nanos) }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sender := contextWake(func(ctx context.Context) error {
		signalFile(t, os.Getenv("SPS_NOTIFY_CONTROL")+".sending")
		<-ctx.Done()
		return ctx.Err()
	})
	if err := NewNotifier(s, sender, NotifyOptions{}).Step(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestNotifyActiveSenderProcessCrash(t *testing.T) {
	s, clock, path := projectStore(t)
	notifySubscribe(t, s, "reader", "all")
	notifyPut(t, s, "state", "writer", "body", "summary")
	control := filepath.Join(t.TempDir(), "control")
	childCtx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestNotifySenderProcessHelper$")
	child.Env = append(os.Environ(), "SPS_NOTIFY_PATH="+path, "SPS_NOTIFY_CONTROL="+control, "SPS_NOTIFY_NOW="+strconv.FormatInt(clock.now().UnixNano(), 10))
	var output bytes.Buffer
	child.Stdout, child.Stderr = &output, &output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	awaitFile(t, control+".sending")
	var id string
	if err := s.db.QueryRow(`SELECT message_id FROM notify_delivery`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	notifyAdvance(clock, notificationLease+time.Second)
	w := &recordingWake{}
	n := NewNotifier(s, w, NotifyOptions{})
	notifyStep(t, n)
	if len(w.all()) != 0 {
		t.Fatal("reclaimed a delivery while another process was sending")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatalf("sender exited before being killed: %s", output.String())
	}
	notifyStep(t, n)
	if p := w.all(); len(p) != 1 || p[0].MessageID != id {
		t.Fatalf("crashed sender did not release its delivery: %+v", p)
	}
	var state string
	var attempts int
	if err := s.db.QueryRow(`SELECT state,attempts FROM notify_delivery`).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != "sent" || attempts != 2 {
		t.Fatalf("crash recovery state=%s attempts=%d", state, attempts)
	}
	locks, err := filepath.Glob(path + ".notify-*.lock")
	if err != nil || len(locks) != 0 {
		t.Fatalf("terminal delivery left lock files: %v, %v", locks, err)
	}
}

func TestNotifyLockFileHygiene(t *testing.T) {
	for _, mode := range []string{"symlink", "readable", "directory"} {
		t.Run(mode, func(t *testing.T) {
			s, _, _ := projectStore(t)
			lock, err := s.tryNotificationLock("delivery")
			if err != nil || lock == nil {
				t.Fatalf("initial lock: %v", err)
			}
			path := lock.Name()
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "symlink":
				if err := os.Rename(path, path+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".target", path); err != nil {
					t.Fatal(err)
				}
			case "readable":
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			lock, err = s.tryNotificationLock("delivery")
			if lock != nil {
				lock.Close()
				t.Fatal("unsafe delivery lock accepted")
			}
			if err == nil {
				t.Fatal("unsafe delivery lock was not refused")
			}
		})
	}
}
