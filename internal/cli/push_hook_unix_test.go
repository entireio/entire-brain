//go:build unix

package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The hook must capture git's ref list, pass the non-deleted local SHAs to
// notify (--pushed), and re-feed the UNCHANGED list to the chained hook —
// which decides the push, so losing its stdin would break privacy filtering.
func TestPushHookForwardsRefListAndChains(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "self")
	argsFile := filepath.Join(dir, "self-args")
	// Publish the complete argument list atomically. The parent can read
	// an empty file between the shell's redirection and printf otherwise.
	child := `#!/bin/sh
printf '%s\n' "$@" > "$0.tmp" && mv "$0.tmp" "$0-args"
`
	if err := os.WriteFile(self, []byte(child), 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, "pre-push")
	if err := os.WriteFile(hook, []byte(pushHookContent(self)), 0o755); err != nil {
		t.Fatal(err)
	}
	backup := hook + pushHookBackupSuffix
	stdinFile := filepath.Join(dir, "backup-stdin")
	if err := os.WriteFile(backup, []byte("#!/bin/sh\ncat > '"+stdinFile+"'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	const (
		sha1 = "630041bf5b7670001df6eaedced9fb99247e6782"
		sha2 = "d2a89cd67f6d23b0a84830e5985944a4ee585d41"
		zero = "0000000000000000000000000000000000000000"
	)
	refList := "refs/heads/feat " + sha1 + " refs/heads/feat " + sha2 + "\n" +
		"refs/heads/gone " + zero + " refs/heads/gone " + sha2 + "\n"

	cmd := exec.Command("sh", hook, "origin", "https://example.com/repo.git")
	cmd.Stdin = strings.NewReader(refList)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hook failed: %v %s", err, out)
	}

	gotStdin, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatalf("chained hook never got stdin: %v", err)
	}
	if string(gotStdin) != refList {
		t.Fatalf("chained hook stdin changed:\n got %q\nwant %q", gotStdin, refList)
	}

	// The notify child is backgrounded; wait for its argv record.
	deadline := time.Now().Add(10 * time.Second)
	var args string
	for {
		data, err := os.ReadFile(argsFile)
		if err == nil {
			args = string(data)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("notify child never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	want := "memory\nnotify\n--event\npush\n--pushed\n" + sha1 + "\n--remote\nhttps://example.com/repo.git\n"
	if args != want {
		t.Fatalf("notify argv:\n got %q\nwant %q (deleted refs' zero SHAs excluded; remote URL forwarded)", args, want)
	}
}

// A local rejection must not start a worker waiting for a push that cannot run.
func TestPushHookRejectedChainSkipsNotify(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "self")
	argsFile := filepath.Join(dir, "self-args")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, "pre-push")
	if err := os.WriteFile(hook, []byte(pushHookContent(self)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook+pushHookBackupSuffix, []byte("#!/bin/sh\ncat >/dev/null\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", hook, "origin", "https://example.com/repo.git")
	cmd.Stdin = strings.NewReader("refs/heads/x 630041bf5b7670001df6eaedced9fb99247e6782 refs/heads/x 0000000000000000000000000000000000000000\n")
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("hook must propagate the chained hook's rejection, got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
		t.Fatalf("notify must not fire on a rejected push (stat err %v)", err)
	}
}

// Without a chained hook the capture must not fail the push: the hook exits
// zero on an empty and a populated ref list alike.
func TestPushHookWithoutBackupStillSucceeds(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "self")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, "pre-push")
	if err := os.WriteFile(hook, []byte(pushHookContent(self)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, stdin := range []string{"", "refs/heads/x 630041bf5b7670001df6eaedced9fb99247e6782 refs/heads/x 0000000000000000000000000000000000000000\n"} {
		cmd := exec.Command("sh", hook, "origin", "https://example.com/repo.git")
		cmd.Stdin = strings.NewReader(stdin)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("hook with stdin %q failed: %v %s", stdin, err, out)
		}
	}
}

// A FIFO at a hook path must fail the read, not block it: os.ReadFile on a
// pipe with no writer hangs before the first byte.
func TestInstallPushHookRefusesFIFOHook(t *testing.T) {
	opts, repoDir, hooksDir := pushHookHarness(t)
	primary := filepath.Join(hooksDir, "pre-push")
	if err := syscall.Mkfifo(primary, 0o755); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := installPushHook(context.Background(), opts, repoDir)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("install must refuse a FIFO in the hook slot")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("install blocked on the FIFO")
	}
}
