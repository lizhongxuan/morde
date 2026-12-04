import assert from 'node:assert/strict'
import test from 'node:test'
import { PLAN_VERIFICATION_HANDOFF, planVerificationHandoff } from '../src/plan-verification-handoff.mjs'

function plan(taskRevision = 2) {
  return { name: 'morde_task_plan_update', callSeq: 5, resultText: JSON.stringify({
    task_revision: taskRevision, revision: 4, fix_plan: {},
    steps: [{ id: 'required-check', verification_check: { basis: 'required' } }],
  }) }
}

function inspection(values = {}) {
  return { name: 'morde_task_plan_verification', callSeq: 8,
    resultText: JSON.stringify({ task_revision: 2, plan_revision: 4, requirement_set_confirmed: true,
      checks: [{ check_id: 'required-check', observation: 'pass', runner_scope_proven: true }], ...values }) }
}

test('handoff requires a current canonical repair plan with real required checks', () => {
  assert.equal(planVerificationHandoff([], [], 2), null)
  assert.equal(planVerificationHandoff([], [plan(1)], 2), null)
  assert.equal(planVerificationHandoff([], [plan(), { ...plan(), callSeq: 11, resultText: 'Tool failed: not recorded' }], 2), null)
  assert.match(planVerificationHandoff([], [plan()], 2), /required-check/)
  assert.match(planVerificationHandoff([], [plan(), inspection({ requirement_set_confirmed: false })], 2), /safe|unknown outcome/)
  assert.match(planVerificationHandoff([], [plan(), inspection({ plan_revision: 3 })], 2), /"plan_revision":4/)
  assert.equal(planVerificationHandoff([], [plan(), inspection()], 2), null)
})

test('a persisted handoff or an unresolved result never leads to automatic repetition', () => {
  const marker = { type: 'user/message', data: { source: { kind: 'plugin', plugin: PLAN_VERIFICATION_HANDOFF } } }
  assert.equal(planVerificationHandoff([marker], [plan()], 2), null)
  assert.equal(planVerificationHandoff([], [plan(), { name: 'authorized_write', resultUnknown: true }], 2), null)
  const fake = { type: 'user/message', data: { source: { kind: 'user', plugin: PLAN_VERIFICATION_HANDOFF } } }
  assert.notEqual(planVerificationHandoff([fake], [plan()], 2), null)
})
