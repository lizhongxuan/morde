# Muse replication gap-fix notes

Re-created 2026-11-30 for the Morde Harness first-two-deliveries program.
The earlier history of this file lives in git (it was deleted in 936389c2);
entries below start from the re-creation. Each entry says what changed,
which design section it traces to, and what Codex must not overwrite.

## 2026-11-30 · S01 remainder: per-revision Harness binding (task_harness_bindings)

What changed: one binding per `(task_id, task_revision)` (`task_harness_bindings`,
`task_harness_binding_requirements`, `task_harness_binding_resources`,
migration 00304), seeded in the same transaction that creates the Task
(`createConversationRouteTask`) and re-seeded when a revision takes execution
(`ApplyNextConversationTaskRevision`). `Store.ResolveHarnessBinding`
re-attests coverage on every call against the latest plan of the revision:
each requirement needs a verifiable source (user message digest or pinned
project-file digest) and a mapped acceptance check, otherwise it is recorded
as uncovered and blocks the revision. A user revision supersedes the old
binding in the same transaction that accepts it
(`beginConversationTaskRevision`); a superseded binding reports its evidence
as superseded, never current, and the new revision starts pending with no
requirements carried over. Bound resources are re-checked against the live
facts on resolve (project Workspace version, personal Workspace digest,
attachment slot); drift is a blocking conflict and the stored version is
never silently updated. Validation verdict facts are re-derived from the
claim revision's steps only (`loadTaskValidationExecutionFacts`): approval
actions, approval ledger entries and repeated-error corrections from
superseded revisions no longer count, mirroring how the test gate already
discards other-revision steps.

Traces to: `docs/design/Morde-Harness-能力设计与开工评审.md` §4 (binding
contract `task_harness_bindings(task_id, task_revision, ...)`, sources with
`target_id/kind/locator_ref/resolved_version/access_mode/evidence_mode`,
"首条解析后的绑定不可静默改写", §4.2 "旧审批、旧唤醒和旧绿色核验没有新派发权")
and TODO §1 (`ResolveHarnessBinding` returning the binding, unresolved goals
or a blocking reason).

What Codex must not overwrite: the `(task_id, task_revision)` primary keys
and the `pending → bound/blocked/superseded` state machine; the supersede
on revision acceptance (not only on apply); the rule that an uncovered
requirement or a drifted resource blocks instead of being adopted; the
revision filter in `loadTaskValidationExecutionFacts` (do not feed it
unfiltered steps again); the `task_harness_binding_*` tables and the
`ResolveHarnessBinding` resolver contract in `internal/app/task_harness_binding.go`.

## 2026-11-30 · S02: EvaluateNextAction, authorized capability projection, binding in dispatch

What changed: `EvaluateNextAction` (`server/internal/app/harness_next_action.go`)
decides the next step after the legality filter — continue / switch /
reconcile / wait_external / ask / deliver — from program-built requirements,
failure receipts and the processed-input watermark, never from a pre-filled
model action. A repeated input with the same watermark reuses its original
decision (no re-decision, no extra attempt). A failure receipt switches route
only when the target snapshot is authorized AND verifiable and an authorized
alternative exists; otherwise it continues an independent item or waits. A
model-proposed end with an unmet requirement continues with the specific gap.
Read-only revisions never select a write requirement, and a continue needs a
budget reserve for verification and return reporting.
`BuildAuthorizedCatalog` / `SelectCapabilitiesForStep`
(`server/internal/app/harness_capability_catalog.go`) project each revision
to the capabilities its binding authorizes: a bound or blocked read-only
binding hides write tools (`morde_workspace_write`, `*_update`, `*_put`,
`mcp_call`, `shell_exec`, `file_write`, desktop actions, …) while keeping
read, discovery (`mcp_discover`) and clarification tools; a write binding
keeps everything; a pending/superseded binding is not projected. The catalog
carries `binding_digest`, `capability_version` (1) and a catalog digest.
`Definitions` applies that projection when the store resolves a binding
(best effort; admission at dispatch stays authoritative), and
`appendSelectedMCPDefinitionsWithinLimit` now appends the MCP group
partially — discovery first — so at 61 base definitions both MCP entries
fit, at 62 only `mcp_discover` fits (the remote 65th tool stays reachable
through discovery), and at 63 neither fits but the required
current-message/history entries are still kept. `cloudDSHTaskProfileToolDefinitionsForBinding`
applies the same projection at every revision, not just the first.
The Worker resolves the S01 binding once per attempt
(`cloudDSHResolveHarnessBinding`), projects the definitions, and carries
`harness_binding` (binding digest, capability version, policy version,
catalog digest, pending verification items) in the DSH start/resume frame.
At the `completed_candidate` boundary the Worker evaluates the next action
from the binding; a continue/switch decision with checkpoint progress
returns `errCloudDSHNextActionPending`, so the task worker reclaims and
resumes the same session instead of delivering an unverified candidate, and
the resume carries the specific gaps as a trusted prompt (a resume with no
new checkpoint progress delivers instead of looping). Node `runAgent`
validates the `harness_binding` frame shape, appends the pending items to
the generic resume follow-up, and echoes `harness_binding_digest` on
settled frames, which Go checks against the start frame. No migration, no
binding-table change, no new dependency.

Traces to: `docs/design/Morde-Harness-能力设计与开工评审.md` §5
(`BuildAuthorizedCatalog`, `SelectCapabilitiesForStep`, 64-tool cap,
discovery entry must survive the cap), §6.1 (`EvaluateNextAction`,
continue / switch / reconcile / wait_external / ask / deliver, decision
attached to requirement/candidate/processed-input watermark, repeated
input reuses the original decision), §6.2 and §7.1 (decision order,
unknown dispatch reconciles, same-gap no-progress guard, budget reserve
for verification), and TODO §1/§2 (Worker → DSH start/resume frames carry
binding digest, capability version and pending verification items).

What Codex must not overwrite: the decision order in `EvaluateNextAction`
(reuse → unknown-dispatch reconcile → authorized+verifiable switch →
independent continue / wait → ask → unmet continue → deliver); the rule
that a switch requires BOTH authorized and verifiable target snapshot;
the read-only projection (write tools hidden per revision, never shown
back by a stale checkpoint); the partial MCP append priority
(`mcp_discover` before `mcp_call`, one clarification slot always
reserved); the `errCloudDSHNextActionPending` reclaim/resume loop and its
no-progress guard (do not turn it into an immediate re-delivery, and do
not remove the settled-frame digest check); the S01 binding resolver
contract and migration 00304, which this change only reads.

Real-model acceptance still pending (staged, not run): with a legitimate
alternative available, drive a real model to propose ending and confirm
the system resumes with the specific gap; run the two-receipt fixture
(two identical failure receipts differing only in target-snapshot
authorization/verifiability) against a real model and score by actual
operations and evidence. See the S02 report for exact commands/fixtures.

## 2026-11-30 · S03: persistent Harness waits, wake on real conditions (task_harness_waits)

New narrow table `task_harness_waits` (migration 00305), keyed by
`(task_id, task_revision, wait_seq)` — wait generations, not a second
task. `RegisterTaskHarnessWait` persists the wait row only, under the running
task's lease (fence-checked); the caller must have durably saved the
checkpoint first (`CheckpointRef` on the spec). `CommitTaskProgress`
releases running → queued only when the progress carries a
`HarnessWaitRelease` whose wait row exists, is still `waiting`, and
matches the lease owner/version of this revision — a stale or
superseded generation can never park the task. Generic claim
(`ClaimNextTaskWithOwnerLimit`) skips every task with an active
(`waiting`) harness wait; due waits are claimed only by `ClaimDueHarnessWait`,
which consumes one generation atomically (CAS on `state='waiting'`,
`RowsAffected==1`) and re-verifies owner execution gate, authorization,
budget, conversation context and step-retry state before setting the
running lease, exactly like the generic claim. Event wake dedupes by
`event_id`: replaying a consumed event returns `AlreadyConsumed=true`
with no second claim; a different event after consumption, an unknown
or future generation, and an event arriving while the task is still
running all return `CodeConflict` and leave the wait untouched. A due
scan orders by earliest wakeable time
(`LEAST(next_check_at, deadline_at)`), so no client heartbeat is
needed; a wait whose task is no longer queued-under-wait is retired to
`superseded` instead of spinning. The worker tries `ClaimDueHarnessWait`
first and falls through to the generic claim when none is due; a
resumed task carries `HarnessWaitResume` (wait_seq, reason,
on_expiry, past_deadline, consumed_via) for the executor to apply the
pre-stored expiry policy. Task detail exposes the wait as
`TaskDetails.HarnessWait` / API `harness_wait` (what is waited on +
next re-check); revoked access strips it via
`taskStatusOnlyDetails`. Waiting wall-clock adds no usage by itself:
`CommitTaskProgress` still sets usage only from caller-supplied
progress, so active budget and already-incurred external costs settle
on the original ledger.

Traces to: design §7.4 (persistent waits: wait record fields, event
dedupe by `event_id`, CAS claim by `(task_id, revision, wait_seq)`,
resume past deadline applies the pre-stored expiry policy, waiting
wall-clock separate from active execution budget, no new Task to
resume) and §12 (the `RegisterTaskHarnessWait` / `ClaimDueHarnessWait` staging
table: extend the existing wait/outbox/consumption records first, add
a narrow wait table only because none of them expresses one task's
activation condition with a uniqueness constraint), and TODO §1 line 20
/ §2 (S03).

What Codex must not overwrite: the one-active-wait-per-task partial
unique index and the `(task_id, task_revision, wait_seq)` generation
key; the release predicate in `CommitTaskProgress` (lease + wait row
re-verified in the same transaction — do not release on the progress
fields alone); the generic claim's `NOT EXISTS` filter (waiting tasks
must never be claimed by the normal path, or a wait can be resumed
twice); the event-dedupe rule (same `event_id` after consumption is a
no-op, never a second claim); the `ClaimDueHarnessWait` re-verification
order (gate → authorization → budget → context, mirroring
`claimNextTask`); the binding-digest check in `RegisterTaskHarnessWait` is
read-only against S01's `task_harness_bindings` and migration 00304 —
this change never writes the binding table. Do not merge the harness
wait table into `model_budget_capacity_waits` (budget-specific, PK
`task_id`, no generations) or into pending requests (approval-specific).

Real-device / real-model acceptance still pending (staged, not run):
the executor seam that turns an S02 `wait_external` decision into a
`RegisterTaskHarnessWait` + release is NOT wired yet — `wait_external`
currently falls through to completion in the settled branch, so a real
model cannot yet trigger a persistent wait end to end; the overnight
wall-clock sample is staged in
`docs/验证记录/fixtures/harness-first-two/S03-overnight-wait-sample.md`
(procedure + checklist, needs the user's overnight run); PC/iOS
outcome display is API-contract only (`harness_wait` in task detail)
until verified on the real clients.

## 2026-11-30 · Merge: origin/release a3072834 into local S00–S03 work

Merge of `origin/release` (a3072834) into local release (HEAD a3206a5a,
WIP S03). 10 files, 14 content hunks, all resolved keeping both sides;
origin added 83 files, local 43, none deleted.

What collided and what was kept:

- Design/TODO/record docs: both sides' status lines and sections kept
  (S00 frozen/checked + S01/S02/S03/S06/A01/B01 started; record keeps
  local S01g followed by origin S02a–S02b–S02e–S04a–S04b).
- `runtime/.../engine.mjs`: both validators kept. Local exported
  `validHarnessBinding(value)` renamed to `validHarnessBindingSummary(value)`;
  origin's `validHarnessBinding(frame, binding)` keeps the name.
  `validStart` accepts either binding shape and treats an explicit
  `harness_binding: undefined` as absent. The merge initially lost a
  shared closing `}` of `harnessPendingVerificationText`; restored,
  `node --check` passes.
- `cloud_dsh_tool_broker.go`: harness projection first, then origin's
  workspace-range append and plan-verification tool append.
- `types_test.go`: all three transition test funcs kept; a duplicated
  orphan body from the merge was removed.
- `task_execution.go`: both wait projections kept (local harness wait +
  origin external wait); hunk 2 is origin-only external-wait commit
  verification.
- `cloud_dsh_session_tree.go`: local harness-resolution block kept, then
  origin's `cloudDSHRootToolDefinitions` replaces the inline root
  assembly (origin preferred: refactored equivalent). Start-frame
  bindings: local frame first, origin `harnessBinding` overwrites if
  present (origin wins on overlap).
- `task_worker.go`: both wait-claimer interfaces kept
  (`TaskHarnessWaitClaimer` with a request arg, origin's
  `TaskWaitSchedulerStore` with no-arg `ClaimDueWait`).
- `portal.yaml`: both schemas kept (`TaskHarnessWait`,
  `TaskExternalWaitOutcome`).

Migration renumbering: local `00293_task_harness_bindings.sql` →
`00296`, local `00294_task_harness_waits.sql` → `00297` (after origin's
00293 external waits, 00294 conversation revision sources, 00295
external wait call identity). References to the local numbers updated
in the gap-fix notes, the TODO doc, the execution record and the S03
overnight-wait fixture; origin's 00293/00294 references untouched. Second renumber 2026-11-30 (merge of origin 51a5d042): origin added 00296_task_followup_links.sql, so local 00296_task_harness_bindings.sql -> 00297 and 00297_task_harness_waits.sql -> 00298. Third renumber 2026-12-01 (re-merge onto origin 5b46bcbd): origin added 00297_task_deferred_user_gates.sql, 00298_task_outcome_publication_slots.sql and 00303_task_approval_step_call_identity.sql, so local 00297_task_harness_bindings.sql -> 00304 and 00298_task_harness_waits.sql -> 00305.
No Go/SQL/YAML code hardcodes migration numbers.

Duplicate symbols: `Store.RegisterTaskWait` / `Store.ClaimDueWait`
existed on both sides with different signatures and tables. Origin's
names untouched; local renamed to `RegisterTaskHarnessWait` /
`ClaimDueHarnessWait` (store, app interface, worker claimer + caller,
tests, docs). Both parallel Harness implementations otherwise coexist;
deciding which wins is a later design decision.

Merge-only fix: `TestCloudDSHCancellingParentChildLeavesSiblingTaskRunning`
passed on both sides alone but failed 8/9 on the merged tree. Cause:
the merged worker runs the harness-wait claim on every 5ms claim-loop
tick (×2 claim goroutines) on top of the generic claim and origin's
task-wait loop; under the loaded test DB that starves the 1s lease
renewal window and `runClaimed` cancels the running execution on a
failed renewal. Fix (local side only, behaviour-preserving):
`claimDueHarnessWait` is throttled to one scan per 100ms
(`harnessWaitPollInterval`, atomic CAS on the worker); Harness waits
resolve on seconds-scale deadlines, so resume behaviour is unchanged.
After the fix the test passes 3/3 (30.91s, 31.10s, 29.70s); skipping
the claim entirely also passed 3/3, confirming the diagnosis.

Verification: `go build ./...` exit 0; `go vet` on the touched
packages exit 0; Node runtime tests 344 pass / 0 fail; targeted Go
tests `internal/app` ok (78.8s), `internal/domain/task` ok (0.02s).
`TestCloudDSHBackgroundOutputContinuationAfterLeaseReclaim` fails
identically on pristine origin/release (pre-existing, not caused by
this merge). Full `go test ./...` exceeds 30m per package in this
loaded environment (postgres + worker packages timed out at 30m).
