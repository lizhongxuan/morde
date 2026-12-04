// A handoff is one advisory turn of the existing root Agent, never an
// operation or permission. Mark it in that session's durable event stream.
export const PLAN_VERIFICATION_HANDOFF = 'morde-plan-verification-handoff'
export const PLAN_VERIFICATION_TOOL = 'morde_task_plan_verification'
const PLAN_UPDATE_TOOL = 'morde_task_plan_update'
const CHECK_ID = /^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$/

function resultObject(text) {
  if (typeof text !== 'string' || text.length > 64 * 1024 || text[0] !== '{') return null
  try {
    const result = JSON.parse(text)
    return result && typeof result === 'object' && !Array.isArray(result) ? result : null
  } catch { return null }
}

export function planVerificationHandoff(events, calls, taskRevision) {
  if (!Number.isSafeInteger(taskRevision) || taskRevision < 0 ||
      events.some(e => e.type === 'user/message' && e.data?.source?.kind === 'plugin' &&
        e.data.source.plugin === PLAN_VERIFICATION_HANDOFF) ||
      calls.some(c => c.resultUnknown)) return null

  // The plan tool returns a canonical Broker receipt, not the assistant's
  // proposed arguments. Never treat an older plan as current after a newer
  // plan call returned without a canonical result.
  const planCall = calls.findLast(call => call.name === PLAN_UPDATE_TOOL)
  const plan = resultObject(planCall?.resultText)
  if (!plan || plan.task_revision !== taskRevision || !Number.isSafeInteger(plan.revision) || plan.revision < 1 ||
      !plan.fix_plan || typeof plan.fix_plan !== 'object' ||
      !Array.isArray(plan.steps) || plan.steps.length > 32) return null
  const checks = plan.steps.filter(step => step?.verification_check?.basis === 'required').map(step => step.id)
  if (checks.length === 0 || !checks.every(id => typeof id === 'string' && CHECK_ID.test(id)) ||
      new Set(checks).size !== checks.length) return null
  const inspection = calls.findLast(c => c.name === PLAN_VERIFICATION_TOOL && c.callSeq > planCall.callSeq)
  const observed = resultObject(inspection?.resultText)
  if (observed && observed.task_revision === taskRevision && observed.plan_revision === plan.revision &&
      observed.requirement_set_confirmed === true && Array.isArray(observed.checks) && observed.checks.length <= 32 &&
      checks.every(id => observed.checks.some(c => c?.check_id === id && c.observation === 'pass' && c.runner_scope_proven === true))) return null

  return 'Before delivering, use the current repair plan verification tool to inspect any unverified checks. ' +
    'If you already inspected these exact observations, use that record and do not repeat it unnecessarily. ' +
    'Do not repeat an earlier operation, perform any action with unknown outcome, or bypass a denial. ' +
    'Only continue an independent step or check with existing explicit authorization; otherwise give the verified portion and say what remains unverified. ' +
    'A check result is not final candidate acceptance. Do not expose internal check identifiers in the user reply. ' +
    JSON.stringify({ plan_revision: plan.revision, required_checks: checks })
}
