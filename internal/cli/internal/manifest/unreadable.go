package manifest

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

// UnreadableCheckpointsPath records checkpoints Entire answered for but could
// not read, so unattended passes stop asking about them.
const UnreadableCheckpointsPath = "export/unreadable-checkpoints.json"

const UnreadableCheckpointsVersion = 1

type UnreadableCheckpoints struct {
	Version int `json:"version"`
	// Fingerprint records the refs at the last save. Older records
	// use it when they have no fingerprint of their own.
	Fingerprint string                                `json:"fingerprint"`
	Checkpoints map[string]UnreadableCheckpointRecord `json:"checkpoints"`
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
	// Retry marks a record whose checkpoint the last pass asked about without
	// getting "unreadable" back (it read, or the read failed for a reason
	// that clears), or one made for sessions published as unavailable while
	// their checkpoint still read. No pass skips it and status does not count
	// it. It keeps its sessions tied to the checkpoint, and every export lists
	// the ones it does not serve as unavailable, until the published manifest
	// serves all of them; it is removed then.
	Retry bool `json:"retry,omitempty"`
	// Attempts counts the unreadable answers in a row, which sets the wait.
	Attempts int `json:"attempts,omitempty"`
	// NotBefore is when the wait ends. Unattended passes do not ask before
	// it, even when the refs moved: every new checkpoint moves them.
	NotBefore time.Time `json:"not_before,omitzero"`
	// Fingerprint is the checkpoint refs as they stood when this checkpoint
	// was last asked about. While it is unchanged nothing new can have
	// arrived for the checkpoint.
	Fingerprint string `json:"fingerprint,omitempty"`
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
