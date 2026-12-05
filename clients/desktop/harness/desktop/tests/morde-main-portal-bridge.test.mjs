import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createRequire } from 'node:module';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
process.env.MORDE_TEST_PORTAL_ASSETS = fileURLToPath(new URL('./portal-fixture', import.meta.url));
const future = '2099-01-01T00:00:00Z';
const serviceInstanceID = '12345678-1234-4234-8234-123456789abc';
const auth = {
  origin: 'https://portal.example', serviceInstanceID, accountName: 'local-test', installationId: 'i1234567',
  clientCredential: 'local-client-credential', clientExpiresAt: future,
};
const capabilities = {
  service_instance_id: serviceInstanceID, api_version: '1', hub_version: null, event_version: null,
  minimum_client_version: null, supported_features: ['password_login', 'client_installations', 'ordered_client_login', 'workspace_sync', 'project_upload'],
  default_max_request_bytes: 1048576,
};
const host = {
  id: 'h1234567', owner_id: 'u1234567', name: 'Local test computer', url: 'https://host.example/', state: 'running', workspace_runtime_online: true,
  workspaces: [{ state: 'active', workspace: { id: 'w1234567', name: 'Default Workspace', state: 'ready' } }],
};
const json = (value, status = 200) => new Response(JSON.stringify(value && typeof value === 'object' && 'web_session_credential' in value && !('web_session_host_frame_source' in value) ? { ...value, web_session_host_frame_source: 'https://*.hosts.example.test' } : value), { status, headers: { 'content-type': 'application/json' } });
const portalStateKeys = ['projectMappings', 'syncCheckpoint', 'syncRecovery', 'syncState'];
const appURL = (h, path) => `${new URL(h.views[0].webContents.url).origin}${path}`;
const flushMain = async () => { for (let index = 0; index < 5; index++) await new Promise((resolve) => setImmediate(resolve)); };
function assertPortalProjectState(state) {
  assert.deepEqual(Object.keys(state).sort(), portalStateKeys);
  for (const key of ['accountName', 'origin', 'installationId', 'expiresAt', 'mappings', 'workspaceSync', 'liveSyncs', 'handoff', 'profileError', 'storageReady', 'view']) {
    assert.equal(Object.hasOwn(state, key), false, `Portal state must not expose ${key}`);
  }
  const serialized = JSON.stringify(state);
  for (const privateValue of ['local-client-credential', 'portal.example', 'i1234567', 'credentials.bin']) {
    assert.equal(serialized.includes(privateValue), false, `Portal state must not expose ${privateValue}`);
  }
}

function mockFetch(calls, notificationHandlers = {}) {
  globalThis.fetch = async (input, options = {}) => {
    const url = new URL(String(input));
    calls.push({ url: url.href, method: options.method ?? 'GET', body: options.body });
    if (url.pathname === '/api/capabilities') return json(capabilities);
    if (url.pathname === '/api/auth/client-web-session') return notificationHandlers.webSession?.() ?? json({ web_session_credential: 'local-web-session', web_session_expires_at: future });
    if (url.pathname === '/api/auth/client-logout') return new Response(null, { status: 204 });
    if (url.pathname === '/api/me') return json({ id: 'u1234567' });
    if (url.pathname === '/api/notifications/incremental') return notificationHandlers.incremental?.(url) ?? json({ items: [], cursor: 'baseline-cursor', has_more: false });
    if (url.pathname === '/api/notifications') return notificationHandlers.list?.(url) ?? json({ items: [], next_cursor: null });
    if (url.pathname === '/api/me/preferences') return json({ default_host_id: 'h1234567' });
    if (url.pathname === '/api/hosts') return json({ items: [host] });
    if (url.pathname === '/api/hosts/h1234567') return json(host);
    if (url.pathname === '/api/hosts/h1234567/sync-folders') return json({ items: [] });
    return json({ error: { code: 'not_found', message: 'local mock route missing' } }, 404);
  };
}

function harness({ checkpoint, assistantCache, portalLoadError, voiceWaveformEnabled = false, packaged = false, notificationSupported = true } = {}) {
  const root = mkdtempSync(join(tmpdir(), 'morde-p11-portal-'));
  const intervals = new Set();
  const intervalCallbacks = [];
  const originalSetInterval = globalThis.setInterval;
  globalThis.setInterval = (...args) => {
    const interval = originalSetInterval(...args);
    intervals.add(interval);
    intervalCallbacks.push(args[0]);
    return interval;
  };
  const userData = join(root, 'Morde Client');
  mkdirSync(userData, { recursive: true });
  writeFileSync(join(userData, 'credentials.bin'), JSON.stringify({ version: 2, credentials: auth }));
  if (assistantCache) {
    const profile = createHash('sha256').update(`${auth.origin}\0${auth.serviceInstanceID}\0${auth.accountName}\0${auth.installationId}`).digest('hex');
    writeFileSync(join(userData, `assistant-cache-${profile}.bin`), assistantCache);
  }
  if (checkpoint) {
    const profile = createHash('sha256').update(`${auth.origin}\0${auth.serviceInstanceID}\0${auth.accountName}\0${auth.installationId}`).digest('hex');
    writeFileSync(join(userData, `sync-checkpoint-${profile}.json`), JSON.stringify(checkpoint));
  }
  const handlers = new Map(), windows = [], views = [], partitions = [], appEvents = new Map(), menus = [];
  let nextContentsID = 1;
  let portalLoaded;
  const portalReady = new Promise((resolve) => { portalLoaded = resolve; });

  class FakeContents {
    id = nextContentsID++;
    events = new Map();
    messages = [];
    url = '';
    closed = false;
    mainFrame = {};
    on(name, fn) { this.events.set(name, fn); }
    setWindowOpenHandler(fn) { this.open = fn; }
    async loadURL(url) { this.url = url; if (this.isPortal) { portalLoaded(); if (portalLoadError) throw portalLoadError; } }
    getURL() { return this.url; }
    isDestroyed() { return this.closed; }
    focus() { this.focused = true; }
    close() { this.closed = true; this.events.get('destroyed')?.(); }
    send(...args) { this.messages.push(args); }
  }

  class FakeWindow {
    static getFocusedWindow() { return windows.find((window) => window.focused && !window.isDestroyed()) ?? null; }
    constructor(options) {
      this.options = options;
      this.events = new Map();
      this.webContents = options.webContents ?? new FakeContents();
      this.contentBounds = { x: 0, y: 0, width: 1120, height: 760 };
      this.contentView = {
        attached: [], addChildView: (view) => this.contentView.attached.push(view),
        removeChildView: (view) => { this.contentView.attached = this.contentView.attached.filter((item) => item !== view); },
      };
      this.minimized = false;
      windows.push(this);
    }
    on(name, fn) { this.events.set(name, fn); }
    once(name, fn) { this.events.set(name, fn); }
    async loadFile(path) { this.path = path; }
    async loadURL(url) { this.webContents.url = url; }
    show() { this.shown = true; }
    isFocused() { return Boolean(this.focused); }
    isMinimized() { return this.minimized; }
    restore() { this.minimized = false; this.restored = true; }
    getContentBounds() { return this.contentBounds; }
    getContentSize() { return [this.contentBounds.width, this.contentBounds.height]; }
    focus() { this.focused = true; }
    isDestroyed() { return this.destroyed ?? false; }
    close() { this.destroyed = true; this.events.get('closed')?.(); }
  }

  class FakeView {
    constructor(options) { this.options = options; this.webContents = new FakeContents(); this.webContents.isPortal = views.length === 0; views.push(this); }
    setBounds(bounds) { this.bounds = bounds; }
    setBorderRadius(radius) { this.borderRadius = radius; }
    setVisible(visible) { this.visible = visible; }
  }

  const fakeSession = { fromPartition(name) {
    const partition = {
      name, cookies: { values: [], async set(value) { this.values.push(value); } },
      webRequest: {
        onCompleted(_filter, fn) { this.completed = fn; },
        onHeadersReceived(_filter, fn) { this.headersReceived = fn; },
      },
      events: new Map(), on(event, fn) { this.events.set(event, fn); },
      setPermissionRequestHandler(fn) { this.permissionRequest = fn; },
      setPermissionCheckHandler(fn) { this.permissionCheck = fn; },
      async clearStorageData() { this.cleared = true; this.clearCount = (this.clearCount ?? 0) + 1; this.cookies.values = []; },
    };
    partitions.push(partition);
    return partition;
  } };
  const dialog = {
    showOpenDialog: async () => ({ canceled: true, filePaths: [] }),
    showMessageBox: async () => ({ response: 1 }),
  };
  const notifications = [];
  class FakeNotification {
    static isSupported() { return notificationSupported; }
    constructor(options) { this.options = options; this.events = new Map(); this.showCalls = 0; notifications.push(this); }
    on(name, listener) { this.events.set(name, listener); return this; }
    show() { this.showCalls++; }
    click() { this.events.get('click')?.(); }
    fail() { this.events.get('failed')?.(); }
  }
  const paths = { appData: root };
  const previousVoiceWaveformSetting = process.env.MORDE_ENABLE_VOICE_WAVEFORM;
  if (voiceWaveformEnabled) process.env.MORDE_ENABLE_VOICE_WAVEFORM = '1';
  else delete process.env.MORDE_ENABLE_VOICE_WAVEFORM;
  const electron = {
    app: {
      setName() {}, getPath: (key) => paths[key] ?? root, setPath: (key, path) => { paths[key] = path; },
      getLocale: () => 'en', getVersion: () => '0.1.0', requestSingleInstanceLock: () => true,
      isPackaged: packaged, whenReady: () => Promise.resolve(), on: (name, fn) => appEvents.set(name, fn), quit() {},
    },
    BrowserWindow: FakeWindow, WebContentsView: FakeView, net: {
      fetch: (...args) => globalThis.fetch(...args),
      request(options) {
        const listeners = new Map();
        return {
          on(name, listener) { listeners.set(name, listener); return this; },
          abort() {},
          end(body) {
            void globalThis.fetch(options.url, { method: options.method, headers: options.headers, body }).then((response) => {
              const responseHeaders = Object.fromEntries([...response.headers].map(([name, value]) => [name, [value]]));
              const setCookies = response.headers.getSetCookie?.();
              if (setCookies?.length) responseHeaders['set-cookie'] = setCookies;
              options.session.webRequest.headersReceived?.({ url: options.url, responseHeaders }, () => {});
              if (response.status >= 300 && response.status < 400 && response.headers.get('location')) {
                listeners.get('redirect')?.(response.status, options.method, response.headers.get('location'), responseHeaders);
              } else {
                listeners.get('response')?.({ statusCode: response.status, headers: responseHeaders });
              }
            }).catch((error) => listeners.get('error')?.(error));
          },
        };
      },
    }, session: fakeSession,
    ipcMain: { handle: (channel, fn) => handlers.set(channel, fn) }, dialog, Notification: FakeNotification,
    Menu: { buildFromTemplate: (template) => ({ template, popup: (options) => menus.push({ template, options }) }), setApplicationMenu() {} },
    safeStorage: {
      isEncryptionAvailable: () => true, getSelectedStorageBackend: () => 'test',
      encryptString: (value) => Buffer.from(value), decryptString: (value) => value.toString(),
    },
    shell: { openExternal: async () => undefined },
    Tray: class { setToolTip() {} setContextMenu() {} on() {} },
  };
  const Module = require('node:module');
  const originalLoad = Module._load;
  const entry = require.resolve('../out/morde-main.js');
  Module._load = function (request, parent, isMain) {
    if (request === 'electron') return electron;
    return originalLoad.call(this, request, parent, isMain);
  };
  delete require.cache[entry];
  try { require(entry); }
  finally {
    Module._load = originalLoad;
    if (previousVoiceWaveformSetting === undefined) delete process.env.MORDE_ENABLE_VOICE_WAVEFORM;
    else process.env.MORDE_ENABLE_VOICE_WAVEFORM = previousVoiceWaveformSetting;
  }

  return {
    root, userData, handlers, windows, views, partitions, appEvents, dialog, menus, notifications, BrowserWindow: FakeWindow,
    async ready() {
      let timeout;
      try {
        await Promise.race([portalReady, new Promise((_, reject) => {
          timeout = setTimeout(() => reject(new Error('Portal view did not load')), 5000);
        })]);
      } finally { clearTimeout(timeout); }
      await new Promise((resolve) => setImmediate(resolve));
    },
    invoke(channel, sender, args = [], senderFrame = sender.mainFrame) {
      return handlers.get(channel)({ sender, senderFrame }, ...args);
    },
    cleanup() {
      globalThis.setInterval = originalSetInterval;
      for (const interval of intervals) clearInterval(interval);
      delete require.cache[entry];
      rmSync(root, { recursive: true, force: true });
    },
    fireIntervals() { for (const callback of intervalCallbacks) callback(); },
  };
}

test('local data cache works on user pages while excluding foreign and embedded frames', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    const contents = JSON.stringify({ version: 1, savedAt: Date.now(), state: { mutations: [], queries: [] } });
    for (const path of ['/assistant', '/personal?section=memory', '/projects', '/goals?view=goals']) {
      portal.url = appURL(h, path);
      assert.deepEqual(await h.invoke('morde:portal-assistant-cache-write', portal, [contents]), { saved: true });
      assert.equal(await h.invoke('morde:portal-assistant-cache-read', portal), contents);
    }
    await assert.rejects(h.invoke('morde:portal-assistant-cache-read', portal, [], {}));
    portal.url = 'https://untrusted.example/personal';
    await assert.rejects(h.invoke('morde:portal-assistant-cache-read', portal));
    portal.url = appURL(h, '/__ch/wb/');
    await assert.rejects(h.invoke('morde:portal-assistant-cache-read', portal));
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('an authorized PC can open existing local data when session renewal is temporarily offline', async () => {
  const originalFetch = globalThis.fetch;
  let online = false;
  mockFetch([], { webSession: () => {
    if (!online) throw new TypeError('network unavailable');
    return json({ web_session_credential: 'local-web-session', web_session_expires_at: future });
  } });
  const cache = JSON.stringify({ version: 1, savedAt: Date.now(), state: { mutations: [], queries: [
    { queryKey: ['auth', 'me'], state: { data: { id: 'u1234567' } } },
  ] } });
  const h = harness({ assistantCache: cache });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    assert.match(portal.url, /\/assistant$/);
    assert.equal(await h.invoke('morde:portal-assistant-cache-read', portal), cache);
    assert.deepEqual(await h.invoke('morde:portal-session-state', portal), { connected: false });
    online = true;
    assert.deepEqual(await h.invoke('morde:open-assistant', h.windows[0].webContents), { opened: true });
    assert.deepEqual(await h.invoke('morde:portal-session-state', portal), { connected: true });
    assert.ok(portal.messages.some(([channel, value]) => channel === 'morde:portal-session-state' && value.connected === true));
    online = false;
    assert.deepEqual(await h.invoke('morde:open-assistant', h.windows[0].webContents), { opened: true });
    assert.deepEqual(await h.invoke('morde:portal-session-state', portal), { connected: false });
    assert.ok(h.windows[0].contentView.attached.includes(h.views[0]));
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('a rejected session does not open cached data', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([], { webSession: () => json({ error: { code: 'forbidden' } }, 403) });
  const cache = JSON.stringify({ version: 1, savedAt: Date.now(), state: { mutations: [], queries: [
    { queryKey: ['auth', 'me'], state: { data: { id: 'u1234567' } } },
  ] } });
  const h = harness({ assistantCache: cache });
  try {
    await flushMain();
    const state = await h.invoke('morde:state', h.windows[0].webContents);
    assert.equal(state.view, 'offline');
    assert.equal(h.views.length, 0);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('Portal text fields expose native editing commands in the context menu', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness();
  try {
    await h.ready();
    const listener = h.views[0].webContents.events.get('context-menu');
    assert.equal(typeof listener, 'function');
    const params = { isEditable: true, selectionText: '', editFlags: {
      canUndo: true, canRedo: false, canCut: true, canCopy: false, canPaste: true, canSelectAll: true,
    } };
    listener({}, params);
    const menu = h.menus.at(-1);
    assert.equal(menu.options.window, h.windows[0]);
    assert.deepEqual(menu.template.map(({ role, enabled }) => [role ?? 'separator', enabled]), [
      ['undo', true], ['redo', false], ['separator', undefined], ['cut', true], ['copy', false], ['paste', true], ['selectAll', true],
    ]);
    const menuCount = h.menus.length;
    listener({}, { ...params, isEditable: false });
    assert.equal(h.menus.length, menuCount);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('assistant page load failure leaves the authenticated client on its offline screen', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness({ portalLoadError: new Error('synthetic navigation failure') });
  try {
    await h.ready();
    const state = await h.invoke('morde:state', h.windows[0].webContents);
    assert.equal(state.authenticated, true);
    assert.equal(state.view, 'offline');
    assert.equal(h.windows[0].contentView.attached.length, 0);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('speech microphone permission requires an explicit recording and keeps the clipboard gate', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    const partition = h.partitions.find((item) => item.name.startsWith('persist:morde-user-'));
    const origin = new URL(portal.url).origin;
    const audio = { requestingUrl: portal.url, isMainFrame: true, mediaType: 'audio', mediaTypes: ['audio'] };
    assert.equal(partition.permissionCheck(portal, 'media', origin, audio), false);
    assert.equal(partition.permissionCheck(portal, 'media', origin), false);
    let missingDetailsAllowed;
    partition.permissionRequest(portal, 'media', (allowed) => { missingDetailsAllowed = allowed; });
    assert.equal(missingDetailsAllowed, false);
    const token = await h.invoke('morde:voice-recording-begin', portal);
    assert.match(token, /^[0-9a-f-]{36}$/i);
    assert.equal(partition.permissionCheck(portal, 'media', origin, audio), true);
    let microphoneAllowed;
    partition.permissionRequest(portal, 'media', (allowed) => { microphoneAllowed = allowed; }, audio);
    assert.equal(microphoneAllowed, true);
    assert.equal(partition.permissionCheck(portal, 'media', origin, audio), false, 'the default recording lease only covers speech recognition');

    assert.equal(partition.permissionCheck(portal, 'clipboard-sanitized-write', origin, { requestingUrl: portal.url, isMainFrame: true }), true);
    let clipboardAllowed;
    partition.permissionRequest(portal, 'clipboard-sanitized-write', (allowed) => { clipboardAllowed = allowed; }, {});
    assert.equal(clipboardAllowed, true);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('native speech capability is read-only and voice controls stay on the trusted Assistant frame', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    const available = await h.invoke('morde:voice-recognition-available', portal);
    assert.equal(typeof available, 'boolean');
    assert.deepEqual(await h.invoke('morde:voice-recognition-stop', portal, ['missing-session']), { stopped: false });
    assert.deepEqual(await h.invoke('morde:voice-recognition-cancel', portal, ['missing-session']), { stopped: false });
    const partition = h.partitions.find((item) => item.name.startsWith('persist:morde-user-'));
    const origin = new URL(portal.url).origin;
    assert.equal(partition.permissionCheck(portal, 'media', origin, { requestingUrl: portal.url, isMainFrame: true, mediaType: 'audio' }), false);

    await assert.rejects(h.invoke('morde:voice-recognition-available', h.windows[0].webContents), /Invalid Morde Assistant voice recognition context/);
    await assert.rejects(h.invoke('morde:voice-recognition-start', h.windows[0].webContents, ['zh-CN']), /Invalid Morde Assistant voice recognition context/);
    portal.url = `${origin}/projects`;
    await assert.rejects(h.invoke('morde:voice-recognition-start', portal, ['zh-CN']), /Invalid Morde Assistant voice recognition context/);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('voice waveform grants one audio-only request to the trusted Assistant main frame', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness({ voiceWaveformEnabled: true });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    const partition = h.partitions.find((item) => item.name.startsWith('persist:morde-user-'));
    const origin = new URL(portal.url).origin;
    const frame = { requestingUrl: portal.url, isMainFrame: true, mediaType: 'audio', mediaTypes: ['audio'] };
    const token = await h.invoke('morde:voice-recording-begin', portal);
    assert.match(token, /^[0-9a-f-]{36}$/i);
    assert.equal(partition.permissionCheck(portal, 'media', origin, frame), true);
    let microphoneAllowed;
    partition.permissionRequest(portal, 'media', (allowed) => { microphoneAllowed = allowed; }, frame);
    assert.equal(microphoneAllowed, true);
    assert.equal(partition.permissionCheck(portal, 'media', origin, frame), true, 'the enabled waveform gets a second audio-only permission');
    let waveformAllowed;
    partition.permissionRequest(portal, 'media', (allowed) => { waveformAllowed = allowed; }, frame);
    assert.equal(waveformAllowed, true);
    assert.equal(partition.permissionCheck(portal, 'media', origin, frame), false);
    assert.deepEqual(await h.invoke('morde:voice-recording-end', portal, [token]), { released: false });

    const secondToken = await h.invoke('morde:voice-recording-begin', portal);
    const camera = { ...frame, mediaType: 'video', mediaTypes: ['video'] };
    assert.equal(partition.permissionCheck(portal, 'media', origin, camera), false);
    let cameraAllowed;
    partition.permissionRequest(portal, 'media', (allowed) => { cameraAllowed = allowed; }, camera);
    assert.equal(cameraAllowed, false);

    await h.invoke('morde:voice-recording-begin', portal);
    const mixedMedia = { ...frame, mediaTypes: ['audio', 'video'] };
    let mixedMediaAllowed;
    partition.permissionRequest(portal, 'media', (allowed) => { mixedMediaAllowed = allowed; }, mixedMedia);
    assert.equal(mixedMediaAllowed, false);
    assert.equal(partition.permissionCheck(portal, 'display-capture', origin, frame), false);
    let displayCaptureAllowed;
    partition.permissionRequest(portal, 'display-capture', (allowed) => { displayCaptureAllowed = allowed; }, frame);
    assert.equal(displayCaptureAllowed, false);

    assert.deepEqual(await h.invoke('morde:voice-recording-end', portal, [secondToken], {}), { released: false });
    await assert.rejects(h.invoke('morde:voice-recording-begin', portal, [], {}), /Invalid Morde Assistant recording context/);
    portal.url = `${origin}/projects`;
    await assert.rejects(h.invoke('morde:voice-recording-begin', portal), /Invalid Morde Assistant recording context/);
    assert.equal(partition.permissionCheck(portal, 'media', origin, frame), false);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('Codex dialogs use the correct overload with or without a parent window', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/codex');
    for (const withParent of [true, false]) {
      h.windows[0].destroyed = !withParent;
      const opened = [], confirmations = [];
      h.dialog.showOpenDialog = async (...args) => {
        opened.push(args);
        return opened.length === 1 ? { canceled: false, filePaths: [h.root] } : { canceled: true, filePaths: [] };
      };
      h.dialog.showMessageBox = async (...args) => { confirmations.push(args); return { response: 0 }; };
      await h.invoke('morde:codex-add-profile', portal);
      await h.invoke('morde:codex-authorize-profile', portal, ['profile-a', ['read', 'live']]);
      await h.invoke('morde:codex-revoke-profile', portal, ['profile-a']);
      assert.deepEqual(opened.map((args) => args.at(-1).properties), [['openDirectory'], ['openFile']]);
      for (const args of [...opened, ...confirmations]) {
        assert.equal(args.length, withParent ? 2 : 1);
        if (withParent) assert.equal(args[0], h.windows[0]);
      }
      assert.equal(confirmations.length, 2);
    }
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('Portal bridge requires the current trusted top-level route and returns only empty-folder metadata', async () => {
  const originalFetch = globalThis.fetch;
  const Sync = require('../out/morde-sync.js').MordeSync;
  const originalFingerprint = Sync.prototype.projectFingerprint;
  Sync.prototype.projectFingerprint = async () => 'a'.repeat(64);
  const calls = [];
  mockFetch(calls);
  const h = harness();
  const selectedRoot = mkdtempSync(join(process.cwd(), '.morde-p11-empty-project-'));
  const selectedDirectory = join(selectedRoot, 'empty-project');
  mkdirSync(selectedDirectory);
  try {
    await h.ready();
    const portal = h.views[0];
    assert.equal(portal.options.webPreferences.sandbox, true);
    assert.equal(portal.options.webPreferences.nodeIntegration, false);
    assert.equal(portal.options.webPreferences.additionalArguments.at(-1), '--morde-preload-mode=portal');
    assert.match(portal.options.webPreferences.preload, /morde-preload\.js$/);

    portal.webContents.url = appURL(h, '/hosts#host-h1234567');
    await assert.rejects(h.invoke('morde:portal-legacy-state', portal.webContents), /Invalid Portal window or route/);
    await assert.rejects(h.invoke('morde:portal-state', portal.webContents), /Invalid Portal window or route/);
    portal.webContents.url = appURL(h, '/hosts');
    await assert.rejects(h.invoke('morde:portal-project-upload-targets', portal.webContents), /Invalid Portal window or route/);
    await assert.rejects(h.invoke('morde:portal-project-local-status', portal.webContents, ['invalid']), /Invalid Portal window or route/);
    portal.webContents.url = `${new URL(h.views[0].webContents.url).origin}/hosts?sync=1&next=/assistant`;
    await assert.rejects(h.invoke('morde:portal-state', portal.webContents), /Invalid Portal window or route/);
    portal.webContents.url = appURL(h, '/hosts/sync?host=h1234567');
    const state = await h.invoke('morde:portal-state', portal.webContents);
    assertPortalProjectState(state);
    assert.deepEqual(state, { projectMappings: [], syncState: 'idle', syncCheckpoint: null, syncRecovery: null });
    portal.webContents.url = appURL(h, '/hosts?sync=1&host=h1234567');
    assertPortalProjectState(await h.invoke('morde:portal-state', portal.webContents));
    const mainState = await h.invoke('morde:state', h.windows[0].webContents);
    assert.equal(mainState.authenticated, true);
    assert.equal(mainState.accountName, auth.accountName);
    assert.equal(mainState.origin, auth.origin);
    await assert.rejects(h.invoke('morde:portal-state', h.windows[0].webContents), /Invalid Portal window or route/);
    await assert.rejects(h.invoke('morde:portal-state', portal.webContents, [], {}), /Invalid Portal window or route/);
    portal.webContents.url = `${new URL(h.views[0].webContents.url).origin}/assistant`;
    await assert.rejects(h.invoke('morde:portal-state', portal.webContents), /Invalid Portal window or route/);
    portal.webContents.url = appURL(h, '/workspaces?host=h1234567');
    await assert.rejects(h.invoke('morde:portal-legacy-state', portal.webContents), /Invalid Portal window or route/);
    portal.webContents.url = appURL(h, '/hosts/sync?host=h1234567');

    const legacy = await h.invoke('morde:portal-legacy-state', portal.webContents);
    assert.deepEqual(legacy, { mappings: [], syncState: 'idle', checkpoint: null, nodeState: 'stopped', safetyCopiesAvailable: true });
    await assert.rejects(h.invoke('morde:portal-legacy-stop', portal.webContents, ['w1234567']), /当前没有可停止的旧版同步/);
    await assert.rejects(h.invoke('morde:portal-legacy-resume', portal.webContents, ['w1234567']), /旧版同步恢复点已变化/);
    await assert.rejects(h.invoke('morde:portal-preserved-restore', portal.webContents, ['w1234567', '../bad']), /Invalid safety-copy ID/);
    h.dialog.showMessageBox = async () => ({ response: 0 });
    assert.deepEqual(await h.invoke('morde:portal-preserved-restore', portal.webContents, ['w1234567', 'a'.repeat(32)]), { cancelled: true });

    const targets = await h.invoke('morde:portal-project-upload-targets', portal.webContents);
    assert.deepEqual(targets.map(({ hostId, workspaceId }) => ({ hostId, workspaceId })), [{ hostId: 'h1234567', workspaceId: 'w1234567' }]);
    assert.equal(calls.every((call) => new URL(call.url).origin === auth.origin), true, 'all network calls are replaced with this test’s local fetch stub');

    h.dialog.showOpenDialog = async () => ({ canceled: false, filePaths: [selectedDirectory] });
    portal.webContents.url = appURL(h, '/hosts/sync?host=h1234567');
    const selection = await h.invoke('morde:portal-project-select-directory', portal.webContents, ['h1234567', 'w1234567']);
    assert.deepEqual(selection, {
      selectionID: selection.selectionID, hostId: 'h1234567', workspaceId: 'w1234567',
      projectName: 'empty-project', directoryName: 'empty-project',
    });
    assert.equal(JSON.stringify(selection).includes(selectedDirectory), false);
    assert.deepEqual(await h.invoke('morde:portal-project-local-status', portal.webContents, [selection.selectionID]), { state: 'pending' });
    const pushedState = portal.webContents.messages.filter(([channel]) => channel === 'morde:portal-state').at(-1)?.[1];
    assertPortalProjectState(pushedState);
    assert.equal(pushedState.projectMappings.length, 1);
    assert.deepEqual(pushedState.projectMappings[0], {
      selectionID: selection.selectionID, hostId: 'h1234567', workspaceId: 'w1234567',
      projectName: 'empty-project', directoryName: 'empty-project',
    });
    assert.equal(JSON.stringify(pushedState).includes(selectedDirectory), false);
    await assert.rejects(
      h.invoke('morde:portal-project-upload', portal.webContents, ['00000000-0000-4000-8000-000000000000', 'empty-project']),
      /先选择本机项目文件夹/,
    );
    await assert.rejects(h.invoke('morde:portal-project-stop', portal.webContents, [selection.selectionID]), /当前没有可停止的项目同步/);
    portal.webContents.url = `${new URL(h.views[0].webContents.url).origin}/assistant`;
    await assert.rejects(h.invoke('morde:portal-project-stop', portal.webContents, [selection.selectionID]), /Invalid Portal window or route/);
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.includes('/sync/')), false);
  } finally {
    Sync.prototype.projectFingerprint = originalFingerprint;
    globalThis.fetch = originalFetch;
    h.cleanup();
    rmSync(selectedRoot, { recursive: true, force: true });
  }
});

test('desktop completion reminders baseline, filter, deduplicate, suppress foreground delivery, and persist opt-out', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls, {
    incremental: (url) => {
      const cursor = url.searchParams.get('cursor');
      if (!cursor) return json({ items: [{ id: 'n0000001', kind: 'completed', summary: 'historic task detail' }], cursor: 'baseline-cursor', has_more: false });
      if (cursor === 'baseline-cursor') return json({ items: [
        { id: 'n0000002', kind: 'failed' }, { id: 'n0000003', kind: 'completed', summary: 'private task title' },
      ], cursor: 'cursor-one', has_more: false });
      if (cursor === 'cursor-one') return json({ items: [{ id: 'n0000003', kind: 'completed', summary: 'duplicate detail' }], cursor: 'cursor-two', has_more: false });
      if (cursor === 'cursor-two') return json({ items: [{ id: 'n0000004', kind: 'completed' }], cursor: 'cursor-three', has_more: false });
      if (cursor === 'cursor-three') return json({ items: [{ id: 'n0000005', kind: 'completed' }], cursor: 'cursor-four', has_more: false });
      return json({ items: [], cursor: 'cursor-four', has_more: false });
    },
  });
  const h = harness({ packaged: true });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/settings');
    assert.deepEqual(await h.invoke('morde:desktop-notification-settings', portal), { enabled: false });
    assert.equal(calls.some((call) => new URL(call.url).pathname === '/api/notifications/incremental'), false,
      'default off must not start an incremental poll');
    await assert.rejects(h.invoke('morde:desktop-notification-settings', h.windows[0].webContents), /Invalid Morde account settings window/);

    assert.deepEqual(await h.invoke('morde:desktop-notification-toggle', portal, [true]), { enabled: true });
    await flushMain();
    const incrementalCalls = () => calls.filter((call) => new URL(call.url).pathname === '/api/notifications/incremental');
    assert.equal(incrementalCalls().length, 1);
    assert.equal(new URL(incrementalCalls()[0].url).searchParams.has('cursor'), false, 'first enable must establish an empty-history baseline');
    assert.equal(h.notifications.length, 0, 'baseline response items must never trigger historical popups');

    h.windows[0].focused = false;
    h.fireIntervals();
    await flushMain();
    assert.equal(h.notifications.length, 1, 'only the completion item should be delivered');
    assert.deepEqual(h.notifications[0].options, { title: 'Morde', body: 'A task has completed' });
    h.notifications[0].fail();
    assert.equal(h.notifications[0].showCalls, 1, 'an OS failure must not retry or trigger another Electron delivery');

    h.fireIntervals();
    await flushMain();
    assert.equal(h.notifications.length, 1, 'a repeated notification ID must be deduplicated');

    h.windows[0].focused = true;
    h.fireIntervals();
    await flushMain();
    assert.equal(h.notifications.length, 1, 'a completion received while the client is foregrounded must not pop');

    h.windows[0].focused = false;
    const auxiliaryWindow = new h.BrowserWindow({ title: 'morde-pc · Host' });
    auxiliaryWindow.focused = true;
    h.fireIntervals();
    await flushMain();
    assert.equal(h.notifications.length, 1, 'a focused Morde auxiliary window must suppress a system popup too');

    assert.deepEqual(await h.invoke('morde:desktop-notification-toggle', portal, [false]), { enabled: false });
    const callsAfterOptOut = incrementalCalls().length;
    h.fireIntervals();
    await flushMain();
    assert.equal(incrementalCalls().length, callsAfterOptOut, 'opt-out must stop polling');
    assert.deepEqual(await h.invoke('morde:desktop-notification-settings', portal), { enabled: false });
    auxiliaryWindow.focused = false;
    auxiliaryWindow.close();
    h.windows[0].focused = false;
    h.notifications[0].click();
    await flushMain();
    assert.equal(h.windows[0].focused, true, 'clicking a notice should only bring the authenticated Assistant window forward');
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('an expired cursor baselines before reconciliation and still delivers a completion arriving in between', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  let baselineCount = 0;
  let cursorCount = 0;
  let listCount = 0;
  mockFetch(calls, {
    incremental: (url) => {
      if (!url.searchParams.has('cursor')) {
        baselineCount++;
        return json({ items: [], cursor: `baseline-${baselineCount}`, has_more: false });
      }
      cursorCount++;
      if (url.searchParams.get('cursor') === 'baseline-1') return json({ error: { code: 'event_cursor_expired' } }, 409);
      assert.equal(url.searchParams.get('cursor'), 'baseline-2', 'recovery polling must start from the newly saved cursor');
      return json({ items: [{ id: 'n0000007', kind: 'completed' }], cursor: 'after-recovery-completion', has_more: false });
    },
    list: () => {
      listCount++;
      return json({ items: [{ id: 'n0000007', kind: 'completed', summary: 'completion committed after baseline' }], next_cursor: null });
    },
  });
  const h = harness({ packaged: true });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/settings');
    await h.invoke('morde:desktop-notification-toggle', portal, [true]);
    await flushMain();
    h.windows[0].focused = false;
    h.fireIntervals();
    await flushMain();

    const requestPath = (call) => new URL(call.url).pathname;
    const listIndex = calls.findIndex((call) => requestPath(call) === '/api/notifications');
    const freshBaselineIndex = calls.findIndex((call) => requestPath(call) === '/api/notifications/incremental' &&
      !new URL(call.url).searchParams.has('cursor') && calls.indexOf(call) > 0);
    const recoveryDrainIndex = calls.findIndex((call) => requestPath(call) === '/api/notifications/incremental' &&
      new URL(call.url).searchParams.get('cursor') === 'baseline-2');
    assert.ok(freshBaselineIndex >= 0 && freshBaselineIndex < listIndex,
      'the replacement cursorless baseline must be saved before scanning the existing list');
    assert.ok(listIndex >= 0 && listIndex < recoveryDrainIndex,
      `list IDs must be collected before incremental reconciliation (${calls.map((call) => `${requestPath(call)}?${new URL(call.url).searchParams}`).join(' | ')})`);
    assert.equal(listCount, 1);
    assert.equal(calls.some((call) => requestPath(call) === '/api/notifications'), true,
      'expired cursors must reconcile through the existing notification list');
    assert.equal(cursorCount, 2);
    assert.equal(baselineCount, 2, 'an expired cursor must be replaced with a new cursorless baseline');
    assert.equal(h.notifications.length, 1,
      'a completion present in the list after baseline must still be delivered from the incremental stream');
    assert.deepEqual(h.notifications[0].options, { title: 'Morde', body: 'A task has completed' });
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('a late old-account completion is discarded after sign-out', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  let resolvePending;
  mockFetch(calls, {
    incremental: (url) => {
      if (!url.searchParams.has('cursor')) return json({ items: [], cursor: 'baseline-cursor', has_more: false });
      return new Promise((resolve) => { resolvePending = resolve; });
    },
  });
  const h = harness({ packaged: true });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/settings');
    await h.invoke('morde:desktop-notification-toggle', portal, [true]);
    await flushMain();
    h.windows[0].focused = false;
    h.fireIntervals();
    await flushMain();
    assert.equal(typeof resolvePending, 'function', 'the incremental response should be in flight');

    await h.invoke('morde:logout', h.windows[0].webContents);
    resolvePending(json({ items: [{ id: 'n0000005', kind: 'completed' }], cursor: 'late-cursor', has_more: false }));
    await flushMain();
    assert.equal(h.notifications.length, 0, 'a response from a revoked account must never reach Electron Notification');
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('unsupported native notifications remain an in-app-only fallback', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls, {
    incremental: (url) => url.searchParams.has('cursor')
      ? json({ items: [{ id: 'n0000006', kind: 'completed' }], cursor: 'after-completion', has_more: false })
      : json({ items: [], cursor: 'baseline-cursor', has_more: false }),
  });
  const h = harness({ packaged: true, notificationSupported: false });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/settings');
    await h.invoke('morde:desktop-notification-toggle', portal, [true]);
    await flushMain();
    h.fireIntervals();
    await flushMain();
    assert.equal(h.notifications.length, 0);
    assert.equal(calls.some((call) => new URL(call.url).searchParams.get('cursor') === 'baseline-cursor'), true,
      'the opted-in cursor advances while the existing in-app notification list remains the fallback');
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('an unpackaged development build does not invoke Electron Notification', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls, {
    incremental: (url) => url.searchParams.has('cursor')
      ? json({ items: [{ id: 'n0000008', kind: 'completed' }], cursor: 'after-completion', has_more: false })
      : json({ items: [], cursor: 'baseline-cursor', has_more: false }),
  });
  const h = harness({ packaged: false, notificationSupported: true });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/settings');
    await h.invoke('morde:desktop-notification-toggle', portal, [true]);
    await flushMain();
    h.fireIntervals();
    await flushMain();
    assert.equal(h.notifications.length, 0);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('project upload rejects path-escaping and reserved project names before remote requests', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls);
  const h = harness();
  const selectedRoot = mkdtempSync(join(process.cwd(), '.morde-project-name-guard-'));
  const selectedDirectory = join(selectedRoot, 'local-project');
  mkdirSync(selectedDirectory);
  try {
    await h.ready();
    const portal = h.views[0];
    portal.webContents.url = appURL(h, '/hosts/sync?host=h1234567');
    h.dialog.showOpenDialog = async () => ({ canceled: false, filePaths: [selectedDirectory] });
    const selection = await h.invoke('morde:portal-project-select-directory', portal.webContents, ['h1234567', 'w1234567']);

    calls.length = 0;
    const invalidNames = ['../escape', 'nested/project', 'CON', 'trailing.', 'x'.repeat(121)];
    for (const projectName of invalidNames) {
      await assert.rejects(
        h.invoke('morde:portal-project-upload', portal.webContents, [selection.selectionID, projectName]),
        /项目名必须是一个有效的目录名|项目名是系统保留名称/,
        `project name ${JSON.stringify(projectName)} must be rejected`,
      );
    }
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.endsWith('/sync-folders')), false,
      'invalid names must not register a cloud folder');
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.includes('/sync-sessions')), false,
      'invalid names must not create an upload session');
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
    rmSync(selectedRoot, { recursive: true, force: true });
  }
});

test('cancelling the native project upload confirmation never registers or starts a sync session', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls);
  const h = harness();
  const selectedRoot = mkdtempSync(join(process.cwd(), '.morde-u13-cancel-project-'));
  const selectedDirectory = join(selectedRoot, 'empty-project');
  mkdirSync(selectedDirectory);
  try {
    await h.ready();
    const portal = h.views[0];
    portal.webContents.url = appURL(h, '/hosts/sync?host=h1234567');
    h.dialog.showOpenDialog = async () => ({ canceled: false, filePaths: [selectedDirectory] });
    const selection = await h.invoke('morde:portal-project-select-directory', portal.webContents, ['h1234567', 'w1234567']);

    let confirmation;
    h.dialog.showMessageBox = async (_window, options) => { confirmation = options; return { response: 1 }; };
    const result = await h.invoke('morde:portal-project-upload', portal.webContents, [selection.selectionID, 'empty-project']);

    assert.deepEqual(result, { cancelled: true });
    assert.equal(confirmation.title, '单向上传项目文件夹');
    assert.deepEqual(confirmation.buttons, ['上传项目', '取消']);
    assert.match(confirmation.message, /Local test computer.*empty-project/);
    assert.match(confirmation.detail, /目标路径：~\/workspace\/project\/empty-project/);
    assert.match(confirmation.detail, /云端变化不会下载到本机/);
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.endsWith('/sync-folders')), false);
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.includes('/sync-sessions')), false);
    const state = await h.invoke('morde:portal-state', portal.webContents);
    assert.equal(state.projectMappings.length, 1, 'cancellation keeps the local selection for a later explicit attempt');
    assert.equal(state.syncCheckpoint, null, 'cancellation does not create a recovery point');
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
    rmSync(selectedRoot, { recursive: true, force: true });
  }
});

test('legacy checkpoint recovery requires confirmation and the same trusted page afterward', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls);
  const h = harness({ checkpoint: { serviceInstanceID, installationId: auth.installationId, workspaceId: 'w1234567',
    directory: '/tmp/synthetic-project', dev: '1', ino: '1', mode: 'upload', scope: ['notes'], idempotencyKey: 'synthetic-checkpoint' } });
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/hosts/sync');
    assert.deepEqual((await h.invoke('morde:portal-legacy-state', portal)).checkpoint,
      { workspaceId: 'w1234567', mode: 'upload', scope: ['notes'] });
    h.dialog.showMessageBox = async () => ({ response: 0 });
    assert.deepEqual(await h.invoke('morde:portal-legacy-resume', portal, ['w1234567']), { cancelled: true });
    h.dialog.showMessageBox = async () => { portal.url = `${new URL(h.views[0].webContents.url).origin}/assistant`; return { response: 1 }; };
    await assert.rejects(h.invoke('morde:portal-legacy-resume', portal, ['w1234567']), /账号、页面或同步恢复点已变化/);
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.includes('/sync/')), false);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('Portal project upload rejects a replaced empty directory before registering or uploading it', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls);
  const h = harness();
  const selectedRoot = mkdtempSync(join(process.cwd(), '.morde-p11-replaced-project-'));
  const selectedDirectory = join(selectedRoot, 'empty-project');
  const movedDirectory = join(selectedRoot, 'original-empty-project');
  mkdirSync(selectedDirectory);
  try {
    await h.ready();
    const portal = h.views[0];
    portal.webContents.url = appURL(h, '/hosts/sync?host=h1234567');
    h.dialog.showOpenDialog = async () => ({ canceled: false, filePaths: [selectedDirectory] });
    const selection = await h.invoke('morde:portal-project-select-directory', portal.webContents, ['h1234567', 'w1234567']);
    assert.equal(selection.projectName, 'empty-project');

    renameSync(selectedDirectory, movedDirectory);
    mkdirSync(selectedDirectory);
    h.dialog.showMessageBox = async () => ({ response: 0 });

    await assert.rejects(
      h.invoke('morde:portal-project-upload', portal.webContents, [selection.selectionID, 'empty-project']),
      /项目文件夹身份已变化，请重新选择/,
    );
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.endsWith('/sync-folders')), false,
      'a changed local directory must be rejected before registering a remote folder');
    assert.equal(calls.some((call) => call.method === 'POST' && new URL(call.url).pathname.includes('/sync-sessions')), false,
      'a changed local directory must never start an upload session');
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
    rmSync(selectedRoot, { recursive: true, force: true });
  }
});

test('returnToPortalHosts is limited to the verified Host Workbench top frame', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls);
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0];
    const returnHandler = h.handlers.get('morde:return-to-portal-hosts');
    await assert.rejects(returnHandler({ sender: h.windows[0].webContents, senderFrame: h.windows[0].webContents.mainFrame }), /Invalid Host Workbench window/);
    await assert.rejects(returnHandler({ sender: portal.webContents, senderFrame: portal.webContents.mainFrame }), /Invalid Host Workbench window/);

    const popup = portal.webContents.open({ url: appURL(h, '/host-entry/h1234567') });
    assert.equal(popup.action, 'allow');
    const hostContents = new portal.webContents.constructor();
    popup.createWindow({ webContents: hostContents, webPreferences: { additionalArguments: ['--existing-arg'] } });
    const hostWindow = h.windows.at(-1);
    Object.defineProperty(hostWindow, 'webContents', {
      configurable: true,
      get() {
        if (hostWindow.destroyed) throw new Error('Object has been destroyed');
        return hostContents;
      },
    });
    assert.equal(hostWindow.options.webPreferences.sandbox, true);
    assert.equal(hostWindow.options.webPreferences.nodeIntegration, false);
    assert.match(hostWindow.options.webPreferences.preload, /morde-preload\.js$/);
    assert.deepEqual(hostWindow.options.webPreferences.additionalArguments, ['--existing-arg', '--morde-preload-mode=host-workbench']);

    const navigate = hostContents.events.get('will-navigate');
    let prevented = false;
    navigate({ preventDefault() { prevented = true; } }, 'https://host.example/__ch/auth?t=local-test-ticket');
    await new Promise((resolve) => setImmediate(resolve));
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(hostContents.url, 'https://host.example/__ch/auth?t=local-test-ticket');
    prevented = false;
    navigate({ preventDefault() { prevented = true; } }, 'https://host.example/__ch/wb/?tab=workspace');
    assert.equal(prevented, false, 'the gateway can open its standalone Workbench route');
    hostContents.url = 'https://host.example/__ch/wb/?tab=workspace';

    await assert.rejects(returnHandler({ sender: hostContents, senderFrame: {} }), /Invalid Host Workbench window/);
    hostContents.url = 'https://host.example/__ch/wb/?task_id=q1234567';
    await assert.rejects(returnHandler({ sender: hostContents, senderFrame: hostContents.mainFrame }), /not on a trusted page/);
    hostContents.url = 'https://evil.example/__ch/wb/';
    await assert.rejects(returnHandler({ sender: hostContents, senderFrame: hostContents.mainFrame }), /not on a trusted page/);

    hostContents.url = 'https://host.example/__ch/wb/';
    const mainWindow = h.windows[0];
    for (const [index, event] of ['resize', 'maximize', 'unmaximize', 'restore', 'enter-full-screen', 'leave-full-screen'].entries()) {
      const bounds = { x: 0, y: 0, width: 1440 + index * 10, height: 900 + index * 10 };
      mainWindow.contentBounds = bounds;
      mainWindow.events.get(event)();
      assert.deepEqual(portal.bounds, bounds, `WebContentsView must follow ${event}`);
    }
    assert.equal(mainWindow.options.frame, true, 'the desktop window uses native OS caption controls');

    const restoredBounds = { x: 0, y: 0, width: 1680, height: 1050 };
    mainWindow.contentBounds = restoredBounds;
    mainWindow.minimized = true;
    mainWindow.shown = false;
    assert.deepEqual(await returnHandler({ sender: hostContents, senderFrame: hostContents.mainFrame }), { returned: true });
    assert.equal(hostWindow.isDestroyed(), true);
    assert.deepEqual(portal.bounds, restoredBounds, 'returning to an already attached view refreshes its bounds');
    assert.equal(mainWindow.restored, true, 'returning from a Host Workbench restores a minimized desktop window');
    assert.equal(mainWindow.shown, true, 'returning from a Host Workbench shows a hidden desktop window');
    assert.equal(mainWindow.focused, true);
    assert.equal(mainWindow.contentView.attached.includes(portal), true);
    await assert.rejects(returnHandler({ sender: hostContents, senderFrame: hostContents.mainFrame }), /Invalid Host Workbench window/);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('task observation windows do not inherit a desktop preload or bridge mode', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  mockFetch(calls);
  const h = harness();
  try {
    await h.ready();
    const popup = h.views[0].webContents.open({ url: 'about:blank', frameName: 'morde-task-observation' });
    assert.equal(popup.action, 'allow');
    popup.createWindow({ webPreferences: { additionalArguments: ['--caller-arg'] } });
    const observationWindow = h.windows.at(-1);
    assert.equal(observationWindow.options.webPreferences.preload, undefined);
    assert.deepEqual(observationWindow.options.webPreferences.additionalArguments, []);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('MCP OAuth windows use a dedicated HTTPS-only popup guard', async () => {
  const originalFetch = globalThis.fetch;
  mockFetch([]);
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    assert.equal(portal.open({ url: 'about:blank', frameName: '_blank' }).action, 'deny');

    const popup = portal.open({ url: 'about:blank', frameName: 'morde-mcp-oauth' });
    assert.equal(popup.action, 'allow');
    const oauthContents = popup.createWindow({ webPreferences: { preload: 'untrusted.js', additionalArguments: ['--untrusted'] } });
    const oauthWindow = h.windows.at(-1);
    assert.equal(oauthWindow.options.title, 'morde-pc · OAuth');
    assert.equal(oauthWindow.options.webPreferences.preload, undefined);
    assert.deepEqual(oauthWindow.options.webPreferences.additionalArguments, []);
    assert.equal(oauthWindow.options.webPreferences.session, h.partitions[0]);

    let prevented = false;
    const navigate = oauthContents.events.get('will-navigate');
    navigate({ preventDefault() { prevented = true; } }, 'https://oauth.example.test/authorize');
    assert.equal(prevented, false);
    prevented = false;
    navigate({ preventDefault() { prevented = true; } }, 'http://oauth.example.test/authorize');
    assert.equal(prevented, true);

    const redirect = oauthContents.events.get('will-redirect');
    prevented = false;
    redirect({ preventDefault() { prevented = true; } }, 'https://portal.example/api/mcp/oauth/callback');
    assert.equal(prevented, false);
    prevented = false;
    redirect({ preventDefault() { prevented = true; } }, 'about:blank');
    assert.equal(prevented, true);
    assert.deepEqual(oauthContents.open({ url: 'https://evil.example.test' }), { action: 'deny' });
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('native Workbench exchange keeps the ticket and strict cookie in an isolated same-window view', async () => {
  const originalFetch = globalThis.fetch;
  const calls = [];
  const nonce = 'B'.repeat(32);
  const ticket = 'A'.repeat(43);
  const exchangeTarget = `https://host.example/__ch/wb/?embed=1&embed_nonce=${nonce}&tab=browser`;
  globalThis.fetch = async (input, options = {}) => {
    const url = new URL(String(input));
    calls.push({ url, options });
    if (url.pathname === '/api/auth/client-web-session') return json({ web_session_credential: 'local-web-session', web_session_expires_at: future });
    if (url.pathname === '/api/hosts/h1234567') return json(host);
    if (url.pathname === '/api/hosts/h1234567/embed-tickets') return json({ exchange_url: 'https://host.example/__ch/embed-auth',
      ticket, embed_nonce: nonce, targets: ['browser', 'terminal', 'workspace'], expires_at: future }, 201);
    if (url.pathname === '/__ch/embed-auth') return new Response(null, { status: 303,
      headers: { location: exchangeTarget, 'set-cookie': 'ch_embed=opaque.signed; Path=/; Max-Age=600; HttpOnly; Secure; SameSite=Strict' } });
    return json({ error: { code: 'not_found', message: 'local mock route missing' } }, 404);
  };
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/assistant');
    const opened = await h.invoke('morde:portal-workbench-open', portal, [{ hostID: 'h1234567', conversationID: 'c1234567',
      initialTarget: 'browser', targets: ['browser', 'terminal', 'workspace'], shared: false }]);
    assert.deepEqual(opened, { hostID: 'h1234567', hostOrigin: 'https://host.example', conversationID: 'c1234567', nonce,
      targets: ['browser', 'terminal', 'workspace'] });
    assert.equal(JSON.stringify(opened).includes(ticket), false, 'the one-time ticket never returns to Portal JavaScript');
    assert.equal(calls.find((call) => call.url.pathname === '/api/hosts/h1234567/embed-tickets').options.headers.cookie, 'ch_portal=local-web-session');
    const exchange = calls.find((call) => call.url.pathname === '/__ch/embed-auth');
    assert.equal(exchange.options.headers.origin, auth.origin);
    assert.equal(exchange.options.headers.authorization, undefined);
    const workbench = h.views[1];
    const partition = h.partitions.at(-1);
    assert.equal(workbench.options.webPreferences.session, partition);
    assert.match(partition.name, /^morde-workbench-/);
    assert.equal(partition.name.startsWith('persist:'), false);
    assert.deepEqual(partition.cookies.values[0], { url: 'https://host.example', name: 'ch_embed', value: 'opaque.signed', path: '/',
      httpOnly: true, secure: true, sameSite: 'strict', expirationDate: partition.cookies.values[0].expirationDate });
    assert.equal(workbench.webContents.url, exchangeTarget);
    assert.equal(h.windows[0].contentView.attached.includes(workbench), true);
    assert.deepEqual(workbench.options.webPreferences.additionalArguments, ['--morde-preload-mode=host-workbench']);

    await assert.rejects(h.invoke('morde:portal-workbench-bounds', portal, ['wrong-nonce', { x: 0, y: 0, width: 100, height: 100 }]), /Invalid Host Workbench bounds request/);
    assert.deepEqual(await h.invoke('morde:portal-workbench-bounds', portal, [nonce, { x: 12, y: 20, width: 700, height: 500 }]), { updated: true });
    assert.deepEqual(workbench.bounds, { x: 12, y: 20, width: 700, height: 500 });
    workbench.webContents.url = 'about:blank';
    assert.deepEqual(await h.invoke('morde:portal-workbench-command', portal, [nonce,
      { type: 'init', conversation_id: 'c1234567', visible: true }]), { sent: true });
    assert.equal(workbench.webContents.messages.some(([channel, message]) => channel === 'morde:host-workbench-message' && message.type === 'init'), false,
      'an init command is buffered until the trusted Workbench page is ready');
    assert.deepEqual(await h.invoke('morde:portal-workbench-command', portal, [nonce,
      { type: 'visibility', conversation_id: 'c1234567', visible: false }]), { sent: true });
    workbench.webContents.url = exchangeTarget;
    const ready = await h.invoke('morde:host-workbench-ready', workbench.webContents, [nonce]);
    assert.deepEqual(ready, { ready: true });
    assert.equal(workbench.webContents.messages.some(([channel, message]) => channel === 'morde:host-workbench-message' && message.type === 'init' &&
      message.conversation_id === 'c1234567' && message.visible === false), true, 'the trusted page receives the buffered init state');
    assert.equal(portal.messages.some(([channel, message]) => channel === 'morde:portal-workbench-message' && message.type === 'ready'), true);
    const selectCommand = { type: 'select_target', target: 'terminal', seq: 1 };
    const lockCommand = { type: 'control_lock', locked: true, seq: 1 };
    assert.deepEqual(await h.invoke('morde:portal-workbench-command', portal, [nonce, selectCommand]), { sent: true });
    assert.deepEqual(await h.invoke('morde:portal-workbench-command', portal, [nonce, lockCommand]), { sent: true });
    assert.equal(workbench.webContents.messages.some(([channel, message]) => channel === 'morde:host-workbench-message' && message.type === 'select_target' && message.target === 'terminal' && message.seq === 1), true);
    assert.equal(workbench.webContents.messages.some(([channel, message]) => channel === 'morde:host-workbench-message' && message.type === 'control_lock' && message.locked === true && message.seq === 1), true);
    const sentCount = workbench.webContents.messages.length;
    await assert.rejects(h.invoke('morde:portal-workbench-command', portal, [nonce, { ...selectCommand, target: 'vscode' }]), /Invalid Host Workbench command/);
    await assert.rejects(h.invoke('morde:portal-workbench-command', portal, [nonce, { ...selectCommand, seq: 3 }]), /Invalid Host Workbench command/);
    assert.equal(workbench.webContents.messages.length, sentCount, 'unauthorized and out-of-order commands do not reach the view');
    await h.invoke('morde:portal-workbench-command', portal, [nonce, { type: 'select_target', target: 'files', seq: 2 }]);
    await h.invoke('morde:portal-workbench-command', portal, [nonce, { type: 'select_target', target: 'browser', seq: 3 }]);
    await h.invoke('morde:portal-workbench-command', portal, [nonce, { type: 'control_lock', locked: false, seq: 2 }]);

    const state = { nonce, type: 'state', conversation_id: 'c1234567', host_id: 'h1234567', workbench_ready: false,
      remote_desktop: 'connecting', control_state: 'taking_over', control_lease_active: false, control_lease_held_by_me: false,
      active_target: 'files', control_version: 2, control_locked: true, selection_seq: 3, lock_seq: 2 };
    assert.deepEqual(await h.invoke('morde:host-workbench-state', workbench.webContents, [state]), { accepted: true });
    const forwarded = portal.messages.findLast(([channel, message]) => channel === 'morde:portal-workbench-message' && message.type === 'state')?.[1];
    assert.deepEqual(forwarded, { type: 'state', nonce, conversation_id: 'c1234567', host_id: 'h1234567', workbench_ready: false,
      remote_desktop: 'connecting', control_state: 'taking_over', control_lease_active: false, control_lease_held_by_me: false,
      active_target: 'files', control_version: 2, control_locked: true, selection_seq: 3, lock_seq: 2 });
    assert.throws(() => h.invoke('morde:host-workbench-state', workbench.webContents, [{ ...state, active_target: 'vscode' }]), /Invalid Host Workbench state: active_target/);
    assert.throws(() => h.invoke('morde:host-workbench-state', workbench.webContents, [{ ...state, control_version: -1 }]), /Invalid Host Workbench state/);
    assert.throws(() => h.invoke('morde:host-workbench-state', workbench.webContents, [{ ...state, selection_seq: 2 }]), /Invalid Host Workbench state/);
    assert.equal(portal.messages.filter(([channel, message]) => channel === 'morde:portal-workbench-message' && message.type === 'state').length, 1,
      'invalid state is not forwarded to Portal');

    portal.url = appURL(h, '/connections');
    portal.events.get('did-navigate-in-page')({}, portal.url);
    assert.equal(h.windows[0].contentView.attached.includes(workbench), false);
    assert.equal(workbench.webContents.isDestroyed(), true);
    assert.equal(partition.cleared, true);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});

test('native Workbench setup failure removes its cookie and closes the partial view', async () => {
  const originalFetch = globalThis.fetch;
  const nonce = 'B'.repeat(32);
  const ticket = 'A'.repeat(43);
  const exchangeTarget = `https://host.example/__ch/wb/?embed=1&embed_nonce=${nonce}&tab=browser`;
  globalThis.fetch = async (input) => {
    const url = new URL(String(input));
    if (url.pathname === '/api/auth/client-web-session') return json({ web_session_credential: 'local-web-session', web_session_expires_at: future });
    if (url.pathname === '/api/hosts/h1234567') return json(host);
    if (url.pathname === '/api/hosts/h1234567/embed-tickets') return json({ exchange_url: 'https://host.example/__ch/embed-auth',
      ticket, embed_nonce: nonce, targets: ['browser'], expires_at: future }, 201);
    if (url.pathname === '/__ch/embed-auth') return new Response(null, { status: 303,
      headers: { location: exchangeTarget, 'set-cookie': 'ch_embed=opaque.signed; Path=/; Max-Age=600; HttpOnly; Secure; SameSite=Strict' } });
    return json({ error: { code: 'not_found', message: 'local mock route missing' } }, 404);
  };
  const h = harness();
  try {
    await h.ready();
    const portal = h.views[0].webContents;
    portal.url = appURL(h, '/assistant');
    h.windows[0].contentView.addChildView = () => { throw new Error('view attachment failed'); };

    await assert.rejects(h.invoke('morde:portal-workbench-open', portal, [{ hostID: 'h1234567', conversationID: 'c1234567',
      initialTarget: 'browser', targets: ['browser'], shared: false }]), /view attachment failed/);

    const workbench = h.views[1];
    const partition = h.partitions.at(-1);
    assert.equal(partition.clearCount, 2, 'the isolated session is cleared again after setup fails');
    assert.deepEqual(partition.cookies.values, []);
    assert.equal(workbench.webContents.isDestroyed(), true);
  } finally {
    globalThis.fetch = originalFetch;
    h.cleanup();
  }
});
