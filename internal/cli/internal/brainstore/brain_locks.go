package brainstore

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
)

const (
	BrainLockDirName      = "locks"
	BrainWriteLockName    = "write.lock"
	brainManifestLockName = "manifest.lock"
	BrainDistillLockName  = "distill-pass.lock"
	BrainExportLockName   = "export-pass.lock"
	BrainWriteLockTimeout = 10 * time.Second
)

func BrainWriteLockPath(brainDir string) string {
	return filepath.Join(brainDir, BrainLockDirName, BrainWriteLockName)
}

func AcquireBrainWriteLock(brainDir string) (func(), error) {
	return AcquireBrainWriteLockTimeout(brainDir, BrainWriteLockTimeout)
}

func AcquireBrainWriteLockTimeout(brainDir string, timeout time.Duration) (func(), error) {
	if timeout < 0 {
		timeout = 0
	}
	return acquirePriorityBrainWriteLock(context.Background(), brainDir, timeout, timeout == 0)
}

func WithBrainWriteLock(brainDir string, fn func() error) error {
	unlock, err := AcquireBrainWriteLock(brainDir)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// WithDistillPassLock is the cross-process guard against two distill passes
// spending agent tokens on the same sessions at once. `setup` creates exactly
// that race: it spawns the detached backfill AND installs a watcher whose first
// tick distills immediately. The brain write lock does not help — it only wraps
// the flush at the END of a pass, so both processes sail through the expensive
// agent calls first and only then serialize on writing the identical facts.
//
// Two properties matter, and both differ from the other brain locks:
//
//   - it is held for the WHOLE pass, not just the write, because the token spend
//     is the resource being protected;
//   - it is TRY-only. A second comer must skip cleanly, not queue behind an
//     hours-long backfill and then re-spend on the sessions that backfill just
//     finished. onBusy reports the skip; the pass returns nil, because "someone
//     else is already doing this" is a success for the caller.
func WithDistillPassLock(brainDir string, onBusy func(), fn func() error) error {
	if err := base.RejectSymlinkedBrainRoot(brainDir); err != nil {
		return err
	}
	if err := base.RejectExistingSymlinkPathComponents(brainDir, BrainLockDirName); err != nil {
		return err
	}
	// timeout 0 = try once; AcquireFileLock reports contention as a timeout.
	lock, err := AcquireFileLock(filepath.Join(brainDir, BrainLockDirName, BrainDistillLockName), "distill_pass_locked", 0)
	if err != nil {
		if errors.Is(err, ErrFileLockTimeout) {
			if onBusy != nil {
				onBusy()
			}
			return nil
		}
		return err
	}
	defer func() { _ = lock.Close() }()
	return fn()
}

// WithExportPassLock lets one session export at a time run against a brain.
// An export reads the record of unreadable checkpoints, asks Entire, saves
// the record, publishes the manifest and then prunes the record, each step
// under the write lock but not as one. Two exports interleaving those steps
// let the older view of one overwrite what the other just wrote. The write
// lock cannot cover the whole pass: it would hold every other writer behind
// minutes of checkpoint reads.
//
// wait 0 is for unattended passes: a second comer skips its turn, onBusy
// reports it, and the pass returns nil, because the running export does the
// same work. A positive wait is for an export someone asked for: it waits
// up to that long, or until cancellation. onBusy runs once on contention.
func WithExportPassLock(ctx context.Context, brainDir string, wait time.Duration, onBusy func(), fn func() error) error {
	if err := base.RejectSymlinkedBrainRoot(brainDir); err != nil {
		return err
	}
	if err := base.RejectExistingSymlinkPathComponents(brainDir, BrainLockDirName); err != nil {
		return err
	}
	path := filepath.Join(brainDir, BrainLockDirName, BrainExportLockName)
	deadline := time.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		lock, err := AcquireFileLock(path, "export_pass_locked", 0)
		if err == nil {
			defer lock.Close()
			return fn()
		}
		if !errors.Is(err, ErrFileLockTimeout) {
			return err
		}
		if onBusy != nil {
			onBusy()
			onBusy = nil
		}
		if wait <= 0 {
			return nil
		}
		if time.Now().Add(FileLockRetryInterval).After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(FileLockRetryInterval):
		}
	}
}

func WithBrainManifestWriteLock(brainDir string, fn func() error) error {
	if err := base.RejectSymlinkedBrainRoot(brainDir); err != nil {
		return err
	}
	if err := base.RejectExistingSymlinkPathComponents(brainDir, BrainLockDirName); err != nil {
		return err
	}
	lock, err := AcquireFileLock(filepath.Join(brainDir, BrainLockDirName, brainManifestLockName), "brain_manifest_locked", BrainWriteLockTimeout)
	if err != nil {
		return err
	}
	defer lock.Close()
	return fn()
}
