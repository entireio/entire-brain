package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// Exercise the coordinator with local exported transcripts and no detached
// successor. Both cases need the real reconcile, claim, publish and settle paths.
func TestMemoryWorkerObsoleteInputs(t *testing.T) {
	prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
	memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })

	for _, scenario := range []string{"duplicate paths", "obsolete owner settles", "fifth claim displaced", "legacy fifth claim displaced", "cancelled fifth claim displaced"} {
		t.Run(scenario, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			manifest := func() *exportManifest {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			m := manifest()
			type input struct {
				session         exportSession
				id, ref, digest string
			}
			makeInput := func(branch, session, name string) input {
				t.Helper()
				rel := "sessions/" + name + ".jsonl"
				data := []byte(fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", name))
				if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), data, 0o600); err != nil {
					t.Fatal(err)
				}
				digest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
				ref, _ := conversationSessionRef(m.RepoKey, branch, session, digest)
				return input{exportSession{SessionID: session, Branch: branch, TranscriptPath: rel, CreatedAt: m.GeneratedAt}, memoryJobID(m.RepoKey, ref, digest, memoryJobKindProjection), ref, digest}
			}
			catalog := func(inputs ...input) {
				t.Helper()
				m := manifest()
				m.Sources.Sessions.Sessions = nil
				for _, in := range inputs {
					m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, in.session)
				}
				if err := writeBrainManifestAndReadme(dir, *m); err != nil {
					t.Fatal(err)
				}
			}
			command := func(args ...string) string {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
				if err != nil {
					t.Fatalf("%v: %v\n%s\n%s", args, err, out, stderr)
				}
				return out
			}
			worker := func() memoryWorkerStats {
				t.Helper()
				out := command("memory", "worker", "--once")
				var stats memoryWorkerStats
				if err := json.Unmarshal([]byte(out), &stats); err != nil || stats.Paused || stats.AlreadyActive || stats.PrepassFailed || stats.HealthDegraded {
					t.Fatalf("worker: %s (%v)", out, err)
				}
				return stats
			}
			job := func(in input) memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, in.id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			proven := func(inputs ...input) {
				t.Helper()
				proof, ok := loadProjectionState(dir, manifest().Sources.History)
				if !ok || len(proof.Sessions) != len(inputs) {
					t.Fatalf("unexpected proof: %+v", proof)
				}
				for _, in := range inputs {
					r, ok := proof.receiptFor(in.ref)
					if !ok || r.InputDigest != in.digest || job(in).State != memoryJobStateComplete {
						t.Fatalf("missing proof or completion for %s: %+v", in.id, r)
					}
				}
			}
			a, b := makeInput("main", "alpha", "a"), makeInput("main", "alpha", "b")
			if scenario == "duplicate paths" {
				peer, otherBranch := makeInput("main", "peer", "peer"), makeInput("topic", "alpha", "topic")
				catalog(b, peer, otherBranch)
				worker()
				proven(b, peer, otherBranch)

				// Both inputs remain readable. Only the first can receive the
				// canonical proof for their shared branch/session identity.
				catalog(a, b, peer, otherBranch)
				worker()
				proven(a, peer, otherBranch)
				if j := job(b); j.State != memoryJobStateSuperseded || j.Attempt != 1 {
					t.Fatalf("losing input: %+v", j)
				}
				// Changing catalog membership can revalidate earlier proof once.
				// The following passes reuse the identical canonical catalog.
				peerJob, branchJob := job(peer), job(otherBranch)
				before, index := loadMemoryJobs(dir), manifest().Sources.History.IndexPath
				if len(before) != 4 {
					t.Fatalf("unexpected jobs: %+v", before)
				}
				for pass := 0; pass < 2; pass++ {
					stats := worker()
					if stats.JobsCompleted != 0 || stats.JobsRetried != 0 || manifest().Sources.History.IndexPath != index || !reflect.DeepEqual(loadMemoryJobs(dir), before) {
						t.Fatalf("stable duplicate caused work on pass %d: %+v", pass, stats)
					}
				}
				if !reflect.DeepEqual(job(peer), peerJob) || !reflect.DeepEqual(job(otherBranch), branchJob) {
					t.Fatal("a different branch or session job was changed")
				}
				return
			}

			if strings.HasSuffix(scenario, "fifth claim displaced") {
				catalog(a)
				write := historyProjectionWriteFile
				t.Cleanup(func() { historyProjectionWriteFile = write })
				historyProjectionWriteFile = func(string, string, []byte, os.FileMode) error {
					return fmt.Errorf("staging temporarily unavailable")
				}
				for i := 1; i < memoryJobMaxAttempts; i++ {
					stats := worker()
					failed := job(a)
					if stats.JobsRetried != 1 || failed.State != memoryJobStateRetryable || failed.Attempt != i {
						t.Fatalf("A's setup attempt %d: %+v, %+v", i, stats, failed)
					}
					due := failed.AvailableAt
					opts.Now = func() time.Time { return due }
				}

				// A has genuinely claimed the last automatic attempt. A new
				// digest arrives before its staged result can be published.
				displaced := false
				var claimAvailableAt time.Time
				historyProjectionWriteFile = func(d, rel string, data []byte, mode os.FileMode) error {
					if err := write(d, rel, data, mode); err != nil {
						return err
					}
					if !displaced {
						displaced = true
						live := job(a)
						claimAvailableAt = live.AvailableAt
						if live.State != memoryJobStateRunning || live.Attempt != memoryJobMaxAttempts || live.OwnerToken == "" {
							t.Fatalf("expected A's owned final attempt: %+v", live)
						}
						if scenario == "cancelled fifth claim displaced" {
							command("memory", "cancel", a.id, "--json")
							if req, err := loadMemoryCancellationRequest(dir, a.id); err != nil || req == nil {
								t.Fatalf("cancellation not accepted: %v %v", req, err)
							}
						}
						catalog(b)
						command("memory", "reconcile")
						// Reconciliation must leave the live owner to settle itself.
						if kept := job(a); kept.State != memoryJobStateRunning || kept.OwnerToken != live.OwnerToken || kept.Attempt != live.Attempt {
							t.Fatalf("reconcile displaced A's live claim: %+v", kept)
						}
					}
					return nil
				}
				out, stderr, err := executeSplit(t, NewRootCommand(opts), "memory", "worker", "--once")
				if !displaced || err != nil || manifest().Sources.History != nil {
					t.Fatalf("fifth attempt was not displaced before publication: %s %s %v", out, stderr, err)
				}
				historyProjectionWriteFile = write
				if scenario == "cancelled fifth claim displaced" {
					// A's owner honored the accepted cancellation at the publication
					// boundary: no ownership error, no stranded request, same attempt.
					got := job(a)
					req, reqErr := loadMemoryCancellationRequest(dir, a.id)
					if got.State != memoryJobStateCancelled || got.Attempt != memoryJobMaxAttempts || req != nil || reqErr != nil {
						t.Fatalf("cancelled claim not settled by its owner: %+v %v %v", got, req, reqErr)
					}
					worker()
					proven(b)
					return
				}
				worker()
				proven(b)
				bGeneration := manifest().Sources.History.IndexPath

				if scenario == "legacy fifth claim displaced" {
					// The pinned writer discarded the origin and error on supersession.
					// Recreate exactly those old serialized fields after the real fifth claim.
					old := job(a)
					if old.State != memoryJobStateSuperseded || old.Attempt != memoryJobMaxAttempts || claimAvailableAt.IsZero() || claimAvailableAt.After(opts.Now()) {
						t.Fatalf("unexpected historical input: %+v", old)
					}
					row := memoryJob{
						JobID: old.JobID, Kind: old.Kind, RepoKey: old.RepoKey, SessionID: old.SessionID, SessionRef: old.SessionRef, Branch: old.Branch,
						InputDigest: old.InputDigest, Trigger: old.Trigger, State: old.State, Attempt: old.Attempt, CreatedAt: old.CreatedAt,
						AvailableAt: claimAvailableAt, StartedAt: old.StartedAt, FinishedAt: old.FinishedAt,
					}
					if err := saveMemoryJob(dir, row); err != nil {
						t.Fatal(err)
					}
				}

				catalog(a)
				stats := worker()
				if got := job(a); got.Attempt != memoryJobMaxAttempts || stats.JobsCompleted != 0 || stats.JobsRetried != 0 || manifest().Sources.History.IndexPath != bGeneration {
					t.Fatalf("A's interrupted final attempt acquired new automatic work: %+v, %+v", got, stats)
				}
				command("memory", "retry", a.id, "--json")
				stats = worker()
				proven(a)
				if got := job(a); got.Attempt != memoryJobMaxAttempts+1 || stats.JobsCompleted != 1 {
					t.Fatalf("explicit retry did not complete A once: %+v, %+v", got, stats)
				}
				return
			}

			catalog(a)
			command("memory", "reconcile")
			catalog(b)
			command("memory", "reconcile")
			if job(a).State != memoryJobStateSuperseded || job(b).State != memoryJobStatePending {
				t.Fatal("A was not displaced by pending B")
			}

			// After B has staged the index outside the write lock, restore A
			// and reconcile while B's coordinator still owns the claim.
			write := historyProjectionWriteFile
			t.Cleanup(func() { historyProjectionWriteFile = write })
			switched := false
			historyProjectionWriteFile = func(d, rel string, data []byte, mode os.FileMode) error {
				if err := write(d, rel, data, mode); err != nil {
					return err
				}
				if !switched {
					switched = true
					live := job(b)
					if live.State != memoryJobStateRunning || live.OwnerToken == "" {
						t.Fatalf("B is not owned: %+v", live)
					}
					catalog(a)
					command("memory", "reconcile")
					if !reflect.DeepEqual(job(b), live) || job(a).State != memoryJobStatePending {
						t.Fatal("foreground reconcile lost B's live claim or failed to reopen A")
					}
				}
				return nil
			}
			stats := worker()
			old := job(b)
			if !switched || stats.JobsRetried != 1 || stats.JobsCompleted != 0 || old.State != memoryJobStateRetryable || old.Attempt != 1 || old.Error == nil || old.Error.Code != "memory_source_stale" {
				t.Fatalf("B did not settle its obsolete claim: %+v, %+v", stats, old)
			}
			opts.Now = func() time.Time { return old.AvailableAt }
			stats = worker()
			proven(a)
			if j := job(b); stats.JobsCompleted != 1 || stats.JobsRetried != 0 || j.State != memoryJobStateSuperseded || j.Attempt != old.Attempt {
				t.Fatalf("obsolete B was claimed again once due: %+v, %+v", stats, j)
			}
		})
	}
}
