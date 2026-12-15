package cli

import (
	"testing"
	"time"
)

// A claim superseded mid-attempt must keep that attempt on the books so a
// returning digest cannot reopen it past the automatic retry bound.
func TestMemorySupersededRunningAttemptKeepsRetryBound(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		attempt  int
		runnable bool
	}{
		{2, true},
		{memoryJobMaxAttempts, false},
	} {
		dir := t.TempDir()
		job := memoryJob{Kind: memoryJobKindProjection, RepoKey: "repo", SessionID: "s", SessionRef: "conversation-session:s", InputDigest: "sha256:a", State: memoryJobStatePending, CreatedAt: now, AvailableAt: now}
		job.JobID = memoryJobID(job.RepoKey, job.SessionRef, job.InputDigest, job.Kind)
		job.Attempt = tc.attempt - 1
		var err error
		if job, err = transitionMemoryJob(dir, job, memoryJobStateRunning, now, ""); err != nil {
			t.Fatal(err)
		}
		if job, err = transitionMemoryJob(dir, job, memoryJobStateSuperseded, now, ""); err != nil {
			t.Fatal(err)
		}
		if job.Error == nil || job.Attempt != tc.attempt {
			t.Fatalf("interrupted attempt not recorded: %+v", job)
		}
		if job, err = transitionMemoryJob(dir, job, memoryJobStateRetryable, now, ""); err != nil {
			t.Fatal(err)
		}
		if got := len(runnableMemoryJobs([]memoryJob{job}, now.Add(time.Second))) == 1; got != tc.runnable {
			t.Fatalf("attempt %d runnable=%v, want %v: %+v", tc.attempt, got, tc.runnable, job)
		}
	}
}
