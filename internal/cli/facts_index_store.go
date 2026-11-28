package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

const (
	factIndexNamespace          = "fact-lexical-v2"
	factIndexLockName           = "write.lock"
	factIndexPublishPrefix      = ".publish-"
	factIndexDirectoryBatchSize = 32
)

func factIndexDirectory(env base.EntireEnv, scope string) (string, error) {
	if strings.TrimSpace(scope) == "" || len(scope) > 4096 {
		return "", fmt.Errorf("fact index requires a source identity")
	}
	dirs, err := base.ResolvePluginDirs(env)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(scope))
	return filepath.Join(dirs.Cache, factIndexNamespace, hex.EncodeToString(sum[:])), nil
}

// The cache root is resolved by PluginDirs, not derived from an artifact path.
// All descendants are pinned and refuse links before any reads or mutations.
type factIndexPinnedDirectory struct {
	cachePath     string
	cache         *os.Root
	cacheInfo     os.FileInfo
	namespace     *os.Root
	namespaceInfo os.FileInfo
	scope         *os.Root
	scopeInfo     os.FileInfo
	scopeName     string
}

func factIndexOpenDirectoryPath(path string) (*os.Root, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		parentPath := filepath.Dir(path)
		if parentPath == path {
			return nil, nil, err
		}
		parent, _, openErr := factIndexOpenDirectoryPath(parentPath)
		if openErr != nil {
			return nil, nil, openErr
		}
		defer parent.Close()
		name := filepath.Base(path)
		if mkdirErr := parent.Mkdir(name, 0700); mkdirErr != nil && !os.IsExist(mkdirErr) {
			return nil, nil, mkdirErr
		}
		return factIndexOpenChild(parent, name)
	}
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, fmt.Errorf("%w: cache root is not a directory", errFactIndexUnsafe)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, nil, fmt.Errorf("%w: cache root changed while opening", errFactIndexUnsafe)
	}
	return root, info, nil
}

func factIndexOpenChild(parent *os.Root, name string) (*os.Root, os.FileInfo, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, fmt.Errorf("%w: cache component is not a directory", errFactIndexUnsafe)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	opened, err := child.Stat(".")
	current, currentErr := parent.Lstat(name)
	if err != nil || currentErr != nil || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, opened) || !os.SameFile(info, current) {
		_ = child.Close()
		return nil, nil, fmt.Errorf("%w: cache component changed while opening", errFactIndexUnsafe)
	}
	return child, info, nil
}

func factIndexEnsureChild(parent *os.Root, name string) (*os.Root, os.FileInfo, error) {
	child, info, err := factIndexOpenChild(parent, name)
	if !os.IsNotExist(err) {
		return child, info, err
	}
	if err = parent.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
		return nil, nil, err
	}
	return factIndexOpenChild(parent, name)
}

func openFactIndexPinnedDirectory(env base.EntireEnv, scope string) (*factIndexPinnedDirectory, error) {
	dirs, err := base.ResolvePluginDirs(env)
	if err != nil {
		return nil, err
	}
	path, err := factIndexDirectory(env, scope)
	if err != nil {
		return nil, err
	}
	pinned := &factIndexPinnedDirectory{cachePath: dirs.Cache, scopeName: filepath.Base(path)}
	pinned.cache, pinned.cacheInfo, err = factIndexOpenDirectoryPath(dirs.Cache)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*factIndexPinnedDirectory, error) { pinned.Close(); return nil, e }
	pinned.namespace, pinned.namespaceInfo, err = factIndexEnsureChild(pinned.cache, factIndexNamespace)
	if err != nil {
		return fail(err)
	}
	pinned.scope, pinned.scopeInfo, err = factIndexEnsureChild(pinned.namespace, pinned.scopeName)
	if err != nil {
		return fail(err)
	}
	if err = pinned.validate(); err != nil {
		return fail(err)
	}
	return pinned, nil
}

func (p *factIndexPinnedDirectory) Close() {
	if p == nil {
		return
	}
	if p.scope != nil {
		_ = p.scope.Close()
	}
	if p.namespace != nil {
		_ = p.namespace.Close()
	}
	if p.cache != nil {
		_ = p.cache.Close()
	}
}

func (p *factIndexPinnedDirectory) validate() error {
	current, err := os.Lstat(p.cachePath)
	if err != nil || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(p.cacheInfo, current) {
		return fmt.Errorf("%w: cache root changed", errFactIndexUnsafe)
	}
	for _, entry := range []struct {
		parent, child *os.Root
		name          string
		info          os.FileInfo
	}{{p.cache, p.namespace, factIndexNamespace, p.namespaceInfo}, {p.namespace, p.scope, p.scopeName, p.scopeInfo}} {
		current, e := entry.parent.Lstat(entry.name)
		opened, openErr := entry.child.Stat(".")
		if e != nil || openErr != nil || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(entry.info, current) || !os.SameFile(entry.info, opened) {
			return fmt.Errorf("%w: pinned cache directory changed", errFactIndexUnsafe)
		}
	}
	return nil
}

func factIndexOpenLeaf(root *os.Root, name string, max int64) (*os.File, os.FileInfo, error) {
	f, info, err := factIndexOpenRegularLeaf(root, name)
	if err != nil {
		return nil, nil, err
	}
	if info.Size() < 1 || info.Size() > max {
		_ = f.Close()
		return nil, nil, errFactIndexBudget
	}
	return f, info, nil
}

func factIndexOpenRegularLeaf(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: cache leaf is not a regular file", errFactIndexUnsafe)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|base.FileLockOpenFlags()|base.MemoryStateReadOpenFlags(), 0)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	current, currentErr := root.Lstat(name)
	if err != nil || currentErr != nil || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, opened) || !os.SameFile(info, current) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: cache leaf changed while opening", errFactIndexUnsafe)
	}
	if err = base.RejectOpenFileHardlink(name, f, opened, "fact index"); err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %w", errFactIndexUnsafe, err)
	}
	return f, info, nil
}

func factIndexLeafUnchanged(root *os.Root, name string, f *os.File, info os.FileInfo) error {
	opened, err := f.Stat()
	current, currentErr := root.Lstat(name)
	if err != nil || currentErr != nil || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, opened) || !os.SameFile(info, current) || opened.Size() != info.Size() || current.Size() != info.Size() || !opened.ModTime().Equal(info.ModTime()) || !current.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("%w: cache leaf changed during reading", errFactIndexUnsafe)
	}
	if err := base.RejectOpenFileHardlink(name, f, opened, "fact index"); err != nil {
		return fmt.Errorf("%w: %w", errFactIndexUnsafe, err)
	}
	return nil
}

func factIndexRandomName(suffix string) (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return factIndexPublishPrefix + hex.EncodeToString(data[:]) + suffix, nil
}

func createFactIndexPublicationLeaf(root *os.Root, suffix string) (*os.File, string, error) {
	name, err := factIndexRandomName(suffix)
	if err != nil {
		return nil, "", err
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|base.FileLockOpenFlags(), 0600)
	if err != nil {
		return nil, "", err
	}
	return f, name, nil
}

func replaceFactIndexLeaf(p *factIndexPinnedDirectory, from, to string) error {
	if err := p.validate(); err != nil {
		return err
	}
	f, _, err := factIndexOpenRegularLeaf(p.scope, to)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if f != nil {
		if err = f.Close(); err != nil {
			return err
		}
	}
	return p.scope.Rename(from, to)
}

func walkFactIndexEntries(ctx context.Context, p *factIndexPinnedDirectory, visit func(os.DirEntry) (bool, error)) error {
	f, err := p.scope.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := f.ReadDir(factIndexDirectoryBatchSize)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		for _, entry := range entries {
			more, err := visit(entry)
			if err != nil {
				return err
			}
			if !more {
				return p.validate()
			}
		}
		if errors.Is(readErr, io.EOF) {
			return p.validate()
		}
	}
}

func factIndexGenerationName(name, suffix string) (string, bool) {
	if !strings.HasSuffix(name, suffix) {
		return "", false
	}
	digest := strings.TrimSuffix(name, suffix)
	return digest, factIndexHexDigest(digest)
}

func removeFactIndexLeaf(p *factIndexPinnedDirectory, name string) error {
	f, info, err := factIndexOpenRegularLeaf(p.scope, name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = factIndexLeafUnchanged(p.scope, name, f, info); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = p.validate(); err != nil {
		return err
	}
	return p.scope.Remove(name)
}

// Close each directory scan before removing a bounded batch so the next scan
// never depends on offsets from before removal. Ignore unowned filenames.
func removeFactIndexEntries(ctx context.Context, p *factIndexPinnedDirectory, match func(string) bool) error {
	batch := make([]string, 0, factIndexDirectoryBatchSize)
	for {
		batch = batch[:0]
		err := walkFactIndexEntries(ctx, p, func(entry os.DirEntry) (bool, error) {
			if match(entry.Name()) {
				batch = append(batch, entry.Name())
			}
			return len(batch) < factIndexDirectoryBatchSize, nil
		})
		if err != nil {
			return err
		}
		for _, name := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := removeFactIndexLeaf(p, name); err != nil {
				return err
			}
		}
		if len(batch) < factIndexDirectoryBatchSize {
			return p.validate()
		}
	}
}

func factIndexKnownUnusable(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, errFactIndexCorrupt) || errors.Is(err, errFactIndexBudget)
}

func readFactPreparedIndex(ctx context.Context, p *factIndexPinnedDirectory, digest string, signatures []factIndexSignature) (*factPreparedIndex, error) {
	if !factIndexHexDigest(digest) {
		return nil, errFactIndexUnsafe
	}
	name := digest + ".lex"
	f, info, err := factIndexOpenLeaf(p.scope, name, factIndexMaxBytes)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, int(info.Size()))
	for start := 0; start < len(data); {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+(64<<10), len(data))
		if _, err = io.ReadFull(f, data[start:end]); err != nil {
			return nil, fmt.Errorf("%w: incomplete artifact: %w", errFactIndexCorrupt, err)
		}
		start = end
	}
	if err = factIndexLeafUnchanged(p.scope, name, f, info); err != nil {
		return nil, err
	}
	if err = p.validate(); err != nil {
		return nil, err
	}
	return decodeFactIndex(ctx, data, digest, signatures)
}

// The source is the caller's already-loaded canonical snapshot. Optional-cache
// failures never replace it or authorize a different source/visibility policy.
func openFactPreparedIndex(ctx context.Context, env base.EntireEnv, scope string, source []factRecord) (*factPreparedIndex, error) {
	return openFactPreparedIndexWithGuard(ctx, env, scope, source, nil)
}

func openFactPreparedIndexWithGuard(ctx context.Context, env base.EntireEnv, scope string, source []factRecord, canPublish func() bool) (result *factPreparedIndex, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pinned, err := openFactIndexPinnedDirectory(env, scope)
	if err != nil {
		return nil, err
	}
	defer pinned.Close()
	digest, signatures, err := factIndexSourceRevision(ctx, scope, source)
	if err != nil {
		return nil, err
	}
	index, err := readFactPreparedIndex(ctx, pinned, digest, signatures)
	if err == nil {
		return index, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !factIndexKnownUnusable(err) {
		return nil, err
	}
	lock, err := brainstore.TryFileLockIn(pinned.scope, factIndexLockName)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := lock.Close(); err != nil && retErr == nil {
			result = nil
			retErr = err
		}
	}()
	index, err = readFactPreparedIndex(ctx, pinned, digest, signatures)
	if err == nil {
		return index, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !factIndexKnownUnusable(err) {
		return nil, err
	}
	// Refresh holds this same lock through cache removal and the canonical
	// replacement. A query that loaded the old store may scan its snapshot,
	// but it must not put deleted terms back on disk.
	if canPublish != nil && !canPublish() {
		return nil, fmt.Errorf("canonical facts changed before cache publication")
	}
	if err = cleanupFactIndexOrphans(ctx, pinned); err != nil {
		return nil, err
	}
	index, data, err := prepareFactIndex(ctx, digest, source, signatures)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, errFactIndexBudget) {
		marker, headerErr := factIndexHeader(digest, factIndexBudgetKind)
		if headerErr != nil {
			return nil, headerErr
		}
		if err = publishFactIndexArtifact(ctx, pinned, digest, sealFactIndex(marker)); err != nil {
			return nil, err
		}
		return nil, errFactIndexOverBudget
	}
	if err != nil {
		return nil, err
	}
	if err = publishFactIndexArtifact(ctx, pinned, digest, data); err != nil {
		return nil, err
	}
	return index, ctx.Err()
}

// withFactIndexDeletion removes all scope artifacts before a canonical
// deletion. If removal fails, the caller can retry the still-pending deletion.
func withFactIndexDeletion(ctx context.Context, env base.EntireEnv, scope string, write func() error) (retErr error) {
	pinned, err := openFactIndexPinnedDirectory(env, scope)
	if err != nil {
		return err
	}
	defer pinned.Close()
	wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var lock *brainstore.FileLock
	for {
		if err = wait.Err(); err != nil {
			return err
		}
		lock, err = brainstore.TryFileLockIn(pinned.scope, factIndexLockName)
		if !errors.Is(err, brainstore.ErrFileLockTimeout) {
			break
		}
		select {
		case <-wait.Done():
			return wait.Err()
		case <-ticker.C:
		}
	}
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, lock.Close()) }()
	if err = removeFactIndexEntries(ctx, pinned, func(name string) bool {
		_, generation := factIndexGenerationName(name, ".lex")
		return generation || factIndexPublicationName(name)
	}); err != nil {
		return err
	}
	return write()
}

func publishFactIndexArtifact(ctx context.Context, p *factIndexPinnedDirectory, digest string, data []byte) error {
	return publishFactIndexArtifactWithBoundary(ctx, p, digest, data, nil)
}

// One atomic artifact replaces the former descriptor/database commit protocol.
// The two test boundaries permit real process interruption, without global hooks.
func publishFactIndexArtifactWithBoundary(ctx context.Context, p *factIndexPinnedDirectory, digest string, data []byte, boundary func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.validate(); err != nil {
		return err
	}
	if !factIndexHexDigest(digest) || len(data) == 0 || int64(len(data)) > factIndexMaxBytes {
		return errFactIndexBudget
	}
	target, name, err := createFactIndexPublicationLeaf(p.scope, ".lex")
	if err != nil {
		return err
	}
	defer func() { _ = target.Close(); _ = p.scope.Remove(name) }()
	for start := 0; start < len(data); {
		if err = ctx.Err(); err != nil {
			return err
		}
		end := min(start+(64<<10), len(data))
		n, writeErr := target.Write(data[start:end])
		if writeErr != nil {
			return writeErr
		}
		if n != end-start {
			return io.ErrShortWrite
		}
		start = end
	}
	// Close the complete image before its single atomic publication. This
	// disposable cache need not survive power loss: missing or damaged bytes
	// are rebuilt from canonical facts, whose durability remains unchanged.
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = target.Close(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if boundary != nil {
		if err = boundary("artifact_ready"); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = replaceFactIndexLeaf(p, name, digest+".lex"); err != nil {
		return err
	}
	if boundary != nil {
		if err = boundary("artifact_committed"); err != nil {
			return err
		}
	}
	if err = retainFactIndexGenerations(ctx, p, digest); err != nil {
		return err
	}
	return p.validate()
}

func factIndexPublicationName(name string) bool {
	if !strings.HasPrefix(name, factIndexPublishPrefix) || !strings.HasSuffix(name, ".lex") {
		return false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(name, factIndexPublishPrefix), ".lex")
	v, err := hex.DecodeString(body)
	return err == nil && len(v) == 16 && strings.ToLower(body) == body
}

func cleanupFactIndexOrphans(ctx context.Context, p *factIndexPinnedDirectory) error {
	return removeFactIndexEntries(ctx, p, factIndexPublicationName)
}

func retainFactIndexGenerations(ctx context.Context, p *factIndexPinnedDirectory, current string) error {
	currentName := current + ".lex"
	isOlder := func(name string) bool {
		_, ok := factIndexGenerationName(name, ".lex")
		return ok && name != currentName
	}
	var newestName string
	var newestTime time.Time
	var olderCount int
	err := walkFactIndexEntries(ctx, p, func(entry os.DirEntry) (bool, error) {
		name := entry.Name()
		if !isOlder(name) {
			return true, nil
		}
		f, info, err := factIndexOpenRegularLeaf(p.scope, name)
		if err != nil {
			return false, err
		}
		if err := f.Close(); err != nil {
			return false, err
		}
		olderCount++
		modified := info.ModTime()
		if newestName == "" || modified.After(newestTime) || modified.Equal(newestTime) && name < newestName {
			newestName, newestTime = name, modified
		}
		return true, nil
	})
	if err != nil || olderCount <= 1 {
		return err
	}
	// Recency chooses only which disposable generation to retain, never freshness.
	return removeFactIndexEntries(ctx, p, func(name string) bool {
		return isOlder(name) && name != newestName
	})
}
