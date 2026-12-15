import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { createInterface } from 'node:readline'
import { PassThrough } from 'node:stream'
import test from 'node:test'
import { DurableSession, recoveryToolCalls, validDeferredToolResultFrame, validToolGateResolutionFrame } from '../src/engine.mjs'
import { WorkerIPC } from '../src/ipc.mjs'

const identity = {
  task_id: 'task_gate_1', owner_id: 'user_gate_1', agent_id: 'agent_gate_1',
  generation: 1, authorization_version: 1, session_id: 'session_gate_1',
}
const start = {
  type: 'start', version: 1, ...identity, task_revision: 7,
  model: 'test-model', prompt: 'Handle the gated action and report accurately.',
}
const gatedTool = {
  name: 'test_gated_action', description: 'Perform the authorized test action.',
  parameters: { type: 'object', properties: { value: { type: 'string' } }, required: ['value'], additionalProperties: false },
}
const jobTools = [
  { name: 'dsh_job_list', description: 'List delegated jobs.',
    parameters: { type: 'object', properties: {}, required: [], additionalProperties: false } },
  { name: 'dsh_job_get', description: 'Read one delegated job.',
    parameters: { type: 'object', properties: { job_id: { type: 'string' } }, required: ['job_id'], additionalProperties: false } },
  { name: 'dsh_job_output', description: 'Read delegated output.',
    parameters: { type: 'object', properties: { job_id: { type: 'string' }, after_seq: { type: 'integer', minimum: -1 },
      after_offset: { type: 'integer', minimum: 0 } }, required: ['job_id', 'after_seq'], additionalProperties: false } },
  { name: 'dsh_job_cancel', description: 'Cancel one delegated job.',
    parameters: { type: 'object', properties: { job_id: { type: 'string' } }, required: ['job_id'], additionalProperties: false } },
  { name: 'dsh_job_message', description: 'Send a focused correction to one delegated job.',
    parameters: { type: 'object', properties: { job_id: { type: 'string' }, message: { type: 'string', minLength: 1, maxLength: 32 * 1024 } },
      required: ['job_id', 'message'], additionalProperties: false } },
]
const gate = {
  request_id: 'request_gate_1', request_version: 1, request_kind: 'approval', task_revision: 7,
  step_id: 'step_gate_1', call_id: 'call_gate_1', tool_name: gatedTool.name,
  request_hash: createHash('sha256').update('request').digest('hex'),
  operation_key: 'operation_key_gate_1', operation_id: '',
}
const deferredOutput = `MORDE_TASK_GATE_DEFERRED_V1 ${JSON.stringify(gate)}\nApproval is required before the action can run.`

function send(proc, frame) {
  proc.stdin.write(`${JSON.stringify(frame)}\n`)
}

function taskFence(frame) {
  return Object.fromEntries(['task_id', 'owner_id', 'agent_id', 'generation', 'authorization_version', 'session_id']
    .map(key => [key, frame[key]]))
}

function acknowledgeCheckpoint(proc, frame, pages) {
  pages.push({ from_seq: frame.from_seq, through_seq: frame.through_seq, payload: frame.payload, sha256: frame.sha256 })
  send(proc, { type: 'checkpoint_ack', ...taskFence(frame), id: frame.id, ok: true,
    through_seq: frame.through_seq, sha256: frame.sha256 })
}

function replyText(proc, frame, text) {
  const chunks = [
    { type: 'block-start', index: 0, blockType: 'text' },
    { type: 'text-delta', index: 0, text },
    { type: 'block-end', index: 0, block: { type: 'text', text } },
    { type: 'usage', usage: { inputTokens: 2, outputTokens: 1 } },
    { type: 'finish', reason: { kind: 'stop' } },
  ]
  chunks.forEach((chunk, index) => send(proc, { type: 'model_chunk', ...taskFence(frame), id: frame.id, index, chunk }))
  send(proc, { type: 'model_end', ...taskFence(frame), id: frame.id, ok: true })
}

function replyToolCall(proc, frame) {
  const chunks = [
    { type: 'tool-call-delta', index: 0, id: gate.call_id, name: gatedTool.name, argumentsDelta: '{"value":"run"}' },
    { type: 'usage', usage: { inputTokens: 2, outputTokens: 1 } },
    { type: 'finish', reason: { kind: 'tool-calls' } },
  ]
  chunks.forEach((chunk, index) => send(proc, { type: 'model_chunk', ...taskFence(frame), id: frame.id, index, chunk }))
  send(proc, { type: 'model_end', ...taskFence(frame), id: frame.id, ok: true })
}

function toolResult(frame) {
  return { type: 'tool_result', ...taskFence(frame), id: frame.id, call_id: frame.call_id,
    status: 'deferred', output: deferredOutput, ...gate }
}

function resolution(frame) {
  return { type: 'tool_gate_resolution', ...taskFence(frame), ...gate,
    decision: 'approved', result_status: 'succeeded', output: 'Broker verified the operation result.', state_version: 3 }
}

function launch(onFrame) {
  const child = spawn(process.execPath, ['bin.mjs'], {
    cwd: new URL('..', import.meta.url),
    env: { PATH: process.env.PATH, LANG: 'C.UTF-8' },
    stdio: ['pipe', 'pipe', 'pipe'],
  })
  const frames = []
  const lines = createInterface({ input: child.stdout })
  lines.on('line', line => {
    const frame = JSON.parse(line)
    frames.push(frame)
    onFrame(frame, child)
  })
  return { child, frames }
}

function eventPages(pages) {
  return pages.flatMap(page => JSON.parse(page.payload).events)
}

test('WorkerIPC accepts a deferred result only when its marker and DSH call identity match', async t => {
  const input = new PassThrough()
  const output = new PassThrough()
  const ipc = new WorkerIPC(input, output)
  input.write(`${JSON.stringify({ ...start, tools: [gatedTool] })}\n`)
  await ipc.start.promise
  const requestWritten = once(output, 'data').then(([bytes]) => JSON.parse(bytes.toString().trim()))
  const pending = ipc.toolCall(identity, 0, gate.call_id, gatedTool.name, { value: 'run' })
  const request = await requestWritten
  input.write(`${JSON.stringify(toolResult(request))}\n`)
  const result = await pending
  assert.equal(result.status, 'deferred')
  assert.equal(result.output, deferredOutput)
  assert.equal(result.call_id, gate.call_id)
  assert.equal(result.tool_name, gatedTool.name)
  assert.equal(validDeferredToolResultFrame(toolResult(request), identity, start.task_revision, gate.call_id, gatedTool.name), true)
  input.destroy()
  output.destroy()
  t.after(() => { input.destroy(); output.destroy() })
})

test('gate frame validator binds the task fence, revision, call, and operation identity', async () => {
  const frame = resolution(identity)
  assert.equal(validToolGateResolutionFrame(frame, identity, start.task_revision), true)
  assert.equal(validToolGateResolutionFrame({ ...frame, call_id: 'call_other' }, identity, start.task_revision), true,
    'the runtime compares call identity against the checkpointed gate map')
  assert.equal(validToolGateResolutionFrame({ ...frame, task_revision: 8 }, identity, start.task_revision), false)
  assert.equal(validToolGateResolutionFrame({ ...frame, session_id: 'session_other' }, identity, start.task_revision), false)
  assert.equal(validToolGateResolutionFrame({ ...frame, request_hash: 'f'.repeat(64) }, identity, start.task_revision), true,
    'the runtime compares the digest against the checkpointed gate map')
  const durable = new DurableSession({}, identity, start)
  durable.pendingGates.set(gate.request_id, { ...gate })
  for (const mismatch of [
    { ...frame, call_id: 'call_other' },
    { ...frame, request_hash: 'f'.repeat(64) },
    { ...frame, task_revision: 8 },
    { ...frame, session_id: 'session_other' },
  ]) {
    await assert.rejects(durable.applyToolGateResolution(mismatch, {}), /fence or fields|does not match a pending request/)
  }
})

test('deferred result stays visibly pending; exact duplicate resolution gets one durable followup and ACK',
  { timeout: 30_000 }, async t => {
    const pages = []
    const acknowledgments = []
    let modelCalls = 0
    let toolCalls = 0
    const { child, frames } = launch((frame, proc) => {
      if (frame.type === 'ready') send(proc, { ...start, tools: [gatedTool] })
      if (frame.type === 'checkpoint') acknowledgeCheckpoint(proc, frame, pages)
      if (frame.type === 'model') {
        modelCalls++
        if (modelCalls === 1) return replyToolCall(proc, frame)
        if (modelCalls === 2) {
          const toolMessage = frame.request.messages.find(message => message.role === 'tool' && message.toolCallId === gate.call_id)
          assert.equal(toolMessage?.content?.[0]?.text, deferredOutput)
          assert.doesNotMatch(toolMessage?.content?.[0]?.text ?? '', /^Tool failed:/)
          const systemText = frame.request.messages.filter(message => message.role === 'system')
            .flatMap(message => message.content ?? []).map(block => block.text ?? '').join('\n')
          assert.match(systemText, /has not been executed or completed/)
          assert.match(systemText, /never copy them into a user-facing answer/)
          const gateResolution = resolution(frame)
          send(proc, gateResolution)
          send(proc, gateResolution)
          return replyText(proc, frame, 'The action is pending approval.')
        }
        assert.ok(frame.request.messages.some(message => message.role === 'user' &&
          message.content?.some(block => block.text?.includes('Worker 已记录待处理请求的已批准决定'))))
        assert.ok(frame.request.messages.some(message => message.role === 'user' &&
          message.content?.some(block => block.text?.includes('不要再次调用或重复这项操作'))))
        replyText(proc, frame, 'The approved operation completed and its result was verified.')
      }
      if (frame.type === 'tool_call') {
        toolCalls++
        send(proc, toolResult(frame))
      }
      if (frame.type === 'tool_gate_resolution_ack') acknowledgments.push(frame)
    })
    t.after(() => child.kill())
    const [code] = await once(child, 'close')
    assert.equal(code, 0, `frames: ${frames.map(frame => frame.type).join(', ')}`)
    assert.equal(frames.find(frame => frame.type === 'settled')?.state, 'completed_candidate')
    assert.equal(toolCalls, 1)
    assert.equal(modelCalls, 3)
    assert.equal(acknowledgments.length, 2)
    assert.deepEqual(acknowledgments[0], acknowledgments[1])
    const durableEvents = eventPages(pages)
    assert.equal(durableEvents.filter(event => event.type === 'tool/result' &&
      event.data.message?.toolCallId === gate.call_id && event.data.message.content?.[0]?.text === deferredOutput).length, 1)
    const gateMessages = [...new Map(durableEvents.flatMap(event => event.type === 'user/message' ? [event.data] :
      event.data?.inserted ?? []).filter(message => message?.id === 'morde_gate_request_gate_1_3')
      .map(message => [message.id, message])).values()]
    assert.equal(gateMessages.length, 1)
    assert.equal(gateMessages[0].source.plugin, 'morde-gate-resolution')
    assert.ok(pages.some(page => page.through_seq === acknowledgments[0].through_seq &&
      page.sha256 === acknowledgments[0].checkpoint_digest))
  })

test('restored runtime rebuilds the pending gate and accepts a matching resolution without replaying the tool',
  { timeout: 30_000 }, async t => {
    const pages = []
    let firstModelCalls = 0
    let firstToolCalls = 0
    const first = launch((frame, proc) => {
      if (frame.type === 'ready') send(proc, { ...start, tools: [gatedTool] })
      if (frame.type === 'checkpoint') acknowledgeCheckpoint(proc, frame, pages)
      if (frame.type === 'model') {
        firstModelCalls++
        if (firstModelCalls === 1) return replyToolCall(proc, frame)
        assert.equal(frame.request.messages.find(message => message.role === 'tool' && message.toolCallId === gate.call_id)
          ?.content?.[0]?.text, deferredOutput)
        replyText(proc, frame, 'Waiting for the required approval.')
      }
      if (frame.type === 'tool_call') {
        firstToolCalls++
        send(proc, toolResult(frame))
      }
    })
    t.after(() => first.child.kill())
    const [firstCode] = await once(first.child, 'close')
    assert.equal(firstCode, 0, `first runtime frames: ${first.frames.map(frame => frame.type).join(', ')}`)
    assert.equal(first.frames.find(frame => frame.type === 'settled')?.state, 'waiting_user')
    assert.equal(firstToolCalls, 1)
    assert.ok(pages.length > 0)

    const last = pages.at(-1)
    const resumeStart = { ...start, tools: [gatedTool, ...jobTools], resume: true,
      checkpoint_through_seq: last.through_seq, checkpoint_sha256: last.sha256 }
    const resumedPages = []
    const acknowledgments = []
    let resumedToolCalls = 0
    let resumedModelCalls = 0
    const resumed = launch((frame, proc) => {
      if (frame.type === 'ready') {
        send(proc, resumeStart)
        send(proc, resolution(identity))
      }
      if (frame.type === 'checkpoint_read') {
        const page = pages.find(value => value.from_seq === frame.from_seq)
        assert.ok(page, `missing restored page at ${frame.from_seq}`)
        send(proc, { type: 'checkpoint_page', ...taskFence(frame), id: frame.id, ok: true,
          from_seq: page.from_seq, through_seq: page.through_seq, payload: page.payload, sha256: page.sha256 })
      }
      if (frame.type === 'checkpoint') acknowledgeCheckpoint(proc, frame, resumedPages)
      if (frame.type === 'tool_call') resumedToolCalls++
      if (frame.type === 'tool_gate_resolution_ack') acknowledgments.push(frame)
      if (frame.type === 'model') {
        resumedModelCalls++
        assert.ok(frame.request.messages.some(message => message.role === 'user' &&
          message.content?.some(block => block.text?.includes('Worker 已记录待处理请求的已批准决定'))))
        replyText(proc, frame, 'Restored approval was applied and the operation result was verified.')
      }
    })
    t.after(() => resumed.child.kill())
    const [resumedCode] = await once(resumed.child, 'close')
    assert.equal(resumedCode, 0, `resumed runtime frames: ${JSON.stringify(resumed.frames)}`)
    assert.equal(resumedToolCalls, 0, 'restoring a deferred call must not execute it again')
    assert.ok(resumedModelCalls >= 1)
    assert.equal(acknowledgments.length, 1)
    assert.equal(resumed.frames.find(frame => frame.type === 'settled')?.state, 'completed_candidate')
    assert.equal(eventPages(resumedPages).filter(event => event.type === 'user/message' &&
      event.data?.id === 'morde_gate_request_gate_1_3').length, 1)

    const combinedPages = [...pages, ...resumedPages]
    const restoredHistory = recoveryToolCalls(eventPages(combinedPages), [gatedTool, ...jobTools])
    assert.deepEqual(restoredHistory.calls.find(call => call.id === gate.call_id)?.deferredGate, gate)
    const latest = combinedPages.at(-1)
    const duplicateStart = { ...resumeStart, checkpoint_through_seq: latest.through_seq, checkpoint_sha256: latest.sha256 }
    const duplicateAcks = []
    const duplicatePages = []
    let duplicateModelCalls = 0
    const duplicateRun = launch((frame, proc) => {
      if (frame.type === 'ready') {
        send(proc, duplicateStart)
        send(proc, resolution(identity))
      }
      if (frame.type === 'checkpoint_read') {
        const page = combinedPages.find(value => value.from_seq === frame.from_seq)
        assert.ok(page, `missing duplicate restore page at ${frame.from_seq}`)
        send(proc, { type: 'checkpoint_page', ...taskFence(frame), id: frame.id, ok: true,
          from_seq: page.from_seq, through_seq: page.through_seq, payload: page.payload, sha256: page.sha256 })
      }
      if (frame.type === 'checkpoint') acknowledgeCheckpoint(proc, frame, duplicatePages)
      if (frame.type === 'tool_gate_resolution_ack') duplicateAcks.push(frame)
      if (frame.type === 'model') {
        duplicateModelCalls++
        replyText(proc, frame, 'The previously checkpointed result remains available.')
      }
    })
    t.after(() => duplicateRun.child.kill())
    const [duplicateCode] = await once(duplicateRun.child, 'close')
    assert.equal(duplicateCode, 0, `duplicate runtime frames: ${JSON.stringify(duplicateRun.frames)}`)
    assert.equal(duplicateAcks.length, 1)
    assert.deepEqual(duplicateAcks[0], acknowledgments[0])
    assert.equal(duplicateRun.frames.find(frame => frame.type === 'settled')?.state, 'completed_candidate')
    assert.equal(eventPages(duplicatePages).filter(event => event.type === 'user/message' &&
      event.data?.id === 'morde_gate_request_gate_1_3').length, 0)
    assert.ok(duplicateModelCalls <= 1)
  })

test('an unconfirmed resolution checkpoint settles as recoverable, without ACK or waiting_user', { timeout: 30_000 }, async t => {
  let modelCalls = 0
  let rejectedResolutionCheckpoint = false
  const acknowledgments = []
  const { child, frames } = launch((frame, proc) => {
    if (frame.type === 'ready') send(proc, { ...start, tools: [gatedTool] })
    if (frame.type === 'checkpoint') {
      const containsGateFollowup = frame.payload.includes('morde_gate_request_gate_1_3')
      if (containsGateFollowup) {
        rejectedResolutionCheckpoint = true
        send(proc, { type: 'checkpoint_ack', ...taskFence(frame), id: frame.id, ok: false,
          through_seq: frame.through_seq, sha256: frame.sha256 })
      } else acknowledgeCheckpoint(proc, frame, [])
    }
    if (frame.type === 'model') {
      modelCalls++
      if (modelCalls === 1) return replyToolCall(proc, frame)
      if (modelCalls === 2) {
        send(proc, resolution(frame))
        return replyText(proc, frame, 'The operation is waiting for its durable resolution.')
      }
      replyText(proc, frame, 'Continue after checkpoint recovery.')
    }
    if (frame.type === 'tool_call') send(proc, toolResult(frame))
    if (frame.type === 'tool_gate_resolution_ack') acknowledgments.push(frame)
  })
  t.after(() => child.kill())
  const [code] = await once(child, 'close')
  assert.equal(code, 0, `frames: ${JSON.stringify(frames)}`)
  assert.equal(rejectedResolutionCheckpoint, true)
  assert.deepEqual(acknowledgments, [])
  assert.equal(frames.find(frame => frame.type === 'settled')?.state, 'recovery_pending')
  assert.equal(frames.some(frame => frame.type === 'settled' && frame.state === 'waiting_user'), false)
})
