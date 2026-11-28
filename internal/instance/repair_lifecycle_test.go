package instance_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/manager"
)

func TestRepairLifecycleChild(t *testing.T) {
	path := os.Getenv("EY_INST_LIFECYCLE_FIXTURE")
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var err error
	if os.Getenv("EY_INST_LIFECYCLE_MODE") == "env" {
		err = manager.ExecuteWithConfigEnv(ctx, "zeroclaw", path, manager.ActionStart, nil)
	} else {
		err = manager.ExecuteWithConfig(ctx, "zeroclaw", path, manager.ActionStart)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("lifecycle did not wait for the repair lock")
	}
}
