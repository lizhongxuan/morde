import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { copyFile, mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'

test('account Runtime smoke rejects incompatible ready frames before starting tasks', async t => {
  const cases = [
    { name: 'missing protocol version', fields: {} },
    { name: 'old protocol version', fields: { runtime_protocol_version: 1 } },
    { name: 'future protocol version', fields: { runtime_protocol_version: 3 } },
    { name: 'different owner', fields: { runtime_protocol_version: 2, owner_id: 'other_owner' } },
    { name: 'unexpected field', fields: { runtime_protocol_version: 2, unexpected: true } },
  ]
  for (const scenario of cases) {
    await t.test(scenario.name, async () => {
      const directory = await mkdtemp(join(tmpdir(), 'morde-smoke-ready-'))
      try {
        await copyFile(new URL('../smoke-account-runtime.mjs', import.meta.url), join(directory, 'smoke-account-runtime.mjs'))
        await writeFile(join(directory, 'bin-account.mjs'), `
import { createInterface } from 'node:readline'
const lines = createInterface({ input: process.stdin })
lines.on('line', line => {
  const frame = JSON.parse(line)
  if (frame.type === 'runtime_start') {
    process.stdout.write(JSON.stringify({ ...frame, type: 'runtime_ready', engine_version: '0.2.0-rc.2', ...${JSON.stringify(scenario.fields)} }) + '\\n')
  } else {
    process.stdout.write(JSON.stringify({ type: 'failed', code: 'legacy_protocol_was_allowed' }) + '\\n')
  }
})
`)
        const result = spawnSync(process.execPath, [join(directory, 'smoke-account-runtime.mjs')], {
          cwd: directory, env: { PATH: process.env.PATH, LANG: 'C.UTF-8' }, encoding: 'utf8', timeout: 10_000,
        })
        assert.equal(result.error, undefined)
        assert.equal(result.status, 1)
        assert.match(result.stderr, /account Runtime readiness identity is invalid/)
        assert.doesNotMatch(result.stderr, /legacy_protocol_was_allowed/)
      } finally {
        await rm(directory, { recursive: true, force: true })
      }
    })
  }
})
