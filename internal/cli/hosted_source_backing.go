package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

type sourceBacking struct {
	available func(factmerge.Record) bool
	held      int
}

func newSourceBacking(brainDir string) *sourceBacking {
	return &sourceBacking{available: factstore.SourceFilter(brainDir)}
}

func (s *sourceBacking) publishable(rec factmerge.Record) bool {
	// Retractions and supersessions must reach peers even after source loss.
	if rec.Status != factmerge.StatusActive || s.available(rec) {
		return true
	}
	s.held++
	return false
}

// Check the source first so each hold has one reason and avoids unnecessary Git calls.
func (s *sourceBacking) gate(contained func(context.Context, factmerge.Record) bool) func(context.Context, factmerge.Record) bool {
	return func(ctx context.Context, rec factmerge.Record) bool {
		return s.publishable(rec) && contained(ctx, rec)
	}
}

func (s *sourceBacking) report(w io.Writer, prefix string, held int) {
	if n := held - s.held; n > 0 {
		fmt.Fprintf(w, "%s: held back %d memory(ies) whose anchor commit is not pushed yet (kept locally; they upload after the commit is pushed)\n", prefix, n)
	}
	if s.held > 0 {
		fmt.Fprintf(w, "%s: held back %d memory(ies) because a source session is missing or unavailable. Sync again when the session is available.\n", prefix, s.held)
	}
}
