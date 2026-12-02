# S03 overnight wait sample — STAGED, NOT RUN

One real wall-clock overnight sample of a persistent Harness wait. This
document is the exact procedure and checklist only. It has NOT been run;
it needs the user's overnight run on the deployed release build.

## What it proves

A task that waits on a real external condition overnight is woken by the
server alone — no PC/iOS client open, no heartbeat, no duplicate Task —
and resumes from the checkpoint its wait was registered against.

## Prerequisites

- S03 deployed on the `release` branch (migration `00298_task_harness_waits`
  applied; server log shows the worker's due-wait claim loop running).
- One real external condition that completes overnight, e.g. a long
  external report job, or a time-based re-check with `next_check_at`
  set ~8 hours out and a `deadline_at` after it.
- PC and iOS clients available in the morning to check the outcome.

## Procedure (evening)

1. Start a real task that reaches a genuine external wait (all remaining
   work is external; nothing independent is left for the worker).
2. Confirm in the task detail (PC or iOS) that the outcome shows the
   wait: what is waited on (`reason` + `external_ref`) and the next
   re-check time (`next_check_at`). Record the task ID, `task_revision`,
   `wait_seq`, `next_check_at`, `deadline_at`, and `on_expiry`.
3. Close the PC and iOS clients completely. Do not leave any client
   open, do not poll the task, do not send a heartbeat.
4. Leave the server and worker running overnight. Do not restart them.

## Procedure (morning)

5. Open the task detail on PC and on iOS. Record the task status,
   `wait_seq`, and whether the outcome still shows the wait or the
   resumed result.
6. Check the server log for the resume: a `task resumed from harness
   wait` line with the same `wait_seq`, `consumed_via` (`due` or
   `event`), and `past_deadline` value.
7. If the wake was by callback: replay the same callback event ID once
   more and confirm the second delivery does NOT re-claim the task
   (already-consumed dedupe — no second resume, no duplicate work).
8. Confirm the task list shows exactly ONE task for this job — no
   duplicate task was created to resume it.
9. Confirm the usage ledger: active seconds / tool calls are unchanged
   by the waiting wall-clock itself; only work done after the resume
   is billed, on the original task's ledger.

## Pass checklist

- [ ] Task waited overnight with no client open (no heartbeat).
- [ ] Task was resumed by the server-side due scan or callback, not by
      a client action.
- [ ] Resumed from the registered checkpoint (`checkpoint_ref` recorded
      in step 2 matches the resume).
- [ ] No duplicate task; exactly one task ID for the whole job.
- [ ] Callback replay (step 7) did not re-claim the task.
- [ ] Waiting consumed no work rounds; usage unchanged by the wait.
- [ ] PC and iOS both show the wait outcome (what is waited on + next
      re-check) and then the resumed result.
- [ ] If the deadline passed overnight, the resume carried the
      pre-stored `on_expiry` policy (`past_deadline: true` in the log).

## Record

Fill in after the run: date, task ID, `wait_seq`, `next_check_at`,
`deadline_at`, `consumed_via`, `past_deadline`, usage before/after,
and attach the server log lines for the claim and the resume.
