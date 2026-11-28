import { spawn, type ChildProcessWithoutNullStreams, type SpawnOptions } from "node:child_process";
import { createInterface } from "node:readline";

export type MordeSpeechEvent = {
  sessionID: string;
  event: "ready" | "listening" | "transcript" | "waveform" | "stopped" | "error";
  text?: string;
  final?: boolean;
  level?: number;
  reason?: string;
};

type SpeechOwner = {
  id: number;
  isDestroyed(): boolean;
  send(channel: string, value: unknown): void;
};

type SpeechChild = ChildProcessWithoutNullStreams;
type SpawnSpeechProcess = (command: string, args: string[], options: SpawnOptions) => SpeechChild;

type SpeechSession = {
  id: string;
  owner: SpeechOwner;
  isTrusted: () => boolean;
  child: SpeechChild;
  stopTimer: NodeJS.Timeout | null;
  cancelled: boolean;
  stoppedSent: boolean;
  resolveExit: () => void;
  exited: Promise<void>;
};

const channel = "morde:voice-recognition-event";
const speechEvents = new Set<MordeSpeechEvent["event"]>(["ready", "listening", "transcript", "waveform", "stopped", "error"]);
const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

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

export class MordeSpeechSessionManager {
  private readonly spawnProcess: SpawnSpeechProcess;
  private active: SpeechSession | null = null;
  private probeResult: { supported: boolean; expiresAt: number } | null = null;
  private probing: Promise<boolean> | null = null;

  constructor(
    private readonly platform: string,
    private readonly helperExecutablePath: string,
    spawnProcess: SpawnSpeechProcess = spawn as SpawnSpeechProcess,
  ) {
    this.spawnProcess = spawnProcess;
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

  async start(owner: SpeechOwner, isTrusted: () => boolean, locale = "zh-CN"): Promise<string> {
    if (this.platform !== "darwin" || locale !== "zh-CN" || !await this.available()) throw new Error("本机语音识别不可用");
    if (this.active) throw new Error("语音识别会话已在运行");

    const child = this.spawnProcess(this.helperExecutablePath, [], { stdio: ["pipe", "pipe", "ignore"] });
    let resolveExit: () => void = () => {};
    const exited = new Promise<void>((resolve) => { resolveExit = resolve; });
    const session: SpeechSession = {
      id: crypto.randomUUID(), owner, isTrusted, child, stopTimer: null, cancelled: false, stoppedSent: false, resolveExit, exited,
    };
    this.active = session;
    const stop = () => this.finish(session);
    const lines = createInterface({ input: child.stdout });
    lines.on("line", (line) => {
      if (this.active !== session) return;
      const event = parseEvent(line, session.id);
      if (!event) return;
      if (event.event === "stopped") {
        session.stoppedSent = true;
        if (!session.cancelled && !session.owner.isDestroyed() && session.isTrusted()) session.owner.send(channel, event);
        session.child.stdin.end();
        stop();
        session.stopTimer = setTimeout(() => session.child.kill(), 1000);
        session.stopTimer.unref?.();
        return;
      }
      if (session.cancelled) return;
      if (session.owner.isDestroyed() || !session.isTrusted()) {
        void this.stopOwner(session.owner);
        return;
      }
      session.owner.send(channel, event);
      if (event.event === "error") void this.stopOwner(session.owner);
    });
    child.once("error", () => {
      if (this.active !== session) return;
      this.send(session, { event: "error", reason: "helper_start_failed" });
      stop();
    });
    child.once("exit", () => {
      if (session.stopTimer) clearTimeout(session.stopTimer);
      session.stopTimer = null;
      if (this.active !== session) { session.resolveExit(); return; }
      if (!session.cancelled && !session.stoppedSent) this.send(session, { event: "error", reason: "helper_exited" });
      stop();
    });

    await new Promise<void>((resolve, reject) => {
      let settled = false;
      const timer = setTimeout(() => finish(new Error("helper_start_timeout")), 3000);
      const finish = (error?: Error) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        child.off("spawn", onSpawn);
        child.off("error", onError);
        if (error) reject(error);
        else resolve();
      };
      const onSpawn = () => {
        try {
          child.stdin.write(`${JSON.stringify({ command: "start", locale })}\n`);
          finish();
        } catch {
          finish(new Error("helper_start_failed"));
        }
      };
      const onError = () => finish(new Error("helper_start_failed"));
      child.once("spawn", onSpawn);
      child.once("error", onError);
    }).catch((error: unknown) => {
      void this.stopOwner(owner);
      throw error;
    });
    return session.id;
  }

  async stop(owner: SpeechOwner, sessionID: unknown, cancel = false): Promise<boolean> {
    const session = this.active;
    if (!session || session.owner !== owner || session.id !== sessionID || session.owner.isDestroyed() || !session.isTrusted()) return false;
    if (cancel) session.cancelled = true;
    try {
      session.child.stdin.write(`${JSON.stringify({ command: cancel ? "cancel" : "stop" })}\n`);
    } catch {
      session.child.kill();
    }
    if (!session.stopTimer) {
      session.stopTimer = setTimeout(() => session.child.kill(), 2500);
      session.stopTimer.unref?.();
    }
    return true;
  }

  async stopOwner(owner: SpeechOwner | null | undefined): Promise<void> {
    const session = this.active;
    if (!session || (owner && session.owner !== owner)) return;
    session.cancelled = true;
    try { session.child.stdin.write('{"command":"cancel"}\n'); } catch { /* The process may already be exiting. */ }
    if (!session.stopTimer) {
      session.stopTimer = setTimeout(() => session.child.kill(), 1000);
      session.stopTimer.unref?.();
    }
    await Promise.race([session.exited, sleep(1500)]);
    if (this.active === session) session.child.kill();
  }

  async stopAll(): Promise<void> { await this.stopOwner(null); }

  private send(session: SpeechSession, event: Omit<MordeSpeechEvent, "sessionID">): void {
    if (this.active !== session || session.cancelled || session.owner.isDestroyed() || !session.isTrusted()) return;
    session.owner.send(channel, { sessionID: session.id, ...event });
  }

  private finish(session: SpeechSession): void {
    if (this.active !== session) return;
    if (!session.stoppedSent && !session.cancelled) this.send(session, { event: "stopped" });
    if (session.stopTimer) clearTimeout(session.stopTimer);
    session.stopTimer = null;
    this.active = null;
    session.resolveExit();
  }
}
