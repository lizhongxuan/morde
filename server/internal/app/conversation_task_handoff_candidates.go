package app

import "context"

// ConversationTaskCandidateSnapshot is one page of a live set bound to an
// accepted main-Agent Turn. SnapshotID is internal until the last page has
// been checked. Every later page is bound to the checkpointed previous result.
type ConversationTaskCandidateSnapshot struct {
	SnapshotID string `json:"snapshot_id,omitempty"`
	// Candidates contain identities, statuses and revisions only. Before
	// exposing details, the caller must authorize each Task through TaskService.
	Candidates      []ConversationRouteCandidate `json:"candidates"`
	Incomplete      bool                         `json:"incomplete"`
	NextAfterTaskID string                       `json:"-"`
}

// ConversationTaskCandidateSnapshotStore captures the authorized candidates
// and their revisions from one database snapshot, bound to the Turn identity.
type ConversationTaskCandidateSnapshotStore interface {
	CaptureConversationTaskCandidateSnapshot(context.Context, ConversationRouteClaim) (ConversationTaskCandidateSnapshot, error)
	ReadConversationTaskCandidatePage(context.Context, ConversationRouteClaim, string, string, string, string) (ConversationTaskCandidateSnapshot, error)
	ValidateConversationTaskCandidateSnapshot(context.Context, ConversationRouteClaim, string) error
}
