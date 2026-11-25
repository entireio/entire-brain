package brainstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
)

func TestRootedFileLockContentionAndRelease(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	first, err := TryFileLockIn(root, "index.lock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	started := time.Now()
	if other, err := TryFileLockIn(root, "index.lock"); !errors.Is(err, ErrFileLockTimeout) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("contending try-lock = %v; want ErrFileLockTimeout", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("optional cache try-lock waited rather than returning contention")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := TryFileLockIn(root, "index.lock")
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "index.lock" {
		t.Fatalf("rooted cache lock wrote diagnostic or other files: %v", entries)
	}
}

func TestRootedFileLockRejectsInvalidLeaves(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", ".", "..", "../outside.lock", "nested/index.lock", filepath.Join(t.TempDir(), "absolute.lock")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if lock, err := TryFileLockIn(root, name); err == nil {
				_ = lock.Close()
				t.Fatalf("accepted invalid leaf %q", name)
			}
		})
	}
	if _, err := TryFileLockIn(nil, "index.lock"); err == nil {
		t.Fatal("accepted nil root")
	}
}

func TestRootedFileLockRejectsAliasesAndDirectories(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"symlink", "hardlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			dir, outside := t.TempDir(), t.TempDir()
			target := filepath.Join(outside, "sentinel")
			const sentinel = "outside bytes must remain unchanged"
			if err := os.WriteFile(target, []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}
			leaf := filepath.Join(dir, "index.lock")
			switch kind {
			case "symlink":
				if err := os.Symlink(target, leaf); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			case "hardlink":
				if err := os.Link(target, leaf); err != nil {
					t.Skipf("hardlink unavailable: %v", err)
				}
			case "directory":
				if err := os.Mkdir(leaf, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			lock, err := TryFileLockIn(root, "index.lock")
			if err == nil {
				_ = lock.Close()
				t.Fatalf("accepted %s cache-lock leaf", kind)
			}
			if kind == "hardlink" && !errors.Is(err, base.ErrFileHardlinked) {
				t.Fatalf("hardlink refusal lost classification: %v", err)
			}
			got, err := os.ReadFile(target)
			if err != nil || string(got) != sentinel {
				t.Fatalf("outside bytes changed: %q (%v)", got, err)
			}
		})
	}
}

func TestRootedFileLockStaysPinnedAcrossPathReplacement(t *testing.T) {
	t.Parallel()
	parent, outside := t.TempDir(), t.TempDir()
	dir, moved := filepath.Join(parent, "cache"), filepath.Join(parent, "cache-moved")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(dir, moved); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("host does not permit renaming an open directory: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	lock, err := TryFileLockIn(root, "index.lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(moved, "index.lock")); err != nil {
		t.Fatalf("pinned directory did not receive lock: %v", err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("path replacement redirected a lock/diagnostic write outside pinned root: %v", entries)
	}
}

const rootedLockHelperEnv = "ENTIRE_BRAIN_TEST_ROOTED_LOCK_DIR"

func TestRootedFileLockProcessHelper(t *testing.T) {
	t.Parallel()
	dir := os.Getenv(rootedLockHelperEnv)
	if dir == "" {
		t.Skip("subprocess helper")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lock, err := TryFileLockIn(root, "index.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	fmt.Println("ROOTED_LOCK_READY")
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}

func TestRootedFileLockKernelReleasesAfterProcessDeath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := execx.NonInteractive(ctx, self, "-test.run=^TestRootedFileLockProcessHelper$")
	private := t.TempDir()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name != "HOME" && !strings.HasPrefix(name, "ENTIRE_") && !strings.HasPrefix(name, "XDG_") && !strings.HasPrefix(name, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env,
		"HOME="+private,
		"XDG_CONFIG_HOME="+filepath.Join(private, "config"),
		"XDG_DATA_HOME="+filepath.Join(private, "data"),
		"XDG_STATE_HOME="+filepath.Join(private, "state"),
		"XDG_CACHE_HOME="+filepath.Join(private, "cache"),
		"ENTIRE_CONFIG_DIR="+filepath.Join(private, "entire-config"),
		"ENTIRE_TOKEN_STORE=file",
		"ENTIRE_TOKEN_STORE_PATH="+filepath.Join(private, "token.json"),
		"ENTIRE_TEST_AUTH_STORE_FILE="+filepath.Join(private, "auth.json"),
		rootedLockHelperEnv+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ROOTED_LOCK_READY" {
		t.Fatalf("child failed to acquire rooted lock: %q (%v)", line, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if other, err := TryFileLockIn(root, "index.lock"); !errors.Is(err, ErrFileLockTimeout) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("another process's lock was not exclusive: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("killed helper unexpectedly exited successfully")
	}
	waited = true
	reacquired, err := TryFileLockIn(root, "index.lock")
	if err != nil {
		t.Fatalf("kernel did not release dead process lock: %v", err)
	}
	if err := reacquired.Close(); err != nil {
		t.Fatal(err)
	}
}
