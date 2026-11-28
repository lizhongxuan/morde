import assert from 'node:assert/strict';
import { EventEmitter, once } from 'node:events';
import { createConnection } from 'node:net';
import { PassThrough } from 'node:stream';
import { test } from 'node:test';
import { MordeSpeechSessionManager } from '../out/morde-speech.js';

class FakeProbeChild extends EventEmitter {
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

function fakeProbeSpawn() {
  const children = [];
  const spawn = (_command, args) => {
    const child = new FakeProbeChild();
    children.push({ child, args });
    setImmediate(() => {
      child.stdout.write('{"event":"ready","supported":true,"locale":"zh-CN"}\n');
      child.emit('exit', 0, null);
    });
    return child;
  };
  return { children, spawn };
}

function fakeLaunch() {
  const sessions = [];
  const launch = async (appPath, args) => {
    assert.match(appPath, /Morde Speech\.app$/);
    assert.equal(args[0], '--socket-path');
    const socket = createConnection({ path: args[1] });
    await once(socket, 'connect');
    const session = { socket, commands: [], buffer: '' };
    socket.on('data', (chunk) => {
      session.buffer += String(chunk);
      for (;;) {
        const newline = session.buffer.indexOf('\n');
        if (newline < 0) break;
        const line = session.buffer.slice(0, newline);
        session.buffer = session.buffer.slice(newline + 1);
        if (line) session.commands.push(JSON.parse(line));
      }
    });
    sessions.push(session);
  };
  return { launch, sessions };
}

const sendEvent = (session, event) => session.socket.write(`${JSON.stringify(event)}\n`);
const flush = () => new Promise((resolve) => setTimeout(resolve, 25));
async function destroySocket(socket) {
  const closed = socket.closed ? Promise.resolve() : once(socket, 'close');
  socket.destroy();
  await closed;
}

test('macOS voice availability fails closed on other desktop platforms', async () => {
  const { spawn, children } = fakeProbeSpawn();
  const { launch, sessions } = fakeLaunch();
  const manager = new MordeSpeechSessionManager('win32', '/helper/Morde Speech.app/Contents/MacOS/Morde Speech', spawn, { launch });
  assert.equal(await manager.available(), false);
  assert.equal(children.length, 0);
  assert.equal(sessions.length, 0);
});

test('native speech transcriptions stay scoped to the trusted owner and stop preserves final output', async () => {
  const { spawn } = fakeProbeSpawn();
  const { launch, sessions } = fakeLaunch();
  const manager = new MordeSpeechSessionManager('darwin', '/helper/Morde Speech.app/Contents/MacOS/Morde Speech', spawn, { launch });
  assert.equal(await manager.available(), true);

  const messages = [];
  const owner = { id: 7, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = sessions[0];
  await flush();
  assert.deepEqual(helper.commands, [{ command: 'start', locale: 'zh-CN' }]);

  assert.equal(await manager.stop({ ...owner }, sessionID), false);
  assert.equal(await manager.stop(owner, sessionID), true);
  const helperClosed = once(helper.socket, 'close');
  sendEvent(helper, { event: 'listening' });
  sendEvent(helper, { event: 'waveform', level: 3 });
  sendEvent(helper, { event: 'transcript', text: '你好，Morde。', final: true });
  sendEvent(helper, { event: 'stopped' });
  await flush();
  assert.equal(messages.length, 4);
  assert.deepEqual(messages.map(([, event]) => event.event), ['listening', 'waveform', 'transcript', 'stopped']);
  assert.equal(messages[0][1].sessionID, sessionID);
  assert.equal(messages[1][1].level, 1);
  assert.equal(messages[2][1].text, '你好，Morde。');
  assert.equal(messages[2][1].final, true);
  assert.equal(helper.commands.at(-1).command, 'stop');
  await helperClosed;
  const nextSessionID = await manager.start(owner, () => true);
  assert.notEqual(nextSessionID, sessionID);
  await destroySocket(sessions[1].socket);
});

test('cancel suppresses late transcripts and stops only its own session', async () => {
  const { spawn } = fakeProbeSpawn();
  const { launch, sessions } = fakeLaunch();
  const manager = new MordeSpeechSessionManager('darwin', '/helper/Morde Speech.app/Contents/MacOS/Morde Speech', spawn, { launch });
  assert.equal(await manager.available(), true);
  const messages = [];
  const owner = { id: 8, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = sessions[0];

  assert.equal(await manager.stop(owner, sessionID, true), true);
  sendEvent(helper, { event: 'transcript', text: 'late', final: true });
  assert.deepEqual(messages, []);
  await flush();
  assert.equal(helper.commands.at(-1).command, 'cancel');
  const helperClosed = once(helper.socket, 'close');
  await manager.stopOwner(owner);
  helper.socket.destroy();
  await helperClosed;
});

test('startup phases are private and a stalled phase reports unavailable and releases the session', async () => {
  const { spawn } = fakeProbeSpawn();
  const { launch, sessions } = fakeLaunch();
  const manager = new MordeSpeechSessionManager('darwin', '/helper/Morde Speech.app/Contents/MacOS/Morde Speech', spawn, {
    launch,
    stageTimeoutsMs: { microphone_permission: 20 },
  });
  const messages = [];
  const owner = { id: 9, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = sessions[0];
  sendEvent(helper, { event: 'stage', stage: 'microphone_permission' });
  await new Promise((resolve) => setTimeout(resolve, 40));

  assert.deepEqual(messages.map(([, event]) => event.event), ['error']);
  assert.equal(messages[0][1].sessionID, sessionID);
  assert.equal(messages[0][1].reason, 'startup_microphone_permission_timeout');
  const helperClosed = once(helper.socket, 'close');
  await manager.stopOwner(owner);
  helper.socket.destroy();
  await helperClosed;
});

test('helper errors mark voice unavailable, release the session and allow a retry', async () => {
  const { spawn } = fakeProbeSpawn();
  const { launch, sessions } = fakeLaunch();
  const manager = new MordeSpeechSessionManager('darwin', '/helper/Morde Speech.app/Contents/MacOS/Morde Speech', spawn, { launch });
  assert.equal(await manager.available(), true);
  const messages = [];
  const owner = { id: 10, isDestroyed: () => false, send: (...args) => messages.push(args) };
  const sessionID = await manager.start(owner, () => true);
  const helper = sessions[0];

  sendEvent(helper, { event: 'error', reason: 'microphone_permission_denied' });
  await flush();
  assert.deepEqual(messages.map(([, event]) => event.event), ['error']);
  assert.equal(messages[0][1].reason, 'microphone_permission_denied');
  const helperClosed = once(helper.socket, 'close');
  await manager.stopOwner(owner);
  helper.socket.destroy();
  await helperClosed;
  const retrySessionID = await manager.start(owner, () => true);
  assert.notEqual(retrySessionID, sessionID);
  await destroySocket(sessions[1].socket);
});
