package factstore

import (
	"slices"
	"strings"
	"sync"

	"github.com/entireio/entire-brain/factmerge"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// HasFullSessionCatalog excludes exports whose scope or limit omits valid sessions.
func HasFullSessionCatalog(m *bmanifest.Manifest) bool {
	if m == nil || m.Sources == nil || m.Sources.Sessions == nil {
		return false
	}
	s := m.Sources.Sessions
	return s.CheckpointLimit == 0 && (s.Scope == "" || s.Scope == "all")
}

// SourceFilter checks local transcript anchors against one catalog per read or
// sync. Defer loading it until a record actually needs a session check.
func SourceFilter(brainDir string) func(factmerge.Record) bool {
	return sourceFilter(func() *bmanifest.Manifest {
		m, _ := bmanifest.Load(brainDir)
		return m
	})
}

func sourceFilter(load func() *bmanifest.Manifest) func(factmerge.Record) bool {
	served := sync.OnceValue(func() map[string]bool {
		m := load()
		if !HasFullSessionCatalog(m) {
			return nil // An incomplete catalog cannot establish absence.
		}
		// Another checkpoint can still serve the same session. Sessions
		// listed only as unavailable cannot supply a transcript.
		sessions := m.Sources.Sessions.Sessions
		ids := make(map[string]bool, len(sessions))
		for _, session := range sessions {
			ids[strings.TrimSpace(session.SessionID)] = true
		}
		return ids
	})
	return func(rec factmerge.Record) bool {
		if rec.Origin != OriginDistilled || HasExplicitAnchor(rec) {
			return true
		}
		for _, anchor := range rec.Provenance {
			// Teammate anchors arrive without a local transcript path.
			id := strings.TrimSpace(anchor.SessionID)
			if anchor.Transcript == "" || id == "" {
				continue
			}
			if ids := served(); ids != nil && !ids[id] {
				return false
			}
		}
		return true
	}
}

// Visible filters records in place after integrity checks and before ranking.
func Visible(records []factmerge.Record, m *bmanifest.Manifest) []factmerge.Record {
	available := sourceFilter(func() *bmanifest.Manifest { return m })
	return slices.DeleteFunc(records, func(r factmerge.Record) bool { return !available(r) })
}

// LoadVisible is for read-only views. Writers and integrity checks must use
// Load so a temporarily hidden record survives the next store rewrite.
func LoadVisible(brainDir string) ([]factmerge.Record, error) {
	records, err := Load(brainDir)
	if err != nil {
		return nil, err
	}
	available := SourceFilter(brainDir)
	return slices.DeleteFunc(records, func(r factmerge.Record) bool { return !available(r) }), nil
}
