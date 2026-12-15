package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// AddTaskDependenciesInTx atomically locks involved Tasks in deterministic
// order, checks for self-loops and multi-hop cycles in task_dependencies using
// PostgreSQL WITH RECURSIVE, and inserts the validated dependency edges.
func AddTaskDependenciesInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID string, dependencyTaskIDs []string) error {
	if ctx == nil || tx == nil || !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) {
		return domain.InvalidArgument("task_dependency", "Task dependency identity is invalid")
	}
	if len(dependencyTaskIDs) == 0 {
		return nil
	}
	if len(dependencyTaskIDs) > app.MaxConversationRouteDependencies {
		return domain.InvalidArgument("task_dependency", "too many Task dependencies")
	}
	seenDeps := make(map[string]struct{}, len(dependencyTaskIDs))
	for _, depID := range dependencyTaskIDs {
		if !domain.ValidTaskID(depID) {
			return domain.InvalidArgument("task_dependency", "dependency Task ID is invalid")
		}
		if depID == taskID {
			return taskDependencyCycleError()
		}
		if _, dup := seenDeps[depID]; dup {
			return domain.InvalidArgument("task_dependency", "Task dependencies contain duplicate IDs")
		}
		seenDeps[depID] = struct{}{}
	}

	var conversationID string
	if err := tx.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1 AND owner_id=$2`,
		taskID, ownerID).Scan(&conversationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		return fmt.Errorf("read dependent Task conversation: %w", err)
	}
	// Serialize dependency-graph edits within the conversation so concurrent
	// multi-hop inserts cannot form a cycle under READ COMMITTED.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('morde:task-dependencies:' || $1 || ':' || $2, 0))`,
		ownerID, conversationID); err != nil {
		return fmt.Errorf("lock conversation task dependency graph: %w", err)
	}

	involved := make([]string, 0, len(dependencyTaskIDs)+1)
	involved = append(involved, taskID)
	involved = append(involved, dependencyTaskIDs...)
	sort.Strings(involved)

	type lockedTaskMeta struct {
		conversationID  string
		initiatorID     string
		projectID       string
		status          string
		waitingReason   string
		desiredRevision int64
	}
	locked := make(map[string]lockedTaskMeta, len(involved))
	rows, err := tx.Query(ctx, `SELECT id,conversation_id,initiator_id,COALESCE(project_id,''),status,waiting_reason,desired_revision
FROM tasks WHERE owner_id=$1 AND id = ANY($2::text[]) ORDER BY id FOR UPDATE`, ownerID, involved)
	if err != nil {
		return fmt.Errorf("lock Tasks for dependency validation: %w", err)
	}
	for rows.Next() {
		var id string
		var meta lockedTaskMeta
		if err := rows.Scan(&id, &meta.conversationID, &meta.initiatorID, &meta.projectID,
			&meta.status, &meta.waitingReason, &meta.desiredRevision); err != nil {
			rows.Close()
			return fmt.Errorf("scan locked Task for dependency validation: %w", err)
		}
		locked[id] = meta
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate locked Tasks for dependency validation: %w", err)
	}
	rows.Close()

	dependent, ok := locked[taskID]
	if !ok || dependent.conversationID != conversationID {
		return domain.NewError(domain.CodeConflict, "dependent Task changed before adding dependencies")
	}
	for _, depID := range dependencyTaskIDs {
		prereq, exists := locked[depID]
		if !exists || prereq.conversationID != dependent.conversationID ||
			prereq.initiatorID != dependent.initiatorID || prereq.projectID != dependent.projectID ||
			!validTaskDependencyPrerequisiteStatus(prereq.status) ||
			prereq.waitingReason == "project_recovery_unavailable" {
			return domain.NewError(domain.CodeConflict, "task dependency changed before submission")
		}
	}

	var existingCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_dependencies WHERE task_id=$1 AND owner_id=$2`,
		taskID, ownerID).Scan(&existingCount); err != nil {
		return fmt.Errorf("count existing Task dependencies: %w", err)
	}
	if existingCount+len(dependencyTaskIDs) > app.MaxConversationRouteDependencies {
		return domain.InvalidArgument("task_dependency", "too many Task dependencies")
	}

	// Adding (taskID -> dep) creates a cycle iff taskID is already reachable
	// from any dep by following existing task_dependencies edges.
	var hasCycle bool
	if err := tx.QueryRow(ctx, `WITH RECURSIVE reachable(node_id, visited) AS (
  SELECT td.dependency_task_id, ARRAY[td.task_id, td.dependency_task_id]
  FROM task_dependencies td
  WHERE td.owner_id=$1 AND td.conversation_id=$2 AND td.task_id = ANY($3::text[])
  UNION ALL
  SELECT td.dependency_task_id, r.visited || td.dependency_task_id
  FROM task_dependencies td
  JOIN reachable r ON td.task_id = r.node_id
  WHERE td.owner_id=$1 AND td.conversation_id=$2
    AND NOT (td.dependency_task_id = ANY(r.visited))
)
SELECT EXISTS (SELECT 1 FROM reachable WHERE node_id = $4)`,
		ownerID, dependent.conversationID, dependencyTaskIDs, taskID).Scan(&hasCycle); err != nil {
		return fmt.Errorf("check cross-task dependency cycles: %w", err)
	}
	if hasCycle {
		return taskDependencyCycleError()
	}

	for _, depID := range dependencyTaskIDs {
		prereq := locked[depID]
		tag, err := tx.Exec(ctx, `INSERT INTO task_dependencies
(task_id,owner_id,conversation_id,dependency_task_id,required_revision)
VALUES ($1,$2,$3,$4,$5) ON CONFLICT (task_id, dependency_task_id) DO NOTHING`,
			taskID, ownerID, dependent.conversationID, depID, prereq.desiredRevision)
		if err != nil {
			return fmt.Errorf("persist task dependency: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "task dependency already exists")
		}
	}
	return nil
}

func validTaskDependencyPrerequisiteStatus(status string) bool {
	switch status {
	case string(task.StatusQueued), string(task.StatusRunning), string(task.StatusWaitingUser),
		string(task.StatusPausing), string(task.StatusPaused), string(task.StatusCancelling):
		return true
	default:
		return false
	}
}

func taskDependencyCycleError() error {
	err := domain.NewError(domain.CodeConflict, "task dependency cannot form a cycle")
	err.Details["reason"] = "dependency_cycle"
	return err
}

func loadTaskDependencyResultsInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string) ([]task.DependencyResult, error) {
	if ctx == nil || tx == nil || !domain.ValidTaskID(taskID) || !domain.ValidUserID(ownerID) {
		return nil, domain.InvalidArgument("task_dependency", "Task dependency identity is invalid")
	}
	var expected int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_dependencies WHERE task_id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&expected); err != nil {
		return nil, fmt.Errorf("count Task dependencies: %w", err)
	}
	if expected > app.MaxConversationRouteDependencies {
		return nil, domain.NewError(domain.CodeInvalidState, "Task has too many dependencies")
	}
	rows, err := tx.Query(ctx, `SELECT dependency.dependency_task_id,dependency.required_revision,prerequisite.objective,prerequisite.result
FROM task_dependencies dependency JOIN tasks prerequisite ON prerequisite.id=dependency.dependency_task_id
 AND prerequisite.owner_id=dependency.owner_id AND prerequisite.conversation_id=dependency.conversation_id
JOIN tasks dependent ON dependent.id=dependency.task_id AND dependent.owner_id=dependency.owner_id
WHERE dependency.task_id=$1 AND dependency.owner_id=$2 AND prerequisite.status='completed'
 AND prerequisite.initiator_id=dependent.initiator_id AND prerequisite.project_id IS NOT DISTINCT FROM dependent.project_id
 AND prerequisite.current_revision=dependency.required_revision AND prerequisite.desired_revision=dependency.required_revision
 AND prerequisite.result<>''
ORDER BY dependency.created_at,dependency.dependency_task_id FOR SHARE OF prerequisite`, taskID, ownerID)
	if err != nil {
		return nil, fmt.Errorf("load completed Task dependencies: %w", err)
	}
	defer rows.Close()
	results := make([]task.DependencyResult, 0, expected)
	for rows.Next() {
		var result task.DependencyResult
		if err := rows.Scan(&result.TaskID, &result.RequiredRevision, &result.Objective, &result.Result); err != nil {
			return nil, fmt.Errorf("read completed Task dependency: %w", err)
		}
		if !utf8.ValidString(result.Objective) || !utf8.ValidString(result.Result) {
			return nil, domain.NewError(domain.CodeInvalidState, "Task dependency result is invalid")
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate completed Task dependencies: %w", err)
	}
	if len(results) != expected {
		return nil, domain.NewError(domain.CodeConflict, "Task dependencies changed before execution")
	}
	return results, nil
}
