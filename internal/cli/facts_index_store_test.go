package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

func factIndexTestArtifact(t *testing.T, env base.EntireEnv, scope string, source []factRecord) (*factPreparedIndex, string) {
	t.Helper()
	index, err := openFactPreparedIndex(context.Background(), env, scope, source)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := factIndexDirectory(env, scope)
	if err != nil {
		t.Fatal(err)
	}
	return index, filepath.Join(dir, index.generation+".lex")
}

func factIndexPreparedSourceError(index *factPreparedIndex, source []factRecord) error {
	if len(index.lengths) != len(source) {
		return fmt.Errorf("prepared source count changed")
	}
	terms := map[string]bool{"absentzz": true}
	for i, record := range source {
		tokens := factSearchTokens(record)
		if index.lengths[i] != len(tokens) {
			return fmt.Errorf("stale document length")
		}
		for _, term := range tokens {
			terms[term] = true
		}
	}
	for term := range terms {
		want := []factIndexPosting{}
		for i, record := range source {
			n := 0
			for _, token := range factSearchTokens(record) {
				if token == term {
					n++
				}
			}
			if n > 0 {
				want = append(want, factIndexPosting{i, n})
			}
		}
		got, err := index.postings(context.Background(), term)
		if err != nil || len(got) != len(want) {
			return fmt.Errorf("stale posting%q: got%v err%v want%v", term, got, err, want)
		}
		for i := range want {
			if got[i] != want[i] {
				return fmt.Errorf("stale posting%q: got%v want%v", term, got, want)
			}
		}
	}
	return nil
}
func factIndexAssertSource(t *testing.T, index *factPreparedIndex, source []factRecord) {
	t.Helper()
	if err := factIndexPreparedSourceError(index, source); err != nil {
		t.Fatal(err)
	}
}

func TestFactIndexStoreReusesPreparationWithoutWarmWrites(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	source := []factRecord{factIndexTestRecord("one", "apple retry")}
	first, path := factIndexTestArtifact(t, env, "reuse", source)
	if first.reused {
		t.Fatal("first generation reused")
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	current := factIndexTestClone(t, source)
	current[0].Author = "current-author"
	current[0].ID = "current-id"
	current[0].UpdatedAt = factIndexTestClock()
	current[0].Status = factStatusRetracted
	second, err := openFactPreparedIndex(context.Background(), env, "reuse", current)
	if err != nil || !second.reused {
		t.Fatalf("metadata-only write rebuilt lexical data: %v", err)
	}
	factIndexAssertSource(t, second, current)
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || !bytes.Equal(data, again) {
		t.Fatal("warm read rewrote cache")
	}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("unexpected scratch/descriptor files: %v", entries)
	}
}

func TestFactIndexStoreSameStatTextChangesInvalidate(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	brain := filepath.Join(env.PluginDataDir, "repos", "local", "fixture")
	source := []factRecord{factIndexTestRecord("one", "apple retry")}
	if err := factstore.Write(brain, source); err != nil {
		t.Fatal(err)
	}
	loaded, err := factstore.Load(brain)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := factIndexTestArtifact(t, env, brain, loaded)
	path := filepath.Join(brain, factstore.RepositoryPath)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	source[0].Text = "grape retry"
	if err = factstore.Write(brain, source); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("invalid same-stat fixture: %v", err)
	}
	loaded, err = factstore.Load(brain)
	if err != nil {
		t.Fatal(err)
	}
	index, err := openFactPreparedIndex(context.Background(), env, brain, loaded)
	if err != nil || index.reused || index.generation == old.generation {
		t.Fatalf("same-stat source edit reused old preparation: %v", err)
	}
	factIndexAssertSource(t, index, loaded)
}

func TestFactIndexStoreRebuildsDamagedGenerations(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"missing", "truncated", "checksum", "format", "source", "count", "posting"} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			env := factIndexTestEnv(t)
			source := []factRecord{factIndexTestRecord("one", "apple apple retry")}
			index, path := factIndexTestArtifact(t, env, variant, source)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body := append([]byte(nil), raw[:len(raw)-sha256.Size]...)
			switch variant {
			case "missing":
				err = os.Remove(path)
			case "truncated":
				err = os.Truncate(path, 17)
			case "checksum":
				raw[len(raw)-1] ^= 1
				err = os.WriteFile(path, raw, 0600)
			case "posting":
				position := index.spans[0][0]
				raw[position+1]++
				err = os.WriteFile(path, raw, 0600)
			default:
				switch variant {
				case "format":
					body[len(factIndexMagic)-2] = '9'
				case "source":
					body[len(factIndexMagic)] = 'z'
				case "count":
					body[len(factIndexMagic)+sha256.Size*2+1]++
				}
				err = os.WriteFile(path, sealFactIndex(body), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			rebuilt, err := openFactPreparedIndex(context.Background(), env, variant, source)
			if err != nil || rebuilt.reused {
				t.Fatalf("damaged generation reused: %v", err)
			}
			factIndexAssertSource(t, rebuilt, source)
		})
	}
}

func TestFactIndexStoreRejectsUnsafeAliases(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cache", "namespace", "scope", "artifact-symlink", "artifact-hardlink"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			env := factIndexTestEnv(t)
			scope := kind
			source := []factRecord{factIndexTestRecord("one", "apple retry")}
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "untouched")
			if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "cache" {
				if err := os.Remove(env.PluginCacheDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, env.PluginCacheDir); err != nil {
					t.Skip(err)
				}
			} else if kind == "namespace" {
				if err := os.Symlink(outside, filepath.Join(env.PluginCacheDir, factIndexNamespace)); err != nil {
					t.Skip(err)
				}
			} else {
				pinned, err := openFactIndexPinnedDirectory(env, scope)
				if err != nil {
					t.Fatal(err)
				}
				pinned.Close()
				dir, err := factIndexDirectory(env, scope)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "scope" {
					if err = os.Remove(dir); err != nil {
						t.Fatal(err)
					}
					if err = os.Symlink(outside, dir); err != nil {
						t.Skip(err)
					}
				} else {
					digest, _, err := factIndexSourceRevision(context.Background(), scope, source)
					if err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(dir, digest+".lex")
					if kind == "artifact-hardlink" {
						err = os.Link(sentinel, path)
					} else {
						err = os.Symlink(sentinel, path)
					}
					if err != nil {
						t.Skip(err)
					}
				}
			}
			if _, err := openFactPreparedIndex(context.Background(), env, scope, source); err == nil {
				t.Fatal("accepted unsafe cache alias")
			}
			got, err := os.ReadFile(sentinel)
			if err != nil || string(got) != "unchanged" {
				t.Fatalf("changed outside file: %q %v", got, err)
			}
		})
	}
}

func TestFactIndexStoreBusyLockAndCancellation(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	pinned, err := openFactIndexPinnedDirectory(env, "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	lock, err := brainstore.TryFileLockIn(pinned.scope, factIndexLockName)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = openFactPreparedIndex(ctx, env, "busy", []factRecord{factIndexTestRecord("one", "apple")})
	if !errors.Is(err, brainstore.ErrFileLockTimeout) {
		t.Fatalf("optional cache waited or changed busy sentinel: %v", err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	if _, err = openFactPreparedIndex(canceled, env, "busy", nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFactIndexStoreBoundsGenerationsAndOrphans(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	source := []factRecord{factIndexTestRecord("one", "apple")}
	for i := 0; i < 6; i++ {
		source[0].Text = fmt.Sprintf("apple revision%d", i)
		_, path := factIndexTestArtifact(t, env, "bounds", source)
		dir := filepath.Dir(path)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) > 3 {
			t.Fatalf("unbounded cache files: %d", len(entries))
		}
	}
	pinned, err := openFactIndexPinnedDirectory(env, "bounds")
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	file, name, err := createFactIndexPublicationLeaf(pinned.scope, ".lex")
	if err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	if err = cleanupFactIndexOrphans(context.Background(), pinned); err != nil {
		t.Fatal(err)
	}
	if _, err = pinned.scope.Lstat(name); !os.IsNotExist(err) {
		t.Fatal("orphan retained")
	}
}

func TestFactIndexStoreBudgetFailureIsNotRetried(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	var text strings.Builder
	for i := 0; i < factIndexMaxTerms+1; i++ {
		fmt.Fprintf(&text, "w%05x ", i)
	}
	source := []factRecord{factIndexTestRecord("one", text.String())}
	_, err := openFactPreparedIndex(context.Background(), env, "budget", source)
	if !errors.Is(err, errFactIndexOverBudget) {
		t.Fatalf("budget detection: %v", err)
	}
	digest, _, err := factIndexSourceRevision(context.Background(), "budget", source)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := factIndexDirectory(env, "budget")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, digest+".lex")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = openFactPreparedIndex(context.Background(), env, "budget", source); !errors.Is(err, errFactIndexOverBudget) {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unprofitable build retried")
	}
	source[0].Text = "small corpus now fits"
	index, err := openFactPreparedIndex(context.Background(), env, "budget", source)
	if err != nil {
		t.Fatal(err)
	}
	factIndexAssertSource(t, index, source)
}

type factIndexKillSpec struct {
	Config, Data, State, Cache, Scope, Phase string
	Source                                   []factRecord
	Same                                     bool
}

func factIndexVariantEncoding(data []byte) []byte {
	body := data[:len(data)-sha256.Size]
	offset := len(factIndexMagic) + sha256.Size*2 + 1
	variant := append([]byte(nil), body[:offset]...)
	variant = append(variant, body[offset]|128, 0)
	variant = append(variant, body[offset+1:]...)
	return sealFactIndex(variant)
}

func TestFactIndexArtifactProcessHelper(t *testing.T) {
	t.Parallel()
	path := os.Getenv("ENTIRE_ENH004_KILL_SPEC")
	if path == "" {
		t.Skip("subprocess helper")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var spec factIndexKillSpec
	if err = json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	env := base.EntireEnv{PluginConfigDir: spec.Config, PluginDataDir: spec.Data, PluginStateDir: spec.State, PluginCacheDir: spec.Cache}
	pinned, err := openFactIndexPinnedDirectory(env, spec.Scope)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	lock, err := brainstore.TryFileLockIn(pinned.scope, factIndexLockName)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	digest, keys, err := factIndexSourceRevision(context.Background(), spec.Scope, spec.Source)
	if err != nil {
		t.Fatal(err)
	}
	_, data, err := prepareFactIndex(context.Background(), digest, spec.Source, keys)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Same {
		data = factIndexVariantEncoding(data)
	}
	err = publishFactIndexArtifactWithBoundary(context.Background(), pinned, digest, data, func(phase string) error {
		if phase == spec.Phase {
			fmt.Fprintln(os.Stdout, "ENH004_READY:"+phase)
			for {
				time.Sleep(time.Second)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Fatal("helper did not reach kill boundary")
}

func TestFactIndexStoreProcessDeathKeepsCompleteGenerations(t *testing.T) {
	t.Parallel()
	for _, same := range []bool{false, true} {
		for _, phase := range []string{"artifact_ready", "artifact_committed"} {
			t.Run(fmt.Sprintf("same=%t/%s", same, phase), func(t *testing.T) {
				t.Parallel()
				env := factIndexTestEnv(t)
				scope := "interrupted"
				old := []factRecord{factIndexTestRecord("one", "apple apple retry")}
				_, path := factIndexTestArtifact(t, env, scope, old)
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				current := factIndexTestClone(t, old)
				if !same {
					current[0].Text = "grape retry"
				}
				spec := factIndexKillSpec{env.PluginConfigDir, env.PluginDataDir, env.PluginStateDir, env.PluginCacheDir, scope, phase, current, same}
				root := t.TempDir()
				specPath := filepath.Join(root, "spec.json")
				raw, err := json.Marshal(spec)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(specPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				executable, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cmd := execx.NonInteractive(ctx, executable, "-test.run=^TestFactIndexArtifactProcessHelper$", "-test.v")
				cmd.Dir = root
				for _, item := range os.Environ() {
					key, _, _ := strings.Cut(item, "=")
					if strings.HasPrefix(key, "ENTIRE_") || strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "XDG_") || key == "HOME" || key == "USERPROFILE" || key == "APPDATA" || key == "LOCALAPPDATA" || key == "TMPDIR" || key == "TMP" || key == "TEMP" || key == "FORCE_COLOR" {
						continue
					}
					cmd.Env = append(cmd.Env, item)
				}
				cmd.Env = append(cmd.Env, "HOME="+root, "USERPROFILE="+root, "APPDATA="+root, "LOCALAPPDATA="+root, "XDG_DATA_HOME="+root, "XDG_STATE_HOME="+root, "TMPDIR="+root, "TMP="+root, "TEMP="+root, "XDG_CONFIG_HOME="+root, "XDG_CACHE_HOME="+root, "ENTIRE_CONFIG_DIR="+root, "ENTIRE_TOKEN_STORE=file", "ENTIRE_TOKEN_STORE_PATH="+filepath.Join(root, "token.json"), "ENTIRE_TEST_AUTH_STORE_FILE="+filepath.Join(root, "auth.json"), "ENTIRE_BRAIN_NO_EGRESS=1", "ENTIRE_ENH004_KILL_SPEC="+specPath)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err = cmd.Start(); err != nil {
					t.Fatal(err)
				}
				ready := make(chan error, 1)
				go func() {
					scan := bufio.NewScanner(stdout)
					for scan.Scan() {
						if scan.Text() == "ENH004_READY:"+phase {
							ready <- nil
							return
						}
					}
					ready <- fmt.Errorf("helper exited before boundary: %v", scan.Err())
				}()
				select {
				case err = <-ready:
				case <-ctx.Done():
					err = ctx.Err()
				}
				if err != nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatalf("kill readiness: %v %s", err, stderr.String())
				}
				if err = cmd.Process.Kill(); err != nil {
					_ = cmd.Wait()
					t.Fatal(err)
				}
				_ = cmd.Wait()
				pinned, err := openFactIndexPinnedDirectory(env, scope)
				if err != nil {
					t.Fatal(err)
				}
				defer pinned.Close()
				digest, keys, err := factIndexSourceRevision(context.Background(), scope, old)
				if err != nil {
					t.Fatal(err)
				}
				retained, err := readFactPreparedIndex(context.Background(), pinned, digest, keys)
				if err != nil {
					t.Fatalf("committed old generation lost: %v", err)
				}
				factIndexAssertSource(t, retained, old)
				if phase == "artifact_ready" {
					after, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(before, after) {
						t.Fatal("failed publication replaced committed bytes")
					}
				}
				if phase == "artifact_committed" {
					digest, keys, err = factIndexSourceRevision(context.Background(), scope, current)
					if err != nil {
						t.Fatal(err)
					}
					committed, err := readFactPreparedIndex(context.Background(), pinned, digest, keys)
					if err != nil {
						t.Fatalf("committed partial generation: %v", err)
					}
					factIndexAssertSource(t, committed, current)
				}
				recovered, err := openFactPreparedIndex(context.Background(), env, scope, current)
				if err != nil {
					t.Fatal(err)
				}
				factIndexAssertSource(t, recovered, current)
			})
		}
	}
}

func TestFactIndexStoreRecoversExcessGenerations(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	scope := "interrupted-revisions"
	ctx := context.Background()
	pinned, err := openFactIndexPinnedDirectory(env, scope)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	interrupted := errors.New("interrupted before pruning")
	for i := range factIndexDirectoryBatchSize + 3 {
		source := []factRecord{factIndexTestRecord("one", fmt.Sprintf("revision%d retry", i))}
		digest, signatures, err := factIndexSourceRevision(ctx, scope, source)
		if err != nil {
			t.Fatal(err)
		}
		_, data, err := prepareFactIndex(ctx, digest, source, signatures)
		if err != nil {
			t.Fatal(err)
		}
		err = publishFactIndexArtifactWithBoundary(ctx, pinned, digest, data, func(phase string) error {
			if phase == "artifact_committed" {
				return interrupted
			}
			return nil
		})
		if !errors.Is(err, interrupted) {
			t.Fatalf("interrupted publication %d: %v", i, err)
		}
	}
	if err := pinned.scope.WriteFile("unrelated", []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	current := []factRecord{factIndexTestRecord("one", "current retry")}
	if _, err := openFactPreparedIndex(ctx, env, scope, current); err != nil {
		t.Fatalf("rebuild in over-limit scope: %v", err)
	}
	warm, err := openFactPreparedIndex(ctx, env, scope, current)
	if err != nil || !warm.reused {
		t.Fatalf("rebuilt snapshot was not reused: %v", err)
	}
	var generations int
	if err := walkFactIndexEntries(ctx, pinned, func(entry os.DirEntry) (bool, error) {
		if _, ok := factIndexGenerationName(entry.Name(), ".lex"); ok {
			generations++
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if generations != 2 {
		t.Fatalf("recovered scope retained %d generations, want 2", generations)
	}
	if data, err := pinned.scope.ReadFile("unrelated"); err != nil || string(data) != "keep" {
		t.Fatalf("unowned file changed during recovery: %q, %v", data, err)
	}
}

func TestFactIndexStoreConcurrentCanonicalSnapshots(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	brain := filepath.Join(env.PluginDataDir, "repos", "local", "concurrent")
	source := []factRecord{factIndexTestRecord("one", "apple retry")}
	if err := factstore.Write(brain, source); err != nil {
		t.Fatal(err)
	}
	var verified atomic.Int32
	errs := make(chan error, 5)
	var group sync.WaitGroup
	group.Go(func() {
		for i := 0; i < 12; i++ {
			records := []factRecord{factIndexTestRecord("one", fmt.Sprintf("revision%d retry", i))}
			if err := factstore.Write(brain, records); err != nil {
				errs <- err
				return
			}
		}
	})
	for range 4 {
		group.Go(func() {
			for range 12 {
				records, err := factstore.Load(brain)
				if err != nil {
					errs <- err
					return
				}
				index, err := openFactPreparedIndex(context.Background(), env, brain, records)
				if err != nil {
					if errors.Is(err, brainstore.ErrFileLockTimeout) || errors.Is(err, errFactIndexUnsafe) || os.IsNotExist(err) {
						continue
					}
					errs <- err
					return
				}
				if err := factIndexPreparedSourceError(index, records); err != nil {
					errs <- err
					return
				}
				verified.Add(1)
			}
		})
	}
	group.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if verified.Load() == 0 {
		t.Fatal("no concurrent snapshot was verified")
	}
}

func TestFactIndexStoreNeedsNoScratchDirectory(t *testing.T) {
	// The invalid temporary directory is process-global; keep this test serial.
	env := factIndexTestEnv(t)
	source := []factRecord{factIndexTestRecord("one", "apple retry")}
	factIndexTestArtifact(t, env, "no-scratch", source)
	unavailable := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(unavailable, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", unavailable)
	t.Setenv("TMP", unavailable)
	t.Setenv("TEMP", unavailable)
	index, err := openFactPreparedIndex(context.Background(), env, "no-scratch", source)
	if err != nil || !index.reused {
		t.Fatalf("warm read required scratch storage: %v", err)
	}
	source[0].Text = "grape retry"
	index, err = openFactPreparedIndex(context.Background(), env, "no-scratch", source)
	if err != nil || index.reused {
		t.Fatalf("build required scratch storage: %v", err)
	}
	factIndexAssertSource(t, index, source)
}

func TestFactIndexStoreRejectsReplacedRootBeforePublication(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	source := []factRecord{factIndexTestRecord("one", "apple retry")}
	pinned, err := openFactIndexPinnedDirectory(env, "replaced-root")
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	digest, keys, err := factIndexSourceRevision(context.Background(), "replaced-root", source)
	if err != nil {
		t.Fatal(err)
	}
	_, data, err := prepareFactIndex(context.Background(), digest, source, keys)
	if err != nil {
		t.Fatal(err)
	}
	old := env.PluginCacheDir + "-retained"
	if err = os.Rename(env.PluginCacheDir, old); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(env.PluginCacheDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = publishFactIndexArtifact(context.Background(), pinned, digest, data); !errors.Is(err, errFactIndexUnsafe) {
		t.Fatalf("replaced cache root accepted: %v", err)
	}
	entries, err := os.ReadDir(env.PluginCacheDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("replacement root modified: %v %v", entries, err)
	}
	dir, err := pinned.scope.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	entries, err = dir.ReadDir(-1)
	if err != nil || len(entries) != 0 {
		t.Fatalf("detached root modified before rejection: %v %v", entries, err)
	}
}
