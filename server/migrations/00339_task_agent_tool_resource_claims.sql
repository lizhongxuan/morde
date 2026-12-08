-- Durable, Task-scoped exclusive claims for DSH tool calls. Claims stay active
-- while a side effect is dispatched or has an unknown outcome; queued calls
-- retain their canonical scope and FIFO order across Worker restarts.
-- +goose Up
CREATE TABLE task_agent_tool_resource_claims (
  task_id             text NOT NULL,
  owner_id            text NOT NULL,
  operation_key       text NOT NULL CHECK (length(operation_key) BETWEEN 1 AND 512),
  request_digest      bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  task_revision       bigint NOT NULL CHECK (task_revision >= 0),
  agent_session_id    text NOT NULL CHECK (length(agent_session_id) BETWEEN 1 AND 128),
  agent_instance_id   text NOT NULL CHECK (length(agent_instance_id) BETWEEN 1 AND 128),
  agent_generation    bigint NOT NULL CHECK (agent_generation > 0),
  lease_version       bigint NOT NULL CHECK (lease_version > 0),
  state               text NOT NULL CHECK (state IN ('active', 'waiting')),
  claims              jsonb NOT NULL CHECK (jsonb_typeof(claims) = 'array'),
  wait_order          bigint GENERATED ALWAYS AS IDENTITY NOT NULL UNIQUE,
  created_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, operation_key),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, operation_key)
    REFERENCES task_agent_tool_call_usage(task_id, operation_key) ON DELETE CASCADE
);

CREATE INDEX task_agent_tool_resource_claims_task_queue
  ON task_agent_tool_resource_claims(task_id, owner_id, state, wait_order);

-- Before resource scopes existed, all live tool calls may have written to an
-- arbitrary target. Conservatively pin them to the whole Task; reconciliation
-- may narrow the requested scope, but it must never rewrite this broad claim.
INSERT INTO task_agent_tool_resource_claims
(task_id,owner_id,operation_key,request_digest,task_revision,agent_session_id,
 agent_instance_id,agent_generation,lease_version,state,claims)
SELECT u.task_id,u.owner_id,u.operation_key,u.request_digest,u.task_revision,u.agent_session_id,
       COALESCE(NULLIF(a.agent_instance_id,''),NULLIF(t.agent_instance_id,''),'legacy_tool_claim'),
       GREATEST(COALESCE(a.agent_generation,t.agent_generation,1),1),GREATEST(COALESCE(t.lease_version,1),1),'active',
       jsonb_build_array(jsonb_build_object('Kind','task','ResourceID',u.task_id,'SubresourceSHA256',''))
FROM task_agent_tool_call_usage u
JOIN tasks t ON t.id=u.task_id AND t.owner_id=u.owner_id
LEFT JOIN task_agent_tool_call_admissions a ON a.task_id=u.task_id AND a.owner_id=u.owner_id AND a.operation_key=u.operation_key
WHERE u.state IN ('reserved','dispatched','unknown');

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_agent_tool_resource_claims) THEN
    RAISE EXCEPTION 'cannot roll back while Task Agent tool resource claims or waiters exist';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX task_agent_tool_resource_claims_task_queue;
DROP TABLE task_agent_tool_resource_claims;
