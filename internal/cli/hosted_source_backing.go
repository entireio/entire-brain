package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// Each sync or status check uses one catalog snapshot. Most syncs have no
// pending distilled records, so defer loading the manifest until needed.
type sourceBacking struct {
	served func() map[string]bool
	held   int
}

func newSourceBacking(brainDir string) *sourceBacking {
	return &sourceBacking{served: sync.OnceValue(func() map[string]bool {
		manifest, err := bmanifest.Load(brainDir)
		if err != nil || !hasFullSessionCatalog(manifest) {
			return nil // An incomplete catalog cannot establish absence.
		}
		// A later checkpoint may still serve the same session. Unavailable
		// sessions count for the deletion mirror, but cannot back an upload.
		sessions := manifest.Sources.Sessions.Sessions
		served := make(map[string]bool, len(sessions))
		for _, session := range sessions {
			served[strings.TrimSpace(session.SessionID)] = true
		}
		return served
	})}
}

func (s *sourceBacking) publishable(rec factmerge.Record) bool {
	// Retractions and supersessions must reach peers even after source loss.
	if rec.Status != factmerge.StatusActive || rec.Origin != factstore.OriginDistilled || factstore.HasExplicitAnchor(rec) {
		return true
	}
	for _, anchor := range rec.Provenance {
		// Only local distillation writes a transcript path. A merged fact
		// can also cite teammate sessions absent from this machine.
		id := strings.TrimSpace(anchor.SessionID)
		if anchor.Transcript == "" || id == "" {
			continue
		}
		if served := s.served(); served != nil && !served[id] {
			s.held++
			return false
		}
	}
	return true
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
