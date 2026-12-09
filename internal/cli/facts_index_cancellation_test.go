package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

// Cancel a real context after work has started, without scheduler-sensitive
// sleeps. Done and Err still share the underlying context's cancellation state.
type factIndexCancelChecks struct {
	context.Context
	cancel    context.CancelFunc
	remaining atomic.Int32
	onCancel  func()
}

func (c *factIndexCancelChecks) Err() error {
	if c.remaining.Add(-1) == 0 {
		if c.onCancel != nil {
			c.onCancel()
		}
		c.cancel()
	}
	return c.Context.Err()
}
func factIndexCancelDuring(t *testing.T, checks int32, onCancel func()) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	observed := &factIndexCancelChecks{Context: ctx, cancel: cancel, onCancel: onCancel}
	observed.remaining.Store(checks)
	return observed
}

func TestFactIndexCancellationDuringPreparation(t *testing.T) {
	t.Parallel()
	source := make([]factRecord, 128)
	for i := range source {
		source[i] = factIndexTestRecord(fmt.Sprint(i), fmt.Sprintf("checkpoint retry component%d", i))
	}
	digest, keys, err := factIndexSourceRevision(context.Background(), "cancel-work", source)
	if err != nil {
		t.Fatal(err)
	}
	index, data, err := prepareFactIndex(context.Background(), digest, source, keys)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(context.Context) error{
		"source-revision": func(ctx context.Context) error {
			_, _, err := factIndexSourceRevision(ctx, "cancel-work", source)
			return err
		},
		"token-preparation": func(ctx context.Context) error { _, _, err := prepareFactIndex(ctx, digest, source, keys); return err },
		"decoding":          func(ctx context.Context) error { _, err := decodeFactIndex(ctx, data, digest, keys); return err },
		"postings":          func(ctx context.Context) error { _, err := index.postings(ctx, "retry"); return err },
		"filtered-statistics": func(ctx context.Context) error {
			_, err := prepareIndexedFactScores(ctx, index, nil, source, []string{"retry"}, nil)
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := run(factIndexCancelDuring(t, 4, nil)); !errors.Is(err, context.Canceled) {
				t.Fatalf("mid-operation cancellation lost: %v", err)
			}
		})
	}
	t.Run("writer-lock-released", func(t *testing.T) {
		t.Parallel()
		env := factIndexTestEnv(t)
		scope := "cancel-build"
		pinned, err := openFactIndexPinnedDirectory(env, scope)
		if err != nil {
			t.Fatal(err)
		}
		defer pinned.Close()
		held := false
		ctx := factIndexCancelDuring(t, int32(len(source)+7), func() {
			lock, err := brainstore.TryFileLockIn(pinned.scope, factIndexLockName)
			held = errors.Is(err, brainstore.ErrFileLockTimeout)
			if lock != nil {
				_ = lock.Close()
			}
		})
		if _, err := openFactPreparedIndex(ctx, env, scope, source); !errors.Is(err, context.Canceled) {
			t.Fatalf("build cancellation: %v", err)
		}
		if !held {
			t.Fatal("fixture did not cancel while the cache writer lock was held")
		}
		lock, err := brainstore.TryFileLockIn(pinned.scope, factIndexLockName)
		if err != nil {
			t.Fatalf("canceled builder retained lock: %v", err)
		}
		if err = lock.Close(); err != nil {
			t.Fatal(err)
		}
		err = walkFactIndexEntries(context.Background(), pinned, func(entry os.DirEntry) (bool, error) {
			if entry.Name() == factIndexLockName {
				return true, nil
			}
			return false, fmt.Errorf("canceled preparation left an artifact: %s", entry.Name())
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestFactIndexCancellationDuringArtifactIO(t *testing.T) {
	t.Parallel()
	words := make([]string, 20000)
	for i := range words {
		words[i] = fmt.Sprintf("term%05d", i)
	}
	source := []factRecord{factIndexTestRecord("large", strings.Join(words, " "))}
	env := factIndexTestEnv(t)
	scope := "cancel-io"
	index, path := factIndexTestArtifact(t, env, scope, source)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= 128<<10 {
		t.Fatalf("fixture does not span enough IO chunks: %d", len(raw))
	}
	pinned, err := openFactIndexPinnedDirectory(env, scope)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if _, err = readFactPreparedIndex(factIndexCancelDuring(t, 2, nil), pinned, index.generation, index.signatures); !errors.Is(err, context.Canceled) {
		t.Fatalf("read cancellation: %v", err)
	}
	if err = publishFactIndexArtifact(factIndexCancelDuring(t, 3, nil), pinned, index.generation, raw); !errors.Is(err, context.Canceled) {
		t.Fatalf("write cancellation: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatal("canceled publication changed committed bytes")
	}
	entries, err := filepath.Glob(filepath.Join(filepath.Dir(path), factIndexPublishPrefix+"*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("canceled publication left private files: %v %v", entries, err)
	}
	if _, err = readFactPreparedIndex(context.Background(), pinned, index.generation, index.signatures); err != nil {
		t.Fatalf("canceled IO left unusable state: %v", err)
	}
}
