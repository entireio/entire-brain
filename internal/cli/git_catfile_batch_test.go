package cli

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const batchTestSpec = "HEAD:blob.txt"

func newBatchTestRepo(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	// Registered AFTER t.TempDir so it runs BEFORE TempDir's RemoveAll
	// (cleanups are LIFO): on Windows a live child's CWD inside the repo makes
	// directory removal fail.
	t.Cleanup(closeCatFileBatches)
	liveGit(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "blob.txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	liveGit(t, dir, "add", "blob.txt")
	liveGit(t, dir, "commit", "-q", "-m", "one")
	return dir
}

// perExecOnlyRunner runs commands exactly like ExecRunner but does not claim
// the cat-file batch capability, so it drives the per-exec fallback path.
type perExecOnlyRunner struct{}

func (perExecOnlyRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, []byte, error) {
	return ExecRunner{}.Run(ctx, dir, name, args...)
}

func (perExecOnlyRunner) RunWithEnv(ctx context.Context, dir string, env map[string]string, name string, args ...string) ([]byte, []byte, error) {
	return ExecRunner{}.RunWithEnv(ctx, dir, env, name, args...)
}

func TestCatFileBatchReadReturnsBlobContent(t *testing.T) {
	content := strings.Repeat("transcript line\n", 200)
	dir := newBatchTestRepo(t, content)
	for range 3 { // repeated reads reuse one child and stay in sync
		got, err := catFileBatchRead(context.Background(), dir, batchTestSpec, true)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != content {
			t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(content))
		}
	}
}

func TestCatFileBatchMissingIsDefinitiveAndNonFatal(t *testing.T) {
	dir := newBatchTestRepo(t, "hello\n")
	_, err := catFileBatchRead(context.Background(), dir, "HEAD:absent.txt", true)
	if !errors.Is(err, errGitObjectMissing) {
		t.Fatalf("want errGitObjectMissing, got %v", err)
	}
	// The child must survive a missing answer and serve the next read.
	got, err := catFileBatchRead(context.Background(), dir, batchTestSpec, true)
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("read after missing: %q %v", got, err)
	}
}

func TestCatFileBatchFailureCoolsDownThenRespawns(t *testing.T) {
	dir := newBatchTestRepo(t, "respawn\n")
	ctx := context.Background()
	if _, err := catFileBatchRead(ctx, dir, batchTestSpec, true); err != nil {
		t.Fatal(err)
	}
	key := catFileBatchKey{gitDir: dir, localOnly: true}
	catFileBatchMu.Lock()
	entry := catFileBatchEntries[key]
	catFileBatchMu.Unlock()
	if entry == nil || entry.proc == nil {
		t.Fatal("expected a registered batch child")
	}
	entry.proc.mu.Lock()
	entry.proc.fail(errors.New("induced failure"))
	entry.proc.mu.Unlock()
	// During the cooldown the key answers an error without spawning.
	if _, err := catFileBatchRead(ctx, dir, batchTestSpec, true); err == nil || errors.Is(err, errGitObjectMissing) {
		t.Fatalf("want a cooldown error, got %v", err)
	}
	// An expired tombstone respawns a working child.
	catFileBatchMu.Lock()
	catFileBatchEntries[key].retryAfter = time.Now().Add(-time.Second)
	catFileBatchMu.Unlock()
	got, err := catFileBatchRead(ctx, dir, batchTestSpec, true)
	if err != nil || string(got) != "respawn\n" {
		t.Fatalf("read after cooldown: %q %v", got, err)
	}
}

func TestLocalObjectTypeBatchAndFallbackAgree(t *testing.T) {
	dir := newBatchTestRepo(t, "typed\n")
	ctx := context.Background()
	batched, err := localObjectType(ctx, ExecRunner{}, dir, batchTestSpec)
	if err != nil {
		t.Fatal(err)
	}
	perExec, err := localObjectType(ctx, perExecOnlyRunner{}, dir, batchTestSpec)
	if err != nil {
		t.Fatal(err)
	}
	if batched != "blob" || perExec != "blob" {
		t.Fatalf("want blob/blob, got %q/%q", batched, perExec)
	}
	// On platforms where the gate disables batching, the missing object still
	// errors — just not with the batch sentinel.
	if _, err := localObjectType(ctx, ExecRunner{}, dir, "HEAD:absent.txt"); err == nil {
		t.Fatal("want an error for a missing object")
	} else if runnerAllowsCatFileBatch(ExecRunner{}) && !errors.Is(err, errGitObjectMissing) {
		t.Fatalf("want errGitObjectMissing, got %v", err)
	}
	if _, err := localObjectType(ctx, perExecOnlyRunner{}, dir, "HEAD:absent.txt"); err == nil {
		t.Fatal("per-exec path must also error for a missing object")
	}
}

func TestCatFileWithPolicyMatchesPerExec(t *testing.T) {
	content := "policy parity\n"
	dir := newBatchTestRepo(t, content)
	ctx := context.Background()
	for _, localOnly := range []bool{true, false} {
		batched, err := catFileWithPolicy(ctx, ExecRunner{}, dir, "HEAD", "blob.txt", localOnly)
		if err != nil {
			t.Fatalf("batched localOnly=%v: %v", localOnly, err)
		}
		perExec, err := catFileWithPolicy(ctx, perExecOnlyRunner{}, dir, "HEAD", "blob.txt", localOnly)
		if err != nil {
			t.Fatalf("per-exec localOnly=%v: %v", localOnly, err)
		}
		if string(batched) != content || string(perExec) != content {
			t.Fatalf("localOnly=%v: batched %q per-exec %q", localOnly, batched, perExec)
		}
	}
	if _, err := catFileWithPolicy(ctx, ExecRunner{}, dir, "HEAD", "absent.txt", true); err == nil {
		t.Fatal("want error for a missing path")
	}
}

func TestCatFileBatchCancelledFirstCallerDoesNotPoisonTheKey(t *testing.T) {
	dir := newBatchTestRepo(t, "unpoisoned\n")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := catFileBatchRead(cancelled, dir, batchTestSpec, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled for the cancelled caller, got %v", err)
	}
	// The key must stay healthy: no cooldown tombstone from the cancelled caller.
	got, err := catFileBatchRead(context.Background(), dir, batchTestSpec, true)
	if err != nil || string(got) != "unpoisoned\n" {
		t.Fatalf("read after cancelled first caller: %q %v", got, err)
	}
}

func TestCatFileBatchStalledChildIsKilledAtDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh; batching is disabled on Windows anyway")
	}
	// A child that swallows requests and never answers simulates a stalled
	// lazy fetch; the caller's deadline must kill it rather than hang.
	cmd := exec.Command("sh", "-c", "cat > /dev/null")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &catFileBatchProc{
		key:    catFileBatchKey{gitDir: t.TempDir(), localOnly: true},
		cmd:    cmd,
		in:     in,
		out:    bufio.NewReader(out),
		stderr: &cappedBuffer{limit: 1024},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err = p.request(ctx, "deadbeef", true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("request hung %v past its 100ms deadline", elapsed)
	}
	if !p.isBrokenForTest() {
		t.Fatal("a killed child must be marked broken")
	}
}

func (p *catFileBatchProc) isBrokenForTest() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.broken
}

func TestCatFileBatchRejectsWhitespaceSpecs(t *testing.T) {
	dir := newBatchTestRepo(t, "x\n")
	for _, spec := range []string{"HEAD:a\nHEAD:b", "HEAD:has space.txt"} {
		if _, err := catFileBatchRead(context.Background(), dir, spec, true); err == nil {
			t.Fatalf("want error for spec %q", spec)
		}
	}
}

func TestCatFileBatchConcurrentReadsStayInSync(t *testing.T) {
	content := strings.Repeat("row\n", 500)
	dir := newBatchTestRepo(t, content)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				got, err := catFileBatchRead(ctx, dir, batchTestSpec, true)
				if err != nil {
					errs <- err
					return
				}
				if string(got) != content {
					errs <- errors.New("content mismatch under concurrency")
					return
				}
				if _, err := catFileBatchRead(ctx, dir, "HEAD:absent.txt", true); !errors.Is(err, errGitObjectMissing) {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// The per-exec path has to classify from an exit code, because `cat-file -t`
// answers a missing object with exit 128 and a `fatal:` line -- the same status
// a repository that cannot be opened produces. Against REAL git: a resolvable
// spec whose object has been pruned is typed as errGitObjectMissing, and an
// unresolvable spec is deliberately not, because its 128 is indistinguishable
// from an unusable repository without reading git's prose.
func TestLocalObjectTypePerExecClassifiesMissingByExitCode(t *testing.T) {
	dir := newBatchTestRepo(t, "pruned\n")
	ctx := context.Background()
	oid := strings.TrimSpace(liveGit(t, dir, "rev-parse", batchTestSpec))
	if len(oid) < 3 {
		t.Fatalf("rev-parse %s returned %q", batchTestSpec, oid)
	}
	// Present: the per-exec probe answers the type and asks nothing further.
	if kind, err := localObjectType(ctx, perExecOnlyRunner{}, dir, batchTestSpec); err != nil || kind != "blob" {
		t.Fatalf("want blob, got %q %v", kind, err)
	}
	// Prune the object itself, leaving the tree entry that names it. This is
	// the shape a partial clone or a pruned checkpoint leaves behind, and the
	// one case the export may skip a session over.
	if err := os.Remove(filepath.Join(dir, ".git", "objects", oid[:2], oid[2:])); err != nil {
		t.Fatalf("pruning the blob: %v", err)
	}
	_, err := localObjectType(ctx, perExecOnlyRunner{}, dir, batchTestSpec)
	if !errors.Is(err, errGitObjectMissing) {
		t.Fatalf("a pruned object must be typed as missing, got %v", err)
	}
	// An unresolvable spec errors, but NOT as a missing object: on this path
	// that verdict is reserved for git's exit 1.
	_, err = localObjectType(ctx, perExecOnlyRunner{}, dir, "HEAD:absent.txt")
	if err == nil {
		t.Fatal("an unresolvable spec must still error")
	}
	if errors.Is(err, errGitObjectMissing) {
		t.Fatalf("git's generic exit 128 was read as a missing object: %v", err)
	}
}

// registeredCatFileBatchProc returns the child the registry holds for key, or
// nil when the slot is empty or a tombstone.
func registeredCatFileBatchProc(key catFileBatchKey) *catFileBatchProc {
	catFileBatchMu.Lock()
	defer catFileBatchMu.Unlock()
	if e, ok := catFileBatchEntries[key]; ok {
		return e.proc
	}
	return nil
}

// reapedForTest reports whether the idle reaper retired p and whether its OS
// process has been waited for.
func (p *catFileBatchProc) reapedForTest() (retired, exited bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.retired, p.cmd.ProcessState != nil
}

// A watch daemon keeps reading through the same registry for weeks, so a child
// that serves no request must not live as long as the daemon (#683). The
// reaper leaves a recently used child alone, shuts an idle one down, and frees
// its slot without a cooldown, so the next read spawns a working child at once.
func TestCatFileBatchIdleChildIsReapedAndRespawns(t *testing.T) {
	dir := newBatchTestRepo(t, "reaped\n")
	ctx := context.Background()
	if _, err := catFileBatchRead(ctx, dir, batchTestSpec, true); err != nil {
		t.Fatal(err)
	}
	key := catFileBatchKey{gitDir: dir, localOnly: true}
	p := registeredCatFileBatchProc(key)
	if p == nil {
		t.Fatal("expected a registered batch child")
	}

	p.reapIfIdle() // used just now: must survive
	if retired, exited := p.reapedForTest(); retired || exited {
		t.Fatalf("a child used within the idle timeout was reaped (retired=%v exited=%v)", retired, exited)
	}
	if registeredCatFileBatchProc(key) != p {
		t.Fatal("a child in use lost its registry slot")
	}

	p.mu.Lock()
	p.lastUsed = time.Now().Add(-2 * p.idleTimeout)
	p.mu.Unlock()
	p.reapIfIdle()
	if retired, exited := p.reapedForTest(); !retired || !exited {
		t.Fatalf("an idle child must be shut down and waited for (retired=%v exited=%v)", retired, exited)
	}
	catFileBatchMu.Lock()
	_, slotted := catFileBatchEntries[key]
	catFileBatchMu.Unlock()
	if slotted {
		t.Fatal("a reaped child must free its slot, not leave a cooldown tombstone")
	}

	got, err := catFileBatchRead(ctx, dir, batchTestSpec, true)
	if err != nil || string(got) != "reaped\n" {
		t.Fatalf("read after reaping: %q %v", got, err)
	}
	if fresh := registeredCatFileBatchProc(key); fresh == nil || fresh == p {
		t.Fatal("the read after reaping must run on a fresh child")
	}
}

// The timer, not only its callback: a child left alone past its idle timeout
// exits on its own, with no caller and no closeCatFileBatches.
func TestCatFileBatchIdleTimerReapsTheChild(t *testing.T) {
	dir := newBatchTestRepo(t, "timer\n")
	ctx := context.Background()
	// Spawned with no reaper so setup time cannot retire the child; the short
	// timer is armed only once the child has served a request.
	p, err := spawnCatFileBatch(ctx, catFileBatchKey{gitDir: dir, localOnly: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.mu.Lock()
		p.shutdown()
		p.mu.Unlock()
	})
	if body, _, err := p.request(ctx, batchTestSpec, true); err != nil || string(body) != "timer\n" {
		t.Fatalf("request: %q %v", body, err)
	}
	p.mu.Lock()
	p.idleTimeout = 50 * time.Millisecond
	p.touch()
	p.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		retired, exited := p.reapedForTest()
		if retired && exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle child still running 5s past a 50ms idle timeout (retired=%v exited=%v)", retired, exited)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := p.request(ctx, batchTestSpec, true); !errors.Is(err, errCatFileBatchRetired) {
		t.Fatalf("a request on a reaped child must say so, got %v", err)
	}
}

// A caller can look a child up just before the reaper retires it. That child
// did not fail, so the caller is served by a fresh one rather than sent to the
// per-exec path, and the stale slot is not reused.
func TestCatFileBatchRequestRetriesAReapedChild(t *testing.T) {
	dir := newBatchTestRepo(t, "retried\n")
	ctx := context.Background()
	key := catFileBatchKey{gitDir: dir, localOnly: true}
	if _, err := catFileBatchRead(ctx, dir, batchTestSpec, true); err != nil {
		t.Fatal(err)
	}
	p := registeredCatFileBatchProc(key)
	if p == nil {
		t.Fatal("expected a registered batch child")
	}
	p.mu.Lock()
	p.lastUsed = time.Now().Add(-2 * p.idleTimeout)
	p.mu.Unlock()
	p.reapIfIdle()
	// Put the retired child back in its slot: the state a caller sees when it
	// fetched the child from the registry before the reaper ran.
	stale := &catFileBatchEntry{proc: p}
	stale.once.Do(func() {})
	catFileBatchMu.Lock()
	catFileBatchEntries[key] = stale
	catFileBatchMu.Unlock()

	got, err := catFileBatchRead(ctx, dir, batchTestSpec, true)
	if err != nil || string(got) != "retried\n" {
		t.Fatalf("read through a reaped child: %q %v", got, err)
	}
	if fresh := registeredCatFileBatchProc(key); fresh == nil || fresh == p {
		t.Fatal("the retry must run on a fresh child, not the reaped one")
	}
}

// A zero idle timeout means no reaper, and the callback honours that on its
// own rather than relying on the timer never being armed.
func TestCatFileBatchZeroIdleTimeoutIsNeverReaped(t *testing.T) {
	dir := newBatchTestRepo(t, "kept\n")
	ctx := context.Background()
	p, err := spawnCatFileBatch(ctx, catFileBatchKey{gitDir: dir, localOnly: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.mu.Lock()
		p.shutdown()
		p.mu.Unlock()
	})
	p.reapIfIdle()
	if retired, exited := p.reapedForTest(); retired || exited {
		t.Fatalf("a child with no idle timeout was reaped (retired=%v exited=%v)", retired, exited)
	}
	if body, _, err := p.request(ctx, batchTestSpec, true); err != nil || string(body) != "kept\n" {
		t.Fatalf("request after a no-op reap: %q %v", body, err)
	}
}
