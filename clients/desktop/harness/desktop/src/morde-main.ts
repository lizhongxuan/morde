import { app, BrowserWindow, dialog, ipcMain, Menu, net, Notification, safeStorage, session, shell, Tray, WebContentsView, type MessageBoxOptions, type Session, type WebContents } from "electron";
import { shouldLogMordeHTTPTrace } from "./morde-http-trace.js";
import { createHash, randomUUID } from "node:crypto";
import { existsSync, readFileSync, writeFileSync, renameSync, mkdirSync, rmSync } from "node:fs";
import { access, lstat, realpath } from "node:fs/promises";
import { constants as fsConstants } from "node:fs";
import { basename, dirname, isAbsolute, join, posix, resolve, win32 } from "node:path";
import { MordeAPI, NotificationCursorExpiredError, checkedId, credentialExpired, credentialExpiresSoon, gatewayURL, localGatewayOrigin, mordeUserDataDirectory, portalOrigin, tracedFetch, withTimeout, type ClientLoginAttempt, type Credentials, type HostEmbedTarget, type NotificationUpdatePage, type ProjectSyncFolder, type WebSession } from "./morde-core";
import { checkedDirectory, MordeSync, pathsOverlap, SyncRunError, validateSyncScope, type HandoffRecord, type HandoffTarget, type Mapping, type PreservedFile, type ProjectHostApplicationStatus, type SyncCheckpoint } from "./morde-sync";
import { MordeSyncthingNode, type ManagedWorkspaceFolder } from "./morde-node";
import { MordeCodexRuntime, type CodexPersistentState } from "./morde-codex";
import { MordeSpeechSessionManager } from "./morde-speech";
import { startLocalPortalServer, type LocalPortalServer } from "./morde-local-portal";
import { exchangeHostEmbedTicket } from "./morde-embed-auth";

// Keep the original name until safeStorage has opened the existing encryption key.
app.setName("Morde");
const userData = mordeUserDataDirectory(app.getPath("appData"), process.env.MORDE_TEST_USER_DATA);
mkdirSync(userData, { recursive: true, mode: 0o700 });
app.setPath("userData", userData);
function outgoingHeaders(input: RequestInfo | URL, init?: RequestInit): Headers {
  const headers = new Headers(input instanceof Request ? input.headers : undefined);
  new Headers(init?.headers).forEach((value, key) => headers.set(key, value));
  return headers;
}
function recordRequestTrace(requestHeaders: Headers, responseHeaders: Headers | undefined, status: number): void {
  if (!shouldLogMordeHTTPTrace(status, process.env.MORDE_DEBUG_HTTP_TRACE)) return;
  const requestID = requestHeaders.get("X-Request-Id");
  const parentTraceID = requestHeaders.get("traceparent")?.split("-")[1];
  const responseTraceID = responseHeaders?.get("X-Trace-Id");
  const traceID = responseTraceID && /^[0-9a-f]{32}$/.test(responseTraceID) ? responseTraceID : parentTraceID;
  console.info("Morde HTTP trace", {
    request_id: requestID && /^[A-Za-z0-9._:-]{1,128}$/.test(requestID) ? requestID : undefined,
    trace_id: traceID && /^[0-9a-f]{32}$/.test(traceID) ? traceID : undefined,
    status,
  });
}
const systemFetch: typeof fetch = (input, init) => tracedFetch(async (requestInput, requestInit) => {
  const headers = outgoingHeaders(requestInput, requestInit);
  const url = typeof requestInput === "string" ? requestInput : requestInput instanceof URL ? requestInput.href : requestInput.url;
  const method = (requestInit?.method ?? (requestInput instanceof Request ? requestInput.method : "GET")).toUpperCase();
  const signal = requestInit?.signal ?? (requestInput instanceof Request ? requestInput.signal : undefined);
  const fetchOnce = () => net.fetch(url, requestInit);
  try {
    let response: Response;
    try { response = await fetchOnce(); }
    catch (error) {
      const errorMessage = error instanceof Error ? error.message : String(error);
      const transientNetworkFailure = /\b(?:net::)?ERR_(?:HTTP2_PROTOCOL_ERROR|CONNECTION_RESET|CONNECTION_CLOSED|CONNECTION_ABORTED|NETWORK_CHANGED)\b/.test(errorMessage);
      if ((method !== "GET" && method !== "HEAD") || !transientNetworkFailure || signal?.aborted) throw error;
      await new Promise<void>((resolve) => setTimeout(resolve, 120));
      if (signal?.aborted) throw error;
      response = await fetchOnce();
    }
    recordRequestTrace(headers, response.headers, response.status);
    return response;
  } catch (error) {
    recordRequestTrace(headers, undefined, 0);
    throw error;
  }
}, input, init);
const hostEmbedFetch: typeof fetch = (input, init) => {
  const options = init;
  const body = options?.body;
  if (!options || !(body instanceof URLSearchParams)) return Promise.reject(new TypeError("Invalid Host embed request body"));
  const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
  const requestSession = session.fromPartition(`morde-host-embed-${randomUUID()}`);
  const headers: Record<string, string> = {};
  new Headers(options.headers).forEach((value, name) => { headers[name] = value; });
  const requestHeaders = new Headers(options.headers);
  const request = net.request({
    url, method: options.method ?? "GET", headers, redirect: "manual", session: requestSession, credentials: "omit",
  });
  return new Promise((resolve, reject) => {
    let settled = false;
    let exchangeHeaders: Record<string, string[]> | undefined;
    const finish = (callback: () => void) => {
      if (settled) return;
      settled = true;
      options.signal?.removeEventListener("abort", onAbort);
      requestSession.webRequest.onHeadersReceived(null);
      void requestSession.clearStorageData().catch(() => undefined);
      callback();
    };
    const onAbort = () => finish(() => {
      recordRequestTrace(requestHeaders, undefined, 0);
      request.abort();
      reject(new Error("Host embed exchange timed out"));
    });
    const headersFrom = (source: Record<string, string | string[] | undefined>) => {
      const headers = new Headers();
      for (const [name, value] of Object.entries(source)) {
        for (const item of Array.isArray(value) ? value : value === undefined ? [] : [value]) headers.append(name, item);
      }
      return headers;
    };
    // The redirect event omits Set-Cookie; capture it before Chromium filters the response headers.
    requestSession.webRequest.onHeadersReceived({ urls: [url] }, (details, callback) => {
      if (details.url === url) exchangeHeaders = details.responseHeaders;
      callback({});
    });
    request.on("redirect", (statusCode, _method, _redirectUrl, headers) => {
      finish(() => {
        const responseHeaders = headersFrom(exchangeHeaders ?? headers);
        recordRequestTrace(requestHeaders, responseHeaders, statusCode);
        resolve(new Response(null, { status: statusCode, headers: responseHeaders }));
      });
    });
    request.on("response", (response) => {
      response.on("data", () => undefined);
      response.on("error", (error) => finish(() => {
        recordRequestTrace(requestHeaders, undefined, 0);
        reject(error);
      }));
      finish(() => {
        const status = response.statusCode ?? 500;
        const responseHeaders = headersFrom(exchangeHeaders ?? response.headers);
        recordRequestTrace(requestHeaders, responseHeaders, status);
        resolve(new Response(null, { status, headers: responseHeaders }));
      });
    });
    request.on("error", (error) => finish(() => {
      recordRequestTrace(requestHeaders, undefined, 0);
      reject(error);
    }));
    options.signal?.addEventListener("abort", onAbort, { once: true });
    if (options.signal?.aborted) onAbort();
    else request.end(body.toString());
  });
};
const zh = (app.getLocale() || "").toLowerCase().startsWith("zh");
let mainWindow: BrowserWindow | null = null;
let codexWindow: BrowserWindow | null = null;
let tray: Tray | null = null;
let credentials: Credentials | null = null;
let lastOrigin: string | null = null;
let lastInstallation: { origin: string; serviceInstanceID?: string; name: string; id: string } | null = null;
type ClientLoginFence = {
  clientInstanceID: string;
  attemptGeneration: string;
  retiredClientInstanceIDs: string[];
  installationID: string | null;
  allowLegacyRenewal: boolean;
};
type WorkspaceSyncBindingState = "pending_node" | "active" | "revoking" | "revoked";
type LocalWorkspaceSyncBinding = {
  bindingID: string;
  folderID: string;
  deviceID: string;
  serverDeviceID: string;
  relayAddress: string;
  state: WorkspaceSyncBindingState;
  enabled: boolean;
};
type PendingWorkspaceSyncRegistration = {
  challengeID: string;
  signingPayload: string;
  signature: string;
  idempotencyKey: string;
  deviceID: string;
};
type WorkspaceSyncProfile = {
  version: 1;
  serviceInstanceID: string;
  installationId: string;
  deviceID: string | null;
  bindings: Record<string, LocalWorkspaceSyncBinding>;
  pending: Record<string, PendingWorkspaceSyncRegistration>;
};
type LiveSyncStatus = "stopped" | "starting" | "running" | "watching" | "scanning" | "transferring" | "reconnecting" | "stopping" | "conflict" | "failed" | "persisted_uncertain";
type LiveSyncRecord = {
  serviceInstanceID: string;
  installationId: string;
  workspaceId: string;
  directory: string;
  dev: string;
  ino: string;
  scope: string[];
  rescanSeconds: number;
  idempotencyKey: string;
  state: LiveSyncStatus;
  recoveryRequired: boolean;
  conflicts: { path: string; reason?: string }[];
  progress?: Record<string, string | number>;
  sessionId?: string;
  lastConfirmedRevision?: number;
  childPid?: number;
  message?: string;
};
type ProjectMapping = {
  selectionID: string;
  sourceBindingID: string;
  hostId: string;
  workspaceId: string;
  projectName: string;
  directory: string;
  dev: string;
  ino: string;
  folderId?: string;
  confirmedFingerprint?: string;
  registrationKey: string;
};
type ProjectTarget = {
  hostId: string;
  hostName: string;
  hostState: "running" | "stopped";
  workspaceId: string;
  workspaceName: string;
  folders: { folderID: string; projectName: string; relativePath: string; state: string }[];
  blockedMessage?: string;
};
type DesktopNotificationProfile = {
  version: 1;
  serviceInstanceID: string;
  accountName: string;
  enabled: boolean;
  cursor: string | null;
  receiptHashes: string[];
};
type DesktopNotificationLoop = {
  auth: Credentials;
  profile: DesktopNotificationProfile;
  generation: number;
  timer: NodeJS.Timeout | null;
  controller: AbortController | null;
  polling: boolean;
};
const desktopNotificationIntervalMs = 30_000;
const desktopNotificationReceiptLimit = 4_096;
const desktopNotificationPageLimit = 10;
let clientLoginAttempts: Record<string, ClientLoginFence> = {};
let clientLoginAttemptsError = false;
let activeProfile: string | null = null;
let mappings: Mapping[] = [];
let projectMappings: ProjectMapping[] = [];
let syncCheckpoint: SyncCheckpoint | null = null;
type SyncRecoveryWarning = { state: "unknown" | "failed"; workspaceId?: string; mode?: SyncCheckpoint["mode"]; message: string };
let syncRecoveryWarning: SyncRecoveryWarning | null = null;
let handoffRecord: HandoffRecord | null = null;
let profileError: string | null = null;
let workspaceSyncProfile: WorkspaceSyncProfile | null = null;
let workspaceSyncProfileError: string | null = null;
let workspaceSyncError: string | null = null;
let liveSyncRecords: Record<string, LiveSyncRecord> = {};
let liveSyncStateError: string | null = null;
let liveSyncCapability: "unknown" | "enabled" | "disabled" = "unknown";
let liveSyncCapabilityMessage = "实时同步能力尚未核实；操作失败关闭。";
const liveSyncRunners = new Map<string, MordeSync>();
const liveSyncStartWaiters = new Map<string, { resolve: () => void; reject: (error: Error) => void }>();
const liveSyncStopping = new Set<string>();
let workspaceSyncOperationInProgress = false;
let syncChildPid: number | undefined;
let desktopNotificationLoop: DesktopNotificationLoop | null = null;
let desktopNotificationGeneration = 0;
let webView: WebContentsView | null = null;
let webPartition: Session | null = null;
const speechHelperBundlePath = process.env.MORDE_SPEECH_HELPER_APP ?? (app.isPackaged
  ? join(dirname(process.execPath), "..", "Helpers", "Morde Speech.app")
  : join(__dirname, "../mac/speech-helper/build/Morde Speech.app"));
const voiceRecognition = new MordeSpeechSessionManager(
  process.platform,
  join(speechHelperBundlePath, "Contents", "MacOS", "Morde Speech"),
);
// Local opt-in: launch with MORDE_ENABLE_VOICE_WAVEFORM=1 make pc. Default stays off.
const voiceWaveformEnabled = process.env.MORDE_ENABLE_VOICE_WAVEFORM === "1";
const voiceWaveformPermissionWindowMs = 5_000;
let voiceWaveformLease: { token: string; owner: WebContents; auth: Credentials; partition: Session; expiresAt: number; remainingAudioRequests: number } | null = null;
type NativeWorkbenchEmbed = {
  auth: Credentials;
  hostID: string;
  hostOrigin: string;
  conversationID: string;
  nonce: string;
  targets: HostEmbedTarget[];
  initialTarget: HostEmbedTarget;
  parent: WebContents;
  view: WebContentsView;
  partition: Session;
  attached: boolean;
  initialized: boolean;
  visible: boolean;
  selectionCommandSeq: number;
  lockCommandSeq: number;
  selectionStateSeq: number;
  lockStateSeq: number;
};
let nativeWorkbenchEmbed: NativeWorkbenchEmbed | null = null;
let localPortalServer: LocalPortalServer | null = null;
let localPortalServerClose: Promise<void> | null = null;
let webAttached = false;
let webOpenTask: { window: BrowserWindow; promise: Promise<void> } | null = null;
let view: "connecting" | "web" | "offline" = "connecting";
type PortalOfflineReason = "session" | "proxy" | "assistant" | "unavailable";
class PortalConnectionFailure extends Error {
  constructor(readonly offlineReason: PortalOfflineReason, readonly allowCachedView = false) {
    super("Morde connection step failed");
    this.name = "PortalConnectionFailure";
  }
}
function portalOfflineReason(error: unknown): PortalOfflineReason {
  return error instanceof PortalConnectionFailure ? error.offlineReason : "unavailable";
}
let offlineReason: PortalOfflineReason | null = null;
let portalSessionConnected = false;
let webRefreshTimer: NodeJS.Timeout | null = null;
let credentialExpiryTimer: NodeJS.Timeout | null = null;
let authorizationCheckTimer: NodeJS.Timeout | null = null;
let logoutInProgress = false;
let directorySelectionInProgress = false;
let projectDirectorySelectionInProgress = false;
let projectUploadInProgress = false;
let preservedOperationInProgress = false;
let exitReady = false;
let quitInProgress = false;
const hostWindows = new Set<BrowserWindow>();
const hostWorkbenchReturnHandlers = new Map<WebContents, () => boolean>();
const guardedWebSessions = new WeakSet<Session>();
const webLogoutWatchers = new WeakSet<Session>();
const api = new MordeAPI(() => credentials, () => app.getVersion(), systemFetch);
const codex = new MordeCodexRuntime(api, {
  load: () => {
    if (!activeProfile) throw new Error("Codex profile is unavailable");
    const raw = readOptionalBuffer(profileFile("codex"));
    if (raw === null) return null;
    if (raw.byteLength > 64 * 1024 * 1024 || !safeStorageReady()) throw new Error("Codex encrypted profile is unavailable");
    return JSON.parse(safeStorage.decryptString(raw)) as unknown;
  },
  save: (value: CodexPersistentState) => {
    if (!credentials || !activeProfile || !safeStorageReady()) throw new Error("Codex secure storage is unavailable");
    savePrivate(profileFile("codex"), safeStorage.encryptString(JSON.stringify(value)));
  },
}, () => notifyState());
const syncBinary = () => app.isPackaged
  ? join(process.resourcesPath, "bin", process.platform === "win32" ? "morde-sync.exe" : "morde-sync")
  : process.env.MORDE_SYNC_BINARY || join(__dirname, "../bin", process.platform === "win32" ? "morde-sync.exe" : "morde-sync");
const workspaceNode = new MordeSyncthingNode(() => app.isPackaged
  ? join(process.resourcesPath, "bin", process.platform === "win32" ? "morde-syncthing.exe" : "morde-syncthing")
  : process.env.MORDE_SYNCTHING_BINARY || join(__dirname, "../bin", process.platform === "win32" ? "morde-syncthing.exe" : "morde-syncthing"));
const sync = new MordeSync(syncBinary, (state, progress) => {
  if (syncCheckpoint && progress?.session_id && /^p[a-z0-9]{7}$/.test(progress.session_id) && progress.session_id !== syncCheckpoint.sessionId) {
    syncCheckpoint.sessionId = progress.session_id;
    try {
      savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint));
      syncRecoveryWarning = null;
    } catch {
      syncRecoveryWarning = { state: "unknown", workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode, message: "恢复点保存状态未知；已请求停止同步。" };
      void sync.stop();
      sendSyncState("shutdown_unknown", progress, "Could not save the sync recovery point");
      notifyState();
      return;
    }
  }
  sendSyncState(state, progress);
}, (pid) => {
  if (!syncCheckpoint) throw new Error("Sync recovery point is missing");
  syncChildPid = pid;
  syncCheckpoint.childPid = pid;
  try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint)); }
  catch {
    syncRecoveryWarning = { state: "unknown", workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode, message: "恢复点保存状态未知；同步进程正在停止。" };
    throw new Error("Could not save the sync recovery point; sync startup was interrupted");
  }
});
const projectFingerprintScanner = new MordeSync(syncBinary, () => undefined);

export function isSystemDirectory(candidate: string, root: string): boolean {
  const path = root.includes("\\") || /^[A-Za-z]:/.test(root) ? win32 : posix;
  if (candidate === root) return true;
  if (path.normalize(root) === path.parse(root).root) return false;
  const relativePath = path.relative(root, candidate);
  return relativePath !== ".." && !relativePath.startsWith(`..${path.sep}`) && !path.isAbsolute(relativePath);
}

function systemDirectoryRoots(): string[] {
  return process.platform === "win32"
    ? [process.env.SystemRoot, process.env.ProgramFiles].filter((value): value is string => Boolean(value))
    : ["/System", "/Applications", "/Library", "/private", "/usr", "/etc", "/var", "/bin", "/sbin", "/dev", "/proc", "/sys", "/run"];
}

async function checkedWorkspaceDirectory(directory: string, workspaceId: string): Promise<Mapping> {
  const appData = app.getPath("userData");
  const protectedMappings = [
    ...mappings.filter((item) => item.workspaceId !== workspaceId),
    ...projectMappings.map(projectAsMapping),
    { workspaceId: "", directory: appData, dev: "", ino: "" },
  ];
  const candidate = await checkedDirectory(directory, protectedMappings);
  const candidateRecoveryRoot = await checkedPreservedRoot(candidate.directory);
  if (await pathsOverlap(candidate.directory, candidateRecoveryRoot)) throw new Error("Workspace folder overlaps its safety-copy directory");
  for (const other of [
    ...protectedMappings,
    ...mappings.filter((item) => item.workspaceId === workspaceId),
  ]) {
    if (await pathsOverlap(candidateRecoveryRoot, other.directory)) throw new Error("Safety-copy directory overlaps a protected folder");
    if (other.workspaceId) {
      const otherRecoveryRoot = await checkedPreservedRoot(other.directory);
      if (await pathsOverlap(candidate.directory, otherRecoveryRoot)) throw new Error("Workspace folder overlaps another safety-copy directory");
    }
  }
  for (const root of systemDirectoryRoots()) {
    let canonicalRoot: string;
    try { canonicalRoot = await realpath(root); }
    catch (error) {
      if ((error as NodeJS.ErrnoException).code === "ENOENT") continue;
      throw new Error("Could not verify protected system directories");
    }
    if (isSystemDirectory(candidate.directory, canonicalRoot)) throw new Error("Choose a project folder outside system directories");
  }
  return candidate;
}

function projectAsMapping(value: ProjectMapping): Mapping {
  return { workspaceId: value.workspaceId, directory: value.directory, dev: value.dev, ino: value.ino };
}

function normalizedProjectName(value: unknown): string {
  if (typeof value !== "string") throw new Error("项目名无效");
  const name = value.normalize("NFC");
  if (!name || name.trim() !== name || [...name].length > 120 || name === "." || name === ".." ||
    /[\\/<>:"|?*\u0000-\u001f\u007f-\u009f]/u.test(name) || /[. ]$/.test(name)) throw new Error("项目名必须是一个有效的目录名");
  const base = name.split(".", 1)[0]!.toUpperCase();
  if (["CON", "PRN", "AUX", "NUL"].includes(base) || /^(?:COM|LPT)[1-9]$/.test(base)) throw new Error("项目名是系统保留名称");
  return name;
}

async function checkedProjectDirectory(directory: string, workspaceId: string, exceptSelectionID?: string): Promise<Mapping> {
  const protectedMappings = [
    ...mappings,
    ...projectMappings.filter((item) => item.selectionID !== exceptSelectionID).map(projectAsMapping),
    { workspaceId: "", directory: app.getPath("userData"), dev: "", ino: "" },
  ];
  let candidate: Mapping;
  try { candidate = await checkedDirectory(directory, protectedMappings); }
  catch (error) {
    if (["ENOENT", "EACCES", "EPERM"].includes((error as NodeJS.ErrnoException).code ?? "")) {
      throw new Error("项目根目录无法访问；请重新选择，未开始上传。");
    }
    throw error;
  }
  const candidateRecoveryRoot = await checkedPreservedRoot(candidate.directory);
  if (await pathsOverlap(candidate.directory, candidateRecoveryRoot)) throw new Error("项目目录与本地安全副本目录重叠");
  for (const other of protectedMappings) {
    if (await pathsOverlap(candidateRecoveryRoot, other.directory)) throw new Error("本地安全副本目录与其他受保护目录重叠");
    if (other.workspaceId) {
      const otherRecoveryRoot = await checkedPreservedRoot(other.directory);
      if (await pathsOverlap(candidate.directory, otherRecoveryRoot)) throw new Error("项目目录与其他本地安全副本目录重叠");
    }
  }
  for (const root of systemDirectoryRoots()) {
    let canonicalRoot: string;
    try { canonicalRoot = await realpath(root); }
    catch (error) {
      if ((error as NodeJS.ErrnoException).code === "ENOENT") continue;
      throw new Error("无法验证受保护的系统目录");
    }
    if (isSystemDirectory(candidate.directory, canonicalRoot)) throw new Error("请选择系统目录之外的项目文件夹");
  }
  return { ...candidate, workspaceId };
}

async function confirmProjectMapping(mapping: ProjectMapping): Promise<void> {
  const current = await checkedProjectDirectory(mapping.directory, mapping.workspaceId, mapping.selectionID);
  if (current.directory !== mapping.directory || current.dev !== mapping.dev || current.ino !== mapping.ino) {
    throw new Error("项目文件夹身份已变化，请重新选择");
  }
}

async function checkedPreservedRoot(directory: string): Promise<string> {
  const root = join(dirname(directory), ".morde-preserved");
  try {
    const info = await lstat(root);
    if (!info.isDirectory() || info.isSymbolicLink()) throw new Error("Safety-copy directory is not a real directory");
    const canonical = await realpath(root);
    if (canonical !== root) throw new Error("Safety-copy directory changed while being checked");
    return canonical;
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return root;
    throw error;
  }
}

async function confirmWorkspaceMapping(mapping: Mapping): Promise<void> {
  const current = await checkedWorkspaceDirectory(mapping.directory, mapping.workspaceId);
  if (current.directory !== mapping.directory || current.dev !== mapping.dev || current.ino !== mapping.ino) {
    throw new Error("Folder identity changed; select it again");
  }
}

function preservedOperationBlocked(): boolean {
  return preservedOperationInProgress || directorySelectionInProgress || projectDirectorySelectionInProgress || projectUploadInProgress || workspaceSyncOperationInProgress || workspaceNode.mayOwnWorkspace() ||
    sync.snapshot() !== "idle" || syncCheckpoint !== null || childMayStillRun(syncCheckpoint) || activeLiveSync();
}

async function withPreservedMapping<T>(workspaceId: unknown, operation: (mapping: Mapping) => Promise<T>): Promise<T> {
  if (preservedOperationBlocked()) throw new Error("Finish or verify the prior sync recovery point before accessing local safety copies");
  const auth = credentials;
  if (!auth || !activeProfile || activeProfile !== profileID(auth)) throw new Error("Log in before accessing local safety copies");
  if (profileError) throw new Error(profileError);
  const id = checkedId("workspace", workspaceId);
  const matches = mappings.filter((item) => item.workspaceId === id);
  if (matches.length !== 1) throw new Error("Choose a local folder for this Workspace first");
  const mapping = matches[0]!;
  preservedOperationInProgress = true;
  try {
    await confirmWorkspaceMapping(mapping);
    if (credentials !== auth || activeProfile !== profileID(auth) || profileError || mappings.filter((item) => item.workspaceId === id).length !== 1) {
      throw new Error("Account or Workspace mapping changed while checking local safety copies");
    }
    await assertNoLiveSyncForDirectory(mapping.directory);
    if (workspaceSyncOperationInProgress || workspaceNode.mayOwnWorkspace() || sync.snapshot() !== "idle" || syncCheckpoint !== null || childMayStillRun(syncCheckpoint)) {
      throw new Error("Finish or verify the prior sync recovery point before accessing local safety copies");
    }
    const result = await operation(mapping);
    if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Account changed during local safety-copy operation");
    return result;
  } finally { preservedOperationInProgress = false; }
}

function childMayStillRun(checkpoint: SyncCheckpoint | null): boolean { return sync.checkpointMayOwnDirectory(checkpoint); }
function priorSyncChildMayStillRun(): boolean { return Boolean(syncCheckpoint?.childPid && syncCheckpoint.childPid !== syncChildPid && childMayStillRun(syncCheckpoint)); }
function clearConfirmedChild(): boolean {
  if (!syncCheckpoint?.childPid) return true;
  if (childMayStillRun(syncCheckpoint)) return false;
  const childPid = syncCheckpoint.childPid;
  const { childPid: _childPid, ...confirmed } = syncCheckpoint;
  try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(confirmed)); }
  catch {
    syncRecoveryWarning = { state: "unknown", workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode, message: "恢复点保存状态未知；请检查本机同步状态。" };
    throw new Error("Could not confirm the sync recovery point was updated");
  }
  syncCheckpoint = confirmed;
  syncRecoveryWarning = null;
  if (syncChildPid === childPid) syncChildPid = undefined;
  return true;
}

function publicDirectoryName(directory: string): string {
  const leaf = basename(directory.replace(/\\/g, "/").replace(/\/+$/, ""));
  return leaf && leaf !== "." && leaf !== ".." ? leaf.slice(-255) : "本机目录";
}

function publicMapping(mapping: Mapping): { workspaceId: string; directoryName: string } {
  return { workspaceId: mapping.workspaceId, directoryName: publicDirectoryName(mapping.directory) };
}

function publicProjectMapping(mapping: ProjectMapping): { selectionID: string; hostId: string; workspaceId: string; projectName: string; directoryName: string; folderId?: string } {
  return {
    selectionID: mapping.selectionID, hostId: mapping.hostId, workspaceId: mapping.workspaceId,
    projectName: mapping.projectName, directoryName: publicDirectoryName(mapping.directory),
    ...(mapping.folderId ? { folderId: mapping.folderId } : {}),
  };
}

function publicHandoff(record: HandoffRecord | null): Omit<HandoffRecord, "id"> | null {
  if (!record) return null;
  const { id: _id, ...publicRecord } = record;
  return { ...publicRecord, scope: [...record.scope] };
}

function publicSyncProgress(value: unknown): Record<string, string | number> | undefined {
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
  const progress = value as Record<string, unknown>;
  const output: Record<string, string | number> = {};
  const states = new Set(["running", "idle", "scanning", "transferring", "conflict", "failed", "cancelled", "unknown", "reconnecting"]);
  const stages = new Set(["inventory", "hash", "planning", "transferring", "scanning", "watching", "reconnecting", "stopping", "scan", "transfer", "reconnect"]);
  if (typeof progress.state === "string" && states.has(progress.state)) output.state = progress.state;
  if (typeof progress.stage === "string" && stages.has(progress.stage)) output.stage = progress.stage;
  if (typeof progress.session_id === "string" && /^p[a-z0-9]{7}$/.test(progress.session_id)) output.session_id = progress.session_id;
  for (const key of ["confirmed_bytes", "planned_bytes", "file_count", "files_processed", "total_bytes", "bytes_processed"]) {
    const count = progress[key];
    if (Number.isSafeInteger(count) && (count as number) >= 0) output[key] = count as number;
  }
  if (Number.isSafeInteger(progress.confirmed_revision) && (progress.confirmed_revision as number) >= 0) output.confirmed_revision = progress.confirmed_revision as number;
  return Object.keys(output).length ? output : undefined;
}

function validLiveSyncRecord(value: unknown, auth: Credentials, workspaceID: string): value is LiveSyncRecord {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const record = value as Partial<LiveSyncRecord>;
  const states = new Set(["stopped", "starting", "running", "watching", "scanning", "transferring", "reconnecting", "stopping", "conflict", "failed", "persisted_uncertain"]);
  const conflicts = publicSyncConflicts(record.conflicts);
  try {
    return record.serviceInstanceID === auth.serviceInstanceID && record.installationId === auth.installationId && record.workspaceId === workspaceID &&
      typeof record.directory === "string" && record.directory.length <= 4096 && record.directory.includes("\0") === false && isAbsolute(record.directory) && resolve(record.directory) === record.directory &&
      typeof record.dev === "string" && /^\d+$/.test(record.dev) && typeof record.ino === "string" && /^\d+$/.test(record.ino) &&
      Number.isSafeInteger(record.rescanSeconds) && (record.rescanSeconds as number) >= 5 && (record.rescanSeconds as number) <= 3600 &&
      typeof record.idempotencyKey === "string" && /^[A-Za-z0-9._~-]{1,128}$/.test(record.idempotencyKey) &&
      typeof record.recoveryRequired === "boolean" && conflicts !== null && Array.isArray(record.conflicts) && record.conflicts.length === conflicts.length &&
      (record.sessionId === undefined || typeof record.sessionId === "string" && /^p[a-z0-9]{7}$/.test(record.sessionId)) &&
      (record.lastConfirmedRevision === undefined || Number.isSafeInteger(record.lastConfirmedRevision) && record.lastConfirmedRevision >= 0) &&
      (record.childPid === undefined || Number.isSafeInteger(record.childPid) && record.childPid > 0) &&
      typeof record.state === "string" && states.has(record.state) && Array.isArray(record.scope) && JSON.stringify(validateSyncScope(record.scope)) === JSON.stringify(record.scope) &&
      (record.progress === undefined || publicSyncProgress(record.progress) !== undefined) &&
      (record.message === undefined || typeof record.message === "string" && record.message.length <= 512);
  } catch { return false; }
}

function validLiveSyncStore(value: unknown, auth: Credentials): value is { version: 1; records: Record<string, LiveSyncRecord> } {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const store = value as { version?: unknown; records?: unknown };
  if (store.version !== 1 || !store.records || typeof store.records !== "object" || Array.isArray(store.records)) return false;
  return Object.entries(store.records).every(([workspaceID, record]) => /^w[a-z0-9]{7}$/.test(workspaceID) && validLiveSyncRecord(record, auth, workspaceID));
}

function saveLiveSyncRecords(): void {
  if (!credentials || !activeProfile || !safeStorageReady() || liveSyncStateError) throw new Error(liveSyncStateError ?? "Secure local Workspace sync storage is unavailable");
  savePrivate(profileFile("live-sync"), safeStorage.encryptString(JSON.stringify({ version: 1, records: liveSyncRecords })));
}

function publicLiveSyncRecord(record: LiveSyncRecord, capability = liveSyncCapability): Record<string, unknown> {
  return {
    workspaceId: record.workspaceId,
    state: record.state,
    capability,
    scope: record.scope,
    rescanSeconds: record.rescanSeconds,
    ...(record.sessionId ? { sessionId: record.sessionId } : {}),
    ...(record.lastConfirmedRevision === undefined ? {} : { lastConfirmedRevision: record.lastConfirmedRevision }),
    ...(record.progress ? { progress: publicSyncProgress(record.progress) } : {}),
    conflicts: record.conflicts,
    recoveryRequired: record.recoveryRequired,
    ...(record.message ? { message: redactPrivateValues(record.message) } : {}),
  };
}

function publicLiveSyncs(): Record<string, unknown> {
  const ids = new Set([...mappings.map((mapping) => mapping.workspaceId), ...Object.keys(liveSyncRecords)]);
  return Object.fromEntries([...ids].map((workspaceID) => {
    const record = liveSyncRecords[workspaceID];
    if (record) return [workspaceID, publicLiveSyncRecord(record)];
    const unavailable = liveSyncCapability !== "enabled" || liveSyncStateError !== null;
    return [workspaceID, {
      workspaceId: workspaceID,
      state: unavailable ? "unavailable" : "stopped",
      capability: unavailable ? "disabled" : "enabled",
      conflicts: [],
      recoveryRequired: false,
      ...(unavailable ? { message: liveSyncStateError ? "本机实时同步状态无法安全读取；操作失败关闭。" : liveSyncCapabilityMessage } : {}),
    }];
  }));
}

function notifyLiveSync(workspaceID: string): void {
  const record = liveSyncRecords[workspaceID];
  if (record) mainWindow?.webContents.send("morde:live-sync-state", { workspaceId: workspaceID, event: publicLiveSyncRecord(record) });
  notifyState();
}

function activeLiveSync(workspaceID?: string): boolean {
  const records = workspaceID ? [liveSyncRecords[workspaceID]].filter((value): value is LiveSyncRecord => Boolean(value)) : Object.values(liveSyncRecords);
  return records.some((record) => liveSyncRunners.get(record.workspaceId)?.snapshot() !== undefined && liveSyncRunners.get(record.workspaceId)?.snapshot() !== "idle" ||
    ["starting", "running", "watching", "scanning", "transferring", "reconnecting", "stopping"].includes(record.state));
}

function liveSyncCheckpoint(record: LiveSyncRecord): SyncCheckpoint {
  return {
    serviceInstanceID: record.serviceInstanceID,
    installationId: record.installationId,
    workspaceId: record.workspaceId,
    directory: record.directory,
    dev: record.dev,
    ino: record.ino,
    mode: "live_sync",
    scope: record.scope,
    idempotencyKey: record.idempotencyKey,
    ...(record.sessionId ? { sessionId: record.sessionId } : {}),
    ...(record.childPid ? { childPid: record.childPid } : {}),
  };
}

async function assertNoLiveSyncForDirectory(directory: string, workspaceID?: string): Promise<void> {
  for (const record of Object.values(liveSyncRecords)) {
    if (record.workspaceId === workspaceID || !record.recoveryRequired && !activeLiveSync(record.workspaceId) && record.state !== "conflict") continue;
    if (await pathsOverlap(directory, record.directory)) throw new Error("Another Workspace has a live sync operation or unresolved recovery state for this folder");
  }
}

function sendSyncState(state: string, progress?: unknown, message?: string): void {
  const checkpoint = syncCheckpoint;
  const safeState = ["running", "idle", "shutdown_unknown"].includes(state) ? state : "unknown";
  const safeProgress = publicSyncProgress(progress);
  const payload = {
    state: safeState,
    workspaceId: checkpoint?.workspaceId ?? null,
    mode: checkpoint?.mode ?? null,
    ...(safeProgress ? { progress: safeProgress } : {}),
    ...(message ? { message } : {}),
    ...(syncRecoveryWarning ? { recovery: syncRecoveryWarning } : {}),
  };
  mainWindow?.webContents.send("morde:sync-state", payload);
  const auth = credentials;
  if (auth && webView && isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth))) {
    const portalCheckpoint = checkpoint?.mode === "project_upload" ? checkpoint : null;
    const recovery = syncRecoveryView();
    webView.webContents.send("morde:portal-sync-state", {
      state: portalCheckpoint ? safeState : "idle",
      workspaceId: portalCheckpoint?.workspaceId ?? null,
      mode: portalCheckpoint ? "project_upload" : null,
      ...(portalCheckpoint && safeProgress ? { progress: safeProgress } : {}),
      ...(portalCheckpoint && message ? { message: safePortalProjectMessage(message) } : {}),
      ...(portalCheckpoint && recovery?.mode === "project_upload" ? {
        recovery: {
          state: recovery.state,
          mode: "project_upload",
          ...(recovery.workspaceId ? { workspaceId: recovery.workspaceId } : {}),
          ...(recovery.message ? { message: safePortalProjectMessage(recovery.message) } : {}),
        },
      } : {}),
    });
  }
}

function publicSyncConflicts(value: unknown): { path: string; reason?: string }[] | null {
  if (!Array.isArray(value) || value.length > 1000) return null;
  const conflicts: { path: string; reason?: string }[] = [];
  for (const item of value) {
    const path = typeof item === "string" ? item : item && typeof item === "object" && !Array.isArray(item) ? (item as { path?: unknown }).path : null;
    if (typeof path !== "string" || path.length > 4096 || /[\u0000-\u001f\u007f]/.test(path)) return null;
    try { validateSyncScope([path]); } catch { return null; }
    const reason = item && typeof item === "object" && !Array.isArray(item) ? (item as { reason?: unknown }).reason : undefined;
    if (reason !== undefined && (typeof reason !== "string" || !/^[a-z][a-z0-9_-]{0,63}$/.test(reason))) return null;
    conflicts.push({ path, ...(typeof reason === "string" ? { reason } : {}) });
  }
  return conflicts;
}

function syncRecoveryView(): { state: "pending" | "unknown" | "failed"; workspaceId?: string; mode?: SyncCheckpoint["mode"]; message?: string } | null {
  if (syncRecoveryWarning) return syncRecoveryWarning;
  if (syncCheckpoint?.mode === "project_upload" && syncCheckpoint.syncOutcome) {
    return { state: syncCheckpoint.syncOutcome, workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode,
      ...(syncCheckpoint.syncMessage ? { message: syncCheckpoint.syncMessage } : {}) };
  }
  if (syncCheckpoint) {
    if (sync.snapshot() === "shutdown_unknown" || childMayStillRun(syncCheckpoint)) {
      return { state: "unknown", workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode, message: "上次同步的停止状态未确认；检查点仍保留。" };
    }
    return { state: "pending", workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode };
  }
  if (profileError) return { state: "unknown", message: "本机同步状态无法读取；本机同步已暂停。" };
  return null;
}

function markProjectUploadRecovery(outcome: "failed" | "unknown", message: string): void {
  const checkpoint = syncCheckpoint?.mode === "project_upload" ? syncCheckpoint : null;
  let state = outcome;
  let safeMessage = safePortalProjectMessage(message).replace(/[\u0000-\u001f\u007f]/g, " ").slice(0, 512);
  if (checkpoint) {
    checkpoint.syncOutcome = state;
    checkpoint.syncMessage = safeMessage;
    try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(checkpoint)); }
    catch {
      state = "unknown";
      safeMessage = "同步结果或本机恢复点状态未知；恢复点已保留。";
      checkpoint.syncOutcome = state;
      checkpoint.syncMessage = safeMessage;
    }
  }
  syncRecoveryWarning = { state, ...(checkpoint ? { workspaceId: checkpoint.workspaceId, mode: "project_upload" } : {}), message: safeMessage };
  notifyState();
}

function publicPortalProjectState(): unknown {
  if (credentials && credentialExpired(credentials.clientExpiresAt)) clearAuthorization();
  const projectUploadCheckpoint = credentials && syncCheckpoint?.mode === "project_upload" ? syncCheckpoint : null;
  const recovery = credentials ? syncRecoveryView() : null;
  const projectRecovery = recovery?.mode === "project_upload" ? {
    state: recovery.state,
    mode: "project_upload" as const,
    ...(recovery.workspaceId ? { workspaceId: recovery.workspaceId } : {}),
    ...(recovery.message ? { message: safePortalProjectMessage(recovery.message) } : {}),
  } : null;
  const snapshot = sync.snapshot();
  return {
    projectMappings: credentials ? projectMappings.map(publicProjectMapping) : [],
    syncState: projectUploadCheckpoint && ["idle", "running", "shutdown_unknown"].includes(snapshot) ? snapshot : "idle",
    syncCheckpoint: projectUploadCheckpoint ? {
      workspaceId: projectUploadCheckpoint.workspaceId,
      mode: "project_upload",
      ...(projectUploadCheckpoint.projectSelectionID ? { projectSelectionID: projectUploadCheckpoint.projectSelectionID } : {}),
      ...(projectUploadCheckpoint.projectName ? { projectName: projectUploadCheckpoint.projectName } : {}),
      ...(projectUploadCheckpoint.sessionId ? { sessionId: projectUploadCheckpoint.sessionId } : {}),
      ...(projectUploadCheckpoint.sessionState ? { sessionState: projectUploadCheckpoint.sessionState } : {}),
      ...(projectUploadCheckpoint.hostApplicationStatus ? { hostApplicationStatus: projectUploadCheckpoint.hostApplicationStatus } : {}),
      ...(!projectUploadCheckpoint.sourceBindingID ? { legacyRecovery: true } : {}),
    } : null,
    syncRecovery: projectRecovery,
  };
}

function markSyncRecoveryUnknown(message: string): void {
  syncRecoveryWarning = {
    state: "unknown",
    ...(syncCheckpoint ? { workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode } : {}),
    message,
  };
  notifyState();
}

function removeSyncCheckpointFile(): void {
  try { rmSync(settingsPath(profileFile("sync-checkpoint")), { force: true }); }
  catch {
    markSyncRecoveryUnknown("本机同步结果已收到，但恢复点清理未确认；请检查本机同步状态。");
    throw new Error("Could not confirm the local sync recovery point was cleared");
  }
}

function settingsPath(name: string): string { return join(app.getPath("userData"), name); }
function accountProfileID(origin: string, accountName: string): string { return createHash("sha256").update(`${origin}\0${accountName}`).digest("hex"); }
// shortcut: local data follows the installation; use a verified account ID to migrate it across a new installation.
function profileID(auth: Credentials): string {
  return createHash("sha256").update(`${auth.origin}\0${auth.serviceInstanceID}\0${auth.accountName}\0${auth.installationId}`).digest("hex");
}
function profileFile(name: "mappings" | "project-mappings" | "sync-checkpoint" | "workspace-sync" | "handoff" | "live-sync" | "codex" | "assistant-cache"): string {
  if (!activeProfile) throw new Error("Log in before changing local Workspace state");
  return `${name}-${activeProfile}.${name === "workspace-sync" || name === "live-sync" || name === "codex" || name === "assistant-cache" ? "bin" : "json"}`;
}
function savePrivate(name: string, value: string | Buffer): void {
  const target = settingsPath(name);
  mkdirSync(app.getPath("userData"), { recursive: true, mode: 0o700 });
  const pending = `${target}.${randomUUID()}.tmp`;
  writeFileSync(pending, value, { mode: 0o600 });
  renameSync(pending, target);
}

const assistantQueryCacheMaxBytes = 64 * 1024 * 1024;
function readAssistantQueryCache(): string | null {
  if (!credentials || !activeProfile || !safeStorageReady()) return null;
  try {
    const encrypted = readFileSync(settingsPath(profileFile("assistant-cache")));
    if (encrypted.byteLength > assistantQueryCacheMaxBytes + 64 * 1024) return null;
    const serialized = safeStorage.decryptString(encrypted);
    return Buffer.byteLength(serialized, "utf8") <= assistantQueryCacheMaxBytes ? serialized : null;
  } catch { return null; }
}

function writeAssistantQueryCache(value: unknown): { saved: boolean } {
  if (typeof value !== "string" || Buffer.byteLength(value, "utf8") > assistantQueryCacheMaxBytes || !safeStorageReady()) {
    throw new Error("本机对话缓存超出安全存储范围");
  }
  savePrivate(profileFile("assistant-cache"), safeStorage.encryptString(value));
  return { saved: true };
}

function clearAssistantQueryCache(): { cleared: boolean } {
  if (!activeProfile) return { cleared: true };
  try { rmSync(settingsPath(profileFile("assistant-cache")), { force: true }); }
  catch { throw new Error("无法清理本机对话缓存"); }
  return { cleared: true };
}

function hasOfflineAssistantCache(): boolean {
  try {
    const raw = readAssistantQueryCache();
    if (!raw) return false;
    const cache = JSON.parse(raw) as { version?: unknown; savedAt?: unknown; state?: { queries?: unknown } };
    if (cache.version !== 1 || typeof cache.savedAt !== "number" || !Number.isFinite(cache.savedAt) ||
      cache.savedAt > Date.now() + 60_000 || Date.now() - cache.savedAt > 180 * 24 * 60 * 60 * 1000 ||
      !Array.isArray(cache.state?.queries)) return false;
    return cache.state.queries.some((query: { queryKey?: unknown; state?: { data?: { id?: unknown } } }) =>
      Array.isArray(query.queryKey) && query.queryKey[0] === "auth" && query.queryKey[1] === "me" &&
      typeof query.state?.data?.id === "string" && query.state.data.id.length > 0);
  } catch { return false; }
}

function validHandoffRecord(value: unknown): value is HandoffRecord {
  if (!value || typeof value !== "object") return false;
  const record = value as Partial<HandoffRecord>;
  if (typeof record.id !== "string" || !/^[A-Za-z0-9._~-]{1,128}$/.test(record.id) || typeof record.workspaceId !== "string" || !/^w[a-z0-9]{7}$/.test(record.workspaceId) ||
    !["desktop", "cloud_workspace"].includes(record.source as string) || !["desktop", "cloud_workspace"].includes(record.target as string) || record.source === record.target ||
    !["checking", "needs_review", "verified"].includes(record.phase as string) ||
    (record.revision !== undefined && (!Number.isSafeInteger(record.revision) || (record.revision as number) < 0)) ||
    (record.phase === "verified" && record.revision === undefined)) return false;
  try { validateSyncScope(record.scope); return true; }
  catch { return false; }
}

function validProjectMapping(value: unknown): value is ProjectMapping {
  return validProjectMappingFields(value, true);
}

type LegacyProjectMapping = Omit<ProjectMapping, "sourceBindingID">;

function validProjectMappingFields(value: unknown, requireSourceBinding: boolean): value is ProjectMapping | LegacyProjectMapping {
  if (!value || typeof value !== "object") return false;
  const mapping = value as Partial<ProjectMapping>;
  try { normalizedProjectName(mapping.projectName); }
  catch { return false; }
  return typeof mapping.selectionID === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(mapping.selectionID) &&
    typeof mapping.hostId === "string" && /^h[a-z0-9]{7}$/.test(mapping.hostId) &&
    typeof mapping.workspaceId === "string" && /^w[a-z0-9]{7}$/.test(mapping.workspaceId) &&
    typeof mapping.directory === "string" && isAbsolute(mapping.directory) && resolve(mapping.directory) === mapping.directory &&
    typeof mapping.dev === "string" && /^\d+$/.test(mapping.dev) && typeof mapping.ino === "string" && /^\d+$/.test(mapping.ino) &&
    (mapping.sourceBindingID === undefined ? !requireSourceBinding : typeof mapping.sourceBindingID === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(mapping.sourceBindingID)) &&
    (mapping.folderId === undefined || typeof mapping.folderId === "string" && /^morde-[a-f0-9]{32}$/.test(mapping.folderId)) &&
    (mapping.confirmedFingerprint === undefined || typeof mapping.confirmedFingerprint === "string" && /^[a-f0-9]{64}$/.test(mapping.confirmedFingerprint) && Boolean(mapping.folderId)) &&
    typeof mapping.registrationKey === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(mapping.registrationKey);
}

function saveHandoffRecord(record: HandoffRecord | null): void {
  if (!record) {
    rmSync(settingsPath(profileFile("handoff")), { force: true });
    handoffRecord = null;
    return;
  }
  if (!validHandoffRecord(record)) throw new Error("Handoff record is invalid");
  const saved = { ...record, scope: validateSyncScope(record.scope) };
  savePrivate(profileFile("handoff"), JSON.stringify(saved));
  handoffRecord = saved;
}

function saveWorkspaceSyncProfile(next: WorkspaceSyncProfile): void {
  if (!credentials || !activeProfile || !safeStorageReady() || !validWorkspaceSyncProfile(next, credentials)) {
    throw new Error("Could not safely save Workspace sync state");
  }
  savePrivate(profileFile("workspace-sync"), safeStorage.encryptString(JSON.stringify(next)));
  workspaceSyncProfile = next;
}
function readOptional(name: string): string | null {
  try { return readFileSync(settingsPath(name), "utf8"); }
  catch (error) { if ((error as NodeJS.ErrnoException).code === "ENOENT") return null; throw error; }
}

function readOptionalBuffer(name: string): Buffer | null {
  try { return readFileSync(settingsPath(name)); }
  catch (error) { if ((error as NodeJS.ErrnoException).code === "ENOENT") return null; throw error; }
}

function desktopNotificationProfileFile(auth: Credentials): string {
  const accountProfile = createHash("sha256").update(`${auth.serviceInstanceID}\0${auth.accountName}`).digest("hex");
  return `desktop-notifications-${accountProfile}.bin`;
}

function emptyDesktopNotificationProfile(auth: Credentials): DesktopNotificationProfile {
  return { version: 1, serviceInstanceID: auth.serviceInstanceID, accountName: auth.accountName, enabled: false, cursor: null, receiptHashes: [] };
}

function validDesktopNotificationProfile(value: unknown, auth: Credentials): value is DesktopNotificationProfile {
  if (!value || typeof value !== "object") return false;
  const profile = value as Partial<DesktopNotificationProfile>;
  return profile.version === 1 && profile.serviceInstanceID === auth.serviceInstanceID && profile.accountName === auth.accountName &&
    typeof profile.enabled === "boolean" && (profile.cursor === null || typeof profile.cursor === "string" && profile.cursor.length > 0 && profile.cursor.length <= 1024) &&
    Array.isArray(profile.receiptHashes) && profile.receiptHashes.length <= desktopNotificationReceiptLimit &&
    profile.receiptHashes.every((receipt) => typeof receipt === "string" && /^[a-f0-9]{64}$/.test(receipt)) &&
    new Set(profile.receiptHashes).size === profile.receiptHashes.length;
}

function readDesktopNotificationProfile(auth: Credentials): DesktopNotificationProfile {
  if (!safeStorageReady()) throw new Error("Secure operating system storage is unavailable");
  const raw = readOptionalBuffer(desktopNotificationProfileFile(auth));
  if (raw === null) return emptyDesktopNotificationProfile(auth);
  if (raw.byteLength > 1024 * 1024) throw new Error("Desktop notification settings are unavailable");
  const saved = JSON.parse(safeStorage.decryptString(raw)) as unknown;
  if (!validDesktopNotificationProfile(saved, auth)) throw new Error("Desktop notification settings are unavailable");
  return saved;
}

function saveDesktopNotificationProfile(auth: Credentials, profile: DesktopNotificationProfile): void {
  if (!safeStorageReady() || !validDesktopNotificationProfile(profile, auth)) throw new Error("Could not safely save desktop notification settings");
  savePrivate(desktopNotificationProfileFile(auth), safeStorage.encryptString(JSON.stringify(profile)));
}

function desktopNotificationReceiptHash(auth: Credentials, id: string): string {
  return createHash("sha256").update(`${auth.serviceInstanceID}\0${auth.accountName}\0${id}`).digest("hex");
}

function desktopNotificationLoopIsCurrent(loop: DesktopNotificationLoop): boolean {
  return desktopNotificationLoop === loop && loop.generation === desktopNotificationGeneration && credentials === loop.auth &&
    activeProfile === profileID(loop.auth) && !logoutInProgress && loop.profile.enabled;
}

function stopDesktopNotificationPolling(): void {
  desktopNotificationGeneration += 1;
  const loop = desktopNotificationLoop;
  desktopNotificationLoop = null;
  if (!loop) return;
  if (loop.timer) clearInterval(loop.timer);
  loop.controller?.abort();
}

function desktopNotificationNativeAvailable(): boolean {
  try { return app.isPackaged && Notification.isSupported(); }
  catch { return false; }
}

function desktopNotificationWindowIsFocused(): boolean {
  const focusedWindow = BrowserWindow.getFocusedWindow();
  return Boolean(focusedWindow && !focusedWindow.isDestroyed());
}

function showDesktopCompletionNotification(loop: DesktopNotificationLoop): void {
  if (!desktopNotificationNativeAvailable() || desktopNotificationWindowIsFocused() || !desktopNotificationLoopIsCurrent(loop)) return;
  try {
    const notice = new Notification({ title: "Morde", body: zh ? "有一项任务已完成" : "A task has completed" });
    notice.on("failed", () => console.warn("Morde desktop notification delivery failed; in-app notifications remain available"));
    notice.on("click", () => {
      const auth = loop.auth;
      if (credentials !== auth || activeProfile !== profileID(auth) || logoutInProgress) return;
      void openAssistant().then(() => {
        if (credentials !== auth || activeProfile !== profileID(auth) || logoutInProgress) return;
        mainWindow?.show();
        mainWindow?.focus();
      }).catch(() => undefined);
    });
    notice.show();
  } catch { /* The existing in-app notification list remains available when OS delivery fails. */ }
}

function persistDesktopNotificationCursor(loop: DesktopNotificationLoop, cursor: string): void {
  const next = { ...loop.profile, cursor };
  saveDesktopNotificationProfile(loop.auth, next);
  loop.profile = next;
}

function scheduleDesktopNotificationPoll(loop: DesktopNotificationLoop, delay = desktopNotificationIntervalMs): void {
  if (!desktopNotificationLoopIsCurrent(loop) || loop.timer) return;
  loop.timer = setInterval(() => { void pollDesktopNotifications(loop); }, Math.max(delay, 1_000));
  loop.timer.unref();
}

async function rebaselineExpiredDesktopNotificationCursor(loop: DesktopNotificationLoop, signal: AbortSignal): Promise<void> {
  // Move the persisted cursor first. A completion committed after this baseline
  // must be read incrementally even if it also appears in the list snapshot.
  const baseline = await api.notificationUpdates(undefined, signal);
  if (!desktopNotificationLoopIsCurrent(loop)) return;
  persistDesktopNotificationCursor(loop, baseline.cursor);

  let cursor: string | undefined;
  const visited = new Set<string>();
  const listedCompletionIDs = new Set<string>();
  for (let pageNumber = 0; pageNumber < 50; pageNumber++) {
    if (!desktopNotificationLoopIsCurrent(loop)) return;
    const page = await api.notificationListPage(cursor, signal);
    if (!desktopNotificationLoopIsCurrent(loop)) return;
    for (const item of page.items) if (item.kind === "completed") listedCompletionIDs.add(item.id);
    if (!page.nextCursor) break;
    if (visited.has(page.nextCursor)) throw new Error("Morde notification list cursor did not advance");
    visited.add(page.nextCursor);
    cursor = page.nextCursor;
  }

  // Drain completions committed between the baseline and the list scan before
  // recording list IDs as already seen. This keeps the list reconciliation
  // from suppressing a new completion that must still produce a desktop notice.
  let pages = 0;
  while (desktopNotificationLoopIsCurrent(loop) && pages < desktopNotificationPageLimit) {
    const previousCursor = loop.profile.cursor;
    const page = await api.notificationUpdates(previousCursor ?? undefined, signal);
    if (!desktopNotificationLoopIsCurrent(loop)) return;
    if (page.hasMore && page.cursor === previousCursor) throw new Error("Morde notification cursor did not advance");
    await processDesktopNotificationPage(loop, page);
    if (!desktopNotificationLoopIsCurrent(loop)) return;
    pages += 1;
    if (!page.hasMore) {
      let receipts = loop.profile.receiptHashes;
      for (const id of listedCompletionIDs) {
        const receipt = desktopNotificationReceiptHash(loop.auth, id);
        if (!receipts.includes(receipt)) receipts = [...receipts, receipt].slice(-desktopNotificationReceiptLimit);
      }
      if (receipts !== loop.profile.receiptHashes) {
        const reconciled = { ...loop.profile, receiptHashes: receipts };
        saveDesktopNotificationProfile(loop.auth, reconciled);
        loop.profile = reconciled;
      }
      scheduleDesktopNotificationPoll(loop);
      return;
    }
  }
  // Leave list IDs unreconciled while the incremental stream still has pages;
  // the next poll will continue from the durably saved cursor.
  if (desktopNotificationLoopIsCurrent(loop)) scheduleDesktopNotificationPoll(loop, 0);
}

async function processDesktopNotificationPage(loop: DesktopNotificationLoop, page: NotificationUpdatePage): Promise<void> {
  if (!desktopNotificationLoopIsCurrent(loop)) return;
  const canNotify = desktopNotificationNativeAvailable() && !desktopNotificationWindowIsFocused();
  for (const item of page.items) {
    if (item.kind !== "completed" || !canNotify || !desktopNotificationLoopIsCurrent(loop)) continue;
    const receipt = desktopNotificationReceiptHash(loop.auth, item.id);
    if (loop.profile.receiptHashes.includes(receipt)) continue;
    const next = { ...loop.profile, receiptHashes: [...loop.profile.receiptHashes, receipt].slice(-desktopNotificationReceiptLimit) };
    saveDesktopNotificationProfile(loop.auth, next);
    loop.profile = next;
    if (desktopNotificationLoopIsCurrent(loop)) showDesktopCompletionNotification(loop);
  }
  if (desktopNotificationLoopIsCurrent(loop)) persistDesktopNotificationCursor(loop, page.cursor);
}

async function pollDesktopNotifications(loop: DesktopNotificationLoop): Promise<void> {
  if (!desktopNotificationLoopIsCurrent(loop) || loop.polling) return;
  loop.polling = true;
  const controller = new AbortController();
  loop.controller = controller;
  try {
    if (loop.profile.cursor === null) {
      const baseline = await api.notificationUpdates(undefined, controller.signal);
      if (!desktopNotificationLoopIsCurrent(loop)) return;
      // A cursorless response establishes the opt-in baseline; its items are never delivered.
      persistDesktopNotificationCursor(loop, baseline.cursor);
      scheduleDesktopNotificationPoll(loop, baseline.hasMore ? 0 : desktopNotificationIntervalMs);
      return;
    }
    let pages = 0;
    while (desktopNotificationLoopIsCurrent(loop) && pages < desktopNotificationPageLimit) {
      const previousCursor = loop.profile.cursor;
      let page: NotificationUpdatePage;
      try { page = await api.notificationUpdates(previousCursor ?? undefined, controller.signal); }
      catch (error) {
        if (!(error instanceof NotificationCursorExpiredError)) throw error;
        await rebaselineExpiredDesktopNotificationCursor(loop, controller.signal);
        return;
      }
      if (!desktopNotificationLoopIsCurrent(loop)) return;
      if (page.hasMore && page.cursor === previousCursor) throw new Error("Morde notification cursor did not advance");
      await processDesktopNotificationPage(loop, page);
      if (!desktopNotificationLoopIsCurrent(loop)) return;
      pages += 1;
      if (!page.hasMore) {
        scheduleDesktopNotificationPoll(loop);
        return;
      }
    }
    scheduleDesktopNotificationPoll(loop, 0);
  } catch (error) {
    if (desktopNotificationLoopIsCurrent(loop)) {
      if (String(error).includes("Authorization expired or revoked")) clearAuthorization();
      else scheduleDesktopNotificationPoll(loop);
    }
  } finally {
    if (loop.controller === controller) loop.controller = null;
    loop.polling = false;
  }
}

function startDesktopNotificationPolling(auth: Credentials, profile: DesktopNotificationProfile): void {
  stopDesktopNotificationPolling();
  if (!profile.enabled || credentials !== auth || activeProfile !== profileID(auth) || logoutInProgress) return;
  const loop: DesktopNotificationLoop = {
    auth, profile, generation: desktopNotificationGeneration, timer: null, controller: null, polling: false,
  };
  desktopNotificationLoop = loop;
  void pollDesktopNotifications(loop);
}

function resumeDesktopNotificationPolling(auth: Credentials): void {
  if (credentials !== auth || activeProfile !== profileID(auth) || credentialExpired(auth.clientExpiresAt)) return;
  try {
    const profile = readDesktopNotificationProfile(auth);
    if (profile.enabled) startDesktopNotificationPolling(auth, profile);
  } catch { /* Corrupt or unavailable local settings keep desktop delivery off; in-app notifications remain available. */ }
}

function desktopNotificationSettings(): { enabled: boolean } {
  const auth = credentials;
  if (!auth || !activeProfile || activeProfile !== profileID(auth) || logoutInProgress) throw new Error("请先登录 Morde");
  return { enabled: readDesktopNotificationProfile(auth).enabled };
}

function setDesktopNotificationsEnabled(enabled: unknown): { enabled: boolean } {
  if (typeof enabled !== "boolean") throw new Error("Desktop notification setting must be on or off");
  const auth = credentials;
  if (!auth || !activeProfile || activeProfile !== profileID(auth) || logoutInProgress) throw new Error("请先登录 Morde");
  const previous = readDesktopNotificationProfile(auth);
  const next = { ...previous, enabled, ...(enabled ? { cursor: null } : {}) };
  saveDesktopNotificationProfile(auth, next);
  if (enabled) startDesktopNotificationPolling(auth, next);
  else stopDesktopNotificationPolling();
  return { enabled: next.enabled };
}

type PendingRevocation = { origin: string; serviceInstanceID: string; installationID: string; clientInstanceID: string | null; createdAt: string };

function readPendingRevocations(): PendingRevocation[] {
  const raw = readOptional("pending-revocations.json");
  if (raw === null) return [];
  const saved = JSON.parse(raw) as unknown;
  if (!Array.isArray(saved) || !saved.every((item) => item && typeof item === "object" &&
    typeof item.origin === "string" && item.origin === portalOrigin(item.origin) &&
    typeof item.serviceInstanceID === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(item.serviceInstanceID) &&
    typeof item.installationID === "string" && /^i[a-z0-9]{7}$/.test(item.installationID) &&
    (item.clientInstanceID === null || typeof item.clientInstanceID === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(item.clientInstanceID)) &&
    typeof item.createdAt === "string" && Number.isFinite(Date.parse(item.createdAt)))) throw new Error("Invalid pending revocation list");
  return saved as PendingRevocation[];
}

function sameRevocation(left: PendingRevocation, right: PendingRevocation): boolean {
  return left.origin === right.origin && left.serviceInstanceID === right.serviceInstanceID && left.installationID === right.installationID && left.clientInstanceID === right.clientInstanceID;
}

function rememberPendingRevocation(identity: Omit<PendingRevocation, "createdAt">): void {
  const entry = { ...identity, createdAt: new Date().toISOString() };
  const pending = readPendingRevocations().filter((item) => !sameRevocation(item, entry));
  savePrivate("pending-revocations.json", JSON.stringify([...pending, entry]));
}

function confirmPendingRevocation(identity: Omit<PendingRevocation, "createdAt">): void {
  const pending = readPendingRevocations().filter((item) => !sameRevocation(item, { ...identity, createdAt: "" }));
  if (pending.length) savePrivate("pending-revocations.json", JSON.stringify(pending));
  else rmSync(settingsPath("pending-revocations.json"), { force: true });
}

function loadClientLoginAttempts(): void {
  try {
    if (existsSync(settingsPath("client-login-attempts.invalid"))) {
      clientLoginAttemptsError = true;
      return;
    }
    const raw = readOptional("client-login-attempts.json");
    if (raw === null) return;
    // Keep the signed 64-bit JSON integer exact in JavaScript by parsing its decimal token as text.
    const saved = JSON.parse(raw.replace(/("attemptGeneration"\s*:\s*)(\d+)(?=\s*[,}])/g, '$1"$2"')) as Record<string, unknown>;
    if (!saved || Array.isArray(saved) || typeof saved !== "object") throw new Error("Invalid client login state");
    const validated: Record<string, ClientLoginFence> = {};
    for (const [key, value] of Object.entries(saved)) {
      const attempt = value as { clientInstanceID?: unknown; attemptGeneration?: unknown; retiredClientInstanceIDs?: unknown; installationID?: unknown; allowLegacyRenewal?: unknown };
      if (!/^[0-9a-f]{64}$/.test(key) || !attempt || typeof attempt !== "object" ||
        typeof attempt.clientInstanceID !== "string" || !/^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(attempt.clientInstanceID) ||
        typeof attempt.attemptGeneration !== "string" || !/^(0|[1-9][0-9]*)$/.test(attempt.attemptGeneration) || BigInt(attempt.attemptGeneration) > 9223372036854775807n ||
        (attempt.retiredClientInstanceIDs !== undefined && (!Array.isArray(attempt.retiredClientInstanceIDs) || !attempt.retiredClientInstanceIDs.every((id) => typeof id === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(id)))) ||
        (attempt.retiredClientInstanceIDs as string[] | undefined)?.includes(attempt.clientInstanceID) ||
        (attempt.installationID !== undefined && attempt.installationID !== null && (typeof attempt.installationID !== "string" || !/^i[a-z0-9]{7}$/.test(attempt.installationID))) ||
        (attempt.allowLegacyRenewal !== undefined && typeof attempt.allowLegacyRenewal !== "boolean")) throw new Error("Invalid client login state");
      const retired = attempt.retiredClientInstanceIDs as string[] | undefined;
      validated[key] = {
        clientInstanceID: attempt.clientInstanceID, attemptGeneration: attempt.attemptGeneration,
        retiredClientInstanceIDs: retired ?? [], installationID: (attempt.installationID as string | null | undefined) ?? null,
        allowLegacyRenewal: attempt.allowLegacyRenewal === true,
      };
    }
    clientLoginAttempts = validated;
  } catch { clientLoginAttemptsError = true; }
}

function writeClientLoginAttempts(next: Record<string, ClientLoginFence>): void {
  if (clientLoginAttemptsError) throw new Error("Morde 登录恢复状态无法安全读取或写入，请修复本地状态文件后重试。");
  const serialized = JSON.stringify(next).replace(/("attemptGeneration"\s*:\s*)"(0|[1-9][0-9]*)"/g, "$1$2");
  try { savePrivate("client-login-attempts.json", serialized); }
  catch (error) {
    clientLoginAttemptsError = true;
    try { writeFileSync(settingsPath("client-login-attempts.invalid"), "Login fence persistence failed.", { mode: 0o600 }); } catch { /* Keep the in-memory fence closed if storage is unavailable. */ }
    throw new Error("Morde 登录恢复状态无法安全保存，本次无法安全登录。请修复本地状态文件后重试。", { cause: error });
  }
  clientLoginAttempts = next;
}

function nextClientLoginAttempt(origin: string, accountName: string): ClientLoginAttempt {
  if (clientLoginAttemptsError) throw new Error("Morde 登录恢复状态无法安全读取或写入，请修复本地状态文件后重试。");
  const key = accountProfileID(origin, accountName);
  const current = clientLoginAttempts[key] ?? {
    clientInstanceID: randomUUID(), attemptGeneration: "0", retiredClientInstanceIDs: [], installationID: null, allowLegacyRenewal: true,
  };
  if (BigInt(current.attemptGeneration) >= 9223372036854775807n) {
    throw new Error("登录尝试计数无法继续，请修复本地状态后重试。");
  }
  const next = { ...current, attemptGeneration: (BigInt(current.attemptGeneration) + 1n).toString() };
  writeClientLoginAttempts({ ...clientLoginAttempts, [key]: next });
  return { ...next, idempotencyKey: randomUUID() };
}

function isCurrentClientLoginAttempt(origin: string, accountName: string, attempt: ClientLoginAttempt): boolean {
  const current = clientLoginAttempts[accountProfileID(origin, accountName)];
  return current?.clientInstanceID === attempt.clientInstanceID && current.attemptGeneration === attempt.attemptGeneration;
}

function isClientLoginStateChanged(error: unknown): boolean {
  return error instanceof Error && (error as Error & { code?: string }).code === "conflict" &&
    (error as Error & { reason?: string }).reason === "client_login_state_changed";
}

function bindClientInstallation(origin: string, accountName: string, attempt: ClientLoginAttempt, installationID: string): void {
  const key = accountProfileID(origin, accountName);
  const current = clientLoginAttempts[key];
  if (!current || current.clientInstanceID !== attempt.clientInstanceID || current.attemptGeneration !== attempt.attemptGeneration) {
    throw new Error("较新的登录尝试已开始，已丢弃此响应。请使用最新尝试登录。");
  }
  writeClientLoginAttempts({ ...clientLoginAttempts, [key]: { ...current, installationID, allowLegacyRenewal: false } });
}

function rotateClientInstanceID(origin: string, accountName: string): void {
  if (clientLoginAttemptsError) throw new Error("Morde 登录恢复状态无法读取，请修复本地状态文件后重试。");
  const key = accountProfileID(origin, accountName);
  const old = clientLoginAttempts[key];
  let clientInstanceID = randomUUID();
  const retiredClientInstanceIDs = [...(old?.retiredClientInstanceIDs ?? []), ...(old ? [old.clientInstanceID] : [])];
  while (retiredClientInstanceIDs.includes(clientInstanceID)) clientInstanceID = randomUUID();
  writeClientLoginAttempts({ ...clientLoginAttempts, [key]: {
    clientInstanceID, attemptGeneration: "0", retiredClientInstanceIDs, installationID: null, allowLegacyRenewal: false,
  } });
}

let storageNameInitialized = false;
function safeStorageReady(): boolean {
  if (!safeStorage.isEncryptionAvailable()) return false;
  if (process.platform === "linux" && !["gnome_libsecret", "kwallet", "kwallet5", "kwallet6"].includes(safeStorage.getSelectedStorageBackend())) return false;
  if (!storageNameInitialized) { app.setName("morde-pc"); storageNameInitialized = true; }
  return true;
}

function decodeWorkspaceSyncBase64(value: unknown, maxBytes: number): Buffer | null {
  if (typeof value !== "string" || !/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(value)) return null;
  const decoded = Buffer.from(value, "base64");
  return decoded.length > 0 && decoded.length <= maxBytes && decoded.toString("base64") === value ? decoded : null;
}

function validWorkspaceSyncRelayAddress(value: unknown, expectedDeviceID: string): value is string {
  if (typeof value !== "string" || value.length > 2048) return false;
  try {
    const url = new URL(value), entries = [...url.searchParams.entries()];
    return url.protocol === "relay:" && !url.username && !url.password && Boolean(url.hostname) &&
      Number.isInteger(Number(url.port)) && Number(url.port) > 0 && Number(url.port) <= 65535 &&
      url.pathname === "/" && !url.hash && entries.length === 2 &&
      url.searchParams.getAll("id").length === 1 && url.searchParams.get("id") === expectedDeviceID &&
      url.searchParams.getAll("token").length === 1 && /^[A-Za-z0-9_-]{32,128}$/.test(url.searchParams.get("token") ?? "");
  } catch { return false; }
}

function emptyWorkspaceSyncProfile(auth: Credentials): WorkspaceSyncProfile {
  return { version: 1, serviceInstanceID: auth.serviceInstanceID, installationId: auth.installationId, deviceID: null, bindings: {}, pending: {} };
}

function validWorkspaceSyncProfile(value: unknown, auth: Credentials): value is WorkspaceSyncProfile {
  if (!value || typeof value !== "object") return false;
  const saved = value as Partial<WorkspaceSyncProfile>;
  if (saved.version !== 1 || saved.serviceInstanceID !== auth.serviceInstanceID || saved.installationId !== auth.installationId ||
    !(saved.deviceID === null || typeof saved.deviceID === "string" && /^[A-Z2-7]{7}(?:-[A-Z2-7]{7}){7}$/.test(saved.deviceID)) ||
    !saved.bindings || typeof saved.bindings !== "object" || Array.isArray(saved.bindings) ||
    !saved.pending || typeof saved.pending !== "object" || Array.isArray(saved.pending)) return false;
  const bindingStates = new Set(["pending_node", "active", "revoking", "revoked"]);
  const bindingsValid = Object.entries(saved.bindings).every(([workspaceID, value]) => Boolean(value) && /^w[a-z0-9]{7}$/.test(workspaceID) &&
    typeof value.bindingID === "string" && /^d[a-z0-9]{7}$/.test(value.bindingID) &&
    typeof value.folderID === "string" && /^morde-[a-f0-9]{32}$/.test(value.folderID) &&
    typeof value.deviceID === "string" && value.deviceID === saved.deviceID && /^[A-Z2-7]{7}(?:-[A-Z2-7]{7}){7}$/.test(value.deviceID) &&
    typeof value.serverDeviceID === "string" && /^[A-Z2-7]{7}(?:-[A-Z2-7]{7}){7}$/.test(value.serverDeviceID) &&
    validWorkspaceSyncRelayAddress(value.relayAddress, value.serverDeviceID) && bindingStates.has(value.state) && typeof value.enabled === "boolean");
  const pendingValid = Object.entries(saved.pending).every(([workspaceID, value]) => Boolean(value) && /^w[a-z0-9]{7}$/.test(workspaceID) &&
    typeof value.challengeID === "string" && /^n[a-z0-9]{7}$/.test(value.challengeID) &&
    Boolean(decodeWorkspaceSyncBase64(value.signingPayload, 16 * 1024)) && Boolean(decodeWorkspaceSyncBase64(value.signature, 1024)) &&
    typeof value.idempotencyKey === "string" && /^[A-Za-z0-9._~-]{1,128}$/.test(value.idempotencyKey) &&
    typeof value.deviceID === "string" && value.deviceID === saved.deviceID && /^[A-Z2-7]{7}(?:-[A-Z2-7]{7}){7}$/.test(value.deviceID));
  return bindingsValid && pendingValid && (saved.deviceID !== null || Object.keys(saved.bindings).length === 0 && Object.keys(saved.pending).length === 0);
}

function loadProfile(auth: Credentials): void {
  activeProfile = profileID(auth);
  mappings = [];
  projectMappings = [];
  syncCheckpoint = null;
  liveSyncRecords = {};
  liveSyncStateError = null;
  liveSyncCapability = "unknown";
  liveSyncCapabilityMessage = "实时同步能力尚未核实；操作失败关闭。";
  handoffRecord = null;
  profileError = null;
  syncRecoveryWarning = null;
  workspaceSyncProfile = emptyWorkspaceSyncProfile(auth);
  workspaceSyncProfileError = null;
  workspaceSyncError = null;
  const mappingFile = profileFile("mappings");
  const projectMappingFile = profileFile("project-mappings");
  const checkpointFile = profileFile("sync-checkpoint");
  try {
    const raw = readOptional(mappingFile);
    if (raw !== null) {
      const saved = JSON.parse(raw) as Mapping[];
      if (!Array.isArray(saved) || !saved.every((m) => m && /^w[a-z0-9]{7}$/.test(m.workspaceId) && typeof m.directory === "string" && typeof m.dev === "string" && typeof m.ino === "string") || new Set(saved.map((m) => m.workspaceId)).size !== saved.length) throw new Error("Invalid Workspace mapping");
      mappings = saved;
    }
  } catch { profileError = "本机同步配置无法读取；同步已暂停，请修复本机安全存储。"; }
  try {
    const raw = readOptional(projectMappingFile);
    if (raw !== null) {
      const saved = JSON.parse(raw) as unknown;
      if (!Array.isArray(saved) || !saved.every((item) => validProjectMappingFields(item, false))) throw new Error("Invalid project mapping");
      const upgraded = saved.map((item) => "sourceBindingID" in item ? item as ProjectMapping : { ...item as LegacyProjectMapping, sourceBindingID: randomUUID() });
      if (!upgraded.every(validProjectMapping) || new Set(upgraded.map((item) => item.selectionID)).size !== upgraded.length ||
        new Set(upgraded.map((item) => item.sourceBindingID)).size !== upgraded.length) throw new Error("Invalid project mapping");
      projectMappings = upgraded;
      if (upgraded.some((item, index) => !("sourceBindingID" in saved[index]!))) {
        savePrivate(projectMappingFile, JSON.stringify(upgraded));
      }
    }
  } catch { profileError ??= "本机项目同步配置无法读取；项目同步已暂停，请检查本机安全存储。"; }
  try {
    const raw = readOptional(checkpointFile);
    if (raw !== null) {
      const saved = JSON.parse(raw) as SyncCheckpoint;
      if (!saved || saved.serviceInstanceID !== auth.serviceInstanceID || saved.installationId !== auth.installationId || !/^w[a-z0-9]{7}$/.test(saved.workspaceId) || typeof saved.directory !== "string" || typeof saved.dev !== "string" || typeof saved.ino !== "string" || !/^[A-Za-z0-9._~-]{1,128}$/.test(saved.idempotencyKey) || !["upload", "download", "bidirectional", "live_sync", "handoff_checkpoint", "project_upload"].includes(saved.mode) || (saved.sessionId && !/^p[a-z0-9]{7}$/.test(saved.sessionId)) || (saved.childPid !== undefined && (!Number.isSafeInteger(saved.childPid) || saved.childPid <= 0)) || (saved.handoffTarget !== undefined && (saved.mode !== "handoff_checkpoint" || !["desktop", "cloud_workspace"].includes(saved.handoffTarget))) ||
        (saved.sessionState !== undefined && (saved.mode !== "project_upload" || !["running", "completed", "conflict", "cancelled", "failed", "expired"].includes(saved.sessionState))) ||
        (saved.hostApplicationStatus !== undefined && (saved.mode !== "project_upload" || !["pending_apply", "applied", "conflict", "unknown"].includes(saved.hostApplicationStatus))) ||
        (saved.snapshotFingerprint !== undefined && (saved.mode !== "project_upload" || typeof saved.snapshotFingerprint !== "string" || !/^[a-f0-9]{64}$/.test(saved.snapshotFingerprint))) ||
        (saved.syncOutcome !== undefined && (saved.mode !== "project_upload" || !["failed", "unknown"].includes(saved.syncOutcome))) ||
        (saved.syncMessage !== undefined && (saved.mode !== "project_upload" || typeof saved.syncMessage !== "string" || saved.syncMessage.length > 512 || /[\u0000-\u001f\u007f]/.test(saved.syncMessage))) ||
        (saved.mode === "project_upload" && saved.sessionState === "completed" && !saved.sessionId) ||
        (saved.mode === "project_upload" && (typeof saved.projectSelectionID !== "string" || !/^[0-9a-f-]{36}$/i.test(saved.projectSelectionID) ||
          (saved.sourceBindingID !== undefined && (typeof saved.sourceBindingID !== "string" || !/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(saved.sourceBindingID))) ||
          typeof saved.hostId !== "string" || !/^h[a-z0-9]{7}$/.test(saved.hostId) || typeof saved.folderId !== "string" || !/^morde-[a-f0-9]{32}$/.test(saved.folderId) || typeof saved.projectName !== "string"))) throw new Error("Invalid sync recovery point");
      syncCheckpoint = { ...saved, scope: validateSyncScope(saved.scope === undefined ? [] : saved.scope), ...(saved.mode === "handoff_checkpoint" ? { handoffTarget: saved.handoffTarget ?? "cloud_workspace" } : {}) };
    }
  } catch {
    profileError ??= "本机同步恢复点无法读取；同步已暂停，请修复本机安全存储。";
    syncRecoveryWarning = { state: "unknown", message: "本机同步恢复点无法读取；同步已暂停。" };
  }
  const handoffFile = profileFile("handoff");
  try {
    const raw = readOptional(handoffFile);
    if (raw !== null) {
      const saved = JSON.parse(raw) as unknown;
      if (!validHandoffRecord(saved)) throw new Error("Invalid handoff record");
      handoffRecord = { ...saved, scope: validateSyncScope(saved.scope) };
    }
  } catch { profileError ??= "本机交接记录无法读取；本机同步已暂停，请修复本机安全存储。"; }
  const workspaceSyncFile = profileFile("workspace-sync");
  try {
    const raw = readOptionalBuffer(workspaceSyncFile);
    if (raw !== null) {
      if (!safeStorageReady()) throw new Error("Secure storage is unavailable");
      const saved = JSON.parse(safeStorage.decryptString(raw)) as unknown;
      if (!validWorkspaceSyncProfile(saved, auth)) throw new Error("Invalid Workspace sync state");
      workspaceSyncProfile = saved;
    }
  } catch { workspaceSyncProfileError = "本机 Workspace 节点状态无法读取；节点已暂停，请修复本机安全存储。"; }
  const liveSyncFile = profileFile("live-sync");
  try {
    const raw = readOptionalBuffer(liveSyncFile);
    if (raw !== null) {
      if (raw.byteLength > 4 * 1024 * 1024 || !safeStorageReady()) throw new Error("Secure storage is unavailable");
      const saved = JSON.parse(safeStorage.decryptString(raw)) as unknown;
      if (!validLiveSyncStore(saved, auth)) throw new Error("Invalid live sync profile");
      liveSyncRecords = saved.records;
      let recoveredUncertain = false;
      for (const record of Object.values(liveSyncRecords)) {
        if (["starting", "running", "watching", "scanning", "transferring", "reconnecting", "stopping"].includes(record.state)) {
          record.state = "persisted_uncertain";
          record.recoveryRequired = true;
          record.message = "上次退出时无法确认实时同步的最终结果；先核对原会话再恢复。";
          record.progress = undefined;
          recoveredUncertain = true;
        }
      }
      if (recoveredUncertain) saveLiveSyncRecords();
    }
  } catch {
    liveSyncStateError = "本机实时同步恢复状态无法安全读取；相关操作已暂停。";
  }
  codex.load(auth.serviceInstanceID, auth.installationId);
}

async function workspaceSyncManagedFolders(): Promise<ManagedWorkspaceFolder[]> {
  if (!workspaceSyncProfile) throw new Error("Workspace sync state is unavailable");
  const folders: ManagedWorkspaceFolder[] = [];
  for (const [workspaceID, binding] of Object.entries(workspaceSyncProfile.bindings)) {
    const matches = mappings.filter((item) => item.workspaceId === workspaceID);
    if (matches.length !== 1) throw new Error("Choose exactly one local folder for each registered Workspace");
    const mapping = matches[0]!;
    await confirmWorkspaceMapping(mapping);
    folders.push({
      workspaceID, folderID: binding.folderID, directory: mapping.directory, bindingState: binding.state,
      enabled: binding.enabled, serverDeviceID: binding.serverDeviceID, relayAddress: binding.relayAddress,
    });
  }
  return folders;
}

async function startWorkspaceNode(auth: Credentials): Promise<{ deviceID: string; certificateDER: Uint8Array }> {
  if (credentials !== auth || !activeProfile || workspaceSyncProfileError || !workspaceSyncProfile) throw new Error("Workspace sync profile is unavailable");
  await api.requireWorkspaceSyncCapability();
  const home = join(userData, "workspace-sync-node", activeProfile);
  const deviceID = workspaceNode.isRunning() ? workspaceNode.identity().then((identity) => identity.deviceID) :
    workspaceNode.start(home, () => {
      workspaceSyncError = "本机 Workspace 节点意外停止；同步状态未知。";
      notifyState();
    });
  const startedID = await deviceID;
  const identity = await workspaceNode.identity();
  if (identity.deviceID !== startedID) throw new Error("Syncthing device identity changed during startup");
  if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while starting Workspace sync");
  if (workspaceSyncProfile.deviceID && workspaceSyncProfile.deviceID !== identity.deviceID) {
    throw new Error("This installation's Syncthing identity changed; its Workspace bindings need repair");
  }
  if (!workspaceSyncProfile.deviceID) saveWorkspaceSyncProfile({ ...workspaceSyncProfile, deviceID: identity.deviceID });
  return identity;
}

async function refreshLiveSyncCapability(auth = credentials): Promise<void> {
  if (!auth) {
    liveSyncCapability = "unknown";
    liveSyncCapabilityMessage = "请先登录后核验实时同步能力。";
    return;
  }
  try {
    await api.requireWorkspaceSyncCapability();
    if (credentials !== auth) return;
    liveSyncCapability = "enabled";
    liveSyncCapabilityMessage = "";
  } catch {
    if (credentials !== auth) return;
    liveSyncCapability = "disabled";
    liveSyncCapabilityMessage = "服务端未开放或暂时无法核验 Workspace 同步能力；实时同步已禁用。";
  }
  notifyState();
}

function liveSyncEventState(progress?: Record<string, string | number>): LiveSyncStatus {
  const state = progress?.state;
  const stage = progress?.stage;
  if (state === "conflict" || stage === "conflict") return "conflict";
  if (state === "reconnecting" || stage === "reconnect" || stage === "reconnecting") return "reconnecting";
  if (stage === "watching" || stage === "watch") return "watching";
  if (stage === "transfer" || stage === "transferring") return "transferring";
  if (stage === "scan" || stage === "scanning" || stage === "planning" || stage === "sync_planning") return "scanning";
  return "running";
}

function persistLiveSyncProgress(workspaceID: string, progressValue?: unknown): void {
  const record = liveSyncRecords[workspaceID];
  if (!record) return;
  const progress = publicSyncProgress(progressValue);
  if (!progress) return;
  let changed = false;
  if (progress.session_id !== undefined && progress.session_id !== record.sessionId) {
    record.sessionId = String(progress.session_id);
    changed = true;
  }
  if (typeof progress.confirmed_revision === "number" && progress.confirmed_revision !== record.lastConfirmedRevision) {
    record.lastConfirmedRevision = progress.confirmed_revision;
    changed = true;
  }
  const nextState = liveSyncEventState(progress);
  if (record.recoveryRequired && nextState === "watching" && typeof progress.confirmed_revision === "number") {
    record.recoveryRequired = false;
    record.message = "原实时同步检查点已核对；正在本机监控 Workspace。";
    changed = true;
  }
  if (record.state !== nextState) {
    record.state = nextState;
    changed = true;
  }
  record.progress = progress;
  if (changed) {
    try { saveLiveSyncRecords(); }
    catch {
      record.state = "persisted_uncertain";
      record.recoveryRequired = true;
      record.message = "实时同步恢复状态无法保存；已请求停止并保留工作目录。";
      void liveSyncRunners.get(workspaceID)?.stop();
    }
  }
  notifyLiveSync(workspaceID);
}

function createLiveSyncRunner(workspaceID: string): MordeSync {
  return new MordeSync(syncBinary, (_state, progress) => persistLiveSyncProgress(workspaceID, progress), (pid) => {
    const record = liveSyncRecords[workspaceID];
    if (!record) throw new Error("Live sync recovery point is missing");
    record.childPid = pid;
    record.state = "running";
    try { saveLiveSyncRecords(); }
    catch {
      record.state = "persisted_uncertain";
      record.recoveryRequired = true;
      record.message = "实时同步进程已启动但恢复点保存失败；正在停止。";
      void liveSyncRunners.get(workspaceID)?.stop();
      throw new Error("Could not save the live sync recovery point; startup was interrupted");
    }
    liveSyncStartWaiters.get(workspaceID)?.resolve();
    liveSyncStartWaiters.delete(workspaceID);
    notifyLiveSync(workspaceID);
  });
}

async function finishLiveSync(workspaceID: string, result: unknown): Promise<void> {
  const record = liveSyncRecords[workspaceID];
  if (!record) return;
  const outcome = result && typeof result === "object" ? result as { session?: { id?: unknown; workspace_id?: unknown; state?: unknown; target_revision?: unknown }; conflicts?: unknown } : null;
  const conflicts = publicSyncConflicts(outcome?.conflicts);
  const session = outcome?.session;
  if (session && typeof session.id === "string" && /^p[a-z0-9]{7}$/.test(session.id) && session.workspace_id === workspaceID && conflicts !== null) {
    record.sessionId = session.id;
    if (Number.isSafeInteger(session.target_revision) && Number(session.target_revision) >= 0) record.lastConfirmedRevision = Number(session.target_revision);
    record.conflicts = conflicts;
    if (conflicts.length || session.state === "conflict") {
      record.state = "conflict";
      record.recoveryRequired = true;
      record.message = "实时同步遇到冲突；两侧数据已保留，自动同步已暂停。请先人工核对冲突。";
    } else {
      record.state = "stopped";
      record.recoveryRequired = false;
      record.message = "实时同步已停止；最后确认 revision 已记录。";
    }
  } else if (!liveSyncStopping.has(workspaceID)) {
    record.state = "persisted_uncertain";
    record.recoveryRequired = true;
    record.message = "实时同步结束但最终结果未确认；请先核对原 session/revision。";
  }
  record.progress = undefined;
  try { saveLiveSyncRecords(); }
  catch {
    record.state = "persisted_uncertain";
    record.recoveryRequired = true;
    record.message = "实时同步结束但恢复状态无法保存；本机状态未知。";
  }
  if (liveSyncRunners.get(workspaceID)?.snapshot() === "idle" && !record.recoveryRequired) liveSyncRunners.delete(workspaceID);
  const waiter = liveSyncStartWaiters.get(workspaceID);
  if (waiter) {
    waiter.reject(new Error(record.message ?? "Live sync ended before startup was confirmed"));
    liveSyncStartWaiters.delete(workspaceID);
  }
  notifyLiveSync(workspaceID);
}

async function failLiveSync(workspaceID: string, error: unknown): Promise<void> {
  const record = liveSyncRecords[workspaceID];
  if (!record) return;
  if (!liveSyncStopping.has(workspaceID)) {
    record.state = "persisted_uncertain";
    record.recoveryRequired = true;
    record.message = "实时同步结果未知；本机恢复点已保留，未自动重试。";
    record.progress = undefined;
    try { saveLiveSyncRecords(); } catch { record.message = "实时同步结果与本机恢复点状态均未知；请保留目录并检查。"; }
  }
  const waiter = liveSyncStartWaiters.get(workspaceID);
  if (waiter) {
    waiter.reject(error instanceof Error ? error : new Error("Live sync could not start"));
    liveSyncStartWaiters.delete(workspaceID);
  }
  notifyLiveSync(workspaceID);
}

async function startLiveSync(workspaceIDInput: unknown, scopeInput: unknown, rescanSecondsInput: unknown, confirmRecoveryInput: unknown): Promise<unknown> {
  const workspaceID = checkedId("workspace", workspaceIDInput);
  const scope = validateSyncScope(scopeInput);
  if (!Number.isSafeInteger(rescanSecondsInput) || (rescanSecondsInput as number) < 5 || (rescanSecondsInput as number) > 3600) {
    throw new Error("Live sync scan interval must be an integer from 5 to 3600 seconds");
  }
  if (typeof confirmRecoveryInput !== "boolean") throw new Error("Live sync recovery confirmation is required");
  const rescanSeconds = rescanSecondsInput as number;
  const auth = credentials;
  if (!auth || !activeProfile || activeProfile !== profileID(auth)) throw new Error("Log in to Morde before starting live sync");
  if (profileError || liveSyncStateError || workspaceSyncProfileError || !workspaceSyncProfile) throw new Error("Local Workspace sync state is unavailable; live sync is paused");
  if (logoutInProgress || preservedOperationInProgress || workspaceSyncOperationInProgress || directorySelectionInProgress || projectDirectorySelectionInProgress || projectUploadInProgress) throw new Error("Another local Workspace operation is in progress");
  if (sync.snapshot() !== "idle" || syncCheckpoint || childMayStillRun(syncCheckpoint)) throw new Error("Resolve the existing sync recovery point before starting live sync");
  if (liveSyncStartWaiters.has(workspaceID) || activeLiveSync(workspaceID)) throw new Error("This Workspace already has a live sync operation");
  const previous = liveSyncRecords[workspaceID];
  if (previous?.state === "conflict") throw new Error("Resolve the reported live sync conflicts before restarting");
  if (previous && (previous.serviceInstanceID !== auth.serviceInstanceID || previous.installationId !== auth.installationId)) throw new Error("Live sync recovery belongs to another service or installation");
  if (previous?.recoveryRequired && confirmRecoveryInput !== true) throw new Error("Confirm recovery only after reviewing the previous live sync state");

  const matches = mappings.filter((mapping) => mapping.workspaceId === workspaceID);
  if (matches.length !== 1) throw new Error("Choose exactly one local folder for this Workspace first");
  const mapping = matches[0]!;
  await confirmWorkspaceMapping(mapping);
  if (previous && (previous.directory !== mapping.directory || previous.dev !== mapping.dev || previous.ino !== mapping.ino)) {
    throw new Error("The Workspace folder identity changed; preserve the old folder and review its recovery state before relinking");
  }
  if (previous && JSON.stringify(previous.scope) !== JSON.stringify(scope)) throw new Error("Resume live sync with its original scope; this directory has no automatic scope reset");
  if (workspaceSyncProfile.bindings[workspaceID]?.enabled) throw new Error("Pause the active Workspace sync binding before starting live sync");
  if (workspaceNode.mayOwnWorkspace()) throw new Error("The local Workspace sync node may still own this folder");
  await assertNoLiveSyncForDirectory(mapping.directory, workspaceID);
  if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while checking live sync prerequisites");

  try {
    await api.requireWorkspaceSyncCapability();
    if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while checking Workspace sync capability");
    liveSyncCapability = "enabled";
    liveSyncCapabilityMessage = "";
  } catch (error) {
    liveSyncCapability = "disabled";
    liveSyncCapabilityMessage = "服务端未开放或暂时无法核验 Workspace 同步能力；实时同步已禁用。";
    notifyState();
    throw error;
  }

  const workspace = await api.workspace(workspaceID) as { state?: string };
  if (credentials !== auth || workspace.state !== "ready") throw new Error("Workspace is not ready for live sync");
  const next: LiveSyncRecord = {
    ...(previous ?? {
      serviceInstanceID: auth.serviceInstanceID,
      installationId: auth.installationId,
      workspaceId: workspaceID,
      directory: mapping.directory,
      dev: mapping.dev,
      ino: mapping.ino,
      scope,
      rescanSeconds,
      idempotencyKey: randomUUID(),
      state: "stopped" as const,
      recoveryRequired: false,
      conflicts: [],
    }),
    scope,
    rescanSeconds,
    state: "starting",
    recoveryRequired: previous?.recoveryRequired ?? false,
    conflicts: [],
    progress: undefined,
    message: previous?.recoveryRequired ? "已获显式恢复确认；正在核对原 session/checkpoint。" : "正在启动本机实时同步。",
  };
  const old = liveSyncRecords[workspaceID];
  liveSyncRecords = { ...liveSyncRecords, [workspaceID]: next };
  try { saveLiveSyncRecords(); }
  catch (error) {
    const restore = { ...liveSyncRecords };
    if (old) restore[workspaceID] = old;
    else delete restore[workspaceID];
    liveSyncRecords = restore;
    throw error;
  }

  let resolveStarted!: () => void;
  let rejectStarted!: (error: Error) => void;
  const started = new Promise<void>((resolve, reject) => { resolveStarted = resolve; rejectStarted = reject; });
  liveSyncStartWaiters.set(workspaceID, { resolve: resolveStarted, reject: rejectStarted });
  let runner = liveSyncRunners.get(workspaceID);
  if (!runner) {
    runner = createLiveSyncRunner(workspaceID);
    liveSyncRunners.set(workspaceID, runner);
  }
  const checkpoint = liveSyncCheckpoint(next);
  if (runner.checkpointMayOwnDirectory(checkpoint)) {
    liveSyncStartWaiters.delete(workspaceID);
    next.state = "persisted_uncertain";
    next.recoveryRequired = true;
    next.message = "旧同步进程仍可能持有目录；实时同步未启动。";
    saveLiveSyncRecords();
    notifyLiveSync(workspaceID);
    throw new Error(next.message);
  }
  void runner.run(auth, mapping, "live_sync", scope, checkpoint,
    () => credentials === auth && !logoutInProgress && !liveSyncStopping.has(workspaceID) && liveSyncRecords[workspaceID]?.state === "starting",
    () => confirmWorkspaceMapping(mapping), rescanSeconds)
    .then((result) => finishLiveSync(workspaceID, result), (error) => failLiveSync(workspaceID, error))
    .catch(() => undefined);
  await started;
  return publicState();
}

async function stopLiveSync(workspaceIDInput: unknown): Promise<unknown> {
  const workspaceID = checkedId("workspace", workspaceIDInput);
  const record = liveSyncRecords[workspaceID];
  const runner = liveSyncRunners.get(workspaceID);
  if (!record || !runner || !activeLiveSync(workspaceID)) throw new Error("This Workspace has no confirmed active live sync process");
  if (liveSyncStopping.has(workspaceID)) throw new Error("Live sync stop is already in progress");
  liveSyncStopping.add(workspaceID);
  record.state = "stopping";
  record.message = "正在停止本机实时同步；最终 session 状态仍需核对。";
  try { saveLiveSyncRecords(); } catch { /* Continue stopping; the last durable recovery record remains. */ }
  notifyLiveSync(workspaceID);
  try {
    const stopped = await runner.stop();
    record.state = "persisted_uncertain";
    record.recoveryRequired = true;
    record.progress = undefined;
    record.message = stopped
      ? "本机停止已确认；云端最终 revision 尚未核对，恢复前需人工确认。"
      : "本机停止状态未确认；保留目录并先核对原 session/revision。";
    if (runner.snapshot() === "idle" && stopped) liveSyncRunners.delete(workspaceID);
    try { saveLiveSyncRecords(); } catch { record.message = "本机停止结果已返回，但恢复点保存失败；当前状态未知。"; }
    return publicLiveSyncRecord(record);
  } finally {
    liveSyncStopping.delete(workspaceID);
    notifyLiveSync(workspaceID);
  }
}

async function stopAllLiveSyncs(): Promise<boolean> {
  let confirmed = true;
  for (const workspaceID of [...liveSyncRunners.keys()]) {
    if (!activeLiveSync(workspaceID)) continue;
    try { await stopLiveSync(workspaceID); }
    catch { confirmed = false; }
  }
  return confirmed;
}

async function registerWorkspaceSyncBinding(auth: Credentials, workspaceID: string, deviceID: string): Promise<LocalWorkspaceSyncBinding> {
  if (!workspaceSyncProfile || credentials !== auth) throw new Error("Authorization changed during Workspace device registration");
  let pending = workspaceSyncProfile.pending[workspaceID];
  const createPending = async (): Promise<PendingWorkspaceSyncRegistration> => {
    const identity = await workspaceNode.identity();
    if (identity.deviceID !== deviceID) throw new Error("Syncthing device identity changed during registration");
    const challenge = await api.createWorkspaceSyncDeviceChallenge(workspaceID, deviceID, identity.certificateDER);
    const signature = await workspaceNode.signDeviceProof(challenge.signingPayload);
    const next: PendingWorkspaceSyncRegistration = {
      challengeID: challenge.id,
      signingPayload: Buffer.from(challenge.signingPayload).toString("base64"),
      signature: Buffer.from(signature).toString("base64"),
      idempotencyKey: randomUUID(),
      deviceID,
    };
    const current = workspaceSyncProfile!;
    saveWorkspaceSyncProfile({ ...current, pending: { ...current.pending, [workspaceID]: next } });
    return next;
  };
  if (pending && pending.deviceID !== deviceID) throw new Error("Pending Workspace registration belongs to another device identity");
  pending ??= await createPending();
  const register = async (value: PendingWorkspaceSyncRegistration) => {
    const payload = decodeWorkspaceSyncBase64(value.signingPayload, 16 * 1024);
    const signature = decodeWorkspaceSyncBase64(value.signature, 1024);
    if (!payload || !signature) throw new Error("Pending Workspace registration is invalid");
    return api.registerWorkspaceSyncDevice(workspaceID, value.challengeID, deviceID, signature, value.idempotencyKey);
  };
  let registered;
  try { registered = await register(pending); }
  catch (error) {
    if (!String(error).includes("HTTP 410")) throw error;
    const current = workspaceSyncProfile!;
    const { [workspaceID]: _expired, ...remaining } = current.pending;
    saveWorkspaceSyncProfile({ ...current, pending: remaining });
    pending = await createPending();
    registered = await register(pending);
  }
  if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed during Workspace device registration");
  const binding: LocalWorkspaceSyncBinding = {
    bindingID: registered.id, folderID: registered.folderID, deviceID: registered.deviceID,
    serverDeviceID: registered.serverDeviceID, relayAddress: registered.relayAddress, state: registered.state, enabled: false,
  };
  const current = workspaceSyncProfile!;
  const { [workspaceID]: _registered, ...remaining } = current.pending;
  saveWorkspaceSyncProfile({ ...current, bindings: { ...current.bindings, [workspaceID]: binding }, pending: remaining });
  return binding;
}

async function configureWorkspaceNode(): Promise<void> {
  try { await workspaceNode.configureWorkspaces(await workspaceSyncManagedFolders()); }
  catch (error) {
    if (!await workspaceNode.stop()) throw new Error("Workspace sync configuration failed and node shutdown was not confirmed; folders remain protected");
    throw error;
  }
}

async function restoreWorkspaceNode(auth: Credentials): Promise<void> {
  if (!workspaceSyncProfile || workspaceSyncProfileError || !Object.values(workspaceSyncProfile.bindings).some((binding) => binding.enabled) || workspaceSyncOperationInProgress) return;
  workspaceSyncOperationInProgress = true;
  try {
    await startWorkspaceNode(auth);
    await configureWorkspaceNode();
    workspaceSyncError = null;
  } catch (error) {
    workspaceSyncError = error instanceof Error ? error.message : "Could not restore Workspace sync";
    if (!await workspaceNode.stop()) workspaceSyncError = "本机 Workspace 节点启动失败且停止状态未确认；目录仍受保护。";
  } finally {
    workspaceSyncOperationInProgress = false;
    notifyState();
  }
}

async function setWorkspaceSyncEnabled(workspaceIDInput: unknown, enabled: unknown): Promise<unknown> {
  const workspaceID = checkedId("workspace", workspaceIDInput);
  if (typeof enabled !== "boolean") throw new Error("Workspace sync switch must be on or off");
  const auth = credentials;
  if (!auth || !workspaceSyncProfile || workspaceSyncProfileError || activeProfile !== profileID(auth)) {
    throw new Error(workspaceSyncProfileError ?? "Log in to Morde before enabling Workspace sync");
  }
  if (workspaceSyncOperationInProgress || preservedOperationInProgress || directorySelectionInProgress || projectDirectorySelectionInProgress || projectUploadInProgress) throw new Error("Another local Workspace operation is in progress");
  if (activeLiveSync(workspaceID) || enabled && (liveSyncRecords[workspaceID]?.recoveryRequired || liveSyncRecords[workspaceID]?.state === "conflict")) throw new Error("Stop or resolve this Workspace's live sync before changing its sync binding");
  if (sync.snapshot() !== "idle" || syncCheckpoint || childMayStillRun(syncCheckpoint)) throw new Error("Resolve the prior sync recovery point before enabling Workspace sync");
  const matches = mappings.filter((item) => item.workspaceId === workspaceID);
  if (matches.length !== 1) throw new Error("Choose exactly one local folder for this Workspace first");
  const mapping = matches[0]!;
  await confirmWorkspaceMapping(mapping);
  if (enabled) {
    const workspace = await api.workspace(workspaceID) as { state?: string };
    if (credentials !== auth || workspace.state !== "ready") throw new Error("Workspace is not ready for sync");
  }

  workspaceSyncOperationInProgress = true;
  try {
    let binding = workspaceSyncProfile.bindings[workspaceID];
    if (enabled) {
      const identity = await startWorkspaceNode(auth);
      binding ??= await registerWorkspaceSyncBinding(auth, workspaceID, identity.deviceID);
      if (binding.deviceID !== identity.deviceID || binding.state === "revoking" || binding.state === "revoked") {
        throw new Error("This Workspace device binding is no longer active; register it again in Morde");
      }
      await configureWorkspaceNode();
      const current = workspaceSyncProfile!;
      saveWorkspaceSyncProfile({ ...current, bindings: { ...current.bindings, [workspaceID]: { ...binding, enabled: true } } });
      try { await configureWorkspaceNode(); }
      catch (error) {
        const latest = workspaceSyncProfile!;
        saveWorkspaceSyncProfile({ ...latest, bindings: { ...latest.bindings, [workspaceID]: { ...latest.bindings[workspaceID]!, enabled: false } } });
        try { await configureWorkspaceNode(); }
        catch { await workspaceNode.stop(); }
        throw error;
      }
    } else if (binding) {
      const current = workspaceSyncProfile;
      saveWorkspaceSyncProfile({ ...current, bindings: { ...current.bindings, [workspaceID]: { ...binding, enabled: false } } });
      if (workspaceNode.isRunning()) await configureWorkspaceNode();
      if (!Object.values(workspaceSyncProfile!.bindings).some((item) => item.enabled) && !await workspaceNode.stop()) {
        throw new Error("Workspace sync node shutdown was not confirmed; its folder remains protected");
      }
    } else if (workspaceSyncProfile.pending[workspaceID]) {
      const current = workspaceSyncProfile;
      const { [workspaceID]: _pending, ...remaining } = current.pending;
      saveWorkspaceSyncProfile({ ...current, pending: remaining });
    }
    if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed during Workspace sync configuration");
    workspaceSyncError = null;
    return publicState();
  } catch (error) {
    workspaceSyncError = error instanceof Error ? error.message : "Workspace sync configuration failed";
    if (!Object.values(workspaceSyncProfile?.bindings ?? {}).some((item) => item.enabled)) await workspaceNode.stop();
    throw error;
  } finally {
    workspaceSyncOperationInProgress = false;
    notifyState();
  }
}

function loadState(): void {
  loadClientLoginAttempts();
  try { lastOrigin = portalOrigin(readFileSync(settingsPath("service-origin.txt"), "utf8").trim()); } catch { lastOrigin = null; }
  try {
    const saved = JSON.parse(readFileSync(settingsPath("installation.json"), "utf8")) as typeof lastInstallation;
    if (saved && saved.origin === portalOrigin(saved.origin) && (saved.serviceInstanceID === undefined || typeof saved.serviceInstanceID === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(saved.serviceInstanceID)) && typeof saved.name === "string" && saved.name && /^i[a-z0-9]{7}$/.test(saved.id)) lastInstallation = saved;
  } catch { lastInstallation = null; }
  try {
    if (safeStorageReady() && existsSync(settingsPath("credentials.bin"))) {
      const saved = JSON.parse(safeStorage.decryptString(readFileSync(settingsPath("credentials.bin")))) as { version?: number; credentials?: Credentials };
      const auth = saved.version === 2 ? saved.credentials : null;
      if (auth && typeof auth.serviceInstanceID === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(auth.serviceInstanceID) && /^i[a-z0-9]{7}$/.test(auth.installationId) && typeof auth.clientCredential === "string" && auth.clientCredential && !credentialExpired(auth.clientExpiresAt)) {
        auth.origin = portalOrigin(auth.origin);
        if (!auth.accountName && lastInstallation?.origin === auth.origin && lastInstallation.id === auth.installationId) auth.accountName = lastInstallation.name;
        if (typeof auth.accountName !== "string" || !auth.accountName) throw new Error("Local account identity is missing");
        credentials = auth;
        lastOrigin = auth.origin;
      } else rmSync(settingsPath("credentials.bin"), { force: true });
    }
  } catch { credentials = null; }
  if (credentials) loadProfile(credentials);
}

function publicState(): unknown {
  if (credentials && credentialExpired(credentials.clientExpiresAt)) clearAuthorization();
  return {
    authenticated: Boolean(credentials), accountName: credentials?.accountName ?? null, origin: credentials?.origin ?? lastOrigin,
    installationId: credentials?.installationId ?? null, expiresAt: credentials?.clientExpiresAt ?? null,
    expiresSoon: credentials ? credentialExpiresSoon(credentials.clientExpiresAt) : false,
    offlineReason: view === "offline" ? offlineReason : null,
    mappings: credentials ? mappings.map(publicMapping) : [], projectMappings: credentials ? projectMappings.map(publicProjectMapping) : [], syncState: sync.snapshot(),
    syncCheckpoint: credentials && syncCheckpoint ? { workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode, installationId: syncCheckpoint.installationId, scope: syncCheckpoint.scope,
      ...(syncCheckpoint.projectSelectionID ? { projectSelectionID: syncCheckpoint.projectSelectionID, projectName: syncCheckpoint.projectName } : {}),
      ...(syncCheckpoint.mode === "project_upload" && syncCheckpoint.sessionId ? { sessionId: syncCheckpoint.sessionId } : {}),
      ...(syncCheckpoint.mode === "project_upload" && syncCheckpoint.sessionState ? { sessionState: syncCheckpoint.sessionState } : {}),
      ...(syncCheckpoint.mode === "project_upload" && syncCheckpoint.hostApplicationStatus ? { hostApplicationStatus: syncCheckpoint.hostApplicationStatus } : {}),
      ...(syncCheckpoint.mode === "project_upload" && !syncCheckpoint.sourceBindingID ? { legacyRecovery: true } : {}),
      ...(syncCheckpoint.handoffTarget ? { handoffTarget: syncCheckpoint.handoffTarget } : {}) } : null,
    syncRecovery: credentials ? syncRecoveryView() : null,
    liveSyncCapability: credentials ? liveSyncCapability : "disabled",
    liveSyncCapabilityMessage: credentials ? liveSyncCapabilityMessage : "",
    liveSyncs: credentials ? publicLiveSyncs() : {},
    handoff: credentials ? publicHandoff(handoffRecord) : null,
    codex: credentials ? codex.publicState() : null,
    profileError: credentials ? profileError : null,
    workspaceSync: credentials ? {
      nodeState: workspaceNode.isRunning() ? "running" : workspaceNode.mayOwnWorkspace() ? "unknown" : "stopped",
      error: workspaceSyncProfileError || workspaceSyncError ? redactPrivateValues(workspaceSyncProfileError ?? workspaceSyncError ?? "") : null,
      bindings: Object.fromEntries(Object.entries(workspaceSyncProfile?.bindings ?? {}).map(([id, binding]) => [id, { enabled: binding.enabled, state: binding.state }])),
    } : null,
    storageReady: safeStorageReady(), view,
  };
}

function notifyState(): void {
  const state = publicState();
  mainWindow?.webContents.send("morde:state", state);
  if (codexWindow && !codexWindow.isDestroyed()) {
    codexWindow.webContents.send("morde:codex-state", { authenticated: Boolean(credentials), codex: credentials ? codex.publicState() : null });
  }
  const auth = credentials;
  if (auth && webView && isTrustedPortalBridgePage(webView.webContents.getURL(), portalOriginFor(auth))) {
    const route = sameOriginURL(webView.webContents.getURL(), portalOriginFor(auth))?.pathname;
    if (isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth))) webView.webContents.send("morde:portal-state", publicPortalProjectState());
    if (route === "/codex") webView.webContents.send("morde:codex-state", { authenticated: true, codex: codex.publicState() });
  }
}
function clearTimer(timer: NodeJS.Timeout | null): null { if (timer) clearTimeout(timer); return null; }
function closeHostWindows(): void { void closeNativeWorkbenchEmbed().catch(() => undefined); for (const window of hostWindows) window.close(); }

type HostProjectUploadContext = { host: Record<string, unknown>; workspaceBinding: Record<string, unknown> };

function projectHostUnavailableMessage(host: Record<string, unknown>): string {
  if (host.state_reason === "restore_failed") {
    return "默认云端电脑恢复失败，项目同步已暂停。请联系管理员检查失败原因；不会自动重试或切换到其他电脑。";
  }
  if (host.state_reason === "restore_unknown") {
    return "默认云端电脑恢复结果待核对，项目同步已暂停。请先核实当前运行状态；确认前不要重试，也不会切换到其他电脑。";
  }
  return "默认云端电脑未运行，项目同步已暂停；启动后可重试，不会切换到其他电脑。";
}

async function checkedOwnedHostWorkspace(auth: Credentials, hostIDInput: unknown, workspaceIDInput: unknown, requireRunning = false): Promise<HostProjectUploadContext> {
  const hostID = checkedId("host", hostIDInput);
  const workspaceID = checkedId("workspace", workspaceIDInput);
  const [meValue, hostValue] = await Promise.all([api.me(), api.host(hostID)]) as [Record<string, unknown>, Record<string, unknown>];
  const workspaces = hostValue?.workspaces;
  if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while checking the cloud computer");
  if (!meValue || typeof meValue.id !== "string" || hostValue?.id !== hostID || hostValue.owner_id !== meValue.id ||
    !["running", "stopped"].includes(String(hostValue.state)) || !Array.isArray(workspaces) || workspaces.length !== 1) {
    throw new Error("请选择自己拥有且文件目录已就绪的云端电脑");
  }
  if (requireRunning && hostValue.state !== "running") throw new Error(projectHostUnavailableMessage(hostValue));
  if (requireRunning && hostValue.workspace_runtime_online !== true) throw new Error("默认云端电脑的文件服务未确认在线，项目同步已暂停。");
  const binding = workspaces[0] as Record<string, unknown> | null;
  const workspace = binding?.workspace as Record<string, unknown> | null;
  if (!binding || binding.state !== "active" || !workspace || workspace.id !== workspaceID || workspace.state !== "ready") {
    throw new Error("云端电脑的文件目录未就绪或与所选目标不匹配");
  }
  return { host: hostValue, workspaceBinding: binding };
}

async function requireProjectDefaultHost(auth: Credentials, hostID: string, session?: WebSession): Promise<void> {
  const portalSession = session ?? await api.webSession();
  const preferences = await api.userPreferences(portalSession);
  if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while checking the default cloud computer");
  if (!preferences.defaultHostID) throw new Error("请先设置默认云端电脑；项目同步已暂停。");
  if (preferences.defaultHostID !== hostID) throw new Error("默认云端电脑已更改。请检查原项目绑定；不会自动切换目标。");
}

async function listProjectUploadTargets(): Promise<ProjectTarget[]> {
  const auth = credentials;
  if (!auth || !activeProfile || activeProfile !== profileID(auth)) throw new Error("请先登录 Morde");
  if (profileError) throw new Error(profileError);
  await api.requireProjectUploadCapability();
  const [meValue, hostsValue, portalSession] = await Promise.all([api.me(), api.hosts(), api.webSession()]) as [Record<string, unknown>, { items?: unknown }, WebSession];
  const preferences = await api.userPreferences(portalSession);
  if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while loading cloud computers");
  if (!meValue || typeof meValue.id !== "string" || !hostsValue || !Array.isArray(hostsValue.items)) throw new Error("云端电脑列表无效");
  if (!preferences.defaultHostID) return [];
  const targets: ProjectTarget[] = [];
  for (const rawHost of hostsValue.items) {
    const host = rawHost as Record<string, unknown> | null;
    if (!host || typeof host.id !== "string" || !/^h[a-z0-9]{7}$/.test(host.id) || host.owner_id !== meValue.id ||
      host.id !== preferences.defaultHostID || !["running", "stopped"].includes(String(host.state)) || !Array.isArray(host.workspaces) || host.workspaces.length !== 1) continue;
    const binding = host.workspaces[0] as Record<string, unknown> | null;
    const workspace = binding?.workspace as Record<string, unknown> | null;
    if (!binding || binding.state !== "active" || !workspace || typeof workspace.id !== "string" ||
      !/^w[a-z0-9]{7}$/.test(workspace.id) || workspace.state !== "ready") continue;
    const folders = await api.hostProjectFolders(host.id, portalSession);
    if (credentials !== auth || activeProfile !== profileID(auth)) throw new Error("Authorization changed while loading project folders");
    const rootFolder = folders.find((folder) => folder.folderKind === "workspace_root" && folder.state !== "revoked");
    const projectFolders = folders.filter((folder) => folder.folderKind === "project").map((folder) => ({
      folderID: folder.folderID, projectName: folder.projectName!, relativePath: folder.relativePath, state: folder.state,
    }));
    const blockedMessages = [
      ...(host.state === "running" ? [] : [projectHostUnavailableMessage(host)]),
      ...(host.state !== "running" || host.workspace_runtime_online === true ? [] : ["默认云端电脑的文件服务未确认在线，当前已暂停项目同步。"]),
      ...(rootFolder ? ["此电脑仍有旧版整目录同步，不能同时启用项目同步。"] : []),
    ];
    targets.push({
      hostId: host.id, hostName: typeof host.name === "string" && host.name ? host.name : host.id,
      hostState: host.state as "running" | "stopped",
      workspaceId: workspace.id, workspaceName: typeof workspace.name === "string" && workspace.name ? workspace.name : workspace.id,
      folders: projectFolders,
      ...(blockedMessages.length ? { blockedMessage: blockedMessages.join(" ") } : {}),
    });
  }
  return targets;
}

async function selectProjectDirectory(hostIDInput: unknown, workspaceIDInput: unknown): Promise<unknown> {
  if (preservedOperationInProgress || workspaceSyncOperationInProgress || projectDirectorySelectionInProgress || projectUploadInProgress) throw new Error("当前有本机文件操作正在运行");
  if (sync.snapshot() !== "idle" || syncCheckpoint || childMayStillRun(syncCheckpoint)) throw new Error("先完成或处理现有同步恢复点");
  const auth = credentials;
  if (!auth || !activeProfile || activeProfile !== profileID(auth)) throw new Error("请先登录 Morde");
  if (profileError) throw new Error(profileError);
  const hostID = checkedId("host", hostIDInput), workspaceID = checkedId("workspace", workspaceIDInput);
  await api.requireProjectUploadCapability();
  const portalSession = await api.webSession();
  await requireProjectDefaultHost(auth, hostID, portalSession);
  await checkedOwnedHostWorkspace(auth, hostID, workspaceID, true);
  const folders = await api.hostProjectFolders(hostID, portalSession);
  if (folders.some((folder) => folder.folderKind === "workspace_root" && folder.state !== "revoked")) {
    throw new Error("此电脑仍有旧版整目录同步，暂不能启用项目同步");
  }
  if (workspaceSyncProfile?.bindings[workspaceID]?.enabled) throw new Error("先暂停此电脑原有的固定目录同步");
  if (directorySelectionInProgress) throw new Error("另一项本机目录选择正在进行");
  projectDirectorySelectionInProgress = true;
  try {
    const picked = await dialog.showOpenDialog(mainWindow!, { properties: ["openDirectory"] });
    if (picked.canceled || !picked.filePaths[0]) return null;
    const projectName = normalizedProjectName(basename(picked.filePaths[0].replace(/\\/g, "/").replace(/\/+$/, "")));
    const previous = projectMappings.find((item) => item.hostId === hostID && item.workspaceId === workspaceID && item.projectName === projectName);
    const candidate = await checkedProjectDirectory(picked.filePaths[0], workspaceID, previous?.selectionID);
    if (credentials !== auth || sync.snapshot() !== "idle" || syncCheckpoint) throw new Error("本机授权或同步状态已变化，请重新选择");
    await assertNoLiveSyncForDirectory(candidate.directory, workspaceID);
    const sameSource = Boolean(previous && previous.directory === candidate.directory && previous.dev === candidate.dev && previous.ino === candidate.ino);
    const mapping: ProjectMapping = {
      selectionID: sameSource ? previous!.selectionID : randomUUID(),
      sourceBindingID: sameSource ? previous!.sourceBindingID : randomUUID(),
      hostId: hostID, workspaceId: workspaceID, projectName,
      directory: candidate.directory, dev: candidate.dev, ino: candidate.ino,
      ...(previous?.folderId ? { folderId: previous.folderId } : {}),
      ...(sameSource && previous?.confirmedFingerprint ? { confirmedFingerprint: previous.confirmedFingerprint } : {}),
      registrationKey: previous?.registrationKey ?? randomUUID(),
    };
    const next = [...projectMappings.filter((item) => item.hostId !== hostID || item.workspaceId !== workspaceID || item.projectName !== projectName), mapping];
    savePrivate(profileFile("project-mappings"), JSON.stringify(next));
    projectMappings = next;
    notifyState();
    return publicProjectMapping(mapping);
  } finally { projectDirectorySelectionInProgress = false; }
}

async function projectLocalStatus(selectionID: unknown): Promise<{ state: "current" | "pending" | "unknown" }> {
  const auth = credentials;
  const mapping = projectMappings.find((item) => item.selectionID === selectionID);
  if (!auth || !activeProfile || activeProfile !== profileID(auth) || !mapping || profileError || projectUploadInProgress || syncCheckpoint || sync.snapshot() !== "idle") {
    return { state: "unknown" };
  }
  try {
    await confirmProjectMapping(mapping);
    if (!mapping.confirmedFingerprint && mapping.folderId) return { state: "unknown" };
    const fingerprint = await projectFingerprintScanner.projectFingerprint(projectAsMapping(mapping));
    await confirmProjectMapping(mapping);
    if (credentials !== auth || activeProfile !== profileID(auth) || projectUploadInProgress || syncCheckpoint || sync.snapshot() !== "idle" ||
      projectMappings.find((item) => item.selectionID === mapping.selectionID) !== mapping) return { state: "unknown" };
    return { state: mapping.confirmedFingerprint && fingerprint === mapping.confirmedFingerprint ? "current" : "pending" };
  } catch {
    return { state: "unknown" };
  }
}

async function ensureProjectFolder(auth: Credentials, mapping: ProjectMapping, projectName: string): Promise<ProjectSyncFolder> {
  const session = await api.webSession();
  await requireProjectDefaultHost(auth, mapping.hostId, session);
  const { host } = await checkedOwnedHostWorkspace(auth, mapping.hostId, mapping.workspaceId, true);
  if (credentials !== auth) throw new Error("Authorization changed before project folder registration");
  const folders = await api.hostProjectFolders(mapping.hostId, session);
  if (folders.some((folder) => folder.folderKind === "workspace_root" && folder.state !== "revoked")) {
    throw new Error("目标电脑仍登记为旧版整目录同步；项目同步已停止");
  }
  let folder: ProjectSyncFolder | undefined;
  if (mapping.folderId) {
    folder = folders.find((item) => item.folderID === mapping.folderId);
    if (!folder || folder.folderKind !== "project" || folder.workspaceID !== mapping.workspaceId || folder.projectName !== projectName ||
      folder.relativePath !== "project/" + projectName || folder.state === "revoked" || folder.syncAvailable) {
      throw new Error("登记的项目目录已变化或撤销；请检查云端目录后重新选择");
    }
  } else {
    const matching = folders.filter((item) => item.folderKind === "project" && item.projectName === projectName);
    if (matching.some((item) => item.state === "revoked")) throw new Error("同名云端项目目录已撤销，请先在云端处理该目录");
    folder = matching.find((item) => item.state === "active" || item.state === "pending_node");
    if (!folder) folder = await api.registerHostProjectFolder(mapping.hostId, projectName, session, mapping.registrationKey);
    if (folder.workspaceID !== mapping.workspaceId || folder.folderKind !== "project" || folder.projectName !== projectName ||
      folder.relativePath !== "project/" + projectName || folder.state === "revoked" || folder.syncAvailable) {
      throw new Error("云端返回的项目目录与所选电脑不匹配");
    }
  }
  if (credentials !== auth || host.id !== mapping.hostId) throw new Error("Authorization changed while registering the project folder");
  const updated = { ...mapping, projectName, folderId: folder.folderID };
  const next = projectMappings.map((item) => item.selectionID === mapping.selectionID ? updated : item);
  savePrivate(profileFile("project-mappings"), JSON.stringify(next));
  projectMappings = next;
  return folder;
}

type ProjectHostApplicationView = {
  status: ProjectHostApplicationStatus;
  targetRevision?: number;
  appliedRevision?: number;
  impacts: { path: string; state: "applied" | "conflict" | "unknown"; reason?: string }[];
};

function projectHostApplicationImpacts(value: unknown): ProjectHostApplicationView["impacts"] | null {
  if (!Array.isArray(value) || value.length > 100) return null;
  const impacts: ProjectHostApplicationView["impacts"] = [];
  const seen = new Set<string>();
  for (const raw of value) {
    if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
    const impact = raw as Record<string, unknown>;
    if (typeof impact.path !== "string" || impact.path.length > 4096 || /[\u0000-\u001f\u007f]/.test(impact.path)) return null;
    if (impact.path !== ".") {
      try { validateSyncScope([impact.path]); } catch { return null; }
    }
    if (!["applied", "conflict", "unknown"].includes(String(impact.state)) || seen.has(impact.path) ||
      impact.reason !== undefined && (typeof impact.reason !== "string" || !/^[a-z0-9_]{1,64}$/.test(impact.reason))) return null;
    seen.add(impact.path);
    impacts.push({ path: impact.path, state: impact.state as "applied" | "conflict" | "unknown",
      ...(typeof impact.reason === "string" ? { reason: impact.reason } : {}) });
  }
  return impacts;
}

function unknownProjectHostApplication(): ProjectHostApplicationView {
  return { status: "unknown", impacts: [] };
}

async function readProjectHostApplication(auth: Credentials, mapping: ProjectMapping, sessionID: string,
  expectedFolderID: string): Promise<ProjectHostApplicationView> {
  if (!auth.syncCredential || credentialExpired(auth.syncExpiresAt) || credentials !== auth || activeProfile !== profileID(auth)) {
    return unknownProjectHostApplication();
  }
  try {
    const workspaceID = checkedId("workspace", mapping.workspaceId);
    if (!/^p[a-z0-9]{7}$/.test(sessionID)) return unknownProjectHostApplication();
    const validSessionID = sessionID;
    const response = await systemFetch(`${auth.origin}/api/workspaces/${workspaceID}/sync-sessions/${validSessionID}`, {
      headers: { authorization: `Bearer ${auth.syncCredential}`, accept: "application/json" },
      cache: "no-store", redirect: "error", signal: AbortSignal.timeout(20_000),
    });
    if (!response.ok || credentials !== auth) return unknownProjectHostApplication();
    const session = await response.json() as Record<string, unknown>;
    const targetRevision = session?.target_revision;
    if (session?.id !== sessionID || session.workspace_id !== mapping.workspaceId || session.folder_id !== expectedFolderID ||
      session.direction !== "upload" || session.state !== "completed" || !Number.isSafeInteger(targetRevision) || Number(targetRevision) < 0) {
      return unknownProjectHostApplication();
    }
    const hostApplication = session.host_application as Record<string, unknown> | null;
    if (!hostApplication || Array.isArray(hostApplication)) return unknownProjectHostApplication();
    const status = hostApplication.status;
    const manifest = hostApplication.manifest_sha256;
    const bindingVersion = hostApplication.workspace_binding_version;
    const impacts = projectHostApplicationImpacts(hostApplication.impacts);
    if (!(["pending_apply", "applied", "conflict", "unknown"].includes(String(status))) ||
      typeof manifest !== "string" || !/^[a-f0-9]{64}$/.test(manifest) || !Number.isSafeInteger(bindingVersion) || Number(bindingVersion) < 1 ||
      hostApplication.host_id !== mapping.hostId || hostApplication.target_revision !== targetRevision || impacts === null) {
      return unknownProjectHostApplication();
    }
    const runtimeGeneration = hostApplication.runtime_generation;
    const appliedRevision = hostApplication.applied_revision;
    const syncState = hostApplication.sync_state;
    if (!(runtimeGeneration === null || Number.isSafeInteger(runtimeGeneration) && Number(runtimeGeneration) > 0) ||
      !(appliedRevision === null || Number.isSafeInteger(appliedRevision) && Number(appliedRevision) >= 0) ||
      !(syncState === null || syncState === "healthy" || syncState === "conflict")) {
      return unknownProjectHostApplication();
    }
    const { workspaceBinding } = await checkedOwnedHostWorkspace(auth, mapping.hostId, mapping.workspaceId);
    const currentBindingVersion = workspaceBinding.binding_version;
    if (credentials !== auth || !Number.isSafeInteger(currentBindingVersion) || Number(currentBindingVersion) !== Number(bindingVersion)) {
      return unknownProjectHostApplication();
    }
    if (status === "applied") {
      const currentAppliedRevision = workspaceBinding.applied_revision;
      if (runtimeGeneration === null || appliedRevision === null || Number(appliedRevision) < Number(targetRevision) ||
        syncState !== "healthy" || impacts.length !== 0 || !Number.isSafeInteger(currentAppliedRevision) ||
        Number(currentAppliedRevision) < Number(appliedRevision)) return unknownProjectHostApplication();
    }
    return {
      status: status as ProjectHostApplicationStatus,
      targetRevision: Number(targetRevision),
      ...(Number.isSafeInteger(appliedRevision) ? { appliedRevision: Number(appliedRevision) } : {}),
      impacts,
    };
  } catch {
    return unknownProjectHostApplication();
  }
}

function safeHostDisplayName(value: unknown, fallback: string): string {
  if (typeof value !== "string") return fallback;
  const display = value.replace(/[\u0000-\u001f\u007f]/g, " ").trim().slice(0, 120);
  return display || fallback;
}

async function uploadProject(selectionIDInput: unknown, projectNameInput: unknown): Promise<unknown> {
  if (projectUploadInProgress) throw new Error("A project upload is already being prepared or transferred");
  projectUploadInProgress = true;
  try { return await performProjectUpload(selectionIDInput, projectNameInput); }
  catch (error) {
    if (syncCheckpoint?.mode === "project_upload" && syncCheckpoint.projectSelectionID === selectionIDInput &&
      syncCheckpoint.projectName === projectNameInput && !syncCheckpoint.syncOutcome && syncRecoveryWarning?.mode !== "project_upload") {
      markProjectUploadRecovery("failed", error instanceof Error ? error.message : "Project upload failed");
    }
    throw error;
  }
  finally { projectUploadInProgress = false; }
}

async function resolveCompletedProjectUpload(auth: Credentials, mapping: ProjectMapping, checkpoint: SyncCheckpoint): Promise<unknown> {
  if (!checkpoint.sessionId || !checkpoint.folderId || checkpoint.mode !== "project_upload") {
    throw new Error("项目上传恢复点缺少 session 身份；恢复点已保留，状态待核验");
  }
  const application = await readProjectHostApplication(auth, mapping, checkpoint.sessionId, checkpoint.folderId);
  checkpoint.sessionState = "completed";
  checkpoint.hostApplicationStatus = application.status;
  if (application.status === "unknown") {
    syncRecoveryWarning = { state: "unknown", workspaceId: checkpoint.workspaceId, mode: "project_upload", message: "目标电脑的本次应用回执暂时无法核实；项目恢复点已保留。" };
  } else {
    syncRecoveryWarning = null;
  }
  try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(checkpoint)); }
  catch {
    syncRecoveryWarning = { state: "unknown", workspaceId: checkpoint.workspaceId, mode: "project_upload", message: "应用状态已读取，但本机恢复点保存状态未知；请保留并检查恢复点。" };
  }
  let localSnapshotConfirmed = false;
  if (application.status === "applied") {
    try {
      const current = projectMappings.find((item) => item.selectionID === mapping.selectionID);
      if (!current || current.sourceBindingID !== checkpoint.sourceBindingID || current.folderId !== checkpoint.folderId || current.projectName !== checkpoint.projectName) {
        throw new Error("Project mapping changed before confirming the local snapshot");
      }
      const { confirmedFingerprint: _oldFingerprint, ...withoutFingerprint } = current;
      const updated = checkpoint.snapshotFingerprint ? { ...withoutFingerprint, confirmedFingerprint: checkpoint.snapshotFingerprint } : withoutFingerprint;
      const next = projectMappings.map((item) => item.selectionID === current.selectionID ? updated : item);
      savePrivate(profileFile("project-mappings"), JSON.stringify(next));
      projectMappings = next;
      localSnapshotConfirmed = Boolean(checkpoint.snapshotFingerprint);
      removeSyncCheckpointFile();
      syncCheckpoint = null;
      syncRecoveryWarning = null;
    } catch {
      localSnapshotConfirmed = false;
      syncRecoveryWarning = { state: "unknown", workspaceId: checkpoint.workspaceId, mode: "project_upload", message: "云端已应用，但本机状态基线未确认；恢复点已保留。" };
    }
  }
  notifyState();
  return {
    session: { id: checkpoint.sessionId, workspace_id: mapping.workspaceId, folder_id: checkpoint.folderId, state: "completed" },
    conflicts: [], cloudStatus: "confirmed", hostStatus: application.status, localSnapshotConfirmed,
    hostApplication: {
      status: application.status,
      ...(application.targetRevision !== undefined ? { targetRevision: application.targetRevision } : {}),
      ...(application.appliedRevision !== undefined ? { appliedRevision: application.appliedRevision } : {}),
      impacts: application.impacts,
    },
  };
}

async function performProjectUpload(selectionIDInput: unknown, projectNameInput: unknown): Promise<unknown> {
  if (preservedOperationInProgress || directorySelectionInProgress || projectDirectorySelectionInProgress || workspaceSyncOperationInProgress) throw new Error("Finish the local file operation before uploading a project");
  if (profileError) throw new Error(profileError);
  const selectionID = typeof selectionIDInput === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(selectionIDInput)
    ? selectionIDInput : "";
  const projectName = normalizedProjectName(projectNameInput);
  const auth = credentials;
  const mapping = projectMappings.find((item) => item.selectionID === selectionID);
  if (!auth || !activeProfile || activeProfile !== profileID(auth) || !mapping) throw new Error("先选择本机项目文件夹");
  if (mapping.folderId && mapping.projectName !== projectName) throw new Error("项目名已绑定到云端目录；如需更名，请重新选择文件夹并创建新项目目录");
  if (sync.snapshot() !== "idle" || childMayStillRun(syncCheckpoint)) throw new Error("先停止并核对已有的同步操作");
  if (syncCheckpoint?.mode === "project_upload" && !syncCheckpoint.sourceBindingID) {
    throw new Error("旧版项目上传恢复点缺少服务端来源身份；恢复点已保留，不能自动续传");
  }
  if (syncCheckpoint && (syncCheckpoint.mode !== "project_upload" || syncCheckpoint.projectSelectionID !== selectionID ||
    syncCheckpoint.hostId !== mapping.hostId || syncCheckpoint.folderId !== mapping.folderId || syncCheckpoint.projectName !== projectName ||
    syncCheckpoint.sourceBindingID !== mapping.sourceBindingID ||
    syncCheckpoint.workspaceId !== mapping.workspaceId || syncCheckpoint.directory !== mapping.directory ||
    syncCheckpoint.dev !== mapping.dev || syncCheckpoint.ino !== mapping.ino)) {
    throw new Error("另一个同步恢复点仍待处理，请先恢复或明确放弃");
  }
  if (syncCheckpoint?.mode === "project_upload" && syncCheckpoint.sessionState === "completed") {
    return resolveCompletedProjectUpload(auth, mapping, syncCheckpoint);
  }
  await api.requireProjectUploadCapability();
  await requireProjectDefaultHost(auth, mapping.hostId);
  const selectedTarget = await checkedOwnedHostWorkspace(auth, mapping.hostId, mapping.workspaceId, true);
  const selectedHostName = safeHostDisplayName(selectedTarget.host.name, mapping.hostId);
  const confirmation = await dialog.showMessageBox(mainWindow!, {
    type: "warning", buttons: ["上传项目", "取消"], defaultId: 1, cancelId: 1,
    title: "单向上传项目文件夹",
    message: `将“${publicDirectoryName(mapping.directory)}”上传到云端电脑“${selectedHostName}”的项目“${projectName}”`,
    detail: `目标电脑：${selectedHostName}（${mapping.hostId}）\n目标路径：~/workspace/project/${projectName}\n同步范围：完整扫描所选本机根目录下的全部文件和子目录，并保留相对路径。根目录或任何范围内文件、目录不可访问时，整次扫描失败并保留恢复点；不会静默跳过，也不会把不可访问内容视为删除。\n只从本机上传，云端变化不会下载到本机；删除只依据此前 Host 已确认的本机来源快照，不影响云端独立新增内容。`,
    noLink: true,
  });
  if (confirmation.response !== 0) return { cancelled: true };
  if (credentials !== auth) throw new Error("Authorization changed before project upload");
  await requireProjectDefaultHost(auth, mapping.hostId);
  await confirmProjectMapping(mapping);
  await assertNoLiveSyncForDirectory(mapping.directory, mapping.workspaceId);
  if (workspaceSyncProfile?.bindings[mapping.workspaceId]?.enabled) throw new Error("先暂停此工作区已有的固定同步绑定");
  const beforeFolderRegistration = await checkedProjectDirectory(mapping.directory, mapping.workspaceId, mapping.selectionID);
  if (beforeFolderRegistration.directory !== mapping.directory || beforeFolderRegistration.dev !== mapping.dev || beforeFolderRegistration.ino !== mapping.ino) {
    throw new Error("项目文件夹身份已变化，请重新选择");
  }
  const folder = await ensureProjectFolder(auth, mapping, projectName);
  const currentMapping = projectMappings.find((item) => item.selectionID === selectionID);
  if (!currentMapping || currentMapping.folderId !== folder.folderID) throw new Error("本机项目目录映射保存状态未确认");
  const checked = await checkedProjectDirectory(currentMapping.directory, currentMapping.workspaceId, currentMapping.selectionID);
  if (checked.directory !== currentMapping.directory || checked.dev !== currentMapping.dev || checked.ino !== currentMapping.ino) throw new Error("项目文件夹身份已变化，请重新选择");
  await requireProjectDefaultHost(auth, currentMapping.hostId);
  await checkedOwnedHostWorkspace(auth, currentMapping.hostId, currentMapping.workspaceId, true);
  if (syncCheckpoint && syncCheckpoint.folderId !== folder.folderID) throw new Error("当前恢复点属于其他项目目录");
  if (!syncCheckpoint) {
    syncCheckpoint = {
      serviceInstanceID: auth.serviceInstanceID, installationId: auth.installationId, workspaceId: currentMapping.workspaceId,
      directory: currentMapping.directory, dev: currentMapping.dev, ino: currentMapping.ino, mode: "project_upload", scope: [],
      projectSelectionID: selectionID, sourceBindingID: currentMapping.sourceBindingID,
      hostId: currentMapping.hostId, folderId: folder.folderID, projectName,
      idempotencyKey: randomUUID(),
    };
    try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint)); }
    catch {
      syncRecoveryWarning = { state: "failed", workspaceId: currentMapping.workspaceId, mode: "project_upload", message: "本机恢复点未能保存；上传未启动。" };
      syncCheckpoint = null;
      notifyState();
      throw new Error("Could not save the project upload recovery point; upload was not started");
    }
    syncRecoveryWarning = null;
  }
  let result: unknown;
  if (syncCheckpoint?.mode === "project_upload" && (syncCheckpoint.syncOutcome || syncCheckpoint.syncMessage)) {
    delete syncCheckpoint.syncOutcome;
    delete syncCheckpoint.syncMessage;
    try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint)); }
    catch {
      markProjectUploadRecovery("unknown", "无法更新本机恢复点；同步未启动。恢复点已保留。");
      throw new Error("Could not update the project upload recovery point; upload was not started");
    }
  }
  syncRecoveryWarning = null;
  try {
    result = await sync.run(auth, projectAsMapping(currentMapping), "project_upload", [], syncCheckpoint,
      () => credentials === auth && !logoutInProgress,
      () => confirmProjectMapping(currentMapping));
  } catch (error) {
    const failureState = error instanceof SyncRunError ? error.outcome : "failed";
    markProjectUploadRecovery(failureState, error instanceof Error ? error.message : "Project upload failed");
    throw error;
  } finally { if (sync.snapshot() === "idle" && !childMayStillRun(syncCheckpoint)) clearConfirmedChild(); }
  const outcome = result && typeof result === "object" ? result as { session?: { id?: unknown; workspace_id?: unknown; folder_id?: unknown; state?: unknown }; conflicts?: unknown; snapshot_fingerprint?: unknown } : null;
  const session = outcome?.session;
  const conflicts = publicSyncConflicts(outcome?.conflicts);
  if (!session || typeof session.id !== "string" || !/^p[a-z0-9]{7}$/.test(session.id) || session.workspace_id !== currentMapping.workspaceId ||
    session.folder_id !== folder.folderID || !["running", "completed", "conflict", "cancelled", "failed", "expired"].includes(String(session.state)) || conflicts === null) {
    markProjectUploadRecovery("unknown", "上传结果无法核实；本机恢复点已保留。");
    throw new Error("Project upload result is unknown; the recovery point was retained");
  }
  if (syncCheckpoint?.mode === "project_upload" && syncCheckpoint.sessionId && syncCheckpoint.sessionId !== session.id) {
    markProjectUploadRecovery("unknown", "上传返回的 session 与本机恢复点不一致；恢复点已保留。");
    throw new Error("Project upload returned a different session than its recovery point; the recovery point was retained");
  }
  if (session.state === "completed" && conflicts.length === 0) {
    if (!syncCheckpoint || syncCheckpoint.mode !== "project_upload") throw new Error("Project upload recovery point is missing");
    syncCheckpoint.sessionId = session.id;
    syncCheckpoint.sessionState = "completed";
    syncCheckpoint.hostApplicationStatus = "pending_apply";
    if (typeof outcome?.snapshot_fingerprint === "string" && /^[a-f0-9]{64}$/.test(outcome.snapshot_fingerprint)) syncCheckpoint.snapshotFingerprint = outcome.snapshot_fingerprint;
    else delete syncCheckpoint.snapshotFingerprint;
    delete syncCheckpoint.childPid;
    try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint)); }
    catch {
      syncRecoveryWarning = { state: "unknown", workspaceId: syncCheckpoint.workspaceId, mode: "project_upload", message: "云端已提交，但目标电脑回执恢复点保存状态未知；本次状态待核验。" };
      notifyState();
      throw new Error("Project upload committed, but its Host receipt recovery point could not be confirmed");
    }
    syncRecoveryWarning = null;
    notifyState();
    return resolveCompletedProjectUpload(auth, currentMapping, syncCheckpoint);
  }
  if (session.state === "running" && syncCheckpoint?.mode === "project_upload") {
    syncCheckpoint.sessionId = session.id;
    syncCheckpoint.sessionState = "running";
    delete syncCheckpoint.hostApplicationStatus;
    try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint)); }
    catch {
      syncRecoveryWarning = { state: "unknown", workspaceId: syncCheckpoint.workspaceId, mode: "project_upload", message: "上传仍在处理中，但 session 恢复点保存状态未知；请保留本机目录。" };
      notifyState();
      throw new Error("Project upload is still running, but its recovery point could not be confirmed");
    }
    notifyState();
  }
  if (session.state !== "running") {
    // morde-sync removes local session metadata after a terminal response. Keep
    // only non-terminal checkpoints so the UI never offers an impossible resume.
    removeSyncCheckpointFile();
    syncCheckpoint = null;
    syncRecoveryWarning = null;
    notifyState();
  }
  return { session: { id: session.id, workspace_id: currentMapping.workspaceId, folder_id: folder.folderID, state: String(session.state) }, conflicts, cloudStatus: "pending" };
}

function detachWeb(): void {
  void voiceRecognition.stopOwner(webView?.webContents);
  voiceWaveformLease = null;
  closeHostWindows();
  if (webView) {
    if (mainWindow && !mainWindow.isDestroyed() && webAttached) mainWindow.contentView.removeChildView(webView);
    webAttached = false;
    if (!webView.webContents.isDestroyed()) webView.webContents.close();
    webView = null;
  }
  if (webPartition) void webPartition.clearStorageData({ storages: ["cookies"] });
  webPartition = null;
  webRefreshTimer = clearTimer(webRefreshTimer);
}

function clearAuthorization(stopRuntime = true): void {
  stopDesktopNotificationPolling();
  if (!credentials) return;
  void codex.stop();
  if (stopRuntime) {
    for (const [workspaceID, runner] of liveSyncRunners) {
      const record = liveSyncRecords[workspaceID];
      if (!record || !activeLiveSync(workspaceID)) continue;
      liveSyncStopping.add(workspaceID);
      record.state = "persisted_uncertain";
      record.recoveryRequired = true;
      record.message = "本机授权结束时实时同步停止状态待核对；恢复点已保留。";
      try { saveLiveSyncRecords(); } catch { /* The prior durable checkpoint remains and is treated as uncertain on next login. */ }
      void runner.stop().finally(() => {
        liveSyncStopping.delete(workspaceID);
        if (runner.snapshot() === "idle") liveSyncRunners.delete(workspaceID);
        notifyState();
      }).catch(() => undefined);
    }
  }
  credentials = null;
  setPortalSessionConnected(false);
  liveSyncCapability = "unknown";
  detachWeb();
  void stopLocalPortalServer();
  credentialExpiryTimer = clearTimer(credentialExpiryTimer);
  authorizationCheckTimer = clearTimer(authorizationCheckTimer);
  rmSync(settingsPath("credentials.bin"), { force: true });
  if (stopRuntime) {
    void sync.stop().then((stopped) => { if (stopped) clearConfirmedChild(); }).catch(() => undefined);
    void workspaceNode.stop().then((stopped) => {
      if (!stopped) workspaceSyncError = "本机 Workspace 节点停止状态未确认，目录仍受保护。";
      notifyState();
    }).catch(() => { workspaceSyncError = "本机 Workspace 节点停止状态未确认，目录仍受保护。"; notifyState(); });
  }
  notifyState();
}

function scheduleCredentialExpiry(): void {
  credentialExpiryTimer = clearTimer(credentialExpiryTimer);
  const auth = credentials;
  if (!auth) return;
  const expiry = Date.parse(auth.clientExpiresAt);
  if (!Number.isFinite(expiry) || expiry <= Date.now()) { clearAuthorization(); return; }
  credentialExpiryTimer = setTimeout(() => {
    if (credentials !== auth) return;
    if (credentialExpired(auth.clientExpiresAt)) clearAuthorization();
    else scheduleCredentialExpiry();
  }, Math.min(expiry - Date.now(), 2_147_483_647));
  credentialExpiryTimer.unref();
}

function scheduleAuthorizationCheck(): void {
  authorizationCheckTimer = clearTimer(authorizationCheckTimer);
  const auth = credentials;
  if (!auth) return;
  authorizationCheckTimer = setTimeout(() => {
    void api.me().catch((error: unknown) => { if (credentials === auth && String(error).includes("Authorization expired or revoked")) clearAuthorization(); })
      .finally(() => { if (credentials === auth) scheduleAuthorizationCheck(); });
  }, 60_000);
  authorizationCheckTimer.unref();
}

function sameOriginURL(value: string, origin: string): URL | null {
  try { const url = new URL(value); return url.origin === origin && !url.username && !url.password ? url : null; } catch { return null; }
}

function isTrustedAssistantPage(value: string, origin: string): boolean {
  return sameOriginURL(value, origin)?.pathname === "/assistant";
}

function portalOriginFor(auth: Credentials): string {
  return localPortalServer?.serviceOrigin === auth.origin ? localPortalServer.origin : "";
}

async function ensureLocalPortalServer(serviceOrigin: string, hostFrameSource?: string): Promise<LocalPortalServer> {
  if (localPortalServer?.serviceOrigin === serviceOrigin) {
    if (hostFrameSource) localPortalServer.setHostFrameSource(hostFrameSource);
    return localPortalServer;
  }
  await stopLocalPortalServer();
  const directory = process.env.MORDE_TEST_PORTAL_ASSETS || (app.isPackaged
    ? join(process.resourcesPath, "portal")
    : resolve(__dirname, "../../../../../web/portal/dist"));
  const savedPort = readLocalPortalPort();
  const server = await startLocalPortalServer(directory, serviceOrigin, hostFrameSource, savedPort ?? 0, systemFetch);
  if (savedPort === null) {
    try { savePrivate("portal-local-origin.json", JSON.stringify({ version: 1, port: Number(new URL(server.origin).port) })); }
    catch (error) { await server.close(); throw error; }
  }
  localPortalServer = server;
  return localPortalServer;
}

async function stopLocalPortalServer(): Promise<void> {
  const server = localPortalServer;
  localPortalServer = null;
  if (server) localPortalServerClose = server.close().catch(() => undefined);
  await localPortalServerClose;
  localPortalServerClose = null;
}

function readLocalPortalPort(): number | null {
  const raw = readOptional("portal-local-origin.json");
  if (raw === null) return null;
  try {
    const value = JSON.parse(raw) as { version?: unknown; port?: unknown };
    if (value.version === 1 && Number.isSafeInteger(value.port) && (value.port as number) >= 1024 && (value.port as number) <= 65535) return value.port as number;
  } catch { /* Preserve damaged local state and fail closed below. */ }
  throw new Error("Local Portal origin state is invalid; local profile data was preserved");
}

function isTrustedProjectSyncPage(value: string, origin: string): boolean {
  const url = sameOriginURL(value, origin);
  if (!url || url.hash) return false;
  const hasValidHost = url.searchParams.getAll("host").length <= 1 &&
    (!url.searchParams.has("host") || /^h[a-z0-9]{7}$/.test(url.searchParams.get("host") ?? ""));
  if (url.pathname === "/hosts/sync") {
    return hasValidHost && [...url.searchParams.keys()].every((key) => key === "host");
  }
  return url.pathname === "/hosts" && hasValidHost && url.searchParams.getAll("sync").length === 1 &&
    url.searchParams.get("sync") === "1" && [...url.searchParams.keys()].every((key) => key === "sync" || key === "host");
}

function isTrustedPortalBridgePage(value: string, origin: string): boolean {
  const url = sameOriginURL(value, origin);
  if (!url || !["/hosts", "/hosts/sync", "/local-projects", "/codex"].includes(url.pathname)) return false;
  if (url.pathname === "/hosts") {
    return !url.search ? (!url.hash || /^#host-h[a-z0-9]{7}$/.test(url.hash)) : isTrustedProjectSyncPage(value, origin);
  }
  if (url.pathname === "/hosts/sync") return isTrustedProjectSyncPage(value, origin);
  if (url.pathname === "/codex") return !url.search && !url.hash;
  return !url.hash && [...url.searchParams.keys()].every((key) => key === "host") && url.searchParams.getAll("host").length <= 1 &&
    (!url.searchParams.has("host") || /^h[a-z0-9]{7}$/.test(url.searchParams.get("host") ?? ""));
}

function isTrustedHostWorkbenchPage(value: string, origin: string): boolean {
  const url = sameOriginURL(value, origin);
  if (!url || url.pathname !== "/__ch/wb/" || url.hash) return false;
  return [...url.searchParams.keys()].every((key) => key === "tab") && url.searchParams.getAll("tab").length <= 1 &&
    (!url.searchParams.has("tab") || url.searchParams.get("tab") === "workspace");
}

function preloadArguments(mode: "portal" | "host-workbench" | "codex", inherited?: string[]): string[] {
  return [...(inherited ?? []).filter((argument) => !argument.startsWith("--morde-preload-mode=")), `--morde-preload-mode=${mode}`];
}

function trustedPortalBridgeEvent(event: { sender: WebContents; senderFrame: { url: string } | null }, auth: Credentials): boolean {
  const contents = webView?.webContents;
  return Boolean(contents && !contents.isDestroyed() && credentials === auth && event.sender === contents &&
    event.senderFrame === event.sender.mainFrame && isTrustedPortalBridgePage(event.sender.getURL(), portalOriginFor(auth)));
}

function trustedAccountSettingsBridgeEvent(event: { sender: WebContents; senderFrame: { url: string } | null }, auth: Credentials): boolean {
  const contents = webView?.webContents;
  const url = contents && sameOriginURL(contents.getURL(), portalOriginFor(auth));
  return Boolean(contents && !contents.isDestroyed() && credentials === auth && event.sender === contents &&
    event.senderFrame === event.sender.mainFrame && url?.pathname === "/settings" && !url.search && !url.hash);
}

function trustedAssistantVoiceEvent(event: { sender: WebContents; senderFrame: { url: string } | null }, auth: Credentials): boolean {
  const contents = webView?.webContents;
  return Boolean(contents && !contents.isDestroyed() && credentials === auth && event.sender === contents &&
    event.senderFrame === event.sender.mainFrame && isTrustedAssistantPage(event.sender.getURL(), portalOriginFor(auth)));
}

const localCachePages = new Set([
  "/assistant", "/personal", "/projects", "/goals", "/reviews", "/hosts", "/hosts/sync", "/hosts/new",
  "/local-projects", "/workspaces", "/connections", "/clients", "/settings", "/settings/sync", "/notifications", "/codex",
]);

function trustedLocalCacheEvent(event: { sender: WebContents; senderFrame: { url: string } | null }, auth: Credentials): boolean {
  const contents = webView?.webContents;
  const url = contents && !contents.isDestroyed() ? sameOriginURL(contents.getURL(), portalOriginFor(auth)) : null;
  return Boolean(contents && credentials === auth && event.sender === contents &&
    event.senderFrame === contents.mainFrame && url && localCachePages.has(url.pathname));
}

function assistantPageBridgeHandler(channel: string, fn: (...args: unknown[]) => Promise<unknown> | unknown): void {
  ipcMain.handle(channel, async (event, ...args: unknown[]) => {
    const auth = credentials;
    if (!auth || !trustedLocalCacheEvent(event, auth)) throw new Error("Invalid Morde user page");
    if (logoutInProgress) throw new Error("Sign-out is in progress");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    try { return await fn(...args); } catch (error) { return sendError(error); }
  });
}

function voiceRecordingPermissionAllowed(
  contents: WebContents | null,
  requestingUrl: string | undefined,
  isMainFrame: boolean | undefined,
  mediaType: string | undefined,
): boolean {
  const auth = credentials;
  const lease = voiceWaveformLease;
  const origin = auth ? portalOriginFor(auth) : "";
  return Boolean(auth && lease && lease.expiresAt >= Date.now() && lease.remainingAudioRequests > 0 && lease.auth === auth &&
    lease.partition === webPartition && contents && !contents.isDestroyed() && contents === lease.owner &&
    contents === webView?.webContents && isMainFrame === true && mediaType === "audio" &&
    isTrustedAssistantPage(contents.getURL(), origin) && typeof requestingUrl === "string" && isTrustedAssistantPage(requestingUrl, origin));
}

const documentLoadOptions = { extraHeaders: "Accept: text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8" };
async function loadAssistantPage(contents: WebContents, url: string): Promise<void> {
  try { await withTimeout(contents.loadURL(url, documentLoadOptions), 20_000, () => contents.stop()); }
  catch { throw new PortalConnectionFailure("assistant"); }
}
function installDocumentErrorRecovery(partition: Session, origin?: string): (contents: WebContents, fallbackURL: string, fallbackLabel: string) => (value: string) => boolean {
  type RecoveryPage = { contents: WebContents; fallbackURL: string; fallbackLabel: string; recoveryPageURL: string | null; blockedDocumentURL: string | null };
  const pages = new Map<number, RecoveryPage>();
  partition.webRequest.onHeadersReceived({ urls: origin ? [`${origin}/*`] : ["<all_urls>"] }, (details, callback) => {
    const contentType = Object.entries(details.responseHeaders ?? {})
      .find(([name]) => name.toLowerCase() === "content-type")?.[1].join(";").toLowerCase() ?? "";
    const isJSONDocument = contentType.includes("application/json") || contentType.includes("+json");
    const page = details.webContentsId === undefined
      ? [...pages.values()].find((candidate) => details.webContents === candidate.contents)
      : pages.get(details.webContentsId);
    if (page && details.resourceType === "mainFrame" && (details.statusCode >= 400 || isJSONDocument)) {
      page.blockedDocumentURL = details.url;
      callback({ cancel: true });
      return;
    }
    callback({});
  });
  return (contents, fallbackURL, fallbackLabel) => {
    const page: RecoveryPage = { contents, fallbackURL, fallbackLabel, recoveryPageURL: null, blockedDocumentURL: null };
    pages.set(contents.id, page);
    contents.on("destroyed", () => pages.delete(contents.id));
    const showRecoveryPage = () => {
      if (contents.isDestroyed()) return;
      const scriptString = (value: string) => JSON.stringify(value).replace(/</g, "\\u003c");
      const html = `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Morde</title><style>*{box-sizing:border-box}body{min-height:100vh;margin:0;padding:24px;display:grid;place-items:center;background:#f5f7fb;color:#1b2932;font:16px/1.6 Inter,system-ui,-apple-system,"Segoe UI",sans-serif}main{width:min(560px,100%);padding:44px 32px;border:1px solid #e3e9ed;border-radius:18px;background:#fff;box-shadow:0 14px 46px #24425417;text-align:center}.mark{width:48px;height:48px;margin:0 auto 18px;display:grid;place-items:center;border:1px solid #f1c9c5;border-radius:50%;color:#b42318;background:#fff4f2;font-size:24px;font-weight:750}h1{margin:0 0 10px;font-size:24px;line-height:1.3}p{margin:0 auto 24px;color:#637784}.actions{display:flex;justify-content:center;flex-wrap:wrap;gap:10px}button{min-height:38px;padding:8px 14px;border:1px solid #c5d0dc;border-radius:9px;background:#fff;color:#34465c;font:600 14px/1.2 Inter,system-ui,sans-serif;cursor:pointer}button.primary{border-color:#2e74a6;background:#2e74a6;color:#fff}</style><body><main role="alert"><div class="mark" aria-hidden="true">!</div><h1>页面暂时无法显示</h1><p>服务没有返回可显示的页面。你可以返回上一页，或回到安全页面继续使用。</p><div class="actions"><button id="back">返回上一页</button><button id="home" class="primary">${fallbackLabel}</button></div></main><script>const fallbackURL=${scriptString(fallbackURL)};document.getElementById('back').onclick=()=>history.length>1?history.back():location.replace(fallbackURL);document.getElementById('home').onclick=()=>location.replace(fallbackURL);</script></body></html>`;
      page.recoveryPageURL = `data:text/html;charset=utf-8,${encodeURIComponent(html)}`;
      void contents.loadURL(page.recoveryPageURL).catch(() => undefined);
    };
    contents.on("did-fail-load", (_event, errorCode, _description, failedURL, isMainFrame) => {
      if (!isMainFrame) return;
      if (page.blockedDocumentURL === failedURL) { page.blockedDocumentURL = null; showRecoveryPage(); return; }
      if (errorCode !== -3 && (origin ? sameOriginURL(failedURL, origin) : /^https?:\/\//i.test(failedURL))) showRecoveryPage();
    });
    return (value) => value === page.recoveryPageURL;
  };
}
function hostEntryURL(value: string, origin: string): { id: string; target: string | null } | null {
  const url = sameOriginURL(value, origin);
  if (!url || url.hash || !/^\/host-entry\/h[a-z0-9]{7}$/.test(url.pathname) || [...url.searchParams.keys()].some((key) => key !== "target") || url.searchParams.getAll("target").length > 1) return null;
  const target = url.searchParams.get("target");
  if (target && target !== "desktop" && target !== "terminal") return null;
  return { id: url.pathname.slice("/host-entry/".length), target };
}

function taskObservationTarget(value: string, serviceOrigin: string): { id: string; url: URL } | null {
  let url: URL;
  try { url = new URL(value); } catch { return null; }
  const id = url.hostname.split(".")[0] ?? "";
  const ticket = url.searchParams.get("ticket");
  if (!/^h[a-z0-9]{7}$/.test(id) || (url.protocol !== "https:" && !localGatewayOrigin(url, serviceOrigin)) || url.username || url.password || url.hash ||
    url.pathname !== "/__ch/task-auth" || url.searchParams.getAll("ticket").length !== 1 || !/^[A-Za-z0-9_-]{40,128}$/.test(ticket ?? "") ||
    [...url.searchParams.keys()].some((key) => key !== "ticket")) return null;
  return { id, url };
}

function taskObservationPage(value: string, origin: string): boolean {
  const url = sameOriginURL(value, origin);
  if (!url || url.hash) return false;
  if (url.pathname === "/__ch/task-auth") {
    const ticket = url.searchParams.get("ticket");
    return url.searchParams.getAll("ticket").length === 1 && /^[A-Za-z0-9_-]{40,128}$/.test(ticket ?? "") &&
      [...url.searchParams.keys()].every((key) => key === "ticket");
  }
  if (url.pathname !== "/__ch/wb/") return false;
  const taskID = url.searchParams.get("task_id");
  return url.searchParams.getAll("task_id").length === 1 && /^q[a-z0-9]{7}$/.test(taskID ?? "") &&
    [...url.searchParams.keys()].every((key) => key === "task_id");
}

function isOAuthURL(value: string): boolean {
  try {
    const url = new URL(value);
    return url.protocol === "https:" && !url.username && !url.password;
  } catch { return false; }
}

function guardOAuthPopupWindow(win: BrowserWindow): void {
  win.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  win.webContents.on("will-navigate", (event, value) => {
    if (value !== "about:blank" && !isOAuthURL(value)) event.preventDefault();
  });
  win.webContents.on("will-redirect", (event, value) => {
    if (!isOAuthURL(value)) event.preventDefault();
  });
}

function guardTaskObservationWindow(win: BrowserWindow, auth: Credentials, isRecoveryPage: (value: string) => boolean): void {
  let allowedGateway: string | null = null;
  let authorizing = false;
  win.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  win.webContents.on("will-navigate", (event, value) => {
    if (isRecoveryPage(value) || value === "about:blank" || (allowedGateway && taskObservationPage(value, allowedGateway))) return;
    const target = taskObservationTarget(value, auth.origin);
    event.preventDefault();
    if (!target || authorizing || credentials !== auth) {
      if (!win.isDestroyed()) win.close();
      return;
    }
    authorizing = true;
    void hostOrigin(target.id, false, auth.origin).then((expected) => {
      if (expected !== target.url.origin || credentials !== auth || win.isDestroyed()) throw new Error("Task observation Host changed");
      allowedGateway = expected;
      return win.loadURL(target.url.href, documentLoadOptions).catch(() => undefined);
    }).catch(() => { if (!win.isDestroyed()) win.close(); }).finally(() => { authorizing = false; });
  });
  win.webContents.on("will-redirect", (event, value) => {
    if (!allowedGateway || !taskObservationPage(value, allowedGateway)) event.preventDefault();
  });
}

async function hostOrigin(id: string, shared: boolean, serviceOrigin: string): Promise<string> {
  const value = shared ? (await api.sharedHosts() as { items?: Array<{ id: string; url: string }> }).items?.find((item) => item.id === id) : await api.host(id) as { url?: string };
  if (!value?.url) throw new Error("Host is unavailable");
  const url = new URL(value.url);
  if ((url.protocol !== "https:" && !localGatewayOrigin(url, serviceOrigin)) || url.username || url.password) throw new Error("Invalid Host origin");
  return url.origin;
}

function closeNativeWorkbenchEmbed(nonce?: string): Promise<void> {
  const embed = nativeWorkbenchEmbed;
  if (!embed || nonce && embed.nonce !== nonce) return Promise.resolve();
  nativeWorkbenchEmbed = null;
  hostWorkbenchReturnHandlers.delete(embed.view.webContents);
  if (embed.attached && mainWindow && !mainWindow.isDestroyed()) mainWindow.contentView.removeChildView(embed.view);
  embed.view.setVisible(false);
  if (!embed.view.webContents.isDestroyed()) embed.view.webContents.close();
  return embed.partition.clearStorageData();
}

function trustedNativeWorkbenchPage(value: string, embed: NativeWorkbenchEmbed): boolean {
  const url = sameOriginURL(value, embed.hostOrigin);
  if (!url || url.pathname !== "/__ch/wb/" || url.hash) return false;
  const query = url.searchParams;
  return query.getAll("embed").length === 1 && query.get("embed") === "1" &&
    query.getAll("embed_nonce").length === 1 && query.get("embed_nonce") === embed.nonce &&
    query.getAll("tab").length === 1 && embed.targets.includes(query.get("tab") as HostEmbedTarget) &&
    [...query.keys()].every((key) => ["embed", "embed_nonce", "tab"].includes(key));
}

function nativeWorkbenchBridgeEvent(event: { sender: WebContents; senderFrame: { url: string } | null }, auth: Credentials): boolean {
  const contents = webView?.webContents;
  const url = contents && !contents.isDestroyed() ? sameOriginURL(contents.getURL(), portalOriginFor(auth)) : null;
  return Boolean(contents && credentials === auth && event.sender === contents && event.senderFrame === contents.mainFrame && url?.pathname === "/assistant");
}

async function openNativeWorkbenchEmbed(input: unknown): Promise<{ hostID: string; hostOrigin: string; conversationID: string; nonce: string; targets: HostEmbedTarget[] }> {
  const auth = credentials;
  if (!auth || credentialExpired(auth.clientExpiresAt) || !webView || !mainWindow || mainWindow.isDestroyed()) throw new Error("请先登录 Morde，并保持客户端授权有效。");
  if (!input || typeof input !== "object" || Array.isArray(input)) throw new Error("Invalid Workbench request");
  const value = input as Record<string, unknown>;
  const hostID = checkedId("host", value.hostID);
  const conversationID = value.conversationID;
  const initialTarget = value.initialTarget;
  const targets = value.targets;
  if (typeof conversationID !== "string" || !/^c[a-z0-9]{7}$/.test(conversationID) ||
    typeof initialTarget !== "string" || !["browser", "terminal", "workspace", "files", "vscode"].includes(initialTarget) ||
    !Array.isArray(targets) || !targets.every((target) => typeof target === "string") || typeof value.shared !== "boolean") {
    throw new Error("Invalid Workbench request");
  }
  const selectedTargets = targets as HostEmbedTarget[];
  await closeNativeWorkbenchEmbed();
  const host = await hostOrigin(hostID, value.shared, auth.origin);
  if (credentials !== auth) throw new Error("Morde authorization changed; reconnect the computer");
  const portalSession = await api.webSession();
  const ticket = await api.issueHostEmbedTicket(hostID, conversationID, initialTarget, selectedTargets, portalSession);
  if (credentials !== auth) throw new Error("Morde authorization changed; reconnect the computer");
  if (!ticket.targets.every((target) => selectedTargets.includes(target)) || !ticket.targets.includes(initialTarget as HostEmbedTarget)) {
    throw new Error("Host authorization targets changed; refresh and reconnect");
  }
  const exchanged = await exchangeHostEmbedTicket(ticket.exchangeURL, host, auth.origin, ticket.ticket, ticket.embedNonce,
    initialTarget as HostEmbedTarget, ticket.targets, hostEmbedFetch);
  if (credentials !== auth || !webView || !mainWindow || mainWindow.isDestroyed()) throw new Error("Morde authorization changed; reconnect the computer");
  const partition = session.fromPartition(`morde-workbench-${profileID(auth)}`);
  let content: WebContentsView | undefined;
  let embed: NativeWorkbenchEmbed | undefined;
  try {
    await partition.clearStorageData();
    await partition.cookies.set({ url: host, name: "ch_embed", value: exchanged.cookie.value, path: "/", httpOnly: true,
      secure: exchanged.cookie.secure, sameSite: "strict", expirationDate: exchanged.cookie.expirationDate });
    if (credentials !== auth) throw new Error("Morde authorization changed; reconnect the computer");
    const workbenchView = new WebContentsView({ webPreferences: {
      session: partition, contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true,
      preload: join(__dirname, "morde-preload.js"), additionalArguments: preloadArguments("host-workbench"),
    } });
    content = workbenchView;
    workbenchView.setBorderRadius(12);
    const nextEmbed: NativeWorkbenchEmbed = { auth, hostID, hostOrigin: host, conversationID, nonce: ticket.embedNonce,
      targets: ticket.targets, initialTarget: initialTarget as HostEmbedTarget, parent: webView.webContents, view: workbenchView,
      partition, attached: false, initialized: false, visible: false, selectionCommandSeq: 0, lockCommandSeq: 0,
      selectionStateSeq: 0, lockStateSeq: 0 };
    embed = nextEmbed;
    installDownloadAndClipboard(partition, auth.origin);
    mainWindow.contentView.addChildView(workbenchView);
    nextEmbed.attached = true;
    nativeWorkbenchEmbed = nextEmbed;
    workbenchView.setBounds({ x: 0, y: 0, width: 0, height: 0 });
    workbenchView.setVisible(false);
    hostWorkbenchReturnHandlers.set(workbenchView.webContents, () => {
      if (nativeWorkbenchEmbed !== nextEmbed || credentials !== auth || !trustedNativeWorkbenchPage(workbenchView.webContents.getURL(), nextEmbed)) return false;
      void closeNativeWorkbenchEmbed(nextEmbed.nonce).catch(() => undefined);
      return true;
    });
    workbenchView.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
    workbenchView.webContents.on("will-navigate", (event, url) => { if (!trustedNativeWorkbenchPage(url, nextEmbed)) event.preventDefault(); });
    workbenchView.webContents.on("will-redirect", (event, url) => { if (!trustedNativeWorkbenchPage(url, nextEmbed)) event.preventDefault(); });
    workbenchView.webContents.on("did-fail-load", (_event, errorCode, _description, _url, isMainFrame) => {
      if (isMainFrame && errorCode !== -3 && nativeWorkbenchEmbed === nextEmbed) nextEmbed.parent.send("morde:portal-workbench-message", { type: "error", nonce: nextEmbed.nonce, error: "工作台页面加载失败，请重试。" });
    });
    workbenchView.webContents.on("render-process-gone", () => {
      if (nativeWorkbenchEmbed === nextEmbed) nextEmbed.parent.send("morde:portal-workbench-message", { type: "error", nonce: nextEmbed.nonce, error: "工作台进程已停止，请重新连接。" });
    });
    void workbenchView.webContents.loadURL(exchanged.url, documentLoadOptions).catch(() => {
      if (nativeWorkbenchEmbed === nextEmbed) nextEmbed.parent.send("morde:portal-workbench-message", { type: "error", nonce: nextEmbed.nonce, error: "无法打开工作台，请重试。" });
    });
    return { hostID, hostOrigin: host, conversationID, nonce: nextEmbed.nonce, targets: nextEmbed.targets };
  } catch (error) {
    if (embed && nativeWorkbenchEmbed === embed) nativeWorkbenchEmbed = null;
    if (content) {
      hostWorkbenchReturnHandlers.delete(content.webContents);
      try { mainWindow.contentView.removeChildView(content); } catch { /* setup may have failed before attachment */ }
      try { content.setVisible(false); } catch { /* preserve the setup error */ }
      try { if (!content.webContents.isDestroyed()) content.webContents.close(); } catch { /* preserve the setup error */ }
    }
    await partition.clearStorageData().catch(() => undefined);
    throw error;
  }
}

function setNativeWorkbenchBounds(nonce: unknown, value: unknown): { updated: boolean } {
  const embed = nativeWorkbenchEmbed;
  if (typeof nonce !== "string" || !embed || nonce !== embed.nonce || credentials !== embed.auth || !mainWindow || mainWindow.isDestroyed() ||
    !value || typeof value !== "object" || Array.isArray(value)) throw new Error("Invalid Host Workbench bounds request");
  const bounds = value as Record<string, unknown>;
  if (![bounds.x, bounds.y, bounds.width, bounds.height].every((item) => typeof item === "number" && Number.isFinite(item)) ||
    (bounds.x as number) < 0 || (bounds.y as number) < 0 || (bounds.width as number) < 0 || (bounds.height as number) < 0) {
    throw new Error("Invalid Host Workbench bounds request");
  }
  const [width = 0, height = 0] = mainWindow.getContentSize();
  const rect = { x: Math.floor(bounds.x as number), y: Math.floor(bounds.y as number),
    width: Math.ceil(bounds.width as number), height: Math.ceil(bounds.height as number) };
  if (rect.x + rect.width > width || rect.y + rect.height > height) throw new Error("Host Workbench bounds exceed the Morde window");
  embed.view.setBounds(rect);
  embed.visible = rect.width > 0 && rect.height > 0;
  embed.view.setVisible(embed.visible);
  return { updated: true };
}

function sendNativeWorkbenchCommand(nonce: unknown, value: unknown): { sent: boolean } {
  const embed = nativeWorkbenchEmbed;
  if (typeof nonce !== "string" || !embed || nonce !== embed.nonce || credentials !== embed.auth ||
    !value || typeof value !== "object" || Array.isArray(value)) throw new Error("Invalid Host Workbench command");
  const message = value as Record<string, unknown>;
  if (embed.view.webContents.isDestroyed()) return { sent: false };
  if (!trustedNativeWorkbenchPage(embed.view.webContents.getURL(), embed)) {
    if (message.type === "init" && message.conversation_id === embed.conversationID && typeof message.visible === "boolean") {
      embed.initialized = true;
      embed.visible = message.visible;
      return { sent: true };
    }
    if (message.type === "visibility" && embed.initialized && typeof message.visible === "boolean") {
      embed.visible = message.visible;
      return { sent: true };
    }
    return { sent: false };
  }
  let forwarded: Record<string, unknown>;
  if (message.type === "init" && message.conversation_id === embed.conversationID && typeof message.visible === "boolean") {
    embed.initialized = true;
    embed.visible = message.visible;
    forwarded = { type: message.type, conversation_id: embed.conversationID, visible: embed.visible };
  } else if (message.type === "visibility" && embed.initialized && typeof message.visible === "boolean") {
    embed.visible = message.visible;
    forwarded = { type: message.type, conversation_id: embed.conversationID, visible: embed.visible };
  } else if (message.type === "select_target" && embed.initialized &&
    ["browser", "terminal", "files", "vscode"].includes(String(message.target)) &&
    Number.isSafeInteger(message.seq) && message.seq === embed.selectionCommandSeq + 1 &&
    (message.target === "files" ? embed.targets.includes("files") || embed.targets.includes("workspace")
      : embed.targets.includes(message.target as HostEmbedTarget))) {
    embed.selectionCommandSeq = message.seq as number;
    forwarded = { type: message.type, target: message.target, seq: embed.selectionCommandSeq };
  } else if (message.type === "control_lock" && embed.initialized && typeof message.locked === "boolean" &&
    Number.isSafeInteger(message.seq) && message.seq === embed.lockCommandSeq + 1) {
    embed.lockCommandSeq = message.seq as number;
    forwarded = { type: message.type, locked: message.locked, seq: embed.lockCommandSeq };
  } else throw new Error("Invalid Host Workbench command");
  embed.view.webContents.send("morde:host-workbench-message", {
    channel: "morde.workbench.embed", version: 1, nonce: embed.nonce, ...forwarded,
  });
  return { sent: true };
}

function notifyNativeWorkbenchReady(event: { sender: WebContents; senderFrame: { url: string } | null }, nonce: unknown): { ready: boolean } {
  const embed = nativeWorkbenchEmbed;
  if (typeof nonce !== "string" || !embed || event.sender !== embed.view.webContents || event.senderFrame !== event.sender.mainFrame ||
    credentials !== embed.auth || !trustedNativeWorkbenchPage(event.sender.getURL(), embed)) throw new Error("Invalid Host Workbench sender");
  if (embed.initialized) event.sender.send("morde:host-workbench-message", {
    channel: "morde.workbench.embed", version: 1, nonce: embed.nonce, type: "init",
    conversation_id: embed.conversationID, visible: embed.visible,
  });
  embed.parent.send("morde:portal-workbench-message", { type: "ready", nonce: embed.nonce });
  return { ready: true };
}

function notifyNativeWorkbenchState(event: { sender: WebContents; senderFrame: { url: string } | null }, value: unknown): { accepted: boolean } {
  const embed = nativeWorkbenchEmbed;
  if (!embed || event.sender !== embed.view.webContents || event.senderFrame !== event.sender.mainFrame || credentials !== embed.auth ||
    !trustedNativeWorkbenchPage(event.sender.getURL(), embed) || !value || typeof value !== "object" || Array.isArray(value)) throw new Error("Invalid Host Workbench sender");
  const message = value as Record<string, unknown>;
  const activeTarget = message.active_target;
  const stateTargets: HostEmbedTarget[] = ["browser", "terminal", "files", "vscode"];
  const activeTargetAllowed = activeTarget === null || typeof activeTarget === "string" && stateTargets.includes(activeTarget as HostEmbedTarget) &&
    (activeTarget === "files" ? embed.targets.includes("files") || embed.targets.includes("workspace") : embed.targets.includes(activeTarget as HostEmbedTarget));
  const validSequence = (sequence: unknown, latestCommand: number, lastState: number) => sequence === null
    ? lastState === 0
    : Number.isSafeInteger(sequence) && (sequence as number) >= Math.max(1, lastState) && (sequence as number) <= latestCommand;
  const invalidFields = [
    ["nonce", message.nonce === embed.nonce], ["type", message.type === "state"],
    ["conversation_id", message.conversation_id === embed.conversationID], ["host_id", message.host_id === embed.hostID],
    ["workbench_ready", typeof message.workbench_ready === "boolean"],
    ["remote_desktop", ["connecting", "connected", "disconnected", "failed"].includes(String(message.remote_desktop))],
    ["control_state", ["ai", "taking_over", "user", "returning", "unknown"].includes(String(message.control_state))],
    ["control_lease_active", typeof message.control_lease_active === "boolean"],
    ["control_lease_held_by_me", typeof message.control_lease_held_by_me === "boolean"], ["active_target", activeTargetAllowed],
    ["control_version", message.control_version === null || Number.isSafeInteger(message.control_version) && (message.control_version as number) >= 0],
    ["control_locked", typeof message.control_locked === "boolean"],
    ["selection_seq", validSequence(message.selection_seq, embed.selectionCommandSeq, embed.selectionStateSeq)],
    ["lock_seq", validSequence(message.lock_seq, embed.lockCommandSeq, embed.lockStateSeq)],
  ].filter(([, valid]) => !valid).map(([field]) => field);
  if (invalidFields.length) throw new Error(`Invalid Host Workbench state: ${invalidFields.join(",")}`);
  if (typeof message.selection_seq === "number") embed.selectionStateSeq = message.selection_seq;
  if (typeof message.lock_seq === "number") embed.lockStateSeq = message.lock_seq;
  embed.parent.send("morde:portal-workbench-message", {
    type: "state", nonce: embed.nonce, conversation_id: embed.conversationID, host_id: embed.hostID,
    workbench_ready: message.workbench_ready, remote_desktop: message.remote_desktop,
    control_state: message.control_state, control_lease_active: message.control_lease_active,
    control_lease_held_by_me: message.control_lease_held_by_me,
    active_target: activeTarget, control_version: message.control_version, control_locked: message.control_locked,
    selection_seq: message.selection_seq, lock_seq: message.lock_seq,
  });
  return { accepted: true };
}

function guardHostWindow(win: BrowserWindow, entry: { id: string; target: string | null }, auth: Credentials, portalOrigin: string, isRecoveryPage: (value: string) => boolean): void {
  hostWindows.add(win);
  const contents = win.webContents;
  let allowedGateway: string | null = null;
  const returnToMain = () => {
    if (!win.isDestroyed()) win.close();
    if (credentials === auth && mainWindow && !mainWindow.isDestroyed()) {
      showView("web");
      if (mainWindow.isMinimized()) mainWindow.restore();
      mainWindow.show();
      mainWindow.focus();
    }
  };
  hostWorkbenchReturnHandlers.set(contents, () => {
    if (credentials !== auth || !allowedGateway || !isTrustedHostWorkbenchPage(contents.getURL(), allowedGateway)) return false;
    returnToMain();
    return true;
  });
  win.on("closed", () => {
    hostWindows.delete(win);
    hostWorkbenchReturnHandlers.delete(contents);
  });
  win.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  win.webContents.on("will-navigate", (event, value) => {
    if (isRecoveryPage(value)) return;
    const same = sameOriginURL(value, portalOrigin);
    if (same?.pathname === `/host-entry/${entry.id}`) return;
    if (same?.pathname === "/hosts") { event.preventDefault(); returnToMain(); return; }
    try { if (allowedGateway && new URL(value).origin === allowedGateway) return; } catch { /* Reject malformed navigation. */ }
    let target: string;
    try { target = gatewayURL(value, auth.origin); } catch { event.preventDefault(); return; }
    const origin = new URL(target).origin;
    if (allowedGateway === origin && credentials === auth) return;
    event.preventDefault();
    void hostOrigin(entry.id, Boolean(entry.target), auth.origin).then((expected) => {
      if (expected !== origin || credentials !== auth || win.isDestroyed()) throw new Error("Host ticket target changed");
      allowedGateway = origin;
      return win.loadURL(target, documentLoadOptions).catch(() => undefined);
    }).catch((error: unknown) => { if (!win.isDestroyed()) void dialog.showMessageBox(win, { type: "error", message: String(error) }); });
  });
  win.webContents.on("will-redirect", (event, value) => {
    if (isRecoveryPage(value)) return;
    const url = sameOriginURL(value, portalOrigin);
    if (url?.pathname === "/hosts") { event.preventDefault(); returnToMain(); return; }
    const portalEntry = url?.pathname === `/host-entry/${entry.id}`;
    try { if (!portalEntry && new URL(value).origin !== allowedGateway) event.preventDefault(); }
    catch { event.preventDefault(); }
  });
  win.webContents.on("did-navigate-in-page", (_event, value) => {
    if (sameOriginURL(value, portalOrigin)?.pathname === "/hosts") returnToMain();
  });
}

function installDownloadAndClipboard(partition: Session, portalOrigin: string): void {
  if (guardedWebSessions.has(partition)) return;
  guardedWebSessions.add(partition);
  partition.on("will-download", (_event, item, contents) => {
    const source = contents.getURL();
    if (!sameOriginURL(source, portalOrigin) && ![...hostWindows].some((win) => win.webContents === contents) && nativeWorkbenchEmbed?.view.webContents !== contents) { item.cancel(); return; }
    item.setSaveDialogOptions({ title: "保存 Morde 文件" });
  });
  partition.setPermissionCheckHandler((contents, permission, requestingOrigin, details) => {
    if (permission === "clipboard-sanitized-write") {
      return Boolean(contents && !contents.isDestroyed() &&
        (sameOriginURL(contents.getURL(), portalOrigin) || [...hostWindows].some((win) => win.webContents === contents) || nativeWorkbenchEmbed?.view.webContents === contents));
    }
    if (permission !== "media" || !sameOriginURL(requestingOrigin, portalOrigin)) return false;
    const requestingUrl = details && "requestingUrl" in details ? details.requestingUrl : undefined;
    const isMainFrame = details && "isMainFrame" in details ? details.isMainFrame : undefined;
    const mediaType = details && "mediaType" in details ? details.mediaType : undefined;
    return voiceRecordingPermissionAllowed(contents, requestingUrl, isMainFrame, mediaType);
  });
  partition.setPermissionRequestHandler((contents, permission, callback, details) => {
    const trusted = Boolean(sameOriginURL(contents.getURL(), portalOrigin)) || [...hostWindows].some((win) => win.webContents === contents) || nativeWorkbenchEmbed?.view.webContents === contents;
    if (permission === "media") {
      const lease = voiceWaveformLease;
      const requestingUrl = details && "requestingUrl" in details ? details.requestingUrl : undefined;
      const isMainFrame = details && "isMainFrame" in details ? details.isMainFrame : undefined;
      const mediaTypes = details && "mediaTypes" in details ? details.mediaTypes : undefined;
      const allowed = Boolean(mediaTypes?.length === 1 && mediaTypes[0] === "audio" &&
        voiceRecordingPermissionAllowed(contents, requestingUrl, isMainFrame, "audio"));
      if (lease?.owner === contents) {
        if (allowed) {
          lease.remainingAudioRequests -= 1;
          if (lease.remainingAudioRequests < 1) voiceWaveformLease = null;
        } else voiceWaveformLease = null;
      }
      callback(allowed);
      return;
    }
    callback(trusted && permission === "clipboard-sanitized-write");
  });
}

function installNativeEditContextMenu(contents: WebContents, owner: BrowserWindow): void {
  contents.on("context-menu", (_event, params) => {
    if (!params.isEditable && !params.selectionText) return;
    const flags = params.editFlags;
    Menu.buildFromTemplate([
      { role: "undo", enabled: flags.canUndo },
      { role: "redo", enabled: flags.canRedo },
      { type: "separator" },
      { role: "cut", enabled: flags.canCut },
      { role: "copy", enabled: flags.canCopy },
      { role: "paste", enabled: flags.canPaste },
      { role: "selectAll", enabled: flags.canSelectAll },
    ]).popup({ window: owner });
  });
}

function positionWeb(): void {
  if (!mainWindow || !webView) return;
  const bounds = mainWindow.getContentBounds();
  webView.setBounds({ x: 0, y: 0, width: bounds.width, height: bounds.height });
}
function showView(next: "web" | "offline"): void {
  if (next === "offline") void closeNativeWorkbenchEmbed().catch(() => undefined);
  view = next;
  if (next === "web") offlineReason = null;
  if (mainWindow && webView) {
    if (next === "web") {
      if (!webAttached) { mainWindow.contentView.addChildView(webView); webAttached = true; webView.webContents.focus(); }
      positionWeb();
    }
    if (next === "offline" && webAttached) { mainWindow.contentView.removeChildView(webView); webAttached = false; }
  }
  notifyState();
}
function showConnecting(): void {
  view = "connecting";
  offlineReason = null;
  if (mainWindow && webAttached && webView) {
    mainWindow.contentView.removeChildView(webView);
    webAttached = false;
  }
  notifyState();
}
function showOffline(reason: PortalOfflineReason = "unavailable"): void {
  offlineReason = reason;
  showView("offline");
  mainWindow?.webContents.send("morde:sync-state", {
    state: "offline", offlineReason: reason,
    message: "Morde 云端页面暂时无法连接；本机同步状态未改变。",
  });
}

function setPortalSessionConnected(connected: boolean): void {
  if (portalSessionConnected === connected) return;
  portalSessionConnected = connected;
  if (webView && !webView.webContents.isDestroyed()) webView.webContents.send("morde:portal-session-state", { connected });
}

function isTransientSessionFailure(error: unknown): boolean {
  if (error instanceof TypeError) return true;
  if (!(error instanceof Error)) return false;
  return ["AbortError", "TimeoutError"].includes(error.name) ||
    /^(?:net::ERR_|Operation timed out|Morde returned HTTP 5\d\d\b)/i.test(error.message);
}

function handlePortalConnectionFailure(error: unknown): void {
  if (error instanceof PortalConnectionFailure && error.allowCachedView && view === "web" && webAttached) return;
  showOffline(portalOfflineReason(error));
}

function scheduleWebSessionRetry(auth: Credentials): void {
  webRefreshTimer = clearTimer(webRefreshTimer);
  webRefreshTimer = setTimeout(() => {
    void refreshWebSession(auth).catch((error: unknown) => {
      if (credentials === auth) handlePortalConnectionFailure(error);
    });
  }, 30_000);
  webRefreshTimer.unref();
}

async function refreshWebSession(auth: Credentials, initial?: WebSession): Promise<void> {
  if (credentials !== auth || !webPartition) return;
  let next: WebSession;
  try {
    next = initial ?? await api.webSession();
  } catch (error) {
    if (credentials !== auth) return;
    if (String(error).includes("Authorization expired or revoked")) { clearAuthorization(); return; }
    setPortalSessionConnected(false);
    scheduleWebSessionRetry(auth);
    throw new PortalConnectionFailure("session", isTransientSessionFailure(error));
  }
  try {
    if (credentials !== auth || !webPartition) return;
    const localPortal = await ensureLocalPortalServer(auth.origin, next.hostFrameSource);
    if (credentials !== auth || !webPartition) return;
    await webPartition.cookies.set({ url: localPortal.origin, name: "ch_portal", value: next.credential, path: "/", httpOnly: true, secure: false, sameSite: "strict", expirationDate: Date.parse(next.expiresAt) / 1000 });
  } catch {
    if (credentials !== auth) return;
    setPortalSessionConnected(false);
    scheduleWebSessionRetry(auth);
    throw new PortalConnectionFailure("proxy");
  }
  if (credentials !== auth || !webPartition) return;
  setPortalSessionConnected(true);
  webRefreshTimer = clearTimer(webRefreshTimer);
  webRefreshTimer = setTimeout(() => {
    void refreshWebSession(auth).catch((error: unknown) => {
      if (credentials === auth) handlePortalConnectionFailure(error);
    });
  }, Math.max(1000, Math.min(Date.parse(next.expiresAt) - Date.now() - 60_000, 2_147_483_647)));
  webRefreshTimer.unref();
}

async function openWeb(initial: WebSession | undefined, owner: BrowserWindow): Promise<void> {
  const auth = credentials;
  if (!auth) throw new Error("Log in to Morde first");
  if (mainWindow !== owner || owner.isDestroyed()) return;
  if (!webPartition) {
    webPartition = session.fromPartition(`persist:morde-user-${profileID(auth)}`);
  }
  const partition = webPartition;
  if (!partition) return;
  try { await refreshWebSession(auth, initial); }
  catch (error) {
    if (credentials !== auth || !(error instanceof PortalConnectionFailure && error.allowCachedView) || !hasOfflineAssistantCache()) throw error;
    await ensureLocalPortalServer(auth.origin);
  }
  if (credentials !== auth || mainWindow !== owner || owner.isDestroyed() || webPartition !== partition) return;
  const appOrigin = portalOriginFor(auth);
  if (!appOrigin) throw new PortalConnectionFailure("proxy");
  const assistantURL = `${appOrigin}/assistant`;
  installDownloadAndClipboard(partition, appOrigin);
  if (!webLogoutWatchers.has(partition)) {
    partition.webRequest.onCompleted({ urls: [`${appOrigin}/api/auth/logout`] }, (details) => {
      if (credentials === auth && details.statusCode === 204 && details.method === "POST") clearAuthorization();
    });
    webLogoutWatchers.add(partition);
  }
  if (!webView) {
    const content = new WebContentsView({ webPreferences: {
      session: partition, contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true,
      preload: join(__dirname, "morde-preload.js"), additionalArguments: preloadArguments("portal"),
    } });
    installNativeEditContextMenu(content.webContents, owner);
    webView = content;
    const registerDocumentRecovery = installDocumentErrorRecovery(partition);
    const isRecoveryPage = registerDocumentRecovery(content.webContents, assistantURL, "返回助手");
    const restoreFromLogin = (loginURL: URL) => {
      const requested = loginURL.searchParams.get("next");
      const returnURL = requested?.startsWith("/") && !requested.startsWith("//") && !requested.includes("\\")
        ? sameOriginURL(new URL(requested, appOrigin).href, appOrigin)
        : null;
      const route = returnURL && returnURL.pathname !== "/login" && !returnURL.pathname.startsWith("/admin")
        ? `${returnURL.pathname}${returnURL.search}${returnURL.hash}`
        : "/assistant";
      void refreshWebSession(auth).then(() => {
        const refreshedOrigin = portalOriginFor(auth);
        if (refreshedOrigin && credentials === auth && mainWindow === owner && webPartition === partition && !content.webContents.isDestroyed()) {
          return loadAssistantPage(content.webContents, `${refreshedOrigin}${route}`);
        }
      }).catch((error: unknown) => { if (credentials === auth && mainWindow === owner) handlePortalConnectionFailure(error); });
    };
    content.webContents.setWindowOpenHandler((details) => {
      const entry = hostEntryURL(details.url, appOrigin);
      if (!entry || credentials !== auth) {
        if (details.url === "about:blank" && credentials === auth && ["morde-mcp-oauth", "morde-task-observation"].includes(details.frameName)) return { action: "allow", createWindow: (options) => {
          const isOAuth = details.frameName === "morde-mcp-oauth";
          const win = new BrowserWindow({ ...options, width: 960, height: 720, title: isOAuth ? "morde-pc · OAuth" : "morde-pc · Task Observation", webPreferences: { ...options.webPreferences, preload: undefined, additionalArguments: [], session: partition, contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true } });
          if (isOAuth) guardOAuthPopupWindow(win);
          else {
            const isObservationRecoveryPage = registerDocumentRecovery(win.webContents, assistantURL, "返回助手");
            guardTaskObservationWindow(win, auth, isObservationRecoveryPage);
          }
          return win.webContents;
        } };
        const target = sameOriginURL(details.url, appOrigin);
        if (target?.pathname.startsWith("/admin")) void shell.openExternal(new URL(`${target.pathname}${target.search}${target.hash}`, auth.origin).href);
        return { action: "deny" };
      }
      return { action: "allow", createWindow: (options) => {
        const win = new BrowserWindow({ ...options, width: 1280, height: 800, title: "morde-pc · Host", webPreferences: {
          ...options.webPreferences,
          preload: join(__dirname, "morde-preload.js"),
          additionalArguments: preloadArguments("host-workbench", options.webPreferences?.additionalArguments),
          session: webPartition!, contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true,
        } });
        const isHostRecoveryPage = registerDocumentRecovery(win.webContents, `${appOrigin}/hosts`, "返回助手");
        guardHostWindow(win, entry, auth, appOrigin, isHostRecoveryPage);
        return win.webContents;
      } };
    });
    const guardNavigation = (event: { preventDefault(): void }, value: string) => {
      if (isRecoveryPage(value)) return;
      const target = sameOriginURL(value, appOrigin);
      if (!target || target.pathname.startsWith("/admin") || target.pathname === "/login") {
        event.preventDefault();
        if (target?.pathname.startsWith("/admin")) void shell.openExternal(new URL(`${target.pathname}${target.search}${target.hash}`, auth.origin).href);
        else if (target?.pathname === "/login") restoreFromLogin(target);
      }
    };
    content.webContents.on("did-start-navigation", (_event, _value, _isInPlace, isMainFrame) => {
      if (isMainFrame) {
        voiceWaveformLease = null;
        void voiceRecognition.stopOwner(content.webContents);
      }
    });
    content.webContents.on("will-navigate", guardNavigation);
    content.webContents.on("will-redirect", guardNavigation);
    content.webContents.on("did-navigate-in-page", (_event, value) => {
      const target = sameOriginURL(value, appOrigin);
      if (!isTrustedAssistantPage(value, appOrigin)) voiceWaveformLease = null;
      if (credentials !== auth) return;
      const embed = nativeWorkbenchEmbed;
      if (embed?.parent === content.webContents && target?.pathname !== "/assistant") void closeNativeWorkbenchEmbed(embed.nonce).catch(() => undefined);
      if (target?.pathname === "/login") restoreFromLogin(target);
      if (target?.pathname.startsWith("/admin")) {
        void shell.openExternal(new URL(`${target.pathname}${target.search}${target.hash}`, auth.origin).href);
        void loadAssistantPage(content.webContents, assistantURL).catch((error: unknown) => { if (credentials === auth && mainWindow === owner) showOffline(portalOfflineReason(error)); });
      }
    });
    await loadAssistantPage(content.webContents, assistantURL);
  } else if (webView.webContents.getURL() !== assistantURL || view !== "web") {
    await loadAssistantPage(webView.webContents, assistantURL);
  }
  if (credentials !== auth || mainWindow !== owner || owner.isDestroyed() || webPartition !== partition) return;
  showView("web");
}

function openAssistant(initial?: WebSession): Promise<void> {
  const owner = mainWindow;
  if (!owner || owner.isDestroyed()) return Promise.reject(new Error("Morde window is unavailable"));
  if (webOpenTask?.window === owner) return webOpenTask.promise;
  const task = openWeb(initial, owner);
  const promise = task.finally(() => { if (webOpenTask?.promise === promise) webOpenTask = null; });
  webOpenTask = { window: owner, promise };
  return promise;
}

async function login(origin: unknown, name: unknown, password: unknown): Promise<unknown> {
  if (preservedOperationInProgress || workspaceSyncOperationInProgress || projectUploadInProgress || workspaceNode.mayOwnWorkspace() || activeLiveSync()) throw new Error("Stop local Workspace operations before changing accounts");
  if (credentials) throw new Error("Sign out before changing accounts");
  if (sync.snapshot() !== "idle" || childMayStillRun(syncCheckpoint)) throw new Error("Finish the previous Workspace sync before changing accounts");
  if (!safeStorageReady()) throw new Error("Secure operating system storage is unavailable");
  const normalizedOrigin = portalOrigin(origin);
  const normalizedName = typeof name === "string" ? name.trim() : "";
  const existingFence = clientLoginAttempts[accountProfileID(normalizedOrigin, normalizedName)];
  const mayRenewInstallation = existingFence ?
    (existingFence.installationID !== null ? existingFence.installationID === lastInstallation?.id : existingFence.allowLegacyRenewal) : true;
  const previousID = lastInstallation?.serviceInstanceID && lastInstallation.origin === normalizedOrigin && lastInstallation.name === normalizedName && mayRenewInstallation
    ? { installationID: lastInstallation.id, serviceInstanceID: lastInstallation.serviceInstanceID } : undefined;
  let attempt = nextClientLoginAttempt(normalizedOrigin, normalizedName);
  let result: Awaited<ReturnType<typeof api.login>>;
  try { result = await api.login(normalizedOrigin, name, password, attempt, previousID); }
  catch (error) {
    if (!isCurrentClientLoginAttempt(normalizedOrigin, normalizedName, attempt)) {
      throw new Error("较新的登录尝试已开始，已丢弃此响应。请使用最新尝试登录。");
    }
    if (!isClientLoginStateChanged(error)) throw error;
    rotateClientInstanceID(normalizedOrigin, normalizedName);
    attempt = nextClientLoginAttempt(normalizedOrigin, normalizedName);
    try { result = await api.login(normalizedOrigin, name, password, attempt); }
    catch (retryError) {
      if (!isCurrentClientLoginAttempt(normalizedOrigin, normalizedName, attempt)) {
        throw new Error("较新的登录尝试已开始，已丢弃此响应。请使用最新尝试登录。");
      }
      throw retryError;
    }
  }
  if (!isCurrentClientLoginAttempt(normalizedOrigin, normalizedName, attempt)) {
    throw new Error("较新的登录尝试已开始，已丢弃此响应。请使用最新尝试登录。");
  }
  const previousInstallation = lastInstallation;
  const previousProfile = activeProfile, previousMappings = mappings, previousCheckpoint = syncCheckpoint, previousLiveSyncRecords = liveSyncRecords, previousLiveSyncStateError = liveSyncStateError, previousCapability = liveSyncCapability, previousCapabilityMessage = liveSyncCapabilityMessage, previousHandoffRecord = handoffRecord, previousProfileError = profileError, previousChildPid = syncChildPid;
  credentials = result.credentials;
  try {
    bindClientInstallation(normalizedOrigin, normalizedName, attempt, result.credentials.installationId);
    loadProfile(result.credentials);
    if (activeProfile !== previousProfile) syncChildPid = undefined;
    savePrivate("credentials.bin", safeStorage.encryptString(JSON.stringify({ version: 2, credentials: result.credentials })));
    savePrivate("service-origin.txt", result.credentials.origin);
    savePrivate("installation.json", JSON.stringify({ origin: result.credentials.origin, serviceInstanceID: result.credentials.serviceInstanceID, name: normalizedName, id: result.credentials.installationId }));
    lastOrigin = credentials.origin;
    lastInstallation = { origin: credentials.origin, serviceInstanceID: credentials.serviceInstanceID, name: normalizedName, id: credentials.installationId };
    scheduleCredentialExpiry();
    scheduleAuthorizationCheck();
    resumeDesktopNotificationPolling(result.credentials);
    void codex.start().catch(() => notifyState());
    void refreshLiveSyncCapability(result.credentials);
    showConnecting();
    try { await openAssistant(result.webSession); }
    catch (error) { showOffline(portalOfflineReason(error)); }
    void restoreWorkspaceNode(result.credentials);
    return publicState();
  } catch (error) {
    try {
      rotateClientInstanceID(normalizedOrigin, normalizedName);
      await new MordeAPI(() => result.credentials, undefined, systemFetch).logout();
    } catch { clientLoginAttemptsError = true; }
    clearAuthorization();
    activeProfile = previousProfile;
    mappings = previousMappings;
    syncCheckpoint = previousCheckpoint;
    liveSyncRecords = previousLiveSyncRecords;
    liveSyncStateError = previousLiveSyncStateError;
    liveSyncCapability = previousCapability;
    liveSyncCapabilityMessage = previousCapabilityMessage;
    handoffRecord = previousHandoffRecord;
    profileError = previousProfileError;
    syncChildPid = previousChildPid;
    lastInstallation = previousInstallation;
    try {
      if (previousInstallation) savePrivate("installation.json", JSON.stringify(previousInstallation));
      else rmSync(settingsPath("installation.json"), { force: true });
    } catch { /* Login still fails closed when local metadata cannot be restored. */ }
    throw error;
  }
}

async function logout(): Promise<string | null> {
  if (preservedOperationInProgress || workspaceSyncOperationInProgress || projectDirectorySelectionInProgress || projectUploadInProgress) throw new Error("Finish the local Workspace operation before signing out");
  if (!credentials) return null;
  if (logoutInProgress) throw new Error("Sign-out is already in progress");
  const auth = credentials;
  const activeFence = clientLoginAttempts[accountProfileID(auth.origin, auth.accountName)];
  const revokeIdentity = {
    origin: auth.origin, serviceInstanceID: auth.serviceInstanceID, installationID: auth.installationId,
    clientInstanceID: activeFence?.clientInstanceID ?? null,
  };
  logoutInProgress = true;
  let warning: string | null = null;
  const addWarning = (message: string) => { warning = warning ? `${warning} ${message}` : message; };
  try {
    // Retire the instance before logout so an uncertain response cannot cause its reuse.
    try { rotateClientInstanceID(auth.origin, auth.accountName); }
    catch {
      clientLoginAttemptsError = true;
      addWarning("本机已退出，但登录设备状态无法保存，后续登录已禁止。请修复本机登录状态文件后重试。");
    }
    let pendingStored = false;
    try { rememberPendingRevocation(revokeIdentity); pendingStored = true; } catch { /* Revoke still runs; report marker failure if it is not confirmed. */ }
    const liveStopsConfirmed = await stopAllLiveSyncs();
    if (!liveStopsConfirmed) addWarning("本机实时同步停止状态未确认；恢复点和工作目录已保留。");
    const syncStop = priorSyncChildMayStillRun() ? Promise.resolve(false) : sync.stop();
    const workspaceStop = workspaceNode.stop();
    try { clearAuthorization(false); }
    catch {
      addWarning("本机授权已从当前会话清除，但授权文件无法删除，请检查本机存储。");
      notifyState();
    }
    lastInstallation = null;
    try { rmSync(settingsPath("installation.json"), { force: true }); }
    catch { addWarning("本机安装信息无法清理，请检查本机存储。"); }

    const remoteRevoke = new MordeAPI(() => auth, undefined, systemFetch).logout();
    let syncStopConfirmed = false;
    try {
      const stopped = await syncStop;
      if (stopped) {
        try {
          if (clearConfirmedChild()) syncStopConfirmed = true;
          else addWarning("同步进程仍可能持有目录；恢复点已保留。");
        } catch { addWarning("同步恢复点保存失败，请检查本机目录。"); }
      } else addWarning("同步进程停止状态未确认；恢复点已保留。");
    } catch { addWarning("同步进程停止状态未确认；恢复点已保留。"); }
    let workspaceStopConfirmed = false;
    try {
      workspaceStopConfirmed = await workspaceStop;
      if (!workspaceStopConfirmed) addWarning("本机 Workspace 节点停止状态未确认；目录仍受保护。");
    } catch { addWarning("本机 Workspace 节点停止状态未确认；目录仍受保护。"); }
    if (syncStopConfirmed && workspaceStopConfirmed && liveStopsConfirmed) {
      activeProfile = null;
      mappings = [];
      projectMappings = [];
      syncCheckpoint = null;
      liveSyncRecords = {};
      liveSyncRunners.clear();
      liveSyncStateError = null;
      handoffRecord = null;
      profileError = null;
      workspaceSyncProfile = null;
      workspaceSyncProfileError = null;
      workspaceSyncError = null;
      syncChildPid = undefined;
      notifyState();
    }

    let revokeConfirmed = false;
    try { await remoteRevoke; revokeConfirmed = true; }
    catch {
      if (pendingStored) addWarning("服务器撤销尚未确认。本机凭证和会话运行状态已清除；未确认的撤销标识已保存在本机，工作目录及本机恢复数据未删除。");
      else addWarning("服务器撤销尚未确认，且本机无法保存撤销标识。请在 Portal 的客户端列表中撤销此设备。");
    }
    if (revokeConfirmed && pendingStored) {
      try { confirmPendingRevocation(revokeIdentity); }
      catch { addWarning("服务端已确认撤销，但本机的旧撤销记录无法更新。"); }
    }
    return warning;
  } finally { logoutInProgress = false; }
}

function redactPrivateValues(value: string): string {
  let message = value;
  const privateValues = [
    app.getPath("userData"),
    ...mappings.map((mapping) => mapping.directory),
    credentials?.clientCredential,
    credentials?.syncCredential,
  ].filter((value): value is string => typeof value === "string" && value.length > 0).sort((left, right) => right.length - left.length);
  for (const value of privateValues) message = message.split(value).join("[本机路径或凭证已隐藏]");
  return message;
}

function safeRendererErrorMessage(error: unknown): string {
  return redactPrivateValues(error instanceof Error ? error.message : "Morde request failed");
}

function safePortalProjectMessage(value: string): string {
  let message = safeRendererErrorMessage(new Error(value));
  const privateValues = [
    credentials?.origin,
    credentials?.accountName,
    credentials?.installationId,
    ...projectMappings.map((mapping) => mapping.directory),
    ...(syncCheckpoint?.mode === "project_upload" ? [syncCheckpoint.directory] : []),
  ].filter((item): item is string => typeof item === "string" && item.length > 0).sort((left, right) => right.length - left.length);
  for (const item of privateValues) message = message.split(item).join("[本机路径或标识已隐藏]");
  return message;
}

function sendError(error: unknown): never {
  const message = safeRendererErrorMessage(error);
  if (message.includes("Authorization expired or revoked")) clearAuthorization();
  else if (message.includes("HTTP 403")) void sync.stop();
  throw new Error(message);
}
function handler<T extends unknown[]>(channel: string, fn: (...args: T) => Promise<unknown> | unknown): void {
  ipcMain.handle(channel, async (event, ...args: T) => {
    if (!mainWindow || event.sender !== mainWindow.webContents) throw new Error("Invalid desktop window");
    if (logoutInProgress && channel !== "morde:logout") throw new Error("Sign-out is in progress");
    if (credentials && credentialExpired(credentials.clientExpiresAt)) clearAuthorization();
    try { return await fn(...args); } catch (error) { return sendError(error); }
  });
}

function codexBridgeHandler(channel: string, fn: (...args: unknown[]) => Promise<unknown> | unknown): void {
  ipcMain.handle(channel, async (event, ...args: unknown[]) => {
    const auth = credentials;
    const localWindow = Boolean(codexWindow && !codexWindow.isDestroyed() && event.sender === codexWindow.webContents && event.senderFrame === event.sender.mainFrame);
    const portalPage = Boolean(auth && trustedPortalBridgeEvent(event, auth) && sameOriginURL(event.sender.getURL(), portalOriginFor(auth))?.pathname === "/codex");
    if (!localWindow && !portalPage) {
      throw new Error("Invalid Codex settings window");
    }
    if (!credentials || logoutInProgress) throw new Error("请先登录 Morde，并保持此电脑授权有效");
    if (credentialExpired(credentials.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    try { return await fn(...args); } catch (error) { return sendError(error); }
  });
}

function portalBridgeHandler(channel: string, fn: (...args: unknown[]) => Promise<unknown> | unknown, localProjectsOnly = false): void {
  ipcMain.handle(channel, async (event, ...args: unknown[]) => {
    const auth = credentials;
    if (!auth || !trustedPortalBridgeEvent(event, auth) || localProjectsOnly && !isTrustedProjectSyncPage(event.sender.getURL(), portalOriginFor(auth))) throw new Error("Invalid Portal window or route");
    if (logoutInProgress) throw new Error("Sign-out is in progress");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    try { return await fn(...args); } catch (error) { return sendError(error); }
  });
}

function accountSettingsBridgeHandler(channel: string, fn: (...args: unknown[]) => Promise<unknown> | unknown): void {
  ipcMain.handle(channel, async (event, ...args: unknown[]) => {
    const auth = credentials;
    if (!auth || !trustedAccountSettingsBridgeEvent(event, auth)) throw new Error("Invalid Morde account settings window");
    if (logoutInProgress) throw new Error("Sign-out is in progress");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    try { return await fn(...args); } catch (error) { return sendError(error); }
  });
}

function workbenchPortalBridgeHandler(channel: string, fn: (...args: unknown[]) => Promise<unknown> | unknown): void {
  ipcMain.handle(channel, async (event, ...args: unknown[]) => {
    const auth = credentials;
    if (!auth || !nativeWorkbenchBridgeEvent(event, auth)) throw new Error("Invalid Morde Assistant window");
    if (logoutInProgress) throw new Error("Sign-out is in progress");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    try { return await fn(...args); } catch (error) { return sendError(error); }
  });
}

function register(): void {
  ipcMain.handle("morde:return-to-portal-hosts", async (event) => {
    const returnToPortalHosts = hostWorkbenchReturnHandlers.get(event.sender);
    if (!returnToPortalHosts || event.senderFrame !== event.sender.mainFrame || event.sender.isDestroyed()) {
      throw new Error("Invalid Host Workbench window");
    }
    if (!returnToPortalHosts()) throw new Error("Host Workbench is not on a trusted page or its authorization changed");
    return { returned: true };
  });
  workbenchPortalBridgeHandler("morde:portal-workbench-open", (input) => openNativeWorkbenchEmbed(input));
  workbenchPortalBridgeHandler("morde:portal-workbench-bounds", (nonce, bounds) => setNativeWorkbenchBounds(nonce, bounds));
  workbenchPortalBridgeHandler("morde:portal-workbench-command", (nonce, command) => sendNativeWorkbenchCommand(nonce, command));
  workbenchPortalBridgeHandler("morde:portal-workbench-close", (nonce) => {
    if (typeof nonce !== "string" || !nativeWorkbenchEmbed || nonce !== nativeWorkbenchEmbed.nonce) return { closed: false };
    closeNativeWorkbenchEmbed(nonce);
    return { closed: true };
  });
  ipcMain.handle("morde:host-workbench-ready", (event, nonce) => notifyNativeWorkbenchReady(event, nonce));
  ipcMain.handle("morde:host-workbench-state", (event, state) => notifyNativeWorkbenchState(event, state));
  ipcMain.handle("morde:voice-recording-begin", async (event) => {
    const auth = credentials;
    if (!auth || !trustedAssistantVoiceEvent(event, auth) || !webPartition || logoutInProgress) throw new Error("Invalid Morde Assistant recording context");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    const token = randomUUID();
    voiceWaveformLease = {
      token, owner: event.sender, auth, partition: webPartition, expiresAt: Date.now() + voiceWaveformPermissionWindowMs,
      remainingAudioRequests: voiceWaveformEnabled ? 2 : 1,
    };
    return token;
  });
  ipcMain.handle("morde:voice-recording-end", async (event, token) => {
    const lease = voiceWaveformLease;
    if (typeof token !== "string" || !lease || lease.token !== token || lease.owner !== event.sender || event.senderFrame !== event.sender.mainFrame) {
      return { released: false };
    }
    voiceWaveformLease = null;
    return { released: true };
  });
  ipcMain.handle("morde:voice-recognition-available", async (event) => {
    const auth = credentials;
    if (!auth || !trustedAssistantVoiceEvent(event, auth) || logoutInProgress) throw new Error("Invalid Morde Assistant voice recognition context");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    return voiceRecognition.available();
  });
  ipcMain.handle("morde:voice-recognition-start", async (event, locale) => {
    const auth = credentials;
    if (!auth || !trustedAssistantVoiceEvent(event, auth) || logoutInProgress) throw new Error("Invalid Morde Assistant voice recognition context");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    if (typeof locale !== "string" || locale !== "zh-CN") throw new Error("Unsupported speech recognition locale");
    const owner = event.sender;
    const isTrusted = () => Boolean(credentials === auth && !logoutInProgress && !owner.isDestroyed() && owner === webView?.webContents &&
      isTrustedAssistantPage(owner.getURL(), portalOriginFor(auth)));
    const sessionID = await voiceRecognition.start(owner, isTrusted, locale);
    return { sessionID };
  });
  ipcMain.handle("morde:voice-recognition-stop", async (event, sessionID) => {
    const auth = credentials;
    if (!auth || !trustedAssistantVoiceEvent(event, auth) || logoutInProgress) throw new Error("Invalid Morde Assistant voice recognition context");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    return { stopped: await voiceRecognition.stop(event.sender, sessionID, false) };
  });
  ipcMain.handle("morde:voice-recognition-cancel", async (event, sessionID) => {
    const auth = credentials;
    if (!auth || !trustedAssistantVoiceEvent(event, auth) || logoutInProgress) throw new Error("Invalid Morde Assistant voice recognition context");
    if (credentialExpired(auth.clientExpiresAt)) { clearAuthorization(); throw new Error("Authorization expired or revoked"); }
    return { stopped: await voiceRecognition.stop(event.sender, sessionID, true) };
  });
  handler("morde:state", () => publicState());
  handler("morde:open-assistant", async () => {
    try { await openAssistant(); return { opened: true }; }
    catch (error) { handlePortalConnectionFailure(error); return { opened: false }; }
  });
  codexBridgeHandler("morde:codex-state", () => ({ authenticated: Boolean(credentials), codex: credentials ? codex.publicState() : null }));
  codexBridgeHandler("morde:codex-add-profile", async () => {
    if (!credentials || !safeStorageReady()) throw new Error("Codex 需要有效的 morde-pc 授权和系统安全存储");
    const parent = mainWindow && !mainWindow.isDestroyed() ? mainWindow : undefined;
    const homeChoice = await (parent ? dialog.showOpenDialog(parent, { properties: ["openDirectory"] }) : dialog.showOpenDialog({ properties: ["openDirectory"] }));
    if (homeChoice.canceled || !homeChoice.filePaths[0]) return codex.publicState();
    const homeDirectory = await realpath(homeChoice.filePaths[0]);
    if (!(await lstat(homeDirectory)).isDirectory()) throw new Error("所选 CODEX_HOME 必须是目录");
    const executableChoice = await (parent ? dialog.showOpenDialog(parent, { properties: ["openFile"] }) : dialog.showOpenDialog({ properties: ["openFile"] }));
    if (executableChoice.canceled || !executableChoice.filePaths[0]) return codex.publicState();
    const executable = await realpath(executableChoice.filePaths[0]);
    if (!(await lstat(executable)).isFile()) throw new Error("所选 Codex 命令必须是文件");
    if (process.platform !== "win32") await access(executable, fsConstants.X_OK);
    await codex.addProfile(homeDirectory, executable);
    notifyState();
    return codex.publicState();
  });
  codexBridgeHandler("morde:codex-select-profile", (profileKey: unknown) => {
    if (typeof profileKey !== "string") throw new Error("Invalid Codex profile");
    codex.selectProfile(profileKey);
    notifyState();
    return codex.publicState();
  });
  codexBridgeHandler("morde:codex-authorize-profile", async (profileKey: unknown, scopes: unknown) => {
    if (typeof profileKey !== "string" || !/^[A-Za-z0-9_-]{1,128}$/.test(profileKey) || !Array.isArray(scopes) || !scopes.every((scope) => typeof scope === "string")) {
      throw new Error("Invalid Codex connection authorization");
    }
    const parent = mainWindow && !mainWindow.isDestroyed() ? mainWindow : undefined;
    const updating = codex.publicState().profiles.some((profile) => profile.profileKey === profileKey && profile.connectionAuthorized);
    const action = updating ? "更新授权并重新同步" : "授权并同步全部会话";
    const options: MessageBoxOptions = { type: "warning", buttons: ["取消", action], defaultId: 0, cancelId: 0,
      message: updating ? "更新此 Codex 配置的 Morde 连接权限？" : "连接此 Codex 配置并同步全部会话？",
      detail: "Morde 将把此配置可读取的历史、运行事件、推理摘要和工具输入/输出同步到当前 Morde 账号；你可选择是否允许从 iOS 向原会话发送消息。普通与归档会话都会纳入。" };
    const answer = await (parent ? dialog.showMessageBox(parent, options) : dialog.showMessageBox(options));
    if (answer.response !== 1) return { cancelled: true };
    await codex.authorizeProfile(profileKey, scopes);
    notifyState();
    return codex.publicState();
  });
  codexBridgeHandler("morde:codex-revoke-profile", async (profileKey: unknown) => {
    if (typeof profileKey !== "string" || !/^[A-Za-z0-9_-]{1,128}$/.test(profileKey)) throw new Error("Invalid Codex profile");
    const parent = mainWindow && !mainWindow.isDestroyed() ? mainWindow : undefined;
    const options: MessageBoxOptions = { type: "warning", buttons: ["取消", "撤销此配置"], defaultId: 0, cancelId: 0,
      message: "撤销这个 Codex 配置的 Morde 连接？",
      detail: "将停止自动发现并撤销此配置下全部会话的 Morde 读取和发送权限。已同步的云端历史保留；尚未确认上传的本机事件会保留并暂停上传。" };
    const answer = await (parent ? dialog.showMessageBox(parent, options) : dialog.showMessageBox(options));
    if (answer.response !== 1) return { cancelled: true };
    await codex.revokeProfile(profileKey);
    notifyState();
    return codex.publicState();
  });
  codexBridgeHandler("morde:codex-list-threads", (cursor: unknown) => {
    if (!(cursor === null || cursor === undefined || typeof cursor === "string" && cursor.length <= 8192)) throw new Error("Invalid Codex thread cursor");
    return codex.listThreads(cursor == null ? null : cursor);
  });
  codexBridgeHandler("morde:codex-authorize-thread", async (threadID: unknown, scopes: unknown) => {
    if (typeof threadID !== "string") throw new Error("Invalid Codex thread");
    const result = await codex.authorize(threadID, scopes);
    notifyState();
    return result;
  });
  codexBridgeHandler("morde:codex-update-scopes", async (sessionID: unknown, scopes: unknown) => {
    if (typeof sessionID !== "string") throw new Error("Invalid Morde Codex session");
    await codex.updateScopes(sessionID, scopes);
    notifyState();
    return codex.publicState();
  });
  codexBridgeHandler("morde:codex-revoke", async (sessionID: unknown) => {
    if (typeof sessionID !== "string") throw new Error("Invalid Morde Codex session");
    await codex.revoke(sessionID);
    notifyState();
    return codex.publicState();
  });
  handler("morde:login", login);
  handler("morde:logout", logout);
  handler("morde:public-page", async (path: unknown, requestedOrigin?: unknown) => {
    if (path !== "register" && path !== "download") throw new Error("Invalid public page");
    const origin = credentials?.origin ?? (requestedOrigin ? portalOrigin(requestedOrigin) : lastOrigin);
    if (!origin) throw new Error("Enter a service address and log in first");
  const appOrigin = localPortalServer?.serviceOrigin === origin ? localPortalServer.origin : (await ensureLocalPortalServer(origin)).origin;
    const partition = session.fromPartition(`morde-public-${randomUUID()}`);
    partition.on("will-download", (_event, item) => item.setSaveDialogOptions({ title: "保存 Morde 安装包" }));
    partition.setPermissionRequestHandler((_contents, _permission, callback) => callback(false));
    const window = new BrowserWindow({ width: 960, height: 720, title: "morde-pc", webPreferences: { session: partition, contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true } });
    const registerDocumentRecovery = installDocumentErrorRecovery(partition, appOrigin);
    const isRecoveryPage = registerDocumentRecovery(window.webContents, `${appOrigin}/register`, "返回注册");
    window.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
    window.webContents.on("will-navigate", (event, value) => {
      if (isRecoveryPage(value)) return;
      const target = sameOriginURL(value, appOrigin);
      if (target?.pathname === "/login") { event.preventDefault(); window.close(); mainWindow?.focus(); return; }
      if (!target || (target.pathname !== "/" && target.pathname !== "/register" && target.pathname !== "/download")) { event.preventDefault(); if (value.startsWith("https://")) void shell.openExternal(value); }
    });
    window.webContents.on("will-redirect", (event, value) => {
      if (isRecoveryPage(value)) return;
      const target = sameOriginURL(value, appOrigin);
      if (!target || (target.pathname !== "/" && target.pathname !== "/register" && target.pathname !== "/download")) event.preventDefault();
      if (target?.pathname === "/login") { window.close(); mainWindow?.focus(); }
    });
    window.webContents.on("did-navigate-in-page", (_event, value) => {
      if (sameOriginURL(value, appOrigin)?.pathname === "/login") { window.close(); mainWindow?.focus(); }
    });
    void window.loadURL(`${appOrigin}/${path}`, documentLoadOptions).catch(() => undefined);
  });
  handler("morde:workspaces", () => api.workspaces());
  handler("morde:project-upload-targets", listProjectUploadTargets);
  handler("morde:project-select-directory", selectProjectDirectory);
  handler("morde:project-upload", uploadProject);
  handler("morde:project-local-status", projectLocalStatus);
  portalBridgeHandler("morde:portal-state", () => publicPortalProjectState(), true);
  assistantPageBridgeHandler("morde:portal-assistant-cache-read", readAssistantQueryCache);
  assistantPageBridgeHandler("morde:portal-assistant-cache-write", (value) => writeAssistantQueryCache(value));
  assistantPageBridgeHandler("morde:portal-assistant-cache-clear", clearAssistantQueryCache);
  assistantPageBridgeHandler("morde:portal-session-state", () => ({ connected: portalSessionConnected }));
  accountSettingsBridgeHandler("morde:desktop-notification-settings", desktopNotificationSettings);
  accountSettingsBridgeHandler("morde:desktop-notification-toggle", setDesktopNotificationsEnabled);
  portalBridgeHandler("morde:portal-project-upload-targets", listProjectUploadTargets, true);
  portalBridgeHandler("morde:portal-project-select-directory", selectProjectDirectory, true);
  portalBridgeHandler("morde:portal-project-upload", uploadProject, true);
  portalBridgeHandler("morde:portal-project-local-status", projectLocalStatus, true);
  portalBridgeHandler("morde:portal-legacy-state", () => ({
    mappings: mappings.map((mapping) => ({ ...publicMapping(mapping),
      syncEnabled: Boolean(workspaceSyncProfile?.bindings[mapping.workspaceId]?.enabled),
      liveRunning: activeLiveSync(mapping.workspaceId),
    })),
    syncState: sync.snapshot(),
    safetyCopiesAvailable: !profileError && !preservedOperationBlocked(),
    checkpoint: syncCheckpoint && syncCheckpoint.mode !== "project_upload"
      ? { workspaceId: syncCheckpoint.workspaceId, mode: syncCheckpoint.mode, scope: syncCheckpoint.scope } : null,
    nodeState: workspaceNode.isRunning() ? "running" : workspaceNode.mayOwnWorkspace() ? "unknown" : "stopped",
  }), true);
  portalBridgeHandler("morde:portal-legacy-pause", async (workspaceID) => {
    await setWorkspaceSyncEnabled(workspaceID, false);
    return { paused: true };
  }, true);
  portalBridgeHandler("morde:portal-legacy-live-stop", async (workspaceID) => {
    await stopLiveSync(workspaceID);
    return { stopped: !activeLiveSync(checkedId("workspace", workspaceID)) };
  }, true);
  handler("morde:workspace-sync-toggle", setWorkspaceSyncEnabled);
  handler("morde:live-sync-start", startLiveSync);
  handler("morde:live-sync-stop", stopLiveSync);
  handler("morde:workspace-sync-status", async (workspaceIDInput: unknown) => {
    const workspaceID = checkedId("workspace", workspaceIDInput);
    const auth = credentials;
    if (!auth || !activeProfile || activeProfile !== profileID(auth) || workspaceSyncProfileError || !workspaceSyncProfile) {
      throw new Error(workspaceSyncProfileError ?? "Log in to Morde before checking Workspace sync");
    }
    if (workspaceSyncOperationInProgress || !workspaceNode.isRunning()) throw new Error("The local Workspace sync node is not ready");
    const binding = workspaceSyncProfile.bindings[workspaceID];
    const matches = mappings.filter((item) => item.workspaceId === workspaceID);
    if (!binding || !binding.enabled || binding.state !== "active" || matches.length !== 1) throw new Error("Enable an active Workspace sync binding first");
    await confirmWorkspaceMapping(matches[0]!);
    const status = await workspaceNode.workspaceStatus(binding.folderID);
    const currentBinding = workspaceSyncProfile?.bindings[workspaceID];
    const currentMappings = mappings.filter((item) => item.workspaceId === workspaceID);
    if (credentials !== auth || credentialExpired(auth.clientExpiresAt) || activeProfile !== profileID(auth) || !workspaceNode.isRunning() ||
      !currentBinding?.enabled || currentBinding.state !== "active" || currentBinding.folderID !== binding.folderID ||
      currentMappings.length !== 1 || currentMappings[0]!.directory !== matches[0]!.directory ||
      currentMappings[0]!.dev !== matches[0]!.dev || currentMappings[0]!.ino !== matches[0]!.ino) {
      throw new Error("Authorization or Workspace sync state changed while checking status");
    }
    await confirmWorkspaceMapping(currentMappings[0]!);
    return { ...status, observedAt: new Date().toISOString() };
  });
  handler("morde:choose-directory", async (workspaceId: unknown) => {
    if (preservedOperationInProgress || workspaceSyncOperationInProgress || workspaceNode.mayOwnWorkspace()) throw new Error("Stop local Workspace operations before changing folders");
    const auth = credentials;
    if (!auth) throw new Error("Log in to Morde first");
    if (profileError) throw new Error(profileError);
    const id = checkedId("workspace", workspaceId);
    const liveRecord = liveSyncRecords[id];
    if (activeLiveSync(id) || liveRecord?.recoveryRequired || liveRecord?.state === "conflict") throw new Error("Stop or resolve this Workspace's live sync before changing folders");
    if (sync.snapshot() !== "idle" || syncCheckpoint) throw new Error("Finish or discard the prior sync recovery point before changing folders");
    if (workspaceSyncProfile?.bindings[id]?.enabled) throw new Error("Pause Workspace sync before changing its local folder");
    const workspace = await api.workspace(id) as { state?: string };
    if (workspace.state !== "ready") throw new Error("Workspace is not ready for sync");
    if (directorySelectionInProgress || projectDirectorySelectionInProgress || projectUploadInProgress) throw new Error("Another folder selection is in progress");
    directorySelectionInProgress = true;
    try {
      const picked = await dialog.showOpenDialog(mainWindow!, { properties: ["openDirectory"] });
      if (picked.canceled || !picked.filePaths[0]) return null;
      const candidate = await checkedWorkspaceDirectory(picked.filePaths[0], id);
      if (credentials !== auth) throw new Error("Authorization changed while selecting a folder");
      if (workspaceSyncOperationInProgress || workspaceNode.mayOwnWorkspace() || sync.snapshot() !== "idle" || syncCheckpoint) throw new Error("Finish or discard the prior sync recovery point before changing folders");
      await assertNoLiveSyncForDirectory(candidate.directory, id);
      const mapping = { ...candidate, workspaceId: id };
      const previousLiveRecord = liveSyncRecords[id];
      if (previousLiveRecord && (previousLiveRecord.directory !== mapping.directory || previousLiveRecord.dev !== mapping.dev || previousLiveRecord.ino !== mapping.ino)) {
        const nextRecords = { ...liveSyncRecords };
        delete nextRecords[id];
        liveSyncRecords = nextRecords;
        try { saveLiveSyncRecords(); }
        catch (error) { liveSyncRecords = { ...liveSyncRecords, [id]: previousLiveRecord }; throw error; }
      }
      const nextMappings = [...mappings.filter((item) => item.workspaceId !== id), mapping];
      savePrivate(profileFile("mappings"), JSON.stringify(nextMappings));
      mappings = nextMappings;
      notifyState();
      return publicMapping(mapping);
    } finally { directorySelectionInProgress = false; }
  });
  const runWorkspaceSync = async (workspaceId: unknown, mode: Parameters<MordeSync["run"]>[2], scopeInput: unknown = [], confirmedQuiesced: unknown = false, handoffTargetInput: unknown = "cloud_workspace") => {
    if (preservedOperationInProgress) throw new Error("Finish the local safety-copy operation before starting sync");
    if (directorySelectionInProgress || projectDirectorySelectionInProgress || projectUploadInProgress) throw new Error("Finish selecting the Workspace folder before starting sync");
    if (profileError) throw new Error(profileError);
    if (!["upload", "download", "bidirectional", "live_sync", "handoff_checkpoint"].includes(mode)) throw new Error("Unsupported sync mode");
    const scope = validateSyncScope(scopeInput);
    const id = checkedId("workspace", workspaceId);
    const auth = credentials;
    const mapping = mappings.find((item) => item.workspaceId === id);
    if (!auth || !mapping) throw new Error("Log in and choose a folder first");
    await assertNoLiveSyncForDirectory(mapping.directory);
    if (workspaceSyncProfileError || !workspaceSyncProfile) throw new Error(workspaceSyncProfileError ?? "Workspace sync state is unavailable");
    if (mode === "live_sync") {
      try {
        await api.requireWorkspaceSyncCapability();
        if (credentials !== auth) throw new Error("Authorization changed while checking Workspace sync capability");
        liveSyncCapability = "enabled";
        liveSyncCapabilityMessage = "";
      } catch (error) {
        liveSyncCapability = "disabled";
        liveSyncCapabilityMessage = "服务端未开放或暂时无法核验 Workspace 同步能力；实时同步已禁用。";
        notifyState();
        throw error;
      }
    }
    if (workspaceSyncProfile.bindings[id]?.enabled) throw new Error("Pause Workspace sync before starting a manual sync or handoff checkpoint");
    if (workspaceSyncOperationInProgress) throw new Error("Finish configuring Workspace sync before starting a manual sync");
    let handoffTarget: HandoffTarget | undefined;
    if (mode === "handoff_checkpoint") {
      if (handoffTargetInput !== "desktop" && handoffTargetInput !== "cloud_workspace") throw new Error("Choose where to continue after the handoff checkpoint");
      handoffTarget = handoffTargetInput;
    }
    if (mode === "handoff_checkpoint" && confirmedQuiesced !== true) throw new Error("Confirm that Workspace writers are paused before creating a handoff checkpoint");
    const workspace = await api.workspace(id) as { state?: string };
    if (credentials !== auth || workspace.state !== "ready") throw new Error("Workspace is not ready for sync");
    if (workspaceSyncOperationInProgress || workspaceSyncProfile?.bindings[id]?.enabled) throw new Error("Pause Workspace sync before starting a manual sync or handoff checkpoint");
    if (childMayStillRun(syncCheckpoint)) throw new Error("A prior sync process may still hold this folder. Stop it before recovery");
    if (syncCheckpoint && (syncCheckpoint.serviceInstanceID !== auth.serviceInstanceID || syncCheckpoint.installationId !== auth.installationId || syncCheckpoint.workspaceId !== id || syncCheckpoint.mode !== mode || syncCheckpoint.directory !== mapping.directory || syncCheckpoint.dev !== mapping.dev || syncCheckpoint.ino !== mapping.ino || (mode === "handoff_checkpoint" && syncCheckpoint.handoffTarget !== handoffTarget))) throw new Error("An earlier sync needs recovery or explicit discard before starting another");
    if (syncCheckpoint && JSON.stringify(syncCheckpoint.scope) !== JSON.stringify(scope)) throw new Error("Resume this sync with its original scope or explicitly discard its recovery point");
    if (!syncCheckpoint) {
      syncCheckpoint = { serviceInstanceID: auth.serviceInstanceID, installationId: auth.installationId, workspaceId: id, directory: mapping.directory, dev: mapping.dev, ino: mapping.ino, mode, scope, ...(handoffTarget ? { handoffTarget } : {}), idempotencyKey: randomUUID() };
      try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(syncCheckpoint)); }
      catch {
        syncRecoveryWarning = { state: "failed", workspaceId: id, mode, message: "本机恢复点未能保存；同步未启动。" };
        syncCheckpoint = null;
        notifyState();
        throw new Error("Could not save the sync recovery point; sync was not started");
      }
      syncRecoveryWarning = null;
    }
    if (mode === "handoff_checkpoint" && syncCheckpoint.handoffTarget) {
      const target = syncCheckpoint.handoffTarget;
      try { saveHandoffRecord({ id: syncCheckpoint.idempotencyKey, workspaceId: id, scope: syncCheckpoint.scope, source: target === "desktop" ? "cloud_workspace" : "desktop", target, phase: "checking" }); }
      catch {
        syncRecoveryWarning = { state: "unknown", workspaceId: id, mode, message: "本机交接记录的保存状态未知；同步尚未启动。" };
        notifyState();
        throw new Error("Could not confirm the local handoff record was saved; sync was not started");
      }
    }
    let result: unknown;
    try { result = await sync.run(auth, mapping, mode, scope, syncCheckpoint, () => credentials === auth && !logoutInProgress, () => confirmWorkspaceMapping(mapping)); }
    catch (error) {
      if (mode === "handoff_checkpoint" && handoffRecord?.id === syncCheckpoint.idempotencyKey) {
        const { revision: _revision, ...record } = handoffRecord;
        try { saveHandoffRecord({ ...record, phase: "needs_review" }); }
        catch { markSyncRecoveryUnknown("本机交接记录保存状态未知；恢复点已保留。"); }
      }
      throw error;
    }
    finally { if (sync.snapshot() === "idle" && !childMayStillRun(syncCheckpoint)) clearConfirmedChild(); }
    const outcome = result && typeof result === "object" ? result as { revision?: unknown; session?: { id?: unknown; workspace_id?: unknown; state?: unknown }; conflicts?: unknown } : null;
    if (mode === "handoff_checkpoint") {
      if (!outcome || !Number.isSafeInteger(outcome.revision) || Number(outcome.revision) < 0) {
        if (handoffRecord?.id === syncCheckpoint.idempotencyKey) {
          const { revision: _revision, ...record } = handoffRecord;
          try { saveHandoffRecord({ ...record, phase: "needs_review" }); }
          catch { markSyncRecoveryUnknown("本机交接记录保存状态未知；恢复点已保留。"); }
        }
        markSyncRecoveryUnknown("交接检查点结果未知；本机恢复点已保留。");
        throw new Error("Workspace checkpoint result is unknown; the recovery point was retained");
      }
      if (!handoffRecord || handoffRecord.id !== syncCheckpoint.idempotencyKey) {
        markSyncRecoveryUnknown("本机交接记录缺失；恢复点已保留。");
        throw new Error("Handoff record is missing; the recovery point was retained");
      }
      try { saveHandoffRecord({ ...handoffRecord, phase: "verified", revision: Number(outcome.revision) }); }
      catch {
        markSyncRecoveryUnknown("交接检查点已核验，但本机交接记录保存状态未知；恢复点已保留。");
        throw new Error("Could not confirm the local handoff record was saved; the recovery point was retained");
      }
      removeSyncCheckpointFile();
      syncCheckpoint = null;
      syncRecoveryWarning = null;
      notifyState();
      return { revision: Number(outcome.revision) };
    } else {
      const session = outcome?.session;
      const conflicts = publicSyncConflicts(outcome?.conflicts);
      if (!session || typeof session.id !== "string" || !/^p[a-z0-9]{7}$/.test(session.id) || session.workspace_id !== id ||
        !["running", "completed", "conflict", "cancelled", "failed", "expired"].includes(String(session.state)) || conflicts === null) {
        throw new Error("Workspace sync result is unknown; the recovery point was retained");
      }
      if (session.state === "completed" && conflicts.length === 0) {
        removeSyncCheckpointFile();
        syncCheckpoint = null;
        syncRecoveryWarning = null;
        notifyState();
      }
      return { session: { id: session.id, workspace_id: id, state: String(session.state) }, conflicts };
    }
  };
  handler("morde:sync", runWorkspaceSync);
  portalBridgeHandler("morde:portal-legacy-resume", async (workspaceID) => {
    const id = checkedId("workspace", workspaceID);
    const auth = credentials;
    const checkpoint = syncCheckpoint;
    if (!checkpoint || checkpoint.mode === "project_upload" || checkpoint.workspaceId !== id) throw new Error("旧版同步恢复点已变化");
    const handoff = checkpoint.mode === "handoff_checkpoint";
    const answer = await dialog.showMessageBox(mainWindow!, { type: "warning", buttons: ["取消", "继续原同步"], defaultId: 0, cancelId: 0,
      message: "按原模式和范围继续旧版同步？",
      detail: handoff ? "继续前请确认 AI、IDE、终端和其他写入者均已停止，且关联的实时同步已暂停。" : "继续可能按原方向传输文件；请先核对同步范围。" });
    if (answer.response !== 1) return { cancelled: true };
    if (!auth || credentials !== auth || !webView || !isTrustedPortalBridgePage(webView.webContents.getURL(), portalOriginFor(auth))
    || !isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth)) || syncCheckpoint !== checkpoint) throw new Error("账号、页面或同步恢复点已变化");
    return runWorkspaceSync(id, checkpoint.mode, checkpoint.scope, handoff, checkpoint.handoffTarget ?? "cloud_workspace");
  }, true);
  const stopSync = async () => {
    if (preservedOperationInProgress) throw new Error("Finish the local safety-copy operation before stopping sync");
    if (priorSyncChildMayStillRun()) throw new Error("A prior sync process may still hold this folder. Its recovery point was kept");
    const stopped = await sync.stop();
    if (stopped && syncCheckpoint?.mode === "handoff_checkpoint" && handoffRecord?.id === syncCheckpoint.idempotencyKey) {
      const { revision: _revision, ...record } = handoffRecord;
      try { saveHandoffRecord({ ...record, phase: "needs_review" }); }
      catch {
        markSyncRecoveryUnknown("本机交接记录保存状态未知；恢复点已保留。");
        throw new Error("Could not confirm the local handoff record was updated");
      }
    }
    if (stopped && !clearConfirmedChild()) throw new Error("A prior sync process may still hold this folder. Its recovery point was kept");
    return stopped;
  };
  handler("morde:sync-stop", stopSync);
  portalBridgeHandler("morde:portal-project-stop", async (selectionID: unknown) => {
    if (typeof selectionID !== "string" || !/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(selectionID) ||
      !syncCheckpoint || syncCheckpoint.mode !== "project_upload" || syncCheckpoint.projectSelectionID !== selectionID) {
      throw new Error("当前没有可停止的项目同步");
    }
    return stopSync();
  }, true);
  const discardSyncCheckpoint = (allowVerifiedLegacyProject: boolean) => {
    if (preservedOperationInProgress) throw new Error("Finish the local safety-copy operation before changing the recovery point");
    if (profileError) throw new Error(profileError);
    if (sync.snapshot() === "running") throw new Error("Stop sync before discarding its recovery point");
    if (childMayStillRun(syncCheckpoint)) throw new Error("A prior sync process may still hold this folder");
    if (!allowVerifiedLegacyProject && syncCheckpoint?.mode === "project_upload" && syncCheckpoint.sessionState === "completed" && syncCheckpoint.hostApplicationStatus !== "applied") {
      throw new Error("目标电脑的本次应用回执尚未确认；项目上传恢复点必须保留");
    }
    if (!sync.discardCheckpoint(syncCheckpoint)) throw new Error("A prior sync process may still hold this folder");
    if (syncCheckpoint?.mode === "handoff_checkpoint" && handoffRecord?.id === syncCheckpoint.idempotencyKey) {
      try { saveHandoffRecord(null); }
      catch {
        markSyncRecoveryUnknown("本机交接记录清理未确认；同步恢复点仍保留。");
        throw new Error("Could not confirm the local handoff record was discarded");
      }
    }
    try { rmSync(settingsPath(profileFile("sync-checkpoint")), { force: true }); }
    catch {
      markSyncRecoveryUnknown("本机同步恢复点清理未确认；请检查本机同步状态。");
      throw new Error("Could not confirm the local sync recovery point was discarded");
    }
    syncCheckpoint = null;
    syncRecoveryWarning = null;
    notifyState();
    return publicState();
  };
  const discardSync = () => discardSyncCheckpoint(false);
  handler("morde:sync-discard", discardSync);
  portalBridgeHandler("morde:portal-legacy-stop", async (workspaceID) => {
    const id = checkedId("workspace", workspaceID);
    if (!syncCheckpoint || syncCheckpoint.mode === "project_upload" || syncCheckpoint.workspaceId !== id) throw new Error("当前没有可停止的旧版同步");
    return stopSync();
  }, true);
  const discardLegacyProjectRecovery = async (workspaceID: string) => {
    const auth = credentials;
    const checkpoint = syncCheckpoint;
    if (!auth || !auth.syncCredential || credentialExpired(auth.syncExpiresAt) || !checkpoint || checkpoint.mode !== "project_upload" ||
      checkpoint.sourceBindingID || checkpoint.workspaceId !== workspaceID || !checkpoint.folderId ||
      !checkpoint.hostId || !checkpoint.projectName || !checkpoint.projectSelectionID ||
      !/^[A-Za-z0-9._~-]{1,128}$/.test(checkpoint.idempotencyKey)) {
      throw new Error("旧版项目恢复点缺少可核对的本机身份；恢复点已保留");
    }
    if (profileError) throw new Error(profileError);
    if (sync.snapshot() !== "idle" || projectUploadInProgress || childMayStillRun(checkpoint)) {
      throw new Error("先停止并核对本机项目上传进程；恢复点已保留");
    }
    let sessionID = checkpoint.sessionId ?? "";
    if (sessionID && !/^p[a-z0-9]{7}$/.test(sessionID)) throw new Error("旧版项目恢复点的 session 身份无效；恢复点已保留");
    const mapping = projectMappings.find((item) => item.selectionID === checkpoint.projectSelectionID && item.hostId === checkpoint.hostId &&
      item.workspaceId === checkpoint.workspaceId && (!item.folderId || item.folderId === checkpoint.folderId));
    if (!mapping) throw new Error("本机项目映射与恢复点不匹配；恢复点已保留");
    const projectName = normalizedProjectName(checkpoint.projectName);
    await confirmProjectMapping(mapping);
    await checkedOwnedHostWorkspace(auth, mapping.hostId, mapping.workspaceId);
    const webSession = await api.webSession();
    const registeredFolders = await api.hostProjectFolders(mapping.hostId, webSession);
    const folder = registeredFolders.find((item) => item.folderID === checkpoint.folderId && item.workspaceID === mapping.workspaceId &&
      item.folderKind === "project" && item.projectName === projectName && item.relativePath === `project/${projectName}` && item.state !== "revoked");
    if (!folder) throw new Error("云端电脑上的项目目录已变化或不可用；恢复点已保留");

    const sessionURL = () => `${auth.origin}/api/workspaces/${workspaceID}/sync-sessions/${sessionID}`;
    const validateSession = (value: Record<string, unknown>): Record<string, unknown> => {
      const recoveredID = typeof value.id === "string" ? value.id : "";
      if (!/^p[a-z0-9]{7}$/.test(recoveredID) || (sessionID !== "" && recoveredID !== sessionID) ||
        value.workspace_id !== workspaceID || value.folder_id !== folder.folderID ||
        value.direction !== "upload" || value.policy !== "compare_merge" ||
        !["planned", "transferring", "verifying", "applying", "completed", "conflict", "cancelled", "failed", "expired"].includes(String(value.state))) {
        throw new Error("云端项目 session 与本机恢复点不匹配；恢复点已保留");
      }
      sessionID = recoveredID;
      return value;
    };
    const parseSessionResponse = async (response: Response): Promise<Record<string, unknown>> => {
      const value: unknown = await response.json().catch(() => null);
      if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("云端项目 session 响应无效；恢复点已保留");
      return validateSession(value as Record<string, unknown>);
    };
    const readSession = async (): Promise<Record<string, unknown> | null> => {
      if (credentials !== auth || activeProfile !== profileID(auth) || !auth.syncCredential || credentialExpired(auth.syncExpiresAt)) {
        throw new Error("账号或文件同步授权已变化；恢复点已保留");
      }
      if (!sessionID) await api.requireLegacyProjectUploadRecoveryCapability();
      if (credentials !== auth || activeProfile !== profileID(auth) || syncCheckpoint !== checkpoint) {
        throw new Error("账号或恢复点已变化；恢复点已保留");
      }
      const response = await systemFetch(sessionID ? sessionURL() : `${auth.origin}/api/workspaces/${workspaceID}/sync-sessions/recover`, {
        method: sessionID ? "GET" : "POST",
        headers: {
          authorization: `Bearer ${auth.syncCredential}`, accept: "application/json",
          ...(!sessionID ? { "Idempotency-Key": checkpoint.idempotencyKey } : {}),
        },
        cache: "no-store", redirect: "error", signal: AbortSignal.timeout(20_000),
      });
      if (credentials !== auth || activeProfile !== profileID(auth) || syncCheckpoint !== checkpoint) {
        throw new Error("账号或恢复点已变化；恢复点已保留");
      }
      if (response.status === 404 && !sessionID) return null;
      if (!response.ok) throw new Error("无法核对云端项目 session；恢复点已保留");
      const recovered = await parseSessionResponse(response);
      if (!checkpoint.sessionId) {
        checkpoint.sessionId = sessionID;
        try { savePrivate(profileFile("sync-checkpoint"), JSON.stringify(checkpoint)); }
        catch {
          syncRecoveryWarning = { state: "unknown", workspaceId: checkpoint.workspaceId, mode: "project_upload", message: "服务端 session 已找回，但本机恢复点保存状态未知；恢复点已保留，请检查本机同步状态。" };
          notifyState();
          throw new Error("找回的云端项目 session 无法写入本机恢复点；恢复点已保留");
        }
      }
      return recovered;
    };
    let session = await readSession();
    if (!session) {
      await checkedOwnedHostWorkspace(auth, mapping.hostId, mapping.workspaceId);
      const answer = await dialog.showMessageBox(mainWindow!, {
        type: "warning", buttons: ["取消", "清除本机恢复点"], defaultId: 0, cancelId: 0,
        title: "清除旧版项目同步恢复点",
        message: "没有找到可核对的云端项目 session。是否只清除本机恢复点？",
        detail: "服务端已按此恢复点的幂等键完成核对，并阻止该旧键再次创建上传。确认后只清除本机恢复点，不会取消、删除或修改任何云端或本机文件；之后的新同步会使用新的恢复点。",
        noLink: true,
      });
      if (answer.response !== 1) return { cancelled: true };
      if (credentials !== auth || activeProfile !== profileID(auth) || !webView || !isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth)) ||
        syncCheckpoint !== checkpoint || sync.snapshot() !== "idle" || projectUploadInProgress || childMayStillRun(checkpoint)) {
        throw new Error("账号、页面或恢复点状态已变化；恢复点已保留");
      }
      return discardSyncCheckpoint(true);
    }
    const terminal = (value: Record<string, unknown>) => ["completed", "conflict", "cancelled", "failed", "expired"].includes(String(value.state));
    const hasHostApplication = session.host_application !== undefined && session.host_application !== null;
    if (hasHostApplication) {
      const application = session.host_application as Record<string, unknown>;
      if (session.state !== "completed" || application.status !== "applied") {
        throw new Error("目标电脑的应用回执尚未确认；旧版恢复点必须保留");
      }
      const verified = await readProjectHostApplication(auth, mapping, sessionID, folder.folderID);
      if (verified.status !== "applied") throw new Error("无法确认目标电脑已应用本次内容；恢复点已保留");
    }

    const answer = await dialog.showMessageBox(mainWindow!, {
      type: "warning", buttons: ["取消", "清除本机恢复点"], defaultId: 0, cancelId: 0,
      title: "清除旧版项目同步恢复点",
      message: "旧版项目同步恢复点无法自动迁移。是否清除本机恢复点？",
      detail: `云端 session 状态：${String(session.state)}。${!terminal(session) ? "确认后会先请求取消仍在进行的上传，只有服务端确认进入终态后才清除。" : ""}\n清除只移除本机恢复点，不会删除本机或云端文件；若旧 session 已提交但没有 Host 应用回执，云端可能已包含本次上传的部分或全部内容。之后的新同步不会根据此旧恢复点推导云端删除。`,
      noLink: true,
    });
    if (answer.response !== 1) return { cancelled: true };
    if (credentials !== auth || activeProfile !== profileID(auth) || !webView || !isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth)) ||
      syncCheckpoint !== checkpoint || sync.snapshot() !== "idle" ||
      projectUploadInProgress || childMayStillRun(checkpoint)) throw new Error("账号、页面或恢复点状态已变化；恢复点已保留");

    if (!terminal(session)) {
      const response = await systemFetch(`${sessionURL()}/cancel`, {
        method: "POST",
        headers: { authorization: `Bearer ${auth.syncCredential}`, accept: "application/json", "Idempotency-Key": randomUUID() },
        cache: "no-store", redirect: "error", signal: AbortSignal.timeout(20_000),
      });
      if (!response.ok) throw new Error("取消云端项目 session 未确认；恢复点已保留");
      session = await parseSessionResponse(response);
      if (!terminal(session)) {
        throw new Error("云端项目 session 仍未进入终态；恢复点已保留");
      }
      if (session.host_application !== undefined && session.host_application !== null) {
        throw new Error("云端项目 session 存在未核实的 Host 应用回执；恢复点已保留");
      }
    }
    if (credentials !== auth || activeProfile !== profileID(auth) || !webView || !isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth)) ||
      syncCheckpoint !== checkpoint || sync.snapshot() !== "idle") throw new Error("账号、页面或恢复点状态已变化；本机恢复点仍保留");
    return discardSyncCheckpoint(true);
  };
  portalBridgeHandler("morde:portal-legacy-discard", async (workspaceID) => {
    const id = checkedId("workspace", workspaceID);
    const auth = credentials;
    const checkpoint = syncCheckpoint;
    if (checkpoint?.mode === "project_upload" && checkpoint.workspaceId === id && !checkpoint.sourceBindingID) {
      return discardLegacyProjectRecovery(id);
    }
    if (!checkpoint || checkpoint.mode === "project_upload" || checkpoint.workspaceId !== id) throw new Error("旧版同步恢复点已变化");
    const answer = await dialog.showMessageBox(mainWindow!, { type: "warning", buttons: ["保留恢复点", "放弃恢复点"], defaultId: 0, cancelId: 0,
      message: "放弃这个旧版同步恢复点？", detail: "放弃后无法从此恢复点继续。不会删除本机文件或云端文件。" });
    if (answer.response !== 1) return { cancelled: true };
    if (!auth || credentials !== auth || !webView || !isTrustedPortalBridgePage(webView.webContents.getURL(), portalOriginFor(auth))
    || !isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth)) || syncCheckpoint !== checkpoint) throw new Error("账号、页面或同步恢复点已变化");
    discardSync();
    return { discarded: true };
  }, true);
  handler("morde:preserved-list", async (workspaceId: unknown) => withPreservedMapping(workspaceId, (mapping): Promise<PreservedFile[]> =>
    sync.listPreserved(mapping, workspaceSyncProfile?.bindings[mapping.workspaceId]?.folderID)));
  handler("morde:preserved-restore", async (workspaceId: unknown, preservedId: unknown) => {
    if (typeof preservedId !== "string" || !/^[a-f0-9]{32}$/.test(preservedId)) throw new Error("Invalid safety-copy ID");
    await withPreservedMapping(workspaceId, async (mapping) => {
      await sync.restorePreserved(mapping, preservedId, workspaceSyncProfile?.bindings[mapping.workspaceId]?.folderID);
    });
    return { restored: true };
  });
  handler("morde:preserved-delete", async (workspaceId: unknown, preservedId: unknown) => {
    if (typeof preservedId !== "string" || !/^[a-f0-9]{32}$/.test(preservedId)) throw new Error("Invalid safety-copy ID");
    await withPreservedMapping(workspaceId, async (mapping) => {
      await sync.deletePreserved(mapping, preservedId, workspaceSyncProfile?.bindings[mapping.workspaceId]?.folderID);
    });
    return { deleted: true };
  });
  portalBridgeHandler("morde:portal-preserved-list", (workspaceID) => withPreservedMapping(workspaceID, (mapping) =>
    sync.listPreserved(mapping, workspaceSyncProfile?.bindings[mapping.workspaceId]?.folderID)), true);
  for (const action of ["restore", "delete"] as const) {
    portalBridgeHandler(`morde:portal-preserved-${action}`, async (workspaceID, preservedID) => {
      if (typeof preservedID !== "string" || !/^[a-f0-9]{32}$/.test(preservedID)) throw new Error("Invalid safety-copy ID");
      const id = checkedId("workspace", workspaceID);
      const auth = credentials;
      const answer = await dialog.showMessageBox(mainWindow!, { type: "warning", buttons: ["取消", action === "restore" ? "恢复" : "删除"], defaultId: 0, cancelId: 0,
        message: action === "restore" ? "恢复所选本机安全副本？" : "删除所选本机安全副本？",
        detail: action === "restore" ? "目标路径必须为空；恢复后安全副本仍会保留。" : "删除后无法恢复，不影响云端文件。" });
      if (answer.response !== 1) return { cancelled: true };
      if (!auth || credentials !== auth || !webView || !isTrustedPortalBridgePage(webView.webContents.getURL(), portalOriginFor(auth))
        || !isTrustedProjectSyncPage(webView.webContents.getURL(), portalOriginFor(auth))) throw new Error("账号或页面已变化，请重新操作");
      await withPreservedMapping(id, async (mapping) => {
        const folderID = workspaceSyncProfile?.bindings[mapping.workspaceId]?.folderID;
        if (action === "restore") await sync.restorePreserved(mapping, preservedID, folderID);
        else await sync.deletePreserved(mapping, preservedID, folderID);
      });
      return action === "restore" ? { restored: true } : { deleted: true };
    }, true);
  }
}

function makeWindow(): BrowserWindow {
  const win = new BrowserWindow({ width: 1120, height: 760, minWidth: 720, minHeight: 520, title: "morde-pc", show: false, frame: true, webPreferences: { contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true, preload: join(__dirname, "morde-preload.js") } });
  win.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  win.webContents.on("will-navigate", (event) => event.preventDefault());
  win.on("resize", positionWeb);
  win.on("maximize", positionWeb);
  win.on("unmaximize", positionWeb);
  win.on("restore", positionWeb);
  win.on("enter-full-screen", positionWeb);
  win.on("leave-full-screen", positionWeb);
  void win.loadFile(join(__dirname, "../resources/morde.html"));
  win.once("ready-to-show", () => win.show());
  win.on("closed", () => { detachWeb(); mainWindow = null; });
  return win;
}
function showWindow(): void {
  const created = !mainWindow;
  if (created) mainWindow = makeWindow();
  if (credentials) {
    if (webView && view === "web") showView("web");
    else {
      showConnecting();
      const owner = mainWindow;
      void openAssistant().catch((error: unknown) => {
        if (!owner || mainWindow !== owner || owner.isDestroyed()) return;
        showOffline(portalOfflineReason(error));
      });
    }
  }
  mainWindow?.show();
  mainWindow?.focus();
}

function signOutFromMenu(): void {
  void logout().then((warning) => {
    if (warning && mainWindow && !mainWindow.isDestroyed()) void dialog.showMessageBox(mainWindow, { type: "warning", message: warning });
  }).catch((error: unknown) => {
    if (mainWindow && !mainWindow.isDestroyed()) void dialog.showMessageBox(mainWindow, { type: "error", message: safeRendererErrorMessage(error) });
  });
}

function openCodexSettings(): void {
  if (!credentials) {
    showWindow();
    if (mainWindow && !mainWindow.isDestroyed()) {
      void dialog.showMessageBox(mainWindow, { type: "info", message: "请先登录 Morde，再配置 Codex 会话。" });
    }
    return;
  }
  if (codexWindow && !codexWindow.isDestroyed()) {
    codexWindow.show();
    codexWindow.focus();
    return;
  }
  const window = new BrowserWindow({
    width: 980, height: 760, minWidth: 720, minHeight: 560, title: "morde-pc · Codex 会话", show: false,
    webPreferences: {
      contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true,
      preload: join(__dirname, "morde-preload.js"), additionalArguments: preloadArguments("codex"),
    },
  });
  codexWindow = window;
  window.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  window.webContents.on("will-navigate", (event) => event.preventDefault());
  window.once("ready-to-show", () => { if (codexWindow === window && !window.isDestroyed()) window.show(); });
  window.on("closed", () => { if (codexWindow === window) codexWindow = null; });
  void window.loadFile(join(__dirname, "../resources/codex.html")).catch((error: unknown) => {
    if (codexWindow !== window || window.isDestroyed()) return;
    codexWindow = null;
    window.close();
    void dialog.showMessageBox({ type: "error", message: `Codex 设置页无法打开：${safeRendererErrorMessage(error)}` });
  });
}

function menuSettings() {
  return [
    { label: zh ? "Codex 会话与授权" : "Codex sessions and access", click: openCodexSettings },
    { label: zh ? "退出此电脑" : "Sign Out This PC", click: signOutFromMenu },
  ];
}

if (!app.requestSingleInstanceLock()) app.quit();
else {
  app.on("second-instance", () => showWindow());
  app.whenReady().then(() => {
    loadState();
    if (credentials) {
      resumeDesktopNotificationPolling(credentials);
      void codex.start().catch(() => notifyState());
    }
    scheduleCredentialExpiry();
    scheduleAuthorizationCheck();
    register();
    Menu.setApplicationMenu(Menu.buildFromTemplate([
      { label: "morde-pc", submenu: [
        { label: zh ? "打开 morde-pc" : "Open morde-pc", click: () => showWindow() },
        { label: zh ? "设置" : "Settings", submenu: menuSettings() },
        { type: "separator" },
        { label: zh ? "退出 morde-pc" : "Quit morde-pc", click: () => app.quit() },
      ] },
      { role: "editMenu" },
    ]));
    showWindow();
    if (credentials) {
      void restoreWorkspaceNode(credentials);
    }
    try { tray = new Tray(join(__dirname, "../resources/morde-icon.png")); tray.setToolTip("morde-pc"); tray.setContextMenu(Menu.buildFromTemplate([
      { label: zh ? "打开 morde-pc" : "Open morde-pc", click: () => showWindow() },
      ...menuSettings(),
      { type: "separator" },
      { label: zh ? "退出 morde-pc" : "Quit morde-pc", click: () => app.quit() },
    ])); tray.on("double-click", () => showWindow()); } catch { tray = null; }
  });
  app.on("activate", () => showWindow());
  app.on("window-all-closed", () => { if (process.platform !== "darwin" && !tray) app.quit(); });
  app.on("before-quit", (event) => {
    if (exitReady) return;
    event.preventDefault();
    if (quitInProgress) return;
    quitInProgress = true;
    stopDesktopNotificationPolling();
    void (async () => {
      try {
        await voiceRecognition.stopAll();
        await codex.stop();
        if (!await stopAllLiveSyncs()) throw new Error("Live sync process shutdown was not confirmed");
        const stopped = !priorSyncChildMayStillRun() && await sync.stop();
        if (!stopped && !sync.discardCheckpoint(syncCheckpoint)) throw new Error("Sync process may still be running");
        if (!await workspaceNode.stop()) throw new Error("Workspace sync node may still be running");
        if (!clearConfirmedChild()) throw new Error("Sync recovery point could not be saved");
        await stopLocalPortalServer();
        exitReady = true;
        app.quit();
      } catch {
        await dialog.showMessageBox({
          type: "warning",
          message: zh
            ? "同步进程或 Workspace 节点尚未确认退出，Morde 将保持打开。请等待进程停止后再次退出；恢复点已保留。"
            : "Sync or Workspace node shutdown was not confirmed. Morde will stay open; wait for the process to stop, then try quitting again. The recovery point was kept.",
        });
      } finally { quitInProgress = false; }
    })();
  });
}
