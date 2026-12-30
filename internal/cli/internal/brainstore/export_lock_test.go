package brainstore

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Two exports over one brain each read and write the record of unreadable
// checkpoints and the manifest in several steps, so one export's older view
// can overwrite what the other just wrote. An unattended export that finds
// another one running skips its turn.
func TestAnUnattendedExportSkipsWhileAnotherRuns(t *testing.T) {
	t.Parallel()
	brainDir := t.TempDir()
	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithExportPassLock(t.Context(), brainDir, 0, nil, func() error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside

	skipped, ran := false, false
	err := WithExportPassLock(t.Context(), brainDir, 0, func() { skipped = true }, func() error {
		ran = true
		return nil
	})
	close(release)
	if firstErr := <-done; firstErr != nil {
		t.Fatalf("first export: %v", firstErr)
	}
	if err != nil {
		t.Fatalf("the unattended export must skip cleanly, not fail: %v", err)
	}
	if ran || !skipped {
		t.Fatalf("the unattended export ran=%v skipped=%v while another export held the brain", ran, skipped)
	}
}

// A refresh the user runs waits for the running export instead of skipping:
// they asked for this one.
func TestARequestedExportWaitsForTheRunningOne(t *testing.T) {
	t.Parallel()
	brainDir := t.TempDir()
	inside := make(chan struct{})
	released := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithExportPassLock(t.Context(), brainDir, 0, nil, func() error {
			close(inside)
			time.Sleep(50 * time.Millisecond)
			close(released)
			return nil
		})
	}()
	<-inside

	err := WithExportPassLock(t.Context(), brainDir, 5*time.Second, nil, func() error {
		select {
		case <-released:
		default:
			t.Error("the requested export ran while the other export still held the brain")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("requested export: %v", err)
	}
	if firstErr := <-done; firstErr != nil {
		t.Fatalf("first export: %v", firstErr)
	}
}

// A requested export that waits too long fails with the lock error rather
// than running alongside the other export.
func TestARequestedExportGivesUpAfterItsWait(t *testing.T) {
	t.Parallel()
	brainDir := t.TempDir()
	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithExportPassLock(t.Context(), brainDir, 0, nil, func() error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	err := WithExportPassLock(t.Context(), brainDir, 30*time.Millisecond, nil, func() error {
		t.Error("the requested export ran alongside another export")
		return nil
	})
	close(release)
	<-done
	if !errors.Is(err, ErrFileLockTimeout) {
		t.Fatalf("got %v, want a lock timeout", err)
	}
}

// A failed export releases the brain for the next one.
func TestAFailedExportReleasesTheBrain(t *testing.T) {
	t.Parallel()
	brainDir := t.TempDir()
	want := errors.New("export failed")
	if err := WithExportPassLock(t.Context(), brainDir, 0, nil, func() error { return want }); !errors.Is(err, want) {
		t.Fatalf("got %v, want the export's error", err)
	}
	ran := false
	if err := WithExportPassLock(t.Context(), brainDir, 0, func() { t.Fatal("the lock outlived a failed export") }, func() error {
		ran = true
		return nil
	}); err != nil || !ran {
		t.Fatalf("next export: ran=%v err=%v", ran, err)
	}
}

func TestCancelRequestedExportWhileWaiting(t *testing.T) {
	brainDir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := WithExportPassLock(t.Context(), brainDir, 0, nil, func() error {
		return WithExportPassLock(ctx, brainDir, time.Second, cancel, func() error {
			t.Fatal("a canceled export ran")
			return nil
		})
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation while waiting, got %v", err)
	}
}
