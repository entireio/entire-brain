package cli

import (
	"context"
	"strings"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// sourceBacking decides which records the hosted push may publish on the
// evidence of the checkpoint catalog, alongside the commit rule in
// anchorContainment.
//
// A distilled fact is an account of a session's transcript. Once the catalog
// stops serving that session the brain can neither produce the transcript nor
// verify the fact against it, so publishing would put an assertion with a dead
// pointer in front of the team. The session stops being served for two reasons
// the brain cannot tell apart -- its checkpoint was deleted, or it could not be
// read -- and it does not need to: both say the source is not there now.
//
// Holding is reversible, which is why absence is safe to act on here and not
// in the mirror: the record stays in the local store and uploads on a later
// sync if the session is served again. This is a gate on NEW publication only.
// A record already on the server is not retracted by anything here.
//
// Authored (`remember`) and imported records are never accounts of a
// transcript this brain serves, so the rule does not apply to them. Authored
// records do acquire checkpoint anchors later (linkRememberedCheckpoints); for
// them the checkpoint is context, not source, and a dead one must not hold the
// memory.
type sourceBacking struct {
	served map[string]bool
	// usable is false when no manifest can speak for the whole catalog: absent,
	// unreadable, branch-scoped or checkpoint-limited. The rule then publishes
	// everything rather than hold most of the store for a reason that is not
	// true.
	usable bool
	held   int
}

func newSourceBacking(brainDir string) *sourceBacking {
	manifest, err := bmanifest.Load(brainDir)
	if err != nil || manifest == nil {
		return &sourceBacking{}
	}
	// Reuse the mirror's partial-catalog rule, then narrow to the sessions the
	// catalog actually serves: its members include the unavailable ones, which
	// are exactly the sessions whose source went missing.
	if _, ok := catalogFromManifest(manifest); !ok {
		return &sourceBacking{}
	}
	served := map[string]bool{}
	for _, session := range manifest.Sources.Sessions.Sessions {
		if id := strings.TrimSpace(session.SessionID); id != "" {
			served[id] = true
		}
	}
	return &sourceBacking{served: served, usable: true}
}

func (s *sourceBacking) publishable(rec factmerge.Record) bool {
	if !s.usable || rec.Origin != factstore.OriginDistilled {
		return true
	}
	for _, anchor := range rec.Provenance {
		id := strings.TrimSpace(anchor.SessionID)
		if id == "" || s.served[id] {
			continue
		}
		s.held++
		return false
	}
	return true
}

// gate composes this rule with the commit rule into the predicate
// pushHostedFacts takes. The source check runs first so a record failing both
// is attributed to one reason, and the commit rule's git calls are skipped for
// a record already held.
func (s *sourceBacking) gate(contained func(context.Context, factmerge.Record) bool) func(context.Context, factmerge.Record) bool {
	return func(ctx context.Context, rec factmerge.Record) bool {
		return s.publishable(rec) && contained(ctx, rec)
	}
}
