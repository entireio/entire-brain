package manifest

import (
	"encoding/json"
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
	// Fingerprint is the checkpoint refs as they stood when these reads
	// failed. While it is unchanged nothing new can have arrived for them.
	Fingerprint string                                `json:"fingerprint"`
	Checkpoints map[string]UnreadableCheckpointRecord `json:"checkpoints"`
}

type UnreadableCheckpointRecord struct {
	Reason    string    `json:"reason"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Sessions are the identities the brain had published from this
	// checkpoint. Every export lists them as unavailable, so their facts are
	// not treated as deleted while the checkpoint cannot be read.
	Sessions []UnavailableSession `json:"sessions,omitempty"`
	// Retry marks a record whose checkpoint the last pass asked about without
	// getting "unreadable" back (it read, or the read failed for a reason
	// that clears), or one made for sessions published as unavailable while
	// their checkpoint still read. No pass skips it and status does not count
	// it. It keeps its sessions tied to the checkpoint, and every export lists
	// the ones it does not serve as unavailable, until the published manifest
	// serves all of them; it is removed then.
	Retry bool `json:"retry,omitempty"`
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
