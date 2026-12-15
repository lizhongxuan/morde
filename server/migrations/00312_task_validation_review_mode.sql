-- Record whether an independent review used the execution model in a separate
-- read-only session or a different catalog-verified model family. Existing
-- completed rows were written under the cross-family constraint and retain
-- that meaning; their execution session was not persisted and is not inferred.
-- +goose Up
ALTER TABLE task_validation_reviews
  ADD COLUMN review_mode text NOT NULL DEFAULT 'cross_family',
  ADD COLUMN execution_session_id text,
  DROP CONSTRAINT task_validation_reviews_independent_models,
  ADD CONSTRAINT task_validation_reviews_review_mode_valid CHECK (
    review_mode IN ('same_model', 'cross_family')
  ),
  ADD CONSTRAINT task_validation_reviews_execution_session_shape CHECK (
    execution_session_id IS NULL OR
      (state = 'reviewed'
        AND execution_session_id ~ '^[A-Za-z0-9_-]{1,128}$'
        AND execution_session_id <> reviewer_session_id)
  ),
  ADD CONSTRAINT task_validation_reviews_review_mode_models CHECK (
    state <> 'reviewed' OR
      (review_mode = 'cross_family'
        AND execution_model_family <> reviewer_model_family
        AND execution_catalog_version = reviewer_catalog_version)
      OR
      (review_mode = 'same_model'
        AND execution_endpoint = reviewer_endpoint
        AND execution_configured_model = reviewer_configured_model
        AND execution_reported_model = reviewer_reported_model
        AND execution_model_family = reviewer_model_family
        AND execution_catalog_version = reviewer_catalog_version
        AND execution_session_id IS NOT NULL
        AND execution_session_id <> reviewer_session_id)
  );

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM task_validation_reviews
    WHERE review_mode = 'same_model' OR execution_session_id IS NOT NULL
  ) THEN
    RAISE EXCEPTION 'cannot remove Task validation review mode or execution session evidence';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE task_validation_reviews
  DROP CONSTRAINT task_validation_reviews_review_mode_models,
  DROP CONSTRAINT task_validation_reviews_execution_session_shape,
  DROP CONSTRAINT task_validation_reviews_review_mode_valid,
  DROP COLUMN execution_session_id,
  DROP COLUMN review_mode,
  ADD CONSTRAINT task_validation_reviews_independent_models CHECK (
    state <> 'reviewed' OR
      (execution_model_family <> reviewer_model_family
       AND execution_catalog_version = reviewer_catalog_version)
  );
