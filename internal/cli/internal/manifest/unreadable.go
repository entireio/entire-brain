package manifest

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

// UnreadableCheckpointsPath records checkpoints Entire answered for but could
// not read, so their memories remain hidden until recovery.
const UnreadableCheckpointsPath = "export/unreadable-checkpoints.json"

const UnreadableCheckpointsVersion = 1

type UnreadableCheckpoints struct {
	Version     int                                   `json:"version"`
	Checkpoints map[string]UnreadableCheckpointRecord `json:"checkpoints"`
	// NoLocalSessions means a local scan found no usable transcripts and
	// retained the old index. Its entries cannot establish availability.
	NoLocalSessions bool `json:"no_local_sessions,omitempty"`
	// RecoveredBy names the last checkpoint that served a session still
	// associated with a failed checkpoint. A partial export may omit both.
	RecoveredBy map[string]string `json:"recovered_by,omitempty"`
}

type UnreadableCheckpointRecord struct {
	Reason    string    `json:"reason"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Sessions identify sources associated with this checkpoint. A different
	// checkpoint can serve them while this one remains unreadable.
	Sessions []UnavailableSession `json:"sessions,omitempty"`
	// Retry keeps a session tied to its checkpoint until publication can
	// serve it again. It does not schedule work or count as a remote error.
	Retry bool `json:"retry,omitempty"`
}

// HasRecoveredSource checks for a new failure even if the export refused
// to replace the catalog. Only a partial catalog can rely on past recovery.
func (l UnreadableCheckpoints) HasRecoveredSource(sessionID string) bool {
	source := l.RecoveredBy[sessionID]
	if source == "" {
		return false
	}
	record, failed := l.Checkpoints[source]
	if !failed {
		return true
	}
	// A readable checkpoint may still need a retry for another session.
	return record.Retry && !slices.ContainsFunc(record.Sessions, func(session UnavailableSession) bool {
		return session.SessionID == sessionID
	})
}

// LoadUnreadableCheckpoints reads the exporter's last checkpoint answers.
// A missing or incompatible file provides no additional evidence.
func LoadUnreadableCheckpoints(brainDir string) UnreadableCheckpoints {
	data, present, err := brainstore.ReadMemoryStateFile(brainDir, UnreadableCheckpointsPath, "unreadable checkpoints", base.DefaultMaxReadBytes)
	var ledger UnreadableCheckpoints
	if err != nil || !present || json.Unmarshal(data, &ledger) != nil || ledger.Version != UnreadableCheckpointsVersion || ledger.Checkpoints == nil {
		return UnreadableCheckpoints{Version: UnreadableCheckpointsVersion, Checkpoints: map[string]UnreadableCheckpointRecord{}}
	}
	return ledger
}
