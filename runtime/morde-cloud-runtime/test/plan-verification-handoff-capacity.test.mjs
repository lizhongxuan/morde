import test from 'node:test'
import assert from 'node:assert/strict'
import { planVerificationHandoff } from '../src/plan-verification-handoff.mjs'

const steps = count => Array.from({ length: count }, (_, i) => ({
  id: `step_${i}`,
  verification_check: { basis: 'required' },
}))

function planCall(count) {
  return { name: 'morde_task_plan_update', callSeq: 1,
    resultText: JSON.stringify({ task_revision: 1, revision: 2, fix_plan: {}, steps: steps(count) }) }
}

for (const count of [33, 64]) {
  test(`repair plan with ${count} checks requests and consumes its actual verification`, () => {
    const plan = planCall(count)
    assert.equal(typeof planVerificationHandoff([], [plan], 1), 'string')
    const observed = { name: 'morde_task_plan_verification', callSeq: 2,
      resultText: JSON.stringify({ task_revision: 1, plan_revision: 2, requirement_set_confirmed: true,
        checks: steps(count).map(step => ({ check_id: step.id, observation: 'pass', runner_scope_proven: true })) }) }
    assert.equal(planVerificationHandoff([], [plan, observed], 1), null)
    const incomplete = JSON.parse(observed.resultText)
    incomplete.checks.pop()
    observed.resultText = JSON.stringify(incomplete)
    assert.equal(typeof planVerificationHandoff([], [plan, observed], 1), 'string')
  })
}

test('a plan above the server limit is not treated as a valid plan receipt', () => {
  assert.equal(planVerificationHandoff([], [planCall(65)], 1), null)
})
