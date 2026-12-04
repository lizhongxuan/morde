-- +goose Up
ALTER TABLE task_operations
  ADD COLUMN result_format text NOT NULL DEFAULT 'legacy',
  ADD COLUMN result_ciphertext bytea,
  ADD COLUMN result_sha256 bytea,
  ADD COLUMN result_cleanup_deferred boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT task_operations_result_envelope_check CHECK (
    (result_format = 'legacy' AND result_ciphertext IS NULL AND result_sha256 IS NULL)
    OR (result_format = 'sealed_v1' AND result = '' AND result_ciphertext IS NOT NULL
        AND result_sha256 IS NOT NULL AND octet_length(result_ciphertext) >= 28
        AND octet_length(result_sha256) = 32)
    OR (result_format = 'expired_v1' AND result = '' AND result_ciphertext IS NOT NULL
        AND result_sha256 IS NOT NULL AND octet_length(result_ciphertext) = 28
        AND octet_length(result_sha256) = 32)
  );

ALTER TABLE task_mcp_connector_operations
  ADD COLUMN result_format text NOT NULL DEFAULT 'legacy',
  ADD COLUMN result_ciphertext bytea,
  ADD COLUMN result_sha256 bytea,
  ADD COLUMN result_cleanup_deferred boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT task_mcp_connector_operations_result_envelope_check CHECK (
    (result_format = 'legacy' AND result_ciphertext IS NULL AND result_sha256 IS NULL)
    OR (result_format = 'sealed_v1' AND result = '' AND result_ciphertext IS NOT NULL
        AND result_sha256 IS NOT NULL AND octet_length(result_ciphertext) BETWEEN 28 AND 65564
        AND octet_length(result_sha256) = 32)
    OR (result_format = 'expired_v1' AND result = '' AND result_ciphertext IS NOT NULL
        AND result_sha256 IS NOT NULL AND octet_length(result_ciphertext) = 28
        AND octet_length(result_sha256) = 32)
  );

-- A domain-separated authenticated proof pins the configured operation-result
-- key across new server instances. Old binaries must still be stopped before
-- this migration: they do not participate in this guard.
CREATE TABLE task_operation_result_key_guard (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) = 28)
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_operations WHERE result_format IN ('sealed_v1', 'expired_v1'))
     OR EXISTS (SELECT 1 FROM task_mcp_connector_operations WHERE result_format IN ('sealed_v1', 'expired_v1')) THEN
    RAISE EXCEPTION 'cannot roll back while encrypted task operation results exist';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE task_operation_result_key_guard;
ALTER TABLE task_mcp_connector_operations
  DROP CONSTRAINT task_mcp_connector_operations_result_envelope_check,
  DROP COLUMN result_cleanup_deferred,
  DROP COLUMN result_sha256,
  DROP COLUMN result_ciphertext,
  DROP COLUMN result_format;
ALTER TABLE task_operations
  DROP CONSTRAINT task_operations_result_envelope_check,
  DROP COLUMN result_cleanup_deferred,
  DROP COLUMN result_sha256,
  DROP COLUMN result_ciphertext,
  DROP COLUMN result_format;
