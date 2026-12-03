-- +goose Up
-- Keep the Runtime snapshot proof only after the review transaction has
-- authenticated a fix-task replay against its result event, Workspace publish
-- receipt and current Host. Late-delivery reads must recheck those facts;
-- old reviewed rows have NULL and do not acquire an inferred passing proof.
ALTER TABLE task_validation_reviews
  ADD COLUMN final_workspace_snapshot_proof jsonb,
  ADD CONSTRAINT task_validation_final_snapshot_proof_shape CHECK (
    final_workspace_snapshot_proof IS NULL OR
    (state = 'reviewed' AND jsonb_typeof(final_workspace_snapshot_proof) = 'object'
      AND octet_length(final_workspace_snapshot_proof::text) <= 8192)
  );

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_validation_reviews WHERE final_workspace_snapshot_proof IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot remove reviewed Task final Workspace snapshot proofs';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE task_validation_reviews
  DROP CONSTRAINT task_validation_final_snapshot_proof_shape,
  DROP COLUMN final_workspace_snapshot_proof;
