import assert from 'node:assert/strict'
import { PassThrough } from 'node:stream'
import test from 'node:test'
import { harnessPendingVerificationText, runAgent, validHarnessBindingSummary, validStart } from '../src/engine.mjs'
import { WorkerIPC } from '../src/ipc.mjs'

const DIGEST = 'a'.repeat(64)
const OTHER_DIGEST = 'b'.repeat(64)

function taskIdentity(sessionID = 'harness_session_123') {
  return {
    task_id: 'harness_task_123', owner_id: 'harness_owner_123', agent_id: 'harness_agent_123',
    generation: 2, authorization_version: 3, session_id: sessionID,
  }
}

function harnessBinding() {
  return {
    binding_digest: DIGEST, catalog_digest: OTHER_DIGEST, capability_version: 1,
    policy_version: 1, authorization_version: 3,
    pending_verification: [{ requirement_id: 'req-open', expected_observation: 'verifiable evidence for requirement req-open' }],
  }
}

function startFrame(sessionID) {
  return {
    type: 'start', version: 1, ...taskIdentity(sessionID), task_revision: 1, model: 'harness-test-model',
    tools: [], prompt: 'Answer this local harness test.', harness_binding: harnessBinding(),
  }
}

function writeFrame(stream, frame) {
  stream.write(`${JSON.stringify(frame)}\n`)
}

function modelChunks(identity, request, text = 'local reply') {
  const chunks = [
    { type: 'block-start', index: 0, blockType: 'text' },
    { type: 'text-delta', index: 0, text },
    { type: 'block-end', index: 0, block: { type: 'text', text } },
    { type: 'finish', reason: { kind: 'stop' } },
  ]
  chunks.forEach((chunk, index) => writeFrame(request.output, {
    type: 'model_chunk', ...identity, id: request.id, index, chunk,
  }))
  writeFrame(request.output, { type: 'model_end', ...identity, id: request.id, ok: true })
}

async function driveRunAgent(start) {
  const identityForFrame = frame => Object.fromEntries(['task_id', 'owner_id', 'agent_id', 'generation', 'authorization_version', 'session_id']
    .map(key => [key, frame[key]]))
  const input = new PassThrough()
  const output = new PassThrough()
  const ipc = new WorkerIPC(input, output)
  const frames = []
  let buffer = ''
  output.on('data', chunk => {
    buffer += chunk.toString('utf8')
    for (;;) {
      const end = buffer.indexOf('\n')
      if (end < 0) break
      const frame = JSON.parse(buffer.slice(0, end))
      buffer = buffer.slice(end + 1)
      frames.push(frame)
      if (frame.type === 'checkpoint') {
        writeFrame(input, {
          type: 'checkpoint_ack', ...identityForFrame(frame), id: frame.id, ok: true,
          through_seq: frame.through_seq, sha256: frame.sha256,
        })
      } else if (frame.type === 'model') {
        modelChunks(identityForFrame(frame), { ...frame, output: input })
      }
    }
  })
  writeFrame(input, start)
  await ipc.start.promise
  try {
    const result = await runAgent(ipc, start)
    return { frames, result }
  } finally {
    input.destroy()
    output.destroy()
  }
}

test('harness binding on the start frame validates its digest, versions, and pending items', () => {
  assert.equal(validStart(startFrame('harness_session_valid')), true)
  assert.equal(validHarnessBindingSummary(harnessBinding()), true)
  assert.equal(validStart({ ...startFrame('harness_session_bad_digest'), harness_binding: { ...harnessBinding(), binding_digest: 'zz' } }), false)
  assert.equal(validStart({ ...startFrame('harness_session_bad_catalog'), harness_binding: { ...harnessBinding(), catalog_digest: 'zz' } }), false)
  assert.equal(validStart({ ...startFrame('harness_session_bad_version'), harness_binding: { ...harnessBinding(), capability_version: 0 } }), false)
  assert.equal(validStart({ ...startFrame('harness_session_bad_item'), harness_binding: { ...harnessBinding(), pending_verification: [{ requirement_id: '', expected_observation: 'x' }] } }), false)
  assert.equal(validStart({ ...startFrame('harness_session_no_binding'), harness_binding: undefined }), true)
})

test('pending verification items render as gap context without naming a next action', () => {
  const text = harnessPendingVerificationText(startFrame('harness_session_text'))
  assert.match(text, /req-open/)
  assert.match(text, /verifiable evidence for requirement req-open/)
  assert.doesNotMatch(text.toLowerCase(), /you must call|next action is/)
  assert.equal(harnessPendingVerificationText({ harness_binding: { pending_verification: [] } }), '')
  assert.equal(harnessPendingVerificationText({}), '')
})

test('a completed candidate settles with the harness binding digest it started with', async () => {
  const { result } = await driveRunAgent(startFrame('harness_session_settled'))
  assert.equal(result.state, 'completed_candidate')
  assert.equal(result.harness_binding_digest, DIGEST)
})

test('a start frame without a harness binding settles without a digest echo', async () => {
  const start = startFrame('harness_session_legacy')
  delete start.harness_binding
  const { result } = await driveRunAgent(start)
  assert.equal(result.state, 'completed_candidate')
  assert.equal(result.harness_binding_digest, undefined)
})
