package postgres

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"

	"github.com/jackc/pgx/v5"
)

const (
	operationResultFormatLegacy    = "legacy"
	operationResultFormatSealedV1  = "sealed_v1"
	operationResultFormatExpiredV1 = "expired_v1"
	operationResultKindHost        = "host"
	operationResultKindMCP         = "mcp"
	operationResultBackfillLimit   = 128
)

type operationResultIdentity struct {
	Kind         string
	OwnerID      string
	TaskID       string
	OperationID  string
	OperationKey string
	RequestHash  []byte
}

type operationResultEnvelope struct {
	Format     string
	Legacy     string
	Ciphertext []byte
	SHA256     []byte
}

func mcpOperationResultIdentity(value app.MCPConnectorOperation) operationResultIdentity {
	return operationResultIdentity{Kind: operationResultKindMCP, OwnerID: value.OwnerID, TaskID: value.TaskID,
		OperationID: value.ID, OperationKey: value.Key, RequestHash: value.RequestHash}
}

// SetOperationResultSealer must be called during Store construction, before serving requests.
func (s *Store) SetOperationResultSealer(sealer *app.Sealer) error {
	if s == nil || sealer == nil {
		return domain.InvalidArgument("sealer", "task operation result sealer is required")
	}
	if s.operationResultSealer.CompareAndSwap(nil, sealer) || s.operationResultSealer.Load() == sealer {
		return nil
	}
	return domain.NewError(domain.CodeInvalidState, "task operation result sealer cannot be replaced")
}

// EnsureOperationResultSealerIdentity pins the result encryption key across
// new server instances. Call before starting workers or serving requests.
// The guard does not fence old binaries; those must be stopped before upgrade.
func (s *Store) EnsureOperationResultSealerIdentity(ctx context.Context) error {
	if s == nil || s.pool == nil || ctx == nil {
		return domain.InvalidArgument("task_operation_result_key_guard", "task operation result key guard is invalid")
	}
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('morde-task-operation-result-key-guard-v1',0))`); err != nil {
			return fmt.Errorf("lock task operation result key guard: %w", err)
		}
		var ciphertext []byte
		err := tx.QueryRow(ctx, `SELECT ciphertext FROM task_operation_result_key_guard WHERE singleton=true FOR UPDATE`).Scan(&ciphertext)
		if errors.Is(err, pgx.ErrNoRows) {
			var existing bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_operations WHERE result_format IN ('sealed_v1','expired_v1'))
OR EXISTS(SELECT 1 FROM task_mcp_connector_operations WHERE result_format IN ('sealed_v1','expired_v1'))`).Scan(&existing); err != nil {
				return fmt.Errorf("inspect existing protected task operation results: %w", err)
			}
			if existing {
				return domain.NewError(domain.CodeInvalidState, "task operation result key guard is missing for protected data")
			}
			ciphertext, err = sealer.SealWithAAD(nil, []byte("morde/task-operation-result-key-guard/v1"))
			if err != nil {
				return fmt.Errorf("create task operation result key guard: %w", err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_operation_result_key_guard(singleton,ciphertext) VALUES(true,$1)`, ciphertext); err != nil {
				return fmt.Errorf("persist task operation result key guard: %w", err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("read task operation result key guard: %w", err)
		}
		plaintext, err := sealer.OpenWithAAD(ciphertext, []byte("morde/task-operation-result-key-guard/v1"))
		if err != nil || len(plaintext) != 0 {
			return domain.NewError(domain.CodeInvalidState, "task operation result key does not match database guard")
		}
		return nil
	})
}

func operationResultAAD(id operationResultIdentity, digest []byte) ([]byte, error) {
	return operationResultAADForFormat(id, digest, operationResultFormatSealedV1)
}

func operationResultAADForFormat(id operationResultIdentity, digest []byte, format string) ([]byte, error) {
	if format != operationResultFormatSealedV1 && format != operationResultFormatExpiredV1 {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result format is invalid")
	}
	if (id.Kind != operationResultKindHost && id.Kind != operationResultKindMCP) || id.OwnerID == "" ||
		id.TaskID == "" || id.OperationID == "" || id.OperationKey == "" || len(id.RequestHash) != sha256.Size ||
		len(digest) != sha256.Size {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result identity is invalid")
	}
	value := struct {
		Version      string `json:"version"`
		Kind         string `json:"kind"`
		OwnerID      string `json:"owner_id"`
		TaskID       string `json:"task_id"`
		OperationID  string `json:"operation_id"`
		OperationKey string `json:"operation_key"`
		RequestHash  string `json:"request_sha256"`
		ResultHash   string `json:"result_sha256"`
	}{
		Version: format, Kind: id.Kind, OwnerID: id.OwnerID, TaskID: id.TaskID,
		OperationID: id.OperationID, OperationKey: id.OperationKey,
		RequestHash: hex.EncodeToString(id.RequestHash), ResultHash: hex.EncodeToString(digest),
	}
	return json.Marshal(value)
}

func (s *Store) encodeOperationResult(id operationResultIdentity, plaintext string) (operationResultEnvelope, error) {
	if s == nil || s.operationResultSealer.Load() == nil {
		return operationResultEnvelope{}, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if !utf8.ValidString(plaintext) || strings.ContainsRune(plaintext, '\x00') {
		return operationResultEnvelope{}, domain.InvalidArgument("result", "task operation result is not valid text")
	}
	digest := sha256.Sum256([]byte(plaintext))
	aad, err := operationResultAAD(id, digest[:])
	if err != nil {
		return operationResultEnvelope{}, err
	}
	ciphertext, err := s.operationResultSealer.Load().SealWithAAD([]byte(plaintext), aad)
	if err != nil {
		return operationResultEnvelope{}, fmt.Errorf("seal task operation result: %w", err)
	}
	return operationResultEnvelope{Format: operationResultFormatSealedV1, Ciphertext: ciphertext,
		SHA256: append([]byte(nil), digest[:]...)}, nil
}

func operationResultAuthenticationError(message string) error {
	err := domain.NewError(domain.CodeInvalidState, message)
	err.Details["reason"] = "operation_result_authentication_failed"
	return err
}

func (s *Store) decodeOperationResult(id operationResultIdentity, envelope operationResultEnvelope) (string, error) {
	if s == nil || s.operationResultSealer.Load() == nil {
		return "", domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	switch envelope.Format {
	case operationResultFormatLegacy:
		if envelope.Ciphertext != nil || envelope.SHA256 != nil {
			return "", domain.NewError(domain.CodeInvalidState, "legacy task operation result envelope is invalid")
		}
		return envelope.Legacy, nil
	case operationResultFormatSealedV1:
		if envelope.Legacy != "" || len(envelope.Ciphertext) < 28 || len(envelope.SHA256) != sha256.Size {
			return "", domain.NewError(domain.CodeInvalidState, "encrypted task operation result envelope is invalid")
		}
		aad, err := operationResultAAD(id, envelope.SHA256)
		if err != nil {
			return "", err
		}
		plaintext, err := s.operationResultSealer.Load().OpenWithAAD(envelope.Ciphertext, aad)
		if err != nil {
			return "", operationResultAuthenticationError("task operation result authentication failed")
		}
		digest := sha256.Sum256(plaintext)
		if subtle.ConstantTimeCompare(digest[:], envelope.SHA256) != 1 {
			return "", operationResultAuthenticationError("task operation result digest is invalid")
		}
		return string(plaintext), nil
	case operationResultFormatExpiredV1:
		if _, err := s.operationResultReceiptSHA256(id, envelope); err != nil {
			return "", err
		}
		err := domain.NewError(domain.CodeInvalidState, "task operation result has expired")
		err.Details["reason"] = "operation_result_expired"
		return "", err
	default:
		return "", domain.NewError(domain.CodeInvalidState, "task operation result format is invalid")
	}
}

// operationResultReceiptSHA256 returns a digest only after authenticating its
// envelope. The empty expired proof authenticates the retained identity and
// original digest without retaining the result body.
func (s *Store) operationResultReceiptSHA256(id operationResultIdentity, envelope operationResultEnvelope) ([]byte, error) {
	if s == nil || s.operationResultSealer.Load() == nil {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if envelope.Format == operationResultFormatExpiredV1 {
		if envelope.Legacy != "" || len(envelope.Ciphertext) != 28 || len(envelope.SHA256) != sha256.Size {
			return nil, domain.NewError(domain.CodeInvalidState, "expired task operation result proof is invalid")
		}
		aad, err := operationResultAADForFormat(id, envelope.SHA256, operationResultFormatExpiredV1)
		if err != nil {
			return nil, err
		}
		proof, err := s.operationResultSealer.Load().OpenWithAAD(envelope.Ciphertext, aad)
		if err != nil || len(proof) != 0 {
			return nil, domain.NewError(domain.CodeInvalidState, "expired task operation result authentication failed")
		}
		return append([]byte(nil), envelope.SHA256...), nil
	}
	if envelope.Format == operationResultFormatLegacy {
		err := domain.NewError(domain.CodeInvalidState, "task operation result digest is not authenticated")
		err.Details["reason"] = "operation_result_unverified"
		return nil, err
	}
	if envelope.Format != operationResultFormatSealedV1 {
		return nil, domain.NewError(domain.CodeInvalidState, "task operation result format is invalid")
	}
	plaintext, err := s.decodeOperationResult(id, envelope)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(plaintext))
	return append([]byte(nil), digest[:]...), nil
}

func (s *Store) expireOperationResult(id operationResultIdentity, envelope operationResultEnvelope) (operationResultEnvelope, error) {
	if envelope.Format != operationResultFormatSealedV1 {
		return operationResultEnvelope{}, domain.NewError(domain.CodeInvalidState, "task operation result is not eligible for expiry")
	}
	digest, err := s.operationResultReceiptSHA256(id, envelope)
	if err != nil {
		return operationResultEnvelope{}, err
	}
	aad, err := operationResultAADForFormat(id, digest, operationResultFormatExpiredV1)
	if err != nil {
		return operationResultEnvelope{}, err
	}
	proof, err := s.operationResultSealer.Load().SealWithAAD(nil, aad)
	if err != nil {
		return operationResultEnvelope{}, fmt.Errorf("seal expired task operation result proof: %w", err)
	}
	return operationResultEnvelope{Format: operationResultFormatExpiredV1, Ciphertext: proof, SHA256: digest}, nil
}

// BackfillLegacyMCPOperationResults seals one bounded batch without changing operation state or timestamps.
func (s *Store) BackfillLegacyMCPOperationResults(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > operationResultBackfillLimit {
		return 0, domain.InvalidArgument("limit", "MCP operation result backfill limit is invalid")
	}
	if s.operationResultSealer.Load() == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	type legacyResult struct {
		identity operationResultIdentity
		result   string
	}
	var count int32
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id,owner_id,task_id,operation_key,request_hash,result
FROM task_mcp_connector_operations WHERE result_format='legacy' ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("select legacy MCP operation results: %w", err)
		}
		values := make([]legacyResult, 0, limit)
		for rows.Next() {
			var value legacyResult
			value.identity.Kind = operationResultKindMCP
			if err := rows.Scan(&value.identity.OperationID, &value.identity.OwnerID, &value.identity.TaskID,
				&value.identity.OperationKey, &value.identity.RequestHash, &value.result); err != nil {
				rows.Close()
				return fmt.Errorf("read legacy MCP operation result: %w", err)
			}
			values = append(values, value)
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return fmt.Errorf("iterate legacy MCP operation results: %w", rowsErr)
		}
		for _, value := range values {
			envelope, err := s.encodeOperationResult(value.identity, value.result)
			if err != nil {
				return err
			}
			command, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1 AND result_format='legacy'`,
				value.identity.OperationID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
			if err != nil {
				return fmt.Errorf("seal legacy MCP operation result: %w", err)
			}
			if command.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "legacy MCP operation changed during backfill")
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// BackfillLegacyHostOperationResults seals one bounded batch without changing
// operation state or timestamps. Owner identity comes from the owning Task.
func (s *Store) BackfillLegacyHostOperationResults(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > operationResultBackfillLimit {
		return 0, domain.InvalidArgument("limit", "Host operation result backfill limit is invalid")
	}
	if s.operationResultSealer.Load() == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	type legacyResult struct {
		identity operationResultIdentity
		result   string
	}
	var count int32
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT o.id,t.owner_id,o.task_id,o.operation_key,o.request_hash,o.result
FROM task_operations o JOIN tasks t ON t.id=o.task_id
WHERE o.result_format='legacy' ORDER BY o.id LIMIT $1 FOR UPDATE OF o SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("select legacy Host operation results: %w", err)
		}
		values := make([]legacyResult, 0, limit)
		for rows.Next() {
			var value legacyResult
			value.identity.Kind = operationResultKindHost
			if err := rows.Scan(&value.identity.OperationID, &value.identity.OwnerID, &value.identity.TaskID,
				&value.identity.OperationKey, &value.identity.RequestHash, &value.result); err != nil {
				rows.Close()
				return fmt.Errorf("read legacy Host operation result: %w", err)
			}
			values = append(values, value)
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return fmt.Errorf("iterate legacy Host operation results: %w", rowsErr)
		}
		for _, value := range values {
			envelope, err := s.encodeOperationResult(value.identity, value.result)
			if err != nil {
				return err
			}
			command, err := tx.Exec(ctx, `UPDATE task_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1 AND result_format='legacy'`,
				value.identity.OperationID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
			if err != nil {
				return fmt.Errorf("seal legacy Host operation result: %w", err)
			}
			if command.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "legacy Host operation changed during backfill")
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// Tasks with durable references whose release cannot be proven are pinned.
// In particular, checkpoint ciphertext is opaque and has no per-operation
// reference index. A future release protocol must prove those pins are gone.
const expiredOperationResultPredicate = `
t.status IN ('completed','failed','cancelled') AND t.finished_at IS NOT NULL
AND t.current_revision=t.desired_revision
AND t.finished_at < clock_timestamp()-interval '90 days'
AND t.updated_at < clock_timestamp()-interval '90 days'
AND o.result_format='sealed_v1' AND NOT o.result_cleanup_deferred AND o.status IN ('succeeded','failed')
AND o.updated_at < clock_timestamp()-interval '90 days'
AND NOT EXISTS (SELECT 1 FROM audit_logs x WHERE x.target=t.id AND x.at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.created_at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.event_type='task.result' AND x.payload ? 'validation_evidence')
AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_batch_items x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_validation_reviews x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_candidate_observations x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_plan_step_execution_bindings x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_github_issue_baselines x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_dependencies x WHERE x.task_id=t.id OR x.dependency_task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_followup_links x WHERE x.previous_task_id=t.id OR x.followup_task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM conversation_result_sources x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_media_staged_objects x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_step_output_captures x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_step_output_capture_statuses x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_model_recovery_schedules x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_step_retry_intents x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_agent_request_reconciliations x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_pending_requests x WHERE x.task_id=t.id AND x.status='pending')
AND NOT EXISTS (SELECT 1 FROM task_steps x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.retryable OR x.detail_state='available'))
AND NOT EXISTS (SELECT 1 FROM task_agent_instances x WHERE x.task_id=t.id
  AND (x.state='active' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_hub_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_call_receipts x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_lifecycles x WHERE x.task_id=t.id
  AND (x.status<>'terminated' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_workspace_publish_receipts x WHERE x.task_id=t.id
  AND (x.state='pending' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM model_call_ledger x WHERE x.task_id=t.id
  AND (x.state IN ('prepared','dispatched','unknown') OR COALESCE(x.settled_at,x.created_at) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_terminal_delivery_outbox x WHERE x.task_id=t.id
  AND (x.state IN ('pending','claimed','reply_ready','unknown') OR x.updated_at >= clock_timestamp()-interval '90 days'))`

type operationResultCleanupCandidate struct{ kind, taskID, operationID string }

// ExpireOperationResults preserves operation identity, idempotency key and a
// separately authenticated original digest. It never treats unreadable data
// or an unproven reference as permission to erase the body.
func (s *Store) ExpireOperationResults(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > operationResultBackfillLimit {
		return 0, domain.InvalidArgument("limit", "task operation result cleanup limit is invalid")
	}
	if s.operationResultSealer.Load() == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "task operation result sealer is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	query := `SELECT kind,task_id,id FROM (
SELECT 'host' AS kind,t.id AS task_id,o.id,o.updated_at FROM tasks t JOIN task_operations o ON o.task_id=t.id
WHERE ` + expiredOperationResultPredicate + `
UNION ALL
SELECT 'mcp' AS kind,t.id AS task_id,o.id,o.updated_at FROM tasks t JOIN task_mcp_connector_operations o ON o.task_id=t.id
WHERE ` + expiredOperationResultPredicate + `
) candidates ORDER BY updated_at,task_id,id,kind LIMIT $1`
	rows, err := s.pool.Query(ctx, query, limit)
	if err != nil {
		return 0, fmt.Errorf("find expired task operation results: %w", err)
	}
	var candidates []operationResultCleanupCandidate
	for rows.Next() {
		var value operationResultCleanupCandidate
		if err := rows.Scan(&value.kind, &value.taskID, &value.operationID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read expired task operation identity: %w", err)
		}
		candidates = append(candidates, value)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return 0, fmt.Errorf("iterate expired task operation results: %w", rowsErr)
	}
	var count, deferredCount int32
	for _, candidate := range candidates {
		var expired, deferred bool
		err := s.WithTx(ctx, func(tx pgx.Tx) error {
			var taskID string
			err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE SKIP LOCKED`, candidate.taskID).Scan(&taskID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock task for operation result cleanup: %w", err)
			}
			table := "task_operations"
			if candidate.kind == operationResultKindMCP {
				table = "task_mcp_connector_operations"
			}
			var identity operationResultIdentity
			var envelope operationResultEnvelope
			identity.Kind = candidate.kind
			err = tx.QueryRow(ctx, `SELECT t.owner_id,t.id,o.id,o.operation_key,o.request_hash,
o.result,o.result_format,o.result_ciphertext,o.result_sha256 FROM tasks t JOIN `+table+` o ON o.task_id=t.id
WHERE t.id=$1 AND o.id=$2 AND `+expiredOperationResultPredicate+` FOR UPDATE OF o SKIP LOCKED`,
				candidate.taskID, candidate.operationID).Scan(&identity.OwnerID, &identity.TaskID, &identity.OperationID,
				&identity.OperationKey, &identity.RequestHash, &envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock expired task operation result: %w", err)
			}
			proof, err := s.expireOperationResult(identity, envelope)
			if err != nil {
				var authenticationError *domain.Error
				if !errors.As(err, &authenticationError) || authenticationError.Code != domain.CodeInvalidState ||
					authenticationError.Details["reason"] != "operation_result_authentication_failed" {
					return err
				}
				// Preserve the unreadable evidence, but prevent it from occupying
				// every future batch. Recovery must repair the evidence and clear
				// this marker in the same administrative transaction.
				marked, markErr := tx.Exec(ctx, `UPDATE `+table+` SET result_cleanup_deferred=true
WHERE id=$1 AND result_format='sealed_v1' AND NOT result_cleanup_deferred`, identity.OperationID)
				if markErr != nil {
					return fmt.Errorf("defer unreadable task operation result cleanup: %w", markErr)
				}
				if marked.RowsAffected() != 1 {
					return domain.NewError(domain.CodeConflict, "task operation result changed before cleanup deferral")
				}
				deferred = true
				return nil
			}
			updated, err := tx.Exec(ctx, `UPDATE `+table+` SET result_format=$2,result_ciphertext=$3,result_sha256=$4
WHERE id=$1 AND result_format='sealed_v1'`, identity.OperationID, proof.Format, proof.Ciphertext, proof.SHA256)
			if err != nil {
				return fmt.Errorf("expire task operation result: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "task operation result changed during cleanup")
			}
			expired = true
			return nil
		})
		if err != nil {
			return count, err
		}
		if expired {
			count++
		}
		if deferred {
			deferredCount++
		}
	}
	if deferredCount > 0 {
		err := domain.NewError(domain.CodeInvalidState, "unreadable task operation results were deferred during cleanup")
		err.Details["reason"] = "operation_result_cleanup_deferred"
		err.Details["records"] = deferredCount
		return count, err
	}
	return count, nil
}
