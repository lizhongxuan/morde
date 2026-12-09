package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func taskPlanSettlementReferences(request app.TaskPlanNodeSettlement) ([]app.TaskPlanOutputReference, error) {
	if len(request.ArtifactIDs) > 0 && len(request.OutputReferences) > 0 {
		return nil, domain.InvalidArgument("task_plan_output", "use only one output reference format")
	}
	refs := make([]app.TaskPlanOutputReference, 0, len(request.ArtifactIDs)+len(request.OutputReferences))
	for _, id := range request.ArtifactIDs {
		refs = append(refs, app.TaskPlanOutputReference{Kind: "artifact", ID: id})
	}
	refs = append(refs, request.OutputReferences...)
	if len(refs) > task.MaxPlanListItems {
		return nil, domain.InvalidArgument("task_plan_output", "too many output references")
	}
	seen := make(map[app.TaskPlanOutputReference]bool, len(refs))
	for _, ref := range refs {
		if ref.ID == "" || len(ref.ID) > 128 || strings.TrimSpace(ref.ID) != ref.ID ||
			(ref.Kind != "artifact" && ref.Kind != "child_result") ||
			(ref.Kind == "artifact" && !domain.ValidArtifactID(ref.ID)) || seen[ref] {
			return nil, domain.InvalidArgument("task_plan_output", "output reference is invalid")
		}
		seen[ref] = true
	}
	return refs, nil
}

func sameTaskPlanOutputReferences(a, b []app.TaskPlanOutputReference) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func taskPlanSettlementOutputsMatch(ctx context.Context, tx pgx.Tx, attemptID string, expected []app.TaskPlanOutputReference) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT output_index,kind,id FROM (
 SELECT output_index,'artifact' AS kind,artifact_id AS id FROM task_plan_node_attempt_outputs WHERE attempt_id=$1
 UNION ALL
 SELECT output_index,'child_result' AS kind,child_session_id AS id FROM task_plan_node_attempt_text_outputs WHERE attempt_id=$1
) outputs ORDER BY output_index`, attemptID)
	if err != nil {
		return false, fmt.Errorf("read task plan settlement outputs: %w", err)
	}
	defer rows.Close()
	actual := make([]app.TaskPlanOutputReference, 0, len(expected))
	for rows.Next() {
		var index int
		var ref app.TaskPlanOutputReference
		if err := rows.Scan(&index, &ref.Kind, &ref.ID); err != nil {
			return false, err
		}
		if index != len(actual) {
			return false, nil
		}
		actual = append(actual, ref)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return sameTaskPlanOutputReferences(actual, expected), nil
}

func taskPlanCurrentChildResultInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	attemptID, childSessionID string) ([]byte, bool, error) {
	var resultSHA []byte
	err := tx.QueryRow(ctx, `SELECT r.result_sha256 FROM task_plan_node_child_results r
JOIN task_plan_node_attempts a ON a.attempt_id=r.attempt_id AND a.task_id=r.task_id
JOIN task_plan_step_execution_bindings b ON b.attempt_id=a.attempt_id AND b.task_id=a.task_id
 AND b.execution_kind='child_session' AND b.execution_id=r.child_session_id
JOIN task_agent_sessions child ON child.task_id=r.task_id AND child.owner_id=$2 AND child.session_id=r.child_session_id
JOIN task_steps child_step ON child_step.task_id=child.task_id AND child_step.id=child.step_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=$4
 AND checkpoint.through_seq=r.checkpoint_through AND checkpoint.digest=r.checkpoint_digest
WHERE r.attempt_id=$1 AND r.task_id=$3 AND r.child_session_id=$5
 AND a.owner_id=$2 AND a.agent_session_id=$4 AND a.task_revision=$6 AND a.plan_revision=$7 AND a.authorization_version=$8
 AND b.owner_id=$2 AND b.agent_session_id=$4 AND b.task_revision=$6 AND b.plan_revision=$7 AND b.authorization_version=$8
 AND child.parent_session_id=$4 AND child.task_revision=$6 AND child.cancel_requested_at IS NULL
 AND child_step.status='succeeded' AND child.checkpoint_through_seq=r.checkpoint_through
 AND child.checkpoint_digest=r.checkpoint_digest AND child.result_bytes=r.result_bytes AND child.result_sha256=r.result_sha256
FOR SHARE OF r,a,b,child,child_step,checkpoint`, attemptID, fence.ownerID, fence.taskID, fence.agentSessionID,
		childSessionID, fence.taskRevision, fence.planRevision, fence.authorizationVersion).Scan(&resultSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("verify task plan child output: %w", err)
	}
	return resultSHA, len(resultSHA) == 32, nil
}

func taskPlanRecordOutputReferenceInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	attemptID string, index int, expected string, ref app.TaskPlanOutputReference) error {
	switch ref.Kind {
	case "artifact":
		digest, ok, err := taskPlanCurrentArtifactInTx(ctx, tx, fence, attemptID, ref.ID, expected)
		if err != nil {
			return err
		}
		if !ok {
			return taskPlanStepBindingConflict("output_unavailable")
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_node_attempt_outputs(attempt_id,output_index,artifact_id,content_sha256)
VALUES($1,$2,$3,$4)`, attemptID, index, ref.ID, digest)
		if err != nil {
			return fmt.Errorf("record task plan artifact output: %w", err)
		}
		return nil
	case "child_result":
		digest, ok, err := taskPlanCurrentChildResultInTx(ctx, tx, fence, attemptID, ref.ID)
		if err != nil {
			return err
		}
		if !ok {
			return taskPlanStepBindingConflict("output_unavailable")
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_node_attempt_text_outputs(attempt_id,output_index,child_session_id,result_sha256)
VALUES($1,$2,$3,$4)`, attemptID, index, ref.ID, digest)
		if err != nil {
			return fmt.Errorf("record task plan child output: %w", err)
		}
		return nil
	default:
		return domain.InvalidArgument("task_plan_output", "output reference kind is invalid")
	}
}
