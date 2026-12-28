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

// SourceFilter checks local transcript anchors against one snapshot per sync.
// Defer loading it until a record actually needs a session check.
func SourceFilter(brainDir string) func(factmerge.Record) bool {
	return sourceFilter(brainDir, func() *bmanifest.Manifest {
		m, _ := bmanifest.Load(brainDir)
		return m
	})
}

func sourceFilter(brainDir string, load func() *bmanifest.Manifest) func(factmerge.Record) bool {
	availability := sync.OnceValue(func() sessionAvailability {
		return loadSessionAvailability(brainDir, load())
	})
	return func(rec factmerge.Record) bool {
		if rec.Origin != OriginDistilled || HasExplicitAnchor(rec) {
			return true
		}
		for _, anchor := range rec.Provenance {
			// Teammate anchors arrive without a local transcript path.
			id := strings.TrimSpace(anchor.SessionID)
			if anchor.Transcript != "" && id != "" && !availability().serves(id) {
				return false
			}
		}
		return true
	}
}

type sessionAvailability struct {
	known map[string]bool
	full  bool
}

func (s sessionAvailability) serves(id string) bool {
	served, seen := s.known[id]
	return served || (!s.full && !seen)
}

func loadSessionAvailability(brainDir string, m *bmanifest.Manifest) sessionAvailability {
	// If the entire export failed, the old manifest still lists sessions
	// served by checkpoints we just failed to read. A retry mark alone
	// does not prove recovery. Publication clears recovered identities.
	ledger := bmanifest.LoadUnreadableCheckpoints(brainDir)
	known := make(map[string]bool)
	for _, record := range ledger.Checkpoints {
		for _, session := range record.Sessions {
			known[strings.TrimSpace(session.SessionID)] = false
		}
	}
	if m != nil && m.Sources != nil && m.Sources.Sessions != nil {
		source := m.Sources.Sessions
		for _, session := range source.UnavailableSessions {
			known[strings.TrimSpace(session.SessionID)] = false
		}
		for _, session := range source.Sessions {
			// An independent checkpoint can still serve this session.
			record := ledger.Checkpoints[session.LatestCheckpoint]
			if slices.Contains(record.Sessions, bmanifest.UnavailableSession{SessionID: session.SessionID, Branch: session.Branch}) {
				continue
			}
			known[strings.TrimSpace(session.SessionID)] = true
		}
	}
	return sessionAvailability{known: known, full: HasFullSessionCatalog(m)}
}

// Visible filters records in place after integrity checks and before ranking.
func Visible(brainDir string, records []factmerge.Record, m *bmanifest.Manifest) []factmerge.Record {
	available := sourceFilter(brainDir, func() *bmanifest.Manifest { return m })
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
