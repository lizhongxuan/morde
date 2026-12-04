import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { PassThrough } from 'node:stream'
import test from 'node:test'
import { AccountRuntime } from '../src/account-runtime.mjs'

const runtimeFence = {
  server_instance_id: 'server_gate_1', owner_id: 'user_gate_1', runtime_id: 'runtime_gate_1', runtime_generation: 2,
}
const fence = {
  task_id: 'task_gate_1', owner_id: 'user_gate_1', agent_id: 'agent_gate_1', session_id: 'session_gate_1',
  generation: 3, authorization_version: 4,
}
const metadata = {
  request_id: 'request_gate_1', request_version: 1, request_kind: 'approval', task_revision: 7,
  step_id: 'step_gate_1', call_id: 'call_gate_1', tool_name: 'test_gated_action',
  request_hash: createHash('sha256').update('request').digest('hex'), operation_key: 'operation_key_gate_1', operation_id: '',
}
const marker = `MORDE_TASK_GATE_DEFERRED_V1 ${JSON.stringify(metadata)}\nApproval is required before the action can run.`
const identityFields = ['task_id', 'owner_id', 'agent_id', 'session_id', 'generation', 'authorization_version']
const taskKey = JSON.stringify(identityFields.map(key => fence[key]))

function accountFrame(frame, runtimeSequence = 9) {
  return { ...frame, ...runtimeFence, runtime_sequence: runtimeSequence }
}

function makeTask(writeLog) {
  return {
    fence: { ...fence }, key: taskKey, runtimeSequence: 9, startFrame: { task_revision: 7 },
    outputBuffer: Buffer.alloc(0), outputFrames: Promise.resolve(), readyReceived: true,
    started: { promise: Promise.resolve() }, startDispatchFailed: false, terminal: false, terminated: false,
    pendingToolCalls: new Map([['ipc_gate_1', { callID: metadata.call_id, sessionID: fence.session_id, name: metadata.tool_name }]]),
    pendingResponses: new Map(), knownSessionIDs: new Set([fence.session_id]), pendingGateRequests: new Map(),
    pendingGateResolutions: new Map(), acknowledgedGateResolutions: new Map(), checkpointReceipts: new Map(),
    child: { stdin: { destroyed: false, write(bytes, callback) { writeLog.push(JSON.parse(bytes.toString())); callback() } } },
  }
}

function makeRuntime() {
  const runtime = new AccountRuntime(new PassThrough(), new PassThrough())
  runtime.runtime = { ...runtimeFence, max_concurrent_tasks: 16 }
  const sent = []
  runtime.send = async frame => sent.push(frame)
  return { runtime, sent }
}

test('AccountRuntime routes only fenced deferred results and exact gate resolutions, then verifies checkpoint ACK', async () => {
  const { runtime, sent } = makeRuntime()
  const writes = []
  const task = makeTask(writes)
  runtime.tasks.set(task.key, task)
  await runtime.routeTaskFrame(accountFrame({ type: 'tool_result', ...fence, id: 'ipc_gate_1', call_id: metadata.call_id,
    status: 'deferred', output: marker, ...metadata, images: [] }))
  assert.equal(writes.length, 1)
  assert.equal(writes[0].status, 'deferred')
  assert.equal(Object.hasOwn(writes[0], 'runtime_sequence'), false)
  assert.equal(task.pendingGateRequests.get(metadata.request_id).metadataSignature,
    JSON.stringify(['request_id', 'request_version', 'request_kind', 'task_revision', 'step_id', 'call_id', 'tool_name',
      'request_hash', 'operation_key', 'operation_id'].map(key => metadata[key])))

  const resolution = accountFrame({ type: 'tool_gate_resolution', ...fence, ...metadata, decision: 'approved',
    result_status: 'succeeded', output: 'Broker verified the operation.', state_version: 3 })
  await runtime.routeTaskFrame(resolution)
  assert.equal(writes.length, 2)
  assert.equal(writes[1].type, 'tool_gate_resolution')
  assert.equal(Object.hasOwn(writes[1], 'runtime_sequence'), false)
  assert.equal(Object.hasOwn(writes[1], 'runtime_id'), false)

  const digest = createHash('sha256').update('checkpoint').digest('hex')
  task.checkpointReceipts.set(fence.session_id, new Map([[23, digest]]))
  const ack = { type: 'tool_gate_resolution_ack', ...fence, request_id: metadata.request_id,
    state_version: 3, through_seq: 23, checkpoint_digest: digest }
  runtime.receiveTaskOutput(task, `${JSON.stringify(ack)}\n`)
  await task.outputFrames
  assert.equal(sent.length, 1)
  assert.equal(sent[0].type, 'tool_gate_resolution_ack')
  assert.equal(sent[0].runtime_sequence, task.runtimeSequence)
  assert.equal(task.pendingGateResolutions.has(metadata.request_id), false)
  assert.equal(task.acknowledgedGateResolutions.get(metadata.request_id).checkpoint_digest, digest)
})

test('AccountRuntime rejects a changed deferred call and a resolution for a different pending gate', async () => {
  const { runtime, sent } = makeRuntime()
  const writes = []
  const task = makeTask(writes)
  runtime.tasks.set(task.key, task)

  const badResult = accountFrame({ type: 'tool_result', ...fence, id: 'ipc_gate_1', ...metadata,
    call_id: 'wrong_call', status: 'deferred', output: marker, images: [] })
  await runtime.routeTaskFrame(badResult)
  assert.equal(writes.length, 0)
  assert.equal(sent.at(-1)?.code, 'invalid_deferred_tool_result')

  await runtime.routeTaskFrame(accountFrame({ type: 'tool_result', ...fence, id: 'ipc_gate_1', call_id: metadata.call_id,
    status: 'deferred', output: marker, ...metadata, images: [] }))
  const wrong = accountFrame({ type: 'tool_gate_resolution', ...fence, ...metadata,
    request_hash: 'f'.repeat(64), decision: 'approved', result_status: 'succeeded', output: 'unmatched', state_version: 3 })
  await runtime.routeTaskFrame(wrong)
  assert.equal(writes.length, 1, 'the mismatched resolution is never forwarded to DSH')
  assert.equal(sent.at(-1)?.code, 'invalid_tool_gate_resolution')
})
