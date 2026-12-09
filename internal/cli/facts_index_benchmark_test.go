package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// TestFactIndexProcessBenchmark is a developer experiment, never an ordinary
// test-suite benchmark. Its serial child processes must run on an otherwise idle
// host. See docs/fact-index-benchmark.md for the retained evidence contract.
func TestFactIndexProcessBenchmark(t *testing.T) {
	t.Parallel()
	configPath := os.Getenv("ENTIRE_FACT_INDEX_BENCH_CONFIG")
	if configPath == "" {
		t.Skip("set ENTIRE_FACT_INDEX_BENCH_CONFIG to an explicit experiment config")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("process peak RSS requires Darwin or Linux /usr/bin/time")
	}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config factProcessConfig
	decoder := json.NewDecoder(bytes.NewReader(configData))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		t.Fatal(err)
	}
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(config.OutputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(config.OutputDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("output_dir must be empty: entries=%d error=%v", len(entries), err)
	}
	metadata := map[string]any{"config": config, "go_version": runtime.Version(), "os": runtime.GOOS,
		"arch": runtime.GOARCH, "started_at": time.Now().UTC(), "rss_unit": "bytes",
		"gomaxprocs": runtime.GOMAXPROCS(0), "GOMAXPROCS_env": os.Getenv("GOMAXPROCS"), "GOGC_env": os.Getenv("GOGC"), "GOMEMLIMIT_env": os.Getenv("GOMEMLIMIT"),
		"wall_scope":       "fresh CLI process plus /usr/bin/time wrapper; excludes fixture and inventory IO",
		"schedule":         "serial rounds, rotate fixture and binary order; seven samples by default",
		"canonical_writer": "current test binary factstore.Write; unchanged writer, not per-binary CLI timing"}
	binaryHashes := make(map[string]string)
	for _, binary := range config.Binaries {
		binaryHashes[binary.Label], err = factProcessFileHash(binary.Path)
		if err != nil {
			t.Fatal(err)
		}
	}
	metadata["binary_sha256"] = binaryHashes
	var publicSourceHash string
	if config.PublicStore != "" {
		publicSourceHash, err = factProcessFileHash(config.PublicStore)
		if err != nil {
			t.Fatal(err)
		}
		metadata["public_source_sha256"] = publicSourceHash
		defer func() {
			after, err := factProcessFileHash(config.PublicStore)
			if err != nil || after != publicSourceHash {
				t.Errorf("original public canonical store changed: before=%s after=%s error=%v", publicSourceHash, after, err)
			}
		}()
	}
	factProcessWriteJSON(t, filepath.Join(config.OutputDir, "environment.json"), metadata)

	log, err := os.OpenFile(filepath.Join(config.OutputDir, "measurements.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	runner := factProcessRunner{t: t, config: config, log: json.NewEncoder(log), refs: make(map[string]string)}
	fixtures := make([]factProcessFixture, 0, len(config.Counts)+1)
	for _, count := range config.Counts {
		fixtures = append(fixtures, runner.fixture(fmt.Sprintf("synthetic-%d", count), factProcessSynthetic(count), config.Queries))
	}
	if config.PublicStore != "" {
		records, loadErr := factstore.Load(filepath.Dir(filepath.Dir(config.PublicStore)))
		if loadErr != nil || len(records) == 0 {
			t.Fatalf("load optional public corpus: count=%d error=%v", len(records), loadErr)
		}
		fixtures = append(fixtures, runner.fixture("public-import", records, config.PublicQueries))
	}

	// Cold means no application cache. It does not mean cold OS disk pages.
	// Clear only the disposable cache this harness just created, each time.
	for sample := 0; sample < config.Samples; sample++ {
		for offset := range fixtures {
			fixture := fixtures[(offset+sample)%len(fixtures)]
			for offset := range config.Binaries {
				bi := (offset + sample) % len(config.Binaries)
				cache := filepath.Join(fixture.Roots[bi], "cache")
				if err := os.RemoveAll(cache); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(cache, 0o700); err != nil {
					t.Fatal(err)
				}
				runner.query(fixture, bi, "first_build", sample, 0)
			}
		}
	}
	for sample := 0; sample < config.Samples; sample++ {
		for offset := range fixtures {
			fixture := fixtures[(offset+sample)%len(fixtures)]
			for qi := range fixture.Queries {
				for offset := range config.Binaries {
					runner.query(fixture, (offset+sample)%len(config.Binaries), "warm", sample, qi)
				}
			}
		}
	}
	if config.ExerciseRebuild {
		for _, fixture := range fixtures {
			for bi := range config.Binaries {
				brainDir := fixture.BrainDirs[bi]
				records, loadErr := factstore.Load(brainDir)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				// Measure a normal canonical replacement separately, outside query
				// timing. The final edit must be visible through the normal loader.
				for sample := 0; sample < config.Samples; sample++ {
					start := time.Now()
					writeErr := factstore.Write(brainDir, records)
					elapsed := time.Since(start)
					if writeErr != nil {
						t.Fatal(writeErr)
					}
					runner.record(factProcessMeasurement{Fixture: fixture.Name, Binary: config.Binaries[bi].Label,
						Phase: "canonical_write", Sample: sample, WallMS: float64(elapsed) / float64(time.Millisecond)})
				}
				records[0].Text += " enh004revisionmarker"
				if err := factstore.Write(brainDir, records); err != nil {
					t.Fatal(err)
				}
				runner.query(fixture, bi, "source_changed", 0, 0)
				changedFixture := fixture
				changedFixture.Queries = append(append([]string(nil), fixture.Queries...), "enh004revisionmarker")
				runner.query(changedFixture, bi, "changed_record_visible", 0, len(changedFixture.Queries)-1)
				if config.ExerciseCorruption {
					runner.corruptCache(fixture, bi)
					runner.query(fixture, bi, "corruption_recovery", 0, 0)
				}
			}
		}
	}
	factProcessWriteJSON(t, filepath.Join(config.OutputDir, "summary.json"), factProcessSummarize(runner.rows))
	t.Logf("retained %d measurements in %s", len(runner.rows), config.OutputDir)
}

type factProcessConfig struct {
	Branch             string              `json:"branch,omitempty"`
	SelectedPercent    int                 `json:"selected_percent,omitempty"`
	OutputDir          string              `json:"output_dir"`
	Binaries           []factProcessBinary `json:"binaries"`
	Samples            int                 `json:"samples"`
	Counts             []int               `json:"counts"`
	Queries            []string            `json:"queries"`
	PublicStore        string              `json:"public_store,omitempty"`
	PublicQueries      []string            `json:"public_queries,omitempty"`
	ExerciseRebuild    bool                `json:"exercise_rebuild"`
	ExerciseCorruption bool                `json:"exercise_corruption"`
}

type factProcessBinary struct {
	Label       string `json:"label"`
	Path        string `json:"path"`
	Revision    string `json:"revision"`
	ExpectIndex bool   `json:"expect_index,omitempty"`
}

func (c *factProcessConfig) validate() error {
	if !filepath.IsAbs(c.OutputDir) || len(c.Binaries) < 2 {
		return fmt.Errorf("absolute output_dir and at least two binaries required")
	}
	// Evidence and generated corpora must not become repository artifacts.
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			rel, err := filepath.Rel(dir, c.OutputDir)
			if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
				return fmt.Errorf("output_dir must be outside the checkout")
			}
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	seen := make(map[string]bool)
	for _, b := range c.Binaries {
		if !regexp.MustCompile(`^[a-zA-Z0-9_-]+$`).MatchString(b.Label) || seen[b.Label] || !filepath.IsAbs(b.Path) || b.Revision == "" {
			return fmt.Errorf("each binary needs a unique safe label, absolute path and exact revision")
		}
		seen[b.Label] = true
	}
	if c.Samples == 0 {
		c.Samples = 7
	}
	if c.Samples < 1 || c.Samples > 100 {
		return fmt.Errorf("samples must be between 1 and 100")
	}
	if c.Counts == nil {
		c.Counts = []int{1000, 10000, 50000}
	}
	seenCounts := make(map[int]bool)
	for _, count := range c.Counts {
		if count < 1 || count > 50000 || seenCounts[count] {
			return fmt.Errorf("synthetic counts must be distinct and between 1 and 50000")
		}
		seenCounts[count] = true
	}
	if len(c.Queries) == 0 {
		c.Queries = []string{"checkpoint retry", "4321", "absentzzzz"}
	}
	if c.PublicStore != "" && (!filepath.IsAbs(c.PublicStore) || filepath.Base(c.PublicStore) != "store.json" || len(c.PublicQueries) == 0) {
		return fmt.Errorf("public_store must be an absolute facts/store.json with explicit public_queries")
	}
	if len(c.Counts) == 0 && c.PublicStore == "" {
		return fmt.Errorf("at least one corpus required")
	}
	for _, query := range append(append([]string(nil), c.Queries...), c.PublicQueries...) {
		if strings.TrimSpace(query) == "" {
			return fmt.Errorf("empty queries are rejected by workspace query, not retrieval measurements")
		}
	}
	if c.SelectedPercent < 0 || c.SelectedPercent > 100 || (c.SelectedPercent > 0 && c.Branch == "") {
		return fmt.Errorf("selected_percent must be 1..100 with an explicit branch")
	}
	if c.ExerciseCorruption && !c.ExerciseRebuild {
		return fmt.Errorf("exercise_corruption requires exercise_rebuild")
	}
	return nil
}

type factProcessFixture struct {
	Name           string   `json:"name"`
	Facts          int      `json:"facts"`
	CanonicalBytes int64    `json:"canonical_bytes"`
	Queries        []string `json:"queries"`
	Roots          []string `json:"roots"`
	BrainDirs      []string `json:"brain_dirs"`
}

func factProcessSynthetic(count int) []factmerge.Record {
	records := make([]factmerge.Record, count)
	for i := range records {
		records[i] = factmerge.Record{ID: fmt.Sprintf("enh004-synthetic-%d", i),
			Text:  fmt.Sprintf("Checkpoint retry policy for component %d uses bounded backoff and preserves session provenance across recovery. The deployment region is local and callers must preserve the durable cursor after each successful write.", i),
			Paths: []string{"architecture.checkpoint.retry"}, Status: factmerge.StatusActive, Branch: "main", Origin: "authored",
			CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC()}
	}
	return records
}

type factProcessCacheFile struct {
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Modified int64  `json:"modified_unix_nano"`
	SHA256   string `json:"sha256"`
}

type factProcessMeasurement struct {
	Fixture      string                 `json:"fixture"`
	Binary       string                 `json:"binary"`
	Phase        string                 `json:"phase"`
	Sample       int                    `json:"sample"`
	Query        string                 `json:"query,omitempty"`
	WallMS       float64                `json:"wall_ms"`
	PeakRSSBytes int64                  `json:"peak_rss_bytes,omitempty"`
	StdoutSHA256 string                 `json:"stdout_sha256,omitempty"`
	CacheBytes   int64                  `json:"cache_bytes,omitempty"`
	CacheStable  bool                   `json:"cache_files_unchanged,omitempty"`
	CacheFiles   []factProcessCacheFile `json:"cache_files,omitempty"`
	Command      []string               `json:"command,omitempty"`
	StdoutFile   string                 `json:"stdout_file,omitempty"`
	StderrFile   string                 `json:"stderr_file,omitempty"`
}

type factProcessRunner struct {
	t      *testing.T
	config factProcessConfig
	log    *json.Encoder
	rows   []factProcessMeasurement
	refs   map[string]string
}

func (r *factProcessRunner) fixture(name string, records []factmerge.Record, queries []string) factProcessFixture {
	r.t.Helper()
	f := factProcessFixture{Name: name, Facts: len(records), Queries: append([]string(nil), queries...)}
	if r.config.SelectedPercent > 0 {
		records = append([]factmerge.Record(nil), records...)
		for i := range records {
			records[i].Branch = "unselected"
			if i%100 < r.config.SelectedPercent {
				records[i].Branch = r.config.Branch
			}
		}
	}
	for _, binary := range r.config.Binaries {
		root := filepath.Join(r.config.OutputDir, "fixtures", name, binary.Label)
		for _, dir := range []string{"home", "config", "data", "state", "cache", "entire-config", "tmp", "cwd"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
				r.t.Fatal(err)
			}
		}
		brainDir := filepath.Join(root, "data", "repos", "local", "enh004-fixture")
		if err := factstore.Write(brainDir, records); err != nil {
			r.t.Fatal(err)
		}
		factProcessWriteJSON(r.t, filepath.Join(brainDir, "manifest.json"), map[string]any{"schema_version": 4, "repo_key": "local/enh004-fixture"})
		factProcessWriteJSON(r.t, filepath.Join(root, "data", "workspaces", "enh004-benchmark", "workspace.json"),
			map[string]any{"schema_version": 1, "name": "enh004-benchmark", "repos": []map[string]string{{"repo_key": "local/enh004-fixture", "name": "local/enh004-fixture"}}})
		info, err := os.Stat(filepath.Join(brainDir, factstore.RepositoryPath))
		if err != nil {
			r.t.Fatal(err)
		}
		f.CanonicalBytes = info.Size()
		f.Roots = append(f.Roots, root)
		f.BrainDirs = append(f.BrainDirs, brainDir)
	}
	factProcessWriteJSON(r.t, filepath.Join(r.config.OutputDir, name+".json"), f)
	return f
}

func (r *factProcessRunner) query(f factProcessFixture, binaryIndex int, phase string, sample, queryIndex int) {
	r.t.Helper()
	binary := r.config.Binaries[binaryIndex]
	root := f.Roots[binaryIndex]
	before := r.cacheInventory(root)
	args := []string{"-l"}
	if runtime.GOOS == "linux" {
		args = []string{"-v"}
	}
	args = append(args, binary.Path, "workspace", "query", "enh004-benchmark", f.Queries[queryIndex], "--source", "fact", "--limit", "10", "--json")
	if r.config.Branch != "" {
		args = append(args, "--branch", r.config.Branch)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := execx.NonInteractive(ctx, "/usr/bin/time", args...)
	cmd.Dir = filepath.Join(root, "cwd")
	cmd.Env = factProcessEnvironment(root)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)
	stem := fmt.Sprintf("%05d-%s-%s-%s", len(r.rows), f.Name, binary.Label, phase)
	stdoutPath, stderrPath := filepath.Join(r.config.OutputDir, stem+".stdout.json"), filepath.Join(r.config.OutputDir, stem+".stderr.txt")
	for path, data := range map[string][]byte{stdoutPath: stdout.Bytes(), stderrPath: stderr.Bytes()} {
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			r.t.Fatal(writeErr)
		}
	}
	if err != nil {
		r.t.Fatalf("%s: %v; retained stdout/stderr: %s", stem, err, stderrPath)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		r.t.Fatalf("invalid CLI JSON: %v", err)
	}
	// A successful process may still report a workspace-member error.
	var envelope struct {
		Results []struct {
			Error   string            `json:"error"`
			Results []json.RawMessage `json:"results"`
		} `json:"results"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || len(envelope.Results) != 1 || envelope.Results[0].Error != "" {
		r.t.Fatalf("unexpected workspace member result in %s: %s", stdoutPath, stdout.String())
	}
	if phase == "changed_record_visible" {
		visible, err := factProcessContainsFactText(stdout.Bytes(), "enh004revisionmarker")
		if err != nil || !visible {
			r.t.Fatalf("canonical edit absent from result payload: %v (%s)", err, stdoutPath)
		}
	}
	if strings.HasPrefix(f.Name, "synthetic-") && f.Queries[queryIndex] == "checkpoint retry" && len(envelope.Results[0].Results) == 0 {
		r.t.Fatalf("broad synthetic query returned no facts: %s", stdoutPath)
	}
	rss, err := factProcessPeakRSS(runtime.GOOS, stderr.String())
	if err != nil {
		r.t.Fatal(err)
	}
	digest := sha256.Sum256(stdout.Bytes())
	hash := hex.EncodeToString(digest[:])
	refPhase := "original"
	if phase == "source_changed" || phase == "changed_record_visible" || phase == "corruption_recovery" {
		refPhase = "changed"
	}
	refKey := f.Name + "/" + refPhase + "/" + f.Queries[queryIndex]
	if ref, ok := r.refs[refKey]; ok && ref != hash {
		r.t.Fatalf("output mismatch %s binary=%s: want %s got %s (%s)", refKey, binary.Label, ref, hash, stdoutPath)
	}
	r.refs[refKey] = hash
	after := r.cacheInventory(root)
	if binary.ExpectIndex {
		hasIndex := false
		for _, file := range after {
			hasIndex = hasIndex || (file.Bytes > 0 && strings.HasSuffix(file.Path, ".lex"))
		}
		if !hasIndex {
			r.t.Fatalf("expected a published lexical index for %s (%s)", binary.Label, phase)
		}
		beforeJSON, _ := json.Marshal(before)
		afterJSON, _ := json.Marshal(after)
		stable := bytes.Equal(beforeJSON, afterJSON)
		if phase == "warm" && !stable {
			r.t.Fatalf("warm cache files changed for %s (%s)", binary.Label, stdoutPath)
		}
		if phase == "source_changed" && stable {
			r.t.Fatalf("canonical revision did not change cache identity for %s", binary.Label)
		}
	}
	var cacheBytes int64
	for _, file := range after {
		cacheBytes += file.Bytes
	}
	beforeJSON, _ := json.Marshal(before)
	afterJSON, _ := json.Marshal(after)
	r.record(factProcessMeasurement{Fixture: f.Name, Binary: binary.Label, Phase: phase, Sample: sample, Query: f.Queries[queryIndex],
		WallMS: float64(elapsed) / float64(time.Millisecond), PeakRSSBytes: rss, StdoutSHA256: hash, CacheBytes: cacheBytes,
		CacheStable: len(before) > 0 && bytes.Equal(beforeJSON, afterJSON), CacheFiles: after,
		Command: append([]string{"/usr/bin/time"}, args...), StdoutFile: stdoutPath, StderrFile: stderrPath})
}

func factProcessEnvironment(root string) []string {
	env := make([]string, 0)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "ENTIRE_") || strings.HasPrefix(key, "XDG_") ||
			key == "HOME" || key == "USERPROFILE" || key == "APPDATA" || key == "LOCALAPPDATA" || key == "TMPDIR" || key == "TMP" || key == "TEMP" || key == "FORCE_COLOR" {
			continue
		}
		env = append(env, entry)
	}
	values := map[string]string{"HOME": filepath.Join(root, "home"), "USERPROFILE": filepath.Join(root, "home"), "APPDATA": filepath.Join(root, "config"), "LOCALAPPDATA": filepath.Join(root, "data"), "TMPDIR": filepath.Join(root, "tmp"),
		"TMP": filepath.Join(root, "tmp"), "TEMP": filepath.Join(root, "tmp"), "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull,
		"ENTIRE_CONFIG_DIR": filepath.Join(root, "entire-config"), "ENTIRE_TOKEN_STORE": "file", "ENTIRE_TOKEN_STORE_PATH": filepath.Join(root, "token.json"),
		"ENTIRE_TEST_AUTH_STORE_FILE": filepath.Join(root, "auth.json"), "ENTIRE_BRAIN_NO_EGRESS": "1", "ENTIRE_BRAIN_NO_GLOBAL_FACTS": "1", "NO_COLOR": "1",
		"LANG": "C", "LC_ALL": "C", "TERM": "dumb", "CLICOLOR": "0", "CLICOLOR_FORCE": "0"}
	for _, kind := range []string{"config", "data", "state", "cache"} {
		values["ENTIRE_PLUGIN_"+strings.ToUpper(kind)+"_DIR"] = filepath.Join(root, kind)
		xdg := "XDG_" + strings.ToUpper(kind) + "_HOME"
		values[xdg] = filepath.Join(root, kind)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func (r *factProcessRunner) cacheInventory(root string) []factProcessCacheFile {
	r.t.Helper()
	var files []factProcessCacheFile
	cache := filepath.Join(root, "cache")
	err := filepath.WalkDir(cache, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected cache symlink: %s", path)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		hash, err := factProcessFileHash(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(cache, path)
		if err != nil {
			return err
		}
		files = append(files, factProcessCacheFile{Path: filepath.ToSlash(rel), Bytes: info.Size(), Modified: info.ModTime().UnixNano(), SHA256: hash})
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return files
}

func (r *factProcessRunner) corruptCache(f factProcessFixture, binaryIndex int) {
	r.t.Helper()
	for _, file := range r.cacheInventory(f.Roots[binaryIndex]) {
		if !strings.HasSuffix(file.Path, ".lex") {
			continue
		}
		path := filepath.Join(f.Roots[binaryIndex], "cache", filepath.FromSlash(file.Path))
		if err := os.WriteFile(path, []byte("deliberately corrupt disposable benchmark cache\n"), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *factProcessRunner) record(row factProcessMeasurement) {
	r.t.Helper()
	if err := r.log.Encode(row); err != nil {
		r.t.Fatal(err)
	}
	r.rows = append(r.rows, row)
}

func factProcessPeakRSS(platform, stderr string) (int64, error) {
	pattern, multiplier := `(?m)^[ \t]*(\d+)[ \t]+maximum resident set size`, int64(1)
	if platform == "linux" {
		pattern, multiplier = `(?m)^[ \t]*Maximum resident set size \(kbytes\):[ \t]*(\d+)`, 1024
	} else if platform != "darwin" {
		return 0, fmt.Errorf("unsupported RSS platform %q", platform)
	}
	match := regexp.MustCompile(pattern).FindStringSubmatch(stderr)
	if len(match) != 2 {
		return 0, fmt.Errorf("missing /usr/bin/time peak RSS for %s", platform)
	}
	value, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || value <= 0 || value > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("invalid peak RSS %q", match[1])
	}
	return value * multiplier, nil
}

func factProcessFileHash(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func factProcessWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func factProcessSummarize(rows []factProcessMeasurement) map[string]any {
	groups := make(map[string][]factProcessMeasurement)
	for _, row := range rows {
		key := row.Fixture + "/" + row.Binary + "/" + row.Phase + "/" + row.Query
		groups[key] = append(groups[key], row)
	}
	result := make(map[string]any)
	for key, group := range groups {
		walls := make([]float64, 0, len(group))
		var peakRSS, maxCache int64
		for _, row := range group {
			walls = append(walls, row.WallMS)
			peakRSS, maxCache = max(peakRSS, row.PeakRSSBytes), max(maxCache, row.CacheBytes)
		}
		sort.Float64s(walls)
		median := walls[len(walls)/2]
		if len(walls)%2 == 0 {
			median = (median + walls[len(walls)/2-1]) / 2
		}
		result[key] = map[string]any{"samples": len(walls), "median_wall_ms": median, "min_wall_ms": walls[0],
			"max_wall_ms": walls[len(walls)-1], "max_peak_rss_bytes": peakRSS, "max_cache_bytes": maxCache}
	}
	return result
}

func TestFactProcessPeakRSS(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, platform, text string
		want                 int64
		valid                bool
	}{
		{"darwin", "darwin", "        32505856  maximum resident set size\n", 32505856, true},
		{"linux", "linux", "Maximum resident set size (kbytes): 31744\n", 32505856, true},
		{"missing", "darwin", "elapsed 0.5", 0, false},
		{"zero", "darwin", "0 maximum resident set size", 0, false},
		{"negative", "darwin", "-1 maximum resident set size", 0, false},
		{"overflow", "linux", "Maximum resident set size (kbytes): 9223372036854775807", 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := factProcessPeakRSS(test.platform, test.text)
			if (err == nil) != test.valid || got != test.want {
				t.Fatalf("peak RSS=%d error=%v; want %d valid=%t", got, err, test.want, test.valid)
			}
		})
	}
}

func TestFactProcessSyntheticFixture(t *testing.T) {
	t.Parallel()
	records := factProcessSynthetic(10)
	seen := make(map[string]bool)
	for _, record := range records {
		if seen[record.ID] || record.Status != factmerge.StatusActive || record.Text == "" {
			t.Fatalf("invalid distinct synthetic record: %+v", record)
		}
		seen[record.ID] = true
	}
	if len(records) != 10 || records[0].Text == records[1].Text {
		t.Fatal("synthetic fixture must retain distinct component text")
	}
}

// BenchmarkFactIndexPhases separates cumulative Go allocations and CPU work
// from the fresh-process RSS experiment above. The index is always read inside indexed_rank: this is not a retained in-process index shortcut.
func BenchmarkFactIndexPhases(b *testing.B) {
	type corpus struct {
		name  string
		count int
		store string
	}
	corpora := []corpus{{name: "synthetic-44", count: 44}, {name: "synthetic-1000", count: 1000},
		{name: "synthetic-10000", count: 10000}, {name: "synthetic-50000", count: 50000}}
	if store := os.Getenv("ENTIRE_FACT_INDEX_BENCH_PUBLIC_STORE"); store != "" {
		if !filepath.IsAbs(store) || filepath.Base(store) != "store.json" {
			b.Fatal("ENTIRE_FACT_INDEX_BENCH_PUBLIC_STORE must name an absolute facts/store.json")
		}
		corpora = append(corpora, corpus{name: "public-import", store: store})
	}
	for _, corpus := range corpora {
		b.Run(corpus.name, func(b *testing.B) {
			records := factProcessSynthetic(corpus.count)
			if corpus.store != "" {
				var err error
				records, err = factstore.Load(filepath.Dir(filepath.Dir(corpus.store)))
				if err != nil || len(records) == 0 {
					b.Fatalf("load public corpus: count=%d error=%v", len(records), err)
				}
			}
			root := b.TempDir()
			brainDir := filepath.Join(root, "data", "repos", "local", "fixture")
			if err := factstore.Write(brainDir, records); err != nil {
				b.Fatal(err)
			}
			env := base.EntireEnv{PluginConfigDir: filepath.Join(root, "config"), PluginDataDir: filepath.Join(root, "data"),
				PluginStateDir: filepath.Join(root, "state"), PluginCacheDir: filepath.Join(root, "cache")}
			ctx := context.Background()
			now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
			b.Run("load", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					loaded, err := factstore.Load(brainDir)
					if err != nil || len(loaded) != len(records) {
						b.Fatalf("load: count=%d error=%v", len(loaded), err)
					}
				}
			})
			// Signature hashing is a real per-request cost, separate from loading.
			b.Run("lexical_signatures", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					for _, record := range records {
						if _, err := factIndexRecordSignature(record); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
			b.Run("index_build", func(b *testing.B) {
				digest, signatures, err := factIndexSourceRevision(ctx, brainDir, records)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					_, _, err := prepareFactIndex(ctx, digest, records, signatures)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
			// Prepare a disposable warm generation once, outside timed loops.
			_, err := openFactPreparedIndex(ctx, env, brainDir, records)
			if err != nil {
				b.Fatal(err)
			}
			b.Run("index_read_revision", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					index, err := openFactPreparedIndex(ctx, env, brainDir, records)
					if err != nil {
						b.Fatal(err)
					}
					if !index.reused {
						b.Fatal("expected a warm prepared index")
					}
				}
			})
			queries := []string{"checkpoint retry", "4321", "absentzzzz", ""}
			if corpus.store != "" {
				queries = []string{"When did Caroline go to the LGBTQ support group?", "When did John have a party with veterans?", "absentzzzz", ""}
			}
			for qi, query := range queries {
				b.Run(fmt.Sprintf("query-%d", qi), func(b *testing.B) {
					want := rankFactsAt(records, query, 10, false, now)
					got, err := rankFactsIndexedAt(ctx, env, brainDir, records, records, query, 10, false, now)
					wantJSON, _ := json.Marshal(want)
					gotJSON, _ := json.Marshal(got)
					if err != nil || !bytes.Equal(wantJSON, gotJSON) {
						b.Fatalf("ranking mismatch before timing: %v", err)
					}
					b.Run("scan_rank", func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							_ = rankFactsAt(records, query, 10, false, now)
						}
					})
					b.Run("indexed_rank", func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							if _, err := rankFactsIndexedAt(ctx, env, brainDir, records, records, query, 10, false, now); err != nil {
								b.Fatal(err)
							}
						}
					})
					if len(factQueryTerms(query)) == 0 {
						return
					}
					b.Run("postings", func(b *testing.B) {
						index, err := openFactPreparedIndex(ctx, env, brainDir, records)
						if err != nil {
							b.Fatal(err)
						}
						terms := factQueryTerms(query)
						b.ReportAllocs()
						b.ResetTimer()
						for b.Loop() {
							for _, term := range terms {
								if _, err := index.postings(ctx, term); err != nil {
									b.Fatal(err)
								}
							}
						}
					})
				})
			}
		})
	}
}

// Inspect result text, never the echoed query, when proving record visibility.
func factProcessContainsFactText(raw []byte, text string) (bool, error) {
	var envelope struct {
		Results []struct {
			Results []struct {
				Text string `json:"text"`
			} `json:"results"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false, err
	}
	for _, member := range envelope.Results {
		for _, result := range member.Results {
			if strings.Contains(result.Text, text) {
				return true, nil
			}
		}
	}
	return false, nil
}
