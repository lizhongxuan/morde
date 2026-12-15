package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

const maxConversationTaskHandoffCandidates = 64

type conversationTaskCandidateFingerprint struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	HostID          string `json:"host_id"`
	CurrentRevision int64  `json:"current_revision"`
	DesiredRevision int64  `json:"desired_revision"`
	AuthVersion     int64  `json:"auth_version"`
	ObjectiveDigest []byte `json:"objective_digest"`
}

// loadLiveConversationTaskCandidatesInTx fingerprints every Task in the
// authorized scope, including terminal Tasks that may become active again.
// The caller holds the conversation row lock through lockConversationRouteClaim;
// locking all existing Tasks prevents a status/revision change during commit.
func loadLiveConversationTaskCandidatesInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	lockTasks bool) ([]app.ConversationRouteCandidate, []byte, bool, error) {
	candidates, digest, incomplete, _, err := loadLiveConversationTaskCandidatePageInTx(ctx, tx, claim, "", lockTasks)
	return candidates, digest, incomplete, err
}

// The digest covers all scoped Tasks, not only this page. Each page is
// ordered by Task ID and may be used only while that full digest is unchanged.
func loadLiveConversationTaskCandidatePageInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	afterTaskID string, lockTasks bool) ([]app.ConversationRouteCandidate, []byte, bool, int, error) {
	if afterTaskID != "" && !domain.ValidTaskID(afterTaskID) {
		return nil, nil, false, 0, domain.InvalidArgument("candidate_page", "Task candidate cursor is invalid")
	}
	query := `SELECT t.id,t.status,COALESCE(t.host_id,''),t.current_revision,t.desired_revision,t.auth_version,
sha256(convert_to(t.objective,'UTF8'))
FROM tasks t
WHERE t.owner_id=$1 AND t.initiator_id=$2 AND t.conversation_id=$3
 AND t.project_id IS NOT DISTINCT FROM NULLIF($4,'')
 AND NOT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls hidden WHERE hidden.task_id=t.id)
ORDER BY t.id`
	if lockTasks {
		query += ` FOR UPDATE OF t`
	}
	rows, err := tx.Query(ctx, query, claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, claim.Input.ProjectID)
	if err != nil {
		return nil, nil, false, 0, fmt.Errorf("read live conversation Task candidates: %w", err)
	}
	defer rows.Close()
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	candidates := make([]app.ConversationRouteCandidate, 0)
	incomplete := false
	total := 0
	for rows.Next() {
		var item conversationTaskCandidateFingerprint
		if err := rows.Scan(&item.ID, &item.Status, &item.HostID, &item.CurrentRevision, &item.DesiredRevision,
			&item.AuthVersion, &item.ObjectiveDigest); err != nil {
			return nil, nil, false, 0, fmt.Errorf("scan live conversation Task candidate: %w", err)
		}
		if err := encoder.Encode(item); err != nil {
			return nil, nil, false, 0, fmt.Errorf("hash live conversation Task candidate: %w", err)
		}
		switch task.Status(item.Status) {
		case task.StatusQueued, task.StatusRunning, task.StatusWaitingUser, task.StatusPausing,
			task.StatusPaused, task.StatusCancelling:
			total++
			if item.ID <= afterTaskID {
				continue
			}
			if len(candidates) == maxConversationTaskHandoffCandidates {
				incomplete = true
				continue
			}
			candidates = append(candidates, app.ConversationRouteCandidate{TaskID: item.ID,
				InitiatorID: claim.Message.ActorID, Status: task.Status(item.Status), Revision: item.DesiredRevision})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, 0, fmt.Errorf("iterate live conversation Task candidates: %w", err)
	}
	return candidates, hash.Sum(nil), incomplete, total, nil
}

// Candidate Task details require current Host access. Acquire Host and grant
// locks before the route/Task locks, following the Task-control lock order.
// The second scan after Task locking rejects a concurrent Host replacement.
func lockConversationTaskCandidateHostsInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim) (map[string]struct{}, error) {
	if claim.Input.ProjectID != "" {
		if _, _, err := lockProjectForActorInTx(ctx, tx, claim.Message.ActorID, claim.Input.ProjectID, project.RoleMember, false); err != nil {
			return nil, err
		}
	}
	hosts, err := conversationTaskCandidateHostIDsInTx(ctx, tx, claim)
	if err != nil {
		return nil, err
	}
	locked := make(map[string]struct{}, len(hosts))
	for _, hostID := range hosts {
		if err := lockTaskTargetHost(ctx, tx, hostID, claim.Message.ActorID); err != nil {
			return nil, err
		}
		var ownerID string
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM hosts WHERE id=$1`, hostID).Scan(&ownerID); err != nil {
			return nil, domain.NewError(domain.CodeNotFound, "Task candidate Host is unavailable")
		}
		if ownerID != claim.Message.ActorID {
			var memberID string
			err := tx.QueryRow(ctx, `SELECT user_id FROM host_members
WHERE host_id=$1 AND owner_id=$2 AND user_id=$3 AND revoked_at IS NULL
 AND 'desktop:control'=ANY(permissions) FOR SHARE`, hostID, ownerID, claim.Message.ActorID).Scan(&memberID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, domain.NewError(domain.CodeNotFound, "Task candidate Host is unavailable")
			}
			if err != nil {
				return nil, fmt.Errorf("lock Task candidate Host grant: %w", err)
			}
		}
		locked[hostID] = struct{}{}
	}
	return locked, nil
}

func conversationTaskCandidateHostIDsInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT t.host_id FROM tasks t
WHERE t.owner_id=$1 AND t.initiator_id=$2 AND t.conversation_id=$3
 AND t.project_id IS NOT DISTINCT FROM NULLIF($4,'') AND t.host_id IS NOT NULL
 AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
 AND NOT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls hidden WHERE hidden.task_id=t.id)
ORDER BY t.host_id`, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, claim.Input.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read Task candidate Hosts: %w", err)
	}
	defer rows.Close()
	var hosts []string
	for rows.Next() {
		var hostID string
		if err := rows.Scan(&hostID); err != nil {
			return nil, fmt.Errorf("scan Task candidate Host: %w", err)
		}
		if !domain.ValidHostID(hostID) {
			return nil, domain.NewError(domain.CodeInvalidState, "Task candidate Host identity is invalid")
		}
		hosts = append(hosts, hostID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Task candidate Hosts: %w", err)
	}
	return hosts, nil
}

func requireConversationTaskCandidateHostsInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim, locked map[string]struct{}) error {
	hosts, err := conversationTaskCandidateHostIDsInTx(ctx, tx, claim)
	if err != nil {
		return err
	}
	if len(hosts) != len(locked) {
		return domain.NewError(domain.CodeConflict, "Task candidate Hosts changed; check them again")
	}
	for _, hostID := range hosts {
		if _, ok := locked[hostID]; !ok {
			return domain.NewError(domain.CodeConflict, "Task candidate Hosts changed; check them again")
		}
	}
	return nil
}

func newConversationTaskCandidateSnapshotID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate Task candidate snapshot identity: %w", err)
	}
	return "cands_" + hex.EncodeToString(value[:]), nil
}

// CaptureConversationTaskCandidateSnapshot records a live, complete set. The
// returned references must still be authorized through TaskService before any
// Task details are exposed to a model.
func (s *Store) CaptureConversationTaskCandidateSnapshot(ctx context.Context, claim app.ConversationRouteClaim) (app.ConversationTaskCandidateSnapshot, error) {
	result := app.ConversationTaskCandidateSnapshot{Candidates: []app.ConversationRouteCandidate{}}
	id, err := newConversationTaskCandidateSnapshotID()
	if err != nil {
		return result, err
	}
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		lockedHosts, err := lockConversationTaskCandidateHostsInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
			return err
		}
		candidates, digest, incomplete, total, err := loadLiveConversationTaskCandidatePageInTx(ctx, tx, claim, "", true)
		if err != nil {
			return err
		}
		if err := requireConversationTaskCandidateHostsInTx(ctx, tx, claim, lockedHosts); err != nil {
			return err
		}
		result.Candidates, result.Incomplete = candidates, incomplete
		if incomplete {
			result.NextAfterTaskID = candidates[len(candidates)-1].TaskID
		}
		sessionID := app.ConversationMainAgentIdentityForClaim(claim).SessionID
		return tx.QueryRow(ctx, `INSERT INTO conversation_task_candidate_snapshots
(snapshot_id,service_instance_id,message_id,owner_id,actor_id,conversation_id,session_id,authorization_version,candidate_digest,candidate_count)
VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (message_id,session_id,authorization_version,candidate_digest) DO UPDATE
 SET snapshot_id=conversation_task_candidate_snapshots.snapshot_id
RETURNING snapshot_id`, id, claim.ServiceInstanceID, claim.Message.ID, claim.Message.OwnerID,
			claim.Message.ActorID, claim.Message.ConversationID, sessionID, claim.Authorization.Version, digest, total).Scan(&result.SnapshotID)
	})
	if err != nil {
		return app.ConversationTaskCandidateSnapshot{}, err
	}
	return result, nil
}

// validateConversationTaskCandidateSnapshotInTx is also used by Task creation
// while the conversation lock and the relevant Task row locks remain held.
func validateConversationTaskCandidateSnapshotInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	snapshotID string) error {
	if !strings.HasPrefix(snapshotID, "cands_") || len(snapshotID) != len("cands_")+32 {
		return domain.InvalidArgument("candidate_snapshot", "Task candidate snapshot is invalid")
	}
	sessionID := app.ConversationMainAgentIdentityForClaim(claim).SessionID
	var stored []byte
	err := tx.QueryRow(ctx, `SELECT candidate_digest FROM conversation_task_candidate_snapshots
WHERE snapshot_id=$1 AND service_instance_id=$2::uuid AND message_id=$3 AND owner_id=$4
 AND actor_id=$5 AND conversation_id=$6 AND session_id=$7 AND authorization_version=$8`, snapshotID,
		claim.ServiceInstanceID, claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, sessionID, claim.Authorization.Version).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "Task candidates must be checked again")
	}
	if err != nil {
		return fmt.Errorf("read Task candidate snapshot: %w", err)
	}
	_, current, _, err := loadLiveConversationTaskCandidatesInTx(ctx, tx, claim, true)
	if err != nil {
		return err
	}
	if !bytes.Equal(stored, current) {
		return domain.NewError(domain.CodeConflict, "Task candidates changed; check them again")
	}
	return nil
}

// ReadConversationTaskCandidatePage advances only from the exact cursor in an
// authenticated, checkpointed previous result of this same Turn. The app
// verifies the sealed cursor and passes its bound snapshot and last Task ID.
func (s *Store) ReadConversationTaskCandidatePage(ctx context.Context, claim app.ConversationRouteClaim,
	snapshotID, afterTaskID, previousCallID, cursor string) (app.ConversationTaskCandidateSnapshot, error) {
	result := app.ConversationTaskCandidateSnapshot{Candidates: []app.ConversationRouteCandidate{}}
	if !domain.ValidTaskID(afterTaskID) || !app.ValidDSHModelToolCallID(previousCallID) || cursor == "" {
		return result, domain.InvalidArgument("candidate_page", "Task candidate cursor is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		lockedHosts, err := lockConversationTaskCandidateHostsInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
			return err
		}
		previous, err := s.mainConversationToolResultInTx(ctx, tx, claim, previousCallID, app.CloudDSHMainConversationTasksToolName)
		if err != nil {
			return err
		}
		if !app.MainConversationTaskToolResultNextCursor(previous, previousCallID, cursor, afterTaskID) {
			return domain.NewError(domain.CodeConflict, "previous Task candidate page was not confirmed")
		}
		if err := validateConversationTaskCandidateSnapshotInTx(ctx, tx, claim, snapshotID); err != nil {
			return err
		}
		if err := requireConversationTaskCandidateHostsInTx(ctx, tx, claim, lockedHosts); err != nil {
			return err
		}
		candidates, _, incomplete, _, err := loadLiveConversationTaskCandidatePageInTx(ctx, tx, claim, afterTaskID, true)
		if err != nil {
			return err
		}
		result.SnapshotID, result.Candidates, result.Incomplete = snapshotID, candidates, incomplete
		if incomplete {
			result.NextAfterTaskID = candidates[len(candidates)-1].TaskID
		}
		return nil
	})
	if err != nil {
		return app.ConversationTaskCandidateSnapshot{}, err
	}
	return result, nil
}

func (s *Store) ValidateConversationTaskCandidateSnapshot(ctx context.Context, claim app.ConversationRouteClaim, snapshotID string) error {
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		lockedHosts, err := lockConversationTaskCandidateHostsInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
			return err
		}
		if err := validateConversationTaskCandidateSnapshotInTx(ctx, tx, claim, snapshotID); err != nil {
			return err
		}
		return requireConversationTaskCandidateHostsInTx(ctx, tx, claim, lockedHosts)
	})
}
