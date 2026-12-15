import assert from 'node:assert/strict'
import test from 'node:test'
import { recoveryToolCalls, repeatedPublicSearchGuardReason, validStart, webResearchToolGuardReason,
  webResearchParallelToolGuardReason, WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, WEB_RESEARCH_PROFILE_PROMPT } from '../src/engine.mjs'

test('public research starts from a known source and only searches for discovery', () => {
  assert.match(WEB_RESEARCH_PROFILE_PROMPT, /Read a known public source directly first/u)
  assert.match(WEB_RESEARCH_PROFILE_PROMPT, /commit-pinned file link/u)
  assert.match(WEB_RESEARCH_PROFILE_PROMPT, /Search when discovery is needed/u)
  assert.match(WEB_RESEARCH_PROFILE_PROMPT, /requested number of distinct items/u)
})

test('parallel research delegates only bounded independent source checks', () => {
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /at least two independent DSH child Agents in parallel/u)
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /run_in_background: true/u)
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /Do not start more than three children/u)
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /use the existing job controls to collect and review both actual results/u)
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /exact requested date range/u)
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /already authorized for this Task/u)
  assert.match(WEB_RESEARCH_PARALLEL_PROFILE_PROMPT, /one source or one narrow item/u)
})

const searchTool = {
  name: 'morde_web_search',
  description: 'Search public web pages.',
  parameters: {
    type: 'object',
    properties: { query: { type: 'string' } },
    required: ['query'],
    additionalProperties: false,
  },
}

const readTool = {
  name: 'morde_web_read',
  description: 'Read a public HTTPS page.',
  parameters: {
    type: 'object',
    properties: { url: { type: 'string' }, start_char: { type: 'integer', minimum: 0 } },
    required: ['url'],
    additionalProperties: false,
  },
}

const resultEvidenceTool = {
  name: 'morde_task_result_evidence',
  description: 'Attach evidence to material claims in the task result.',
  parameters: { type: 'object', properties: {}, additionalProperties: false },
}

const askUserTool = {
  name: 'ask_user',
  description: 'Ask the user a necessary clarification.',
  parameters: { type: 'object', properties: {}, additionalProperties: false },
}

const askUserQuestionTool = {
  name: 'ask_user_question',
  description: 'Ask the user a structured clarification.',
  parameters: { type: 'object', properties: {}, additionalProperties: false },
}

const taskStart = {
  type: 'start',
  version: 1,
  task_id: 'task_123',
  owner_id: 'user_123',
  agent_id: 'agent_123',
  generation: 1,
  authorization_version: 1,
  session_id: 'session_456',
  task_revision: 0,
  model: 'test-model',
  prompt: 'Research this topic.',
}

function call(id, name, args, seq) {
  return {
    type: 'tool/call',
    seq,
    data: { turn: 1, step: seq, callId: id, name, arguments: JSON.stringify(args) },
  }
}

function result(id, text, seq, { failed = false, guardDenied = false } = {}) {
  return {
    type: 'tool/result',
    seq,
    surfaceOp: 'append',
    sourceEventSeqs: [seq - 1],
    data: {
      turn: 1,
      step: seq - 1,
      message: {
        role: 'tool',
        toolCallId: id,
        source: { kind: 'tool', callId: id },
        content: [{ type: 'text', text }],
        isError: guardDenied,
      },
      ...(guardDenied ? { error: { name: 'WebResearchGuardError', code: 'WEB_RESEARCH_GUARD' } } : {}),
    },
    ...(failed ? { failed: true } : {}),
  }
}

function successfulCall(id, name, args, callSeq, resultSeq) {
  return [call(id, name, args, callSeq), result(id, 'Public evidence returned.', resultSeq)]
}

function currentCall(events, id, name, args) {
  const event = call(id, name, args, events.length + 1)
  return [
    webResearchToolGuardReason([...events, event], id, name, args),
    event,
  ]
}

test('research can continue with different searches and sources when evidence is incomplete', () => {
  const history = [
    ...successfulCall('search_1', 'morde_web_search', { query: 'first topic' }, 1, 2),
    ...successfulCall('search_2', 'morde_web_search', { query: 'second topic' }, 3, 4),
    ...successfulCall('read_1', 'morde_web_read', { url: 'https://one.example/a' }, 5, 6),
    ...successfulCall('read_2', 'morde_web_read', { url: 'https://two.example/b' }, 7, 8),
    ...successfulCall('read_3', 'morde_web_read', { url: 'https://three.example/c' }, 9, 10),
  ]
  assert.equal(currentCall(history, 'search_3', 'morde_web_search', { query: 'third topic' })[0], undefined)
  assert.equal(currentCall(history, 'read_4', 'morde_web_read', { url: 'https://four.example/d' })[0], undefined)
})

test('web_research start accepts only revision zero and the narrow tool set', () => {
  const profileStart = { ...taskStart, agent_tool_profile: 'web_research', tools: [searchTool, readTool, resultEvidenceTool] }
  assert.equal(validStart(profileStart), true)
  assert.equal(validStart({ ...profileStart, task_revision: 1 }), false)
  assert.equal(validStart({ ...profileStart, agent_tool_profile: 'unknown' }), false)
  assert.equal(validStart({ ...profileStart, tools: [searchTool] }), false)
  assert.equal(validStart({ ...profileStart, tools: [searchTool, readTool, resultEvidenceTool, askUserTool, askUserQuestionTool] }), true)
  assert.equal(validStart({ ...taskStart, tools: [searchTool, readTool, resultEvidenceTool, askUserQuestionTool] }), false)
  assert.equal(validStart({ ...profileStart, tools: [searchTool, readTool, {
    name: 'shell', description: 'Run commands.', parameters: { type: 'object', properties: {}, additionalProperties: false },
  }] }), false)
})

test('web_research_parallel requires web tools and the complete DSH delegation controls', () => {
  const jobTools = [
    { name: 'dsh_job_list', description: 'List jobs.', parameters: { type: 'object', properties: {}, required: [], additionalProperties: false } },
    { name: 'dsh_job_get', description: 'Get one job.', parameters: { type: 'object', properties: { job_id: { type: 'string' } }, required: ['job_id'], additionalProperties: false } },
    { name: 'dsh_job_output', description: 'Read job output.', parameters: { type: 'object', properties: {
      job_id: { type: 'string' }, after_seq: { type: 'integer', minimum: -1 }, after_offset: { type: 'integer', minimum: 0 },
    }, required: ['job_id', 'after_seq'], additionalProperties: false } },
    { name: 'dsh_job_cancel', description: 'Cancel one job.', parameters: { type: 'object', properties: { job_id: { type: 'string' } }, required: ['job_id'], additionalProperties: false } },
    { name: 'dsh_job_message', description: 'Message one job.', parameters: { type: 'object', properties: {
      job_id: { type: 'string' }, message: { type: 'string', minLength: 1, maxLength: 32 * 1024 },
    }, required: ['job_id', 'message'], additionalProperties: false } },
  ]
  const delegate = { name: 'dsh_delegate', description: 'Delegate a bounded source check.', parameters: {
    type: 'object', properties: {
      title: { type: 'string' }, objective: { type: 'string' }, run_in_background: { type: 'boolean' },
      tool_names: { type: 'array', items: { type: 'string', enum: [searchTool.name, readTool.name] }, uniqueItems: true },
    }, required: ['title', 'objective', 'tool_names'], additionalProperties: false,
  } }
  const tools = [searchTool, readTool, resultEvidenceTool, askUserQuestionTool, delegate, ...jobTools]
  const profileStart = { ...taskStart, agent_tool_profile: 'web_research_parallel', tools }
  assert.equal(validStart(profileStart), true)
  assert.equal(validStart({ ...profileStart, tools: tools.filter(tool => tool.name !== 'dsh_job_cancel') }), false)
  assert.equal(validStart({ ...profileStart, tools: [...tools, { name: 'shell', description: 'Run a command.', parameters: { type: 'object', properties: {}, additionalProperties: false } }] }), false)
})

test('parallel news requires two distinct background delegates before root web calls and caps them at three', () => {
  const delegate = (source, index) => ({
    title: `Check ${source}`,
    objective: `Verify today's news from ${source}; return dates and direct source links.`,
    tool_names: [searchTool.name, readTool.name],
    run_in_background: true,
  })
  const firstArgs = delegate('publisher one', 1)
  const firstCall = call('delegate_one', 'dsh_delegate', firstArgs, 1)
  assert.equal(webResearchParallelToolGuardReason([firstCall], 'delegate_one', 'dsh_delegate', firstArgs), undefined)

  const oneStarted = [firstCall, result('delegate_one', JSON.stringify({ job_id: 'child_session_1', status: 'running' }), 2)]
  const rootSearchOne = call('root_search_one', searchTool.name,
    { query: 'today news', category: 'news', time_range: 'day' }, 3)
  assert.match(webResearchParallelToolGuardReason([...oneStarted, rootSearchOne], 'root_search_one', searchTool.name,
    { query: 'today news', category: 'news', time_range: 'day' }), /two distinct background child Agents/u)

  const duplicateArgs = delegate('publisher one', 2)
  const duplicateCall = call('delegate_duplicate', 'dsh_delegate', duplicateArgs, 3)
  assert.match(webResearchParallelToolGuardReason([...oneStarted, duplicateCall], 'delegate_duplicate', 'dsh_delegate',
    duplicateArgs), /already running or was started/u)

  const secondArgs = delegate('publisher two', 2)
  const secondCall = call('delegate_two', 'dsh_delegate', secondArgs, 3)
  assert.equal(webResearchParallelToolGuardReason([...oneStarted, secondCall], 'delegate_two', 'dsh_delegate', secondArgs), undefined)
  const twoStarted = [
    ...oneStarted,
    secondCall,
    result('delegate_two', JSON.stringify({ job_id: 'child_session_2', status: 'running' }), 4),
  ]
  const rootSearchTwo = call('root_search_two', searchTool.name,
    { query: 'today technology news', category: 'news', time_range: 'day' }, 5)
  assert.equal(webResearchParallelToolGuardReason([...twoStarted, rootSearchTwo], 'root_search_two', searchTool.name,
    { query: 'today technology news', category: 'news', time_range: 'day' }), undefined)

  const foregroundArgs = { ...delegate('publisher three', 3), run_in_background: false }
  const foregroundCall = call('delegate_foreground', 'dsh_delegate', foregroundArgs, 5)
  assert.match(webResearchParallelToolGuardReason([...twoStarted, foregroundCall], 'delegate_foreground', 'dsh_delegate',
    foregroundArgs), /requires background child Agents/u)

  let threeStarted = []
  for (let index = 1; index <= 3; index++) {
    const args = delegate(`publisher ${index}`, index)
    const id = `delegate_cap_${index}`
    threeStarted.push(call(id, 'dsh_delegate', args, index * 2 - 1))
    threeStarted.push(result(id, JSON.stringify({ job_id: `child_session_${index}`, status: 'running' }), index * 2))
  }
  const fourthArgs = delegate('publisher four', 4)
  const fourthCall = call('delegate_cap_four', 'dsh_delegate', fourthArgs, 7)
  assert.match(webResearchParallelToolGuardReason([...threeStarted, fourthCall], 'delegate_cap_four', 'dsh_delegate',
    fourthArgs), /three-child limit/u)
})

test('the persisted call/result history blocks successful duplicates but allows follow-up queries', () => {
  const history = successfulCall('search_one', 'morde_web_search', { query: 'today news', category: 'news' }, 1, 2)
  const [duplicate] = currentCall(history, 'search_duplicate', 'morde_web_search', { category: 'news', query: 'TODAY   NEWS' })
  assert.match(duplicate, /already succeeded/)
  const [different] = currentCall(history, 'search_two', 'morde_web_search', { query: 'today technology news', category: 'news' })
  assert.equal(different, undefined)
})

test('distinct queries remain available after failed searches', () => {
  const history = [
    call('search_one', 'morde_web_search', { query: 'today finance', category: 'news' }, 1),
    result('search_one', 'Tool failed: temporary upstream failure', 2, { failed: true }),
    call('search_two', 'morde_web_search', { query: 'today science', category: 'news' }, 3),
    result('search_two', 'Tool failed: temporary upstream failure', 4, { failed: true }),
  ]
  const [reason] = currentCall(history, 'search_three', 'morde_web_search', { query: 'today culture', category: 'news' })
  assert.equal(reason, undefined)
})

test('a clean empty response from the pinned search connector permits one different discovery query', () => {
  const query = 'synthetic missing release notes'
  const empty = `🔍 No results found for "${query}". Try different search terms or check if SearXNG search engines are working.`
  const envelope = text => JSON.stringify({ is_error: false, text: [text] })
  const history = [
    call('search_empty', 'morde_web_search', { query }, 1),
    result('search_empty', envelope(empty), 2),
  ]
  const [retrySame] = currentCall(history, 'search_repeat', 'morde_web_search', { query: 'SYNTHETIC missing release notes' })
  assert.match(retrySame, /already succeeded/)
  const next = { query: 'project changelog' }
  const [retryDifferent] = currentCall(history, 'search_next', 'morde_web_search', next)
  assert.equal(retryDifferent, undefined)
  const [readKnown] = currentCall(history, 'read_known', 'morde_web_read', { url: 'https://example.test/release' })
  assert.equal(readKnown, undefined)
  const [third] = currentCall([
    ...history,
    call('search_next', 'morde_web_search', next, 3),
    result('search_next', 'Tool failed: timed out', 4),
  ], 'search_third', 'morde_web_search', { query: 'another source' })
  assert.equal(third, undefined)
  for (const text of [envelope(empty + '\n\nTitle: Actual candidate'), envelope(empty.replace(query, 'other query')), empty]) {
    const [unexpected] = currentCall([history[0], result('search_empty', text, 2)],
      'search_next', 'morde_web_search', next)
    assert.equal(unexpected, undefined)
  }
})

test('failed searches may retry, and guard-denied calls do not consume the search cap', () => {
  const events = [
    call('search_failed', 'morde_web_search', { query: 'today finance' }, 1),
    result('search_failed', 'Tool failed: temporary upstream failure', 2),
    call('search_guarded', 'morde_web_search', { query: 'today finance' }, 3),
    result('search_guarded', 'Error: web_research guard: duplicate', 4, { guardDenied: true }),
  ]
  const [reason] = currentCall(events, 'search_retry', 'morde_web_search', { query: 'today finance' })
  assert.equal(reason, undefined)
})

test('the persisted URL/window history blocks exact repeats but allows a new read window', () => {
  const url = 'https://example.com/news'
  const history = successfulCall('read_one', 'morde_web_read', { url, start_char: 0 }, 1, 2)
  const [duplicate] = currentCall(history, 'read_duplicate', 'morde_web_read', { url: `${url}#fragment`, start_char: 0 })
  assert.match(duplicate, /URL window already succeeded/)
  const [nextWindow] = currentCall(history, 'read_next_window', 'morde_web_read', { url, start_char: 2400 })
  assert.equal(nextWindow, undefined)
})

test('web research allows distinct sources and read windows', () => {
  const twoURLs = [
    ...successfulCall('read_one', 'morde_web_read', { url: 'https://one.example/a' }, 1, 2),
    ...successfulCall('read_two', 'morde_web_read', { url: 'https://two.example/b' }, 3, 4),
  ]
  const [thirdURL] = currentCall(twoURLs, 'read_three', 'morde_web_read', { url: 'https://three.example/c' })
  assert.equal(thirdURL, undefined)

  const twoWindows = [
    ...successfulCall('window_zero', 'morde_web_read', { url: 'https://one.example/a', start_char: 0 }, 1, 2),
    ...successfulCall('window_2400', 'morde_web_read', { url: 'https://one.example/a', start_char: 2400 }, 3, 4),
  ]
  const [thirdWindow] = currentCall(twoWindows, 'window_4800', 'morde_web_read', { url: 'https://one.example/a', start_char: 4800 })
  assert.equal(thirdWindow, undefined)

  const threeReads = [
    ...successfulCall('read_1', 'morde_web_read', { url: 'https://source1.example/article', start_char: 0 }, 1, 2),
    ...successfulCall('read_2', 'morde_web_read', { url: 'https://source1.example/article', start_char: 2400 }, 3, 4),
    ...successfulCall('read_3', 'morde_web_read', { url: 'https://source2.example/article', start_char: 0 }, 5, 6),
  ]
  const [fourthRead] = currentCall(threeReads, 'read_4', 'morde_web_read', {
    url: 'https://source2.example/article', start_char: 2400,
  })
  assert.equal(fourthRead, undefined)
})

test('an unresolved prior call cannot be repeated before its outcome is known', () => {
  const pending = [call('read_pending', 'morde_web_read', { url: 'https://example.com/news', start_char: 0 }, 1)]
  const [reason] = currentCall(pending, 'read_duplicate_pending', 'morde_web_read', {
    url: 'https://example.com/news', start_char: 0,
  })
  assert.match(reason, /still unresolved/)
})

test('checkpoint recovery recognizes a guard denial as settled without replaying the tool', () => {
  const callID = 'search_guard_1'
  const argumentsJSON = JSON.stringify({ query: 'today news', category: 'news' })
  const events = [
    { type: 'turn/start', seq: 0, data: { turn: 1 } },
    { type: 'step/start', seq: 1, data: { turn: 1, step: 1 } },
    { type: 'assistant/message', seq: 2, data: { turn: 1, step: 1, message: { role: 'assistant', content: [
      { type: 'tool-call', id: callID, name: 'morde_web_search', arguments: argumentsJSON },
    ] } } },
    { type: 'tool/call', seq: 3, data: { turn: 1, step: 1, callId: callID, name: 'morde_web_search', arguments: argumentsJSON } },
    {
      type: 'tool/result', seq: 4, surfaceOp: 'append', sourceEventSeqs: [3],
      data: {
        turn: 1,
        step: 1,
        message: {
          role: 'tool', toolCallId: callID, source: { kind: 'tool', callId: callID }, isError: true,
          content: [{ type: 'text', text: 'Error: web_research guard: the two-search limit has been reached.' }],
        },
        error: { name: 'WebResearchGuardError', code: 'WEB_RESEARCH_GUARD' },
      },
    },
    { type: 'step/end', seq: 5, data: { turn: 1, step: 1 } },
    { type: 'turn/end', seq: 6, data: { turn: 1, reason: { kind: 'completed' } } },
  ]

  const history = recoveryToolCalls(events, [searchTool])
  assert.equal(history.completed, true)
  assert.equal(history.calls.length, 1)
  assert.equal(history.calls[0].resultGuardDenied, true)
  assert.equal(history.calls[0].resultText.startsWith('Error: web_research guard:'), true)
})

test('general public search redirects exact same-turn repeats before dispatch', () => {
  const name = searchTool.name
  const args = { query: 'checkpoint recovery', time_range: 'week' }
  const earlier = call('first', name, args, 1)
  const reorder = { time_range: 'week', query: 'checkpoint recovery' }
  const current = call('second', name, reorder, 3)
  const success = result('first', 'Public evidence returned.', 2)
  const failed = result('first', 'Tool failed: definitive upstream failure', 2)
  assert.match(repeatedPublicSearchGuardReason([earlier, success, current], 'second', name, reorder), /recorded result/u)
  assert.match(repeatedPublicSearchGuardReason([earlier, current], 'second', name, reorder), /in progress/u)
  assert.equal(repeatedPublicSearchGuardReason([earlier, current], 'first', name, args), undefined)
  assert.equal(repeatedPublicSearchGuardReason([earlier, failed, current], 'second', name, reorder), undefined)

  for (const changed of [{ ...args, time_range: 'month' }, { ...args, query: 'checkpoint ledger' }]) {
    assert.equal(repeatedPublicSearchGuardReason([earlier, success, call('second', name, changed, 3)], 'second', name, changed), undefined)
  }
  const nextTurn = { ...current, data: { ...current.data, turn: 2 } }
  assert.equal(repeatedPublicSearchGuardReason([earlier, success, nextTurn], 'second', name, reorder), undefined)
  const page = { url: 'https://example.test/', start_char: 1200 }
  const pages = [call('a', readTool.name, page, 1), result('a', 'Page evidence.', 2), call('b', readTool.name, page, 3)]
  assert.equal(repeatedPublicSearchGuardReason(pages, 'b', readTool.name, page), undefined)
  const guard = result('first', 'Error: web_research guard: skipped.', 2, { guardDenied: true })
  assert.equal(repeatedPublicSearchGuardReason([earlier, guard, current], 'second', name, reorder), undefined)
})
