import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import { test } from 'node:test';
import { MordeSpeechSessionManager } from '../out/morde-speech.js';

class FakeChild extends EventEmitter {
  stdin = new PassThrough();
  stdout = new PassThrough();
  killed = false;
  kill() {
    if (!this.killed) {
      this.killed = true;
      queueMicrotask(() => this.emit('exit', 0, null));
    }
    return true;
  }
}

function fakeSpawn() {
  const children = [];
  const spawn = (_command, args) => {
    const child = new FakeChild();
    child.commands = [];
    child.stdin.on('end', () => child.kill());
    child.stdin.on('data', (chunk) => {
      const commands = String(chunk).trim().split('\n').filter(Boolean).map((line) => JSON.parse(line));
      child.commands.push(...commands);
      if (commands.some((command) => command.command === 'cancel')) setImmediate(() => child.kill());
    });
    children.push({ child, args });
    if (args[0] === '--probe') {
      setImmediate(() => {
        child.stdout.write('{"event":"ready","supported":true,"locale":"zh-CN"}\n');
        child.emit('exit', 0, null);
      });
    } else setImmediate(() => child.emit('spawn'));
    return child;
  };
  return { children, spawn };
}

test('macOS voice availability fails closed on other desktop platforms', async () => {
  const { spawn, children } = fakeSpawn();
  const manager = new MordeSpeechSessionManager('win32', '/helper', spawn);
  assert.equal(await manager.available(), false);
  assert.equal(children.length, 0);
});

test('native speech transcriptions stay scoped to the trusted owner and stop preserves final output', async () => {
  const { spawn, children } = fakeSpawn();
  const manager = new MordeSpeechSessionManager('darwin', '/helper', spawn);
  assert.equal(await manager.available(), true);

  const messages = [];
  const owner = { id: 7, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = children.find((entry) => entry.args.length === 0).child;
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(helper.commands, [{ command: 'start', locale: 'zh-CN' }]);

  assert.equal(await manager.stop({ ...owner }, sessionID), false);
  assert.equal(await manager.stop(owner, sessionID), true);
  helper.stdout.write('{"event":"listening"}\n');
  helper.stdout.write('{"event":"waveform","level":3}\n');
  helper.stdout.write('{"event":"transcript","text":"你好，Morde。","final":true}\n');
  helper.stdout.write('{"event":"stopped"}\n');
  assert.equal(messages.length, 4);
  assert.deepEqual(messages.map(([, event]) => event.event), ['listening', 'waveform', 'transcript', 'stopped']);
  assert.equal(messages[0][1].sessionID, sessionID);
  assert.equal(messages[1][1].level, 1);
  assert.equal(messages[2][1].text, '你好，Morde。');
  assert.equal(messages[2][1].final, true);
  assert.equal(helper.commands.at(-1).command, 'stop');
  await new Promise((resolve) => setImmediate(resolve));
  const nextSessionID = await manager.start(owner, () => true);
  assert.notEqual(nextSessionID, sessionID);
  children.find((entry) => entry.args.length === 0 && entry.child !== helper).child.kill();
});

test('cancel suppresses late transcripts and stops only its own session', async () => {
  const { spawn, children } = fakeSpawn();
  const manager = new MordeSpeechSessionManager('darwin', '/helper', spawn);
  assert.equal(await manager.available(), true);
  const messages = [];
  const owner = { id: 8, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = children.find((entry) => entry.args.length === 0).child;

  assert.equal(await manager.stop(owner, sessionID, true), true);
  helper.stdout.write('{"event":"transcript","text":"late","final":true}\n');
  assert.deepEqual(messages, []);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(helper.commands.at(-1).command, 'cancel');
  await manager.stopOwner(owner);
  assert.equal(helper.killed, true);
});

test('helper errors mark voice unavailable, release the session and allow a retry', async () => {
  const { spawn, children } = fakeSpawn();
  const manager = new MordeSpeechSessionManager('darwin', '/helper', spawn);
  assert.equal(await manager.available(), true);
  const messages = [];
  const owner = { id: 9, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = children.find((entry) => entry.args.length === 0).child;

  helper.stdout.write('{"event":"error","reason":"microphone_permission_denied"}\n');
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(messages.map(([, event]) => event.event), ['error']);
  assert.equal(messages[0][1].reason, 'microphone_permission_denied');
  const retrySessionID = await manager.start(owner, () => true);
  assert.notEqual(retrySessionID, sessionID);
  children.find((entry) => entry.args.length === 0 && entry.child !== helper).child.kill();
});
