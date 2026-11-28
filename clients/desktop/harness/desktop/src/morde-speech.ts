import { spawn, type ChildProcessWithoutNullStreams, type SpawnOptions } from "node:child_process";
import { randomUUID } from "node:crypto";
import { createInterface } from "node:readline";
import { chmodSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { createServer, type Server, type Socket } from "node:net";

export type MordeSpeechEvent = {
  sessionID: string;
  event: "ready" | "listening" | "transcript" | "waveform" | "stopped" | "error" | "stage";
  text?: string;
  final?: boolean;
  level?: number;
  reason?: string;
  stage?: SpeechStartupStage;
};

type SpeechOwner = {
  id: number;
  isDestroyed(): boolean;
  send(channel: string, value: unknown): void;
};

type SpeechChild = ChildProcessWithoutNullStreams;
type SpawnSpeechProcess = (command: string, args: string[], options: SpawnOptions) => SpeechChild;
type SpeechStartupStage = "microphone_permission" | "asset_status" | "asset_download" | "analyzer_prepare" | "analyzer_start" | "audio_capture";
type LaunchSpeechHelper = (appBundlePath: string, args: string[]) => Promise<void>;

export type MordeSpeechSessionManagerOptions = {
  /** Start only: `open -n -g -a <bundle> --args …` gives the permission-owning helper a LaunchServices identity. */
  launch?: LaunchSpeechHelper;
  socketStartTimeoutMs?: number;
  startupTimeoutMs?: number;
  stageTimeoutsMs?: Partial<Record<SpeechStartupStage, number>>;
};

type SpeechSession = {
  id: string;
  owner: SpeechOwner;
  isTrusted: () => boolean;
  socket: Socket;
  socketDirectory: string;
  stopTimer: NodeJS.Timeout | null;
  startupTimer: NodeJS.Timeout | null;
  cancelled: boolean;
  stoppedSent: boolean;
  resolveExit: () => void;
  exited: Promise<void>;
};

const channel = "morde:voice-recognition-event";
const speechEvents = new Set<MordeSpeechEvent["event"]>(["ready", "listening", "transcript", "waveform", "stopped", "error", "stage"]);
const speechStages = new Set<SpeechStartupStage>([
  "microphone_permission", "asset_status", "asset_download", "analyzer_prepare", "analyzer_start", "audio_capture",
]);
const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

function withTimeout<T>(promise: Promise<T>, timeoutMs: number, reason: string): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  return Promise.race([
    promise,
    new Promise<never>((_, reject) => {
      timer = setTimeout(() => reject(new Error(reason)), timeoutMs);
      timer.unref?.();
    }),
  ]).finally(() => { if (timer) clearTimeout(timer); });
}

function parseEvent(line: string, sessionID: string): MordeSpeechEvent | null {
  if (line.length > 16_384) return null;
  try {
    const value = JSON.parse(line) as Record<string, unknown>;
    if (typeof value.event !== "string" || !speechEvents.has(value.event as MordeSpeechEvent["event"])) return null;
    if (value.event === "transcript") {
      if (typeof value.text !== "string" || value.text.length > 8192 || typeof value.final !== "boolean") return null;
      return { sessionID, event: "transcript", text: value.text, final: value.final };
    }
    if (value.event === "waveform") {
      if (typeof value.level !== "number" || !Number.isFinite(value.level)) return null;
      return { sessionID, event: "waveform", level: Math.max(0, Math.min(1, value.level)) };
    }
    if (value.event === "stage") {
      if (typeof value.stage !== "string" || !speechStages.has(value.stage as SpeechStartupStage)) return null;
      return { sessionID, event: "stage", stage: value.stage as SpeechStartupStage };
    }
    // Helper diagnostics are restricted to a short stable code; never forward raw OS errors.
    if (value.event === "error") {
      const reason = typeof value.reason === "string" && /^[a-z0-9_:-]{1,64}$/.test(value.reason) ? value.reason : "recognition_failed";
      return { sessionID, event: "error", reason };
    }
    return { sessionID, event: value.event as MordeSpeechEvent["event"] };
  } catch {
    return null;
  }
}

function launchWithLaunchServices(appBundlePath: string, args: string[], run: SpawnSpeechProcess = spawn as SpawnSpeechProcess): Promise<void> {
  return new Promise((resolve, reject) => {
    const child = run("open", ["-n", "-g", "-a", appBundlePath, "--args", ...args], { stdio: ["ignore", "ignore", "ignore"] });
    child.once("error", reject);
    child.once("exit", (code) => code === 0 ? resolve() : reject(new Error("speech_helper_launch_failed")));
  });
}

function bundlePathForExecutable(executablePath: string): string {
  return resolve(dirname(executablePath), "..", "..");
}

function closeServer(server: Server): void {
  try { server.close(); } catch { /* The listener may already be closed. */ }
}

export class MordeSpeechSessionManager {
  private readonly spawnProcess: SpawnSpeechProcess;
  private readonly launchHelper: LaunchSpeechHelper;
  private active: SpeechSession | null = null;
  private probeResult: { supported: boolean; expiresAt: number } | null = null;
  private probing: Promise<boolean> | null = null;

  constructor(
    private readonly platform: string,
    private readonly helperExecutablePath: string,
    spawnProcess: SpawnSpeechProcess = spawn as SpawnSpeechProcess,
    private readonly options: MordeSpeechSessionManagerOptions = {},
  ) {
    this.spawnProcess = spawnProcess;
    this.launchHelper = options.launch ?? ((appPath, args) => launchWithLaunchServices(appPath, args, this.spawnProcess));
  }

  async available(): Promise<boolean> {
    if (this.platform !== "darwin") return false;
    if (this.probeResult && this.probeResult.expiresAt > Date.now()) return this.probeResult.supported;
    if (this.probing) return this.probing;
    this.probing = this.runProbe();
    try {
      const supported = await this.probing;
      this.probeResult = { supported, expiresAt: Date.now() + 30_000 };
      return supported;
    } finally {
      this.probing = null;
    }
  }

  private runProbe(): Promise<boolean> {
    return new Promise((resolve) => {
      let child: SpeechChild;
      try {
        // A capability probe does not use the microphone, so it can remain a short-lived
        // subprocess. Only the permission-owning recording app needs LaunchServices.
        child = this.spawnProcess(this.helperExecutablePath, ["--probe"], { stdio: ["ignore", "pipe", "ignore"] });
      } catch {
        resolve(false);
        return;
      }
      let settled = false;
      let output = "";
      const finish = (supported: boolean) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        child.kill();
        resolve(supported);
      };
      const timer = setTimeout(() => finish(false), 3000);
      createInterface({ input: child.stdout }).on("line", (line) => {
        if (line.length > 4096) { finish(false); return; }
        output += line;
        try {
          const value = JSON.parse(output) as Record<string, unknown>;
          finish(value.event === "ready" && value.supported === true && value.locale === "zh-CN");
        } catch {
          if (output.length > 4096) finish(false);
        }
      });
      child.once("error", () => finish(false));
      child.once("exit", () => { if (!settled) finish(false); });
    });
  }

  private async connectHelper(): Promise<{ socket: Socket; directory: string }> {
    const directory = mkdtempSync(join(tmpdir(), "mvs-"));
    chmodSync(directory, 0o700);
    const socketPath = join(directory, "voice.sock");
    const server = createServer();
    let connected: Promise<Socket>;
    connected = new Promise<Socket>((resolve, reject) => {
      server.once("connection", (socket) => {
        closeServer(server);
        try { chmodSync(socketPath, 0o600); } catch { /* The connected socket can still be used if chmod is unsupported. */ }
        resolve(socket);
      });
      server.once("error", reject);
    });
    // Keep a rejection handled while the LaunchServices request is in flight.
    void connected.catch(() => undefined);
    try {
      await new Promise<void>((resolve, reject) => {
        server.listen(socketPath, () => resolve());
        server.once("error", reject);
      });
      const helperBundlePath = bundlePathForExecutable(this.helperExecutablePath);
      const launchTimeout = this.options.socketStartTimeoutMs ?? 5000;
      await withTimeout(this.launchHelper(helperBundlePath, ["--socket-path", socketPath]), launchTimeout, "speech_helper_launch_timeout");
      const socket = await withTimeout(connected, launchTimeout, "speech_helper_connect_timeout");
      return { socket, directory };
    } catch (error) {
      closeServer(server);
      rmSync(directory, { recursive: true, force: true });
      throw error;
    }
  }

  async start(owner: SpeechOwner, isTrusted: () => boolean, locale = "zh-CN"): Promise<string> {
    if (this.platform !== "darwin" || locale !== "zh-CN" || !await this.available()) throw new Error("本机语音识别不可用");
    if (this.active) throw new Error("语音识别会话已在运行");

    let transport: { socket: Socket; directory: string };
    try {
      transport = await this.connectHelper();
    } catch {
      throw new Error("本机语音识别启动失败");
    }
    const { socket, directory } = transport;
    let resolveExit: () => void = () => {};
    const exited = new Promise<void>((resolve) => { resolveExit = resolve; });
    const session: SpeechSession = {
      id: randomUUID(), owner, isTrusted, socket, socketDirectory: directory,
      stopTimer: null, startupTimer: null, cancelled: false, stoppedSent: false, resolveExit, exited,
    };
    this.active = session;
    const stop = () => this.finish(session);
    const lines = createInterface({ input: socket });
    lines.on("line", (line) => {
      if (this.active !== session) return;
      const event = parseEvent(line, session.id);
      if (!event) return;
      if (event.event === "stage") {
        const stage = event.stage ?? "microphone_permission";
        const defaultTimeouts: Record<SpeechStartupStage, number> = {
          microphone_permission: 90_000,
          asset_status: 30_000,
          asset_download: 240_000,
          analyzer_prepare: 60_000,
          analyzer_start: 60_000,
          audio_capture: 15_000,
        };
        const timeout = this.options.stageTimeoutsMs?.[stage] ?? defaultTimeouts[stage];
        this.setStartupWatchdog(session, timeout, `startup_${stage}_timeout`);
        return;
      }
      if (event.event === "listening") {
        this.clearStartupWatchdog(session);
      }
      if (event.event === "stopped") {
        session.stoppedSent = true;
        if (!session.cancelled && !session.owner.isDestroyed() && session.isTrusted()) session.owner.send(channel, event);
        session.socket.end();
        stop();
        session.stopTimer = setTimeout(() => session.socket.destroy(), 1000);
        session.stopTimer.unref?.();
        return;
      }
      if (session.cancelled) return;
      if (session.owner.isDestroyed() || !session.isTrusted()) {
        void this.stopOwner(session.owner);
        return;
      }
      session.owner.send(channel, event);
      if (event.event === "error") {
        this.clearStartupWatchdog(session);
        void this.stopOwner(session.owner);
      }
    });
    socket.once("error", () => {
      if (this.active !== session) return;
      this.clearStartupWatchdog(session);
      this.send(session, { event: "error", reason: "helper_connection_failed" });
      session.cancelled = true;
      stop();
      socket.destroy();
    });
    socket.once("close", () => {
      this.clearStartupWatchdog(session);
      if (session.stopTimer) clearTimeout(session.stopTimer);
      session.stopTimer = null;
      if (this.active === session) {
        if (!session.cancelled && !session.stoppedSent) this.send(session, { event: "error", reason: "helper_exited" });
        session.cancelled = true;
        stop();
      }
      rmSync(session.socketDirectory, { recursive: true, force: true });
      session.resolveExit();
    });

    this.setStartupWatchdog(session, this.options.startupTimeoutMs ?? 15_000, "startup_timeout");
    try {
      socket.write(`${JSON.stringify({ command: "start", locale })}\n`);
    } catch {
      this.send(session, { event: "error", reason: "helper_start_failed" });
      session.cancelled = true;
      stop();
      socket.destroy();
      throw new Error("speech_helper_start_failed");
    }
    return session.id;
  }

  async stop(owner: SpeechOwner, sessionID: unknown, cancel = false): Promise<boolean> {
    const session = this.active;
    if (!session || session.owner !== owner || session.id !== sessionID || session.owner.isDestroyed() || !session.isTrusted()) return false;
    if (cancel) session.cancelled = true;
    try {
      session.socket.write(`${JSON.stringify({ command: cancel ? "cancel" : "stop" })}\n`);
    } catch {
      session.socket.destroy();
    }
    if (!session.stopTimer) {
      session.stopTimer = setTimeout(() => session.socket.destroy(), 2500);
      session.stopTimer.unref?.();
    }
    return true;
  }

  async stopOwner(owner: SpeechOwner | null | undefined): Promise<void> {
    const session = this.active;
    if (!session || (owner && session.owner !== owner)) return;
    session.cancelled = true;
    try { session.socket.write('{"command":"cancel"}\n'); } catch { /* The socket may already be closed. */ }
    if (!session.stopTimer) {
      session.stopTimer = setTimeout(() => session.socket.destroy(), 1000);
      session.stopTimer.unref?.();
    }
    await Promise.race([session.exited, sleep(1500)]);
    if (this.active === session) session.socket.destroy();
  }

  async stopAll(): Promise<void> { await this.stopOwner(null); }

  private setStartupWatchdog(session: SpeechSession, timeoutMs: number, reason: string): void {
    this.clearStartupWatchdog(session);
    session.startupTimer = setTimeout(() => {
      if (this.active !== session || session.cancelled) return;
      this.send(session, { event: "error", reason });
      void this.stopOwner(session.owner);
    }, timeoutMs);
    session.startupTimer.unref?.();
  }

  private clearStartupWatchdog(session: SpeechSession): void {
    if (session.startupTimer) clearTimeout(session.startupTimer);
    session.startupTimer = null;
  }

  private send(session: SpeechSession, event: Omit<MordeSpeechEvent, "sessionID">): void {
    if (this.active !== session || session.cancelled || session.owner.isDestroyed() || !session.isTrusted()) return;
    session.owner.send(channel, { sessionID: session.id, ...event });
  }

  private finish(session: SpeechSession): void {
    if (this.active !== session) return;
    if (!session.stoppedSent && !session.cancelled) this.send(session, { event: "stopped" });
    this.clearStartupWatchdog(session);
    if (session.stopTimer) clearTimeout(session.stopTimer);
    session.stopTimer = null;
    this.active = null;
  }
}
