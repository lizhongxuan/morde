package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
)

// The caller holds SHARE locks on every queried table for the entire first-key transaction.
func (s *Store) verifyHistoricalClientKey(ctx context.Context, tx pgx.Tx) (int, error) {
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return 0, operationResultKeyUnverified()
	}
	anchors, err := verifyHistoricalOutputCaptureKeys(ctx, tx, sealer)
	if err != nil {
		return 0, err
	}
	iosAnchors, err := verifyHistoricalIOSPushKeys(ctx, tx, sealer)
	if err != nil {
		return 0, err
	}
	summaryAnchors, err := verifyHistoricalConversationSummaryKeys(ctx, tx, sealer)
	if err != nil {
		return 0, err
	}
	return anchors + iosAnchors + summaryAnchors, nil
}

func verifyHistoricalIOSPushKeys(ctx context.Context, tx pgx.Tx, sealer *app.Sealer) (int, error) {
	rows, err := tx.Query(ctx, `SELECT owner_id,installation_id,environment,token_sha256,token_ciphertext FROM ios_push_devices ORDER BY installation_id`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical iOS push encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var device app.IOSPushDevice
		if err := rows.Scan(&device.OwnerID, &device.InstallationID, &device.Environment, &device.TokenHash, &device.TokenCiphertext); err != nil {
			return 0, fmt.Errorf("read historical iOS push encryption: %w", err)
		}
		if err := app.VerifyIOSPushDeviceKey(sealer, device); err != nil {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical iOS push encryption: %w", err)
	}
	return count, nil
}

type historicalSummarySource struct {
	Order      int    `json:"order"`
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	ObjectType string `json:"object_type"`
	Version    int64  `json:"version"`
	Sequence   int64  `json:"sequence"`
	Digest     string `json:"digest"`
}

func verifyHistoricalConversationSummaryKeys(ctx context.Context, tx pgx.Tx, sealer *app.Sealer) (int, error) {
	rows, err := tx.Query(ctx, `SELECT v.service_instance_id::text,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,
v.authorization_version,v.scope_version,v.version,v.previous_version,v.operation_id,v.summary_digest,v.source_digest,v.ciphertext,
COALESCE(jsonb_agg(jsonb_build_object('order',s.source_order,'kind',s.source_kind,'id',s.source_id,
 'object_type',s.source_object_type,'version',s.source_version,'sequence',s.source_sequence,'digest',encode(s.source_digest,'hex'))
 ORDER BY s.source_order) FILTER (WHERE s.source_order IS NOT NULL),'[]'::jsonb)
FROM conversation_summary_versions v LEFT JOIN LATERAL (
 SELECT source_order,source_kind,source_id,source_object_type,source_version,source_sequence,source_digest
 FROM conversation_summary_sources s WHERE s.service_instance_id=v.service_instance_id AND s.owner_id=v.owner_id AND s.actor_id=v.actor_id
 AND s.conversation_id=v.conversation_id AND s.scope_kind=v.scope_kind AND s.scope_id=v.scope_id AND s.summary_version=v.version
 ORDER BY s.source_order LIMIT $1
) s ON true
GROUP BY v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,v.version
ORDER BY v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,v.version`, app.MaxConversationSummarySources+1)
	if err != nil {
		return 0, fmt.Errorf("inspect historical conversation summary encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var value app.StoredConversationSummary
		var sourcesJSON []byte
		i := &value.Identity
		if err := rows.Scan(&i.ServiceInstanceID, &i.OwnerID, &i.ActorID, &i.ConversationID, &i.ScopeKind, &i.ScopeID,
			&i.AuthorizationVersion, &i.ScopeVersion, &value.Version, &value.Previous, &value.OperationID,
			&value.SummarySHA256, &value.SourcesSHA256, &value.Ciphertext, &sourcesJSON); err != nil {
			return 0, fmt.Errorf("read historical conversation summary encryption: %w", err)
		}
		var sources []historicalSummarySource
		if err := json.Unmarshal(sourcesJSON, &sources); err != nil || len(sources) == 0 || len(sources) > app.MaxConversationSummarySources {
			return 0, operationResultKeyUnverified()
		}
		for index, source := range sources {
			digest, err := hex.DecodeString(source.Digest)
			if err != nil || source.Order != index+1 {
				return 0, operationResultKeyUnverified()
			}
			value.Sources = append(value.Sources, app.ConversationSummarySource{Kind: source.Kind, ID: source.ID,
				ObjectType: source.ObjectType, Version: source.Version, Sequence: source.Sequence, SHA256: digest})
		}
		if err := app.VerifyConversationSummaryKey(sealer, value); err != nil {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical conversation summary encryption: %w", err)
	}
	return count, nil
}

type historicalCapture struct {
	value        app.TaskStepOutputCaptureRecord
	pageCount    int
	storedBytes  int
	storageBytes int
	actualPages  int
	actualBytes  int
}

func verifyHistoricalOutputCaptureKeys(ctx context.Context, tx pgx.Tx, sealer *app.Sealer) (int, error) {
	var orphan bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_step_output_capture_pages p LEFT JOIN task_step_output_captures c
 ON c.task_id=p.task_id AND c.step_id=p.step_id WHERE c.task_id IS NULL)`).Scan(&orphan); err != nil {
		return 0, fmt.Errorf("inspect historical supplemental output association: %w", err)
	}
	if orphan {
		return 0, operationResultKeyUnverified()
	}
	rows, err := tx.Query(ctx, `SELECT c.owner_id,c.task_id,c.authorization_version,c.task_revision,c.workspace_id,
c.workspace_authorization_version,c.workspace_binding_version,c.workspace_view_id,c.workspace_checkpoint_revision,
c.step_id,c.call_id,c.operation_id,c.stdout_source_bytes,c.stdout_total_bytes,c.stdout_sha256,
c.stderr_source_bytes,c.stderr_total_bytes,c.stderr_sha256,c.page_count,c.stored_bytes,c.storage_bytes,
p.stream,p.page_index,p.page_offset,p.plaintext_bytes,p.page_sha256,p.payload_ciphertext
FROM task_step_output_captures c LEFT JOIN task_step_output_capture_pages p ON p.task_id=c.task_id AND p.step_id=c.step_id
ORDER BY c.task_id,c.step_id,p.stream,p.page_index`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical supplemental output encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	var current *historicalCapture
	finish := func() error {
		if current == nil {
			return nil
		}
		if current.actualPages != current.pageCount || current.actualBytes != current.storageBytes ||
			current.storedBytes != current.value.Stdout.TotalBytes+current.value.Stderr.TotalBytes ||
			app.VerifyTaskStepOutputCaptureKey(sealer, current.value) != nil {
			return operationResultKeyUnverified()
		}
		count += current.actualPages
		return nil
	}
	for rows.Next() {
		var capture historicalCapture
		value := &capture.value
		i := &value.Identity
		var stream *string
		var index, offset, size *int
		var pageDigest, ciphertext []byte
		if err := rows.Scan(&i.OwnerID, &i.TaskID, &i.AuthorizationVersion, &i.TaskRevision, &i.WorkspaceID,
			&i.WorkspaceAuthorizationVersion, &i.WorkspaceBindingVersion, &i.WorkspaceViewID, &i.WorkspaceCheckpointRevision,
			&i.StepID, &i.CallID, &i.OperationID, &value.Stdout.SourceBytes, &value.Stdout.TotalBytes, &value.Stdout.SHA256,
			&value.Stderr.SourceBytes, &value.Stderr.TotalBytes, &value.Stderr.SHA256, &capture.pageCount, &capture.storedBytes,
			&capture.storageBytes, &stream, &index, &offset, &size, &pageDigest, &ciphertext); err != nil {
			return 0, fmt.Errorf("read historical supplemental output encryption: %w", err)
		}
		if current == nil || current.value.Identity.TaskID != i.TaskID || current.value.Identity.StepID != i.StepID {
			if err := finish(); err != nil {
				return 0, err
			}
			value.Stdout.Stream, value.Stderr.Stream = "stdout", "stderr"
			current = &capture
		}
		if stream == nil {
			if index != nil || offset != nil || size != nil || pageDigest != nil || ciphertext != nil {
				return 0, operationResultKeyUnverified()
			}
			continue
		}
		if index == nil || offset == nil || size == nil {
			return 0, operationResultKeyUnverified()
		}
		var target *app.TaskStepOutputCaptureStreamRecord
		switch *stream {
		case "stdout":
			target = &current.value.Stdout
		case "stderr":
			target = &current.value.Stderr
		default:
			return 0, operationResultKeyUnverified()
		}
		target.Pages = append(target.Pages, app.TaskStepOutputCapturePageRecord{Identity: current.value.Identity, Stream: *stream,
			SourceBytes: target.SourceBytes, TotalBytes: target.TotalBytes, StreamSHA256: target.SHA256,
			PageIndex: *index, Offset: *offset, PlaintextBytes: *size, PageSHA256: pageDigest, Ciphertext: ciphertext})
		current.actualPages++
		current.actualBytes += len(ciphertext)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical supplemental output encryption: %w", err)
	}
	if err := finish(); err != nil {
		return 0, err
	}
	return count, nil
}
