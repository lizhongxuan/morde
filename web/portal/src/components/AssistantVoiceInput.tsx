import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { MordeIcon } from './MordeIcon';

type SpeechAlternativeLike = { transcript?: string };
type SpeechResultLike = ArrayLike<SpeechAlternativeLike> & { isFinal?: boolean };
type SpeechResultEventLike = { resultIndex?: number; results: ArrayLike<SpeechResultLike> };
type SpeechErrorEventLike = { error?: string };

interface SpeechRecognitionLike {
  lang: string;
  continuous: boolean;
  interimResults: boolean;
  processLocally?: boolean;
  onresult: ((event: SpeechResultEventLike) => void) | null;
  onerror: ((event: SpeechErrorEventLike) => void) | null;
  onstart: (() => void) | null;
  onend: (() => void) | null;
  start(): void;
  stop(): void;
  abort(): void;
}

type SpeechRecognitionConstructor = (new () => SpeechRecognitionLike) & {
  install?: (options: { langs: string[]; processLocally: true; quality: 'dictation' }) => Promise<boolean>;
};

type VoiceWaveformBridge = {
  voiceWaveformEnabled?: boolean;
  beginVoiceRecording?: () => Promise<unknown>;
  endVoiceRecording?: (token: string) => Promise<unknown>;
  voiceRecognitionAvailable?: () => Promise<boolean>;
  startVoiceRecognition?: (locale: string) => Promise<{ sessionID?: string }>;
  stopVoiceRecognition?: (sessionID: string) => Promise<{ stopped: boolean }>;
  cancelVoiceRecognition?: (sessionID: string) => Promise<{ stopped: boolean }>;
  onVoiceRecognitionEvent?: (listener: (event: unknown) => void) => () => void;
};

type LocalSpeechEvent = {
  sessionID: string;
  event: 'ready' | 'listening' | 'transcript' | 'waveform' | 'stopped' | 'error';
  text?: string;
  final?: boolean;
  level?: number;
  reason?: string;
};

type NativeSpeechAttempt = {
  sessionID: string | null;
  stopRequested: boolean;
  stopSent: boolean;
  stopAccepted: boolean;
  terminalSeen: boolean;
  early: Array<{ event: LocalSpeechEvent; arrivedAt: number }>;
  finalSegments: string[];
};

type VoicePhase = 'idle' | 'preparing' | 'recording' | 'finalizing';

const maxPendingNativeEvents = 64;
const finalizeTimeoutMs = 8000;

function elapsedLabel(seconds: number): string {
  return [Math.floor(seconds / 60), seconds % 60].map((part) => String(part).padStart(2, '0')).join(':');
}

type SpeechRecognitionWindow = Window & {
  SpeechRecognition?: SpeechRecognitionConstructor;
  webkitSpeechRecognition?: SpeechRecognitionConstructor;
  AudioContext?: typeof AudioContext;
  webkitAudioContext?: typeof AudioContext;
  morde?: VoiceWaveformBridge;
};

type WaveformCapture = {
  generation: number;
  bridge: VoiceWaveformBridge;
  token: string | null;
  tokenReleased: boolean;
  stream: MediaStream | null;
  context: AudioContext | null;
  source: MediaStreamAudioSourceNode | null;
  analyser: AnalyserNode | null;
  data: Uint8Array<ArrayBuffer> | null;
  frame: number | null;
  contextResume: Promise<void> | null;
  disposed: boolean;
};

export type AssistantVoiceInputProps = {
  onTranscript: (transcript: string) => void;
  disabled?: boolean;
  language?: string;
  compact?: boolean;
};

function speechRecognitionConstructor(): SpeechRecognitionConstructor | undefined {
  if (typeof window === 'undefined') return undefined;
  const supportedWindow = window as SpeechRecognitionWindow;
  return supportedWindow.SpeechRecognition ?? supportedWindow.webkitSpeechRecognition;
}

function installLocalSpeechLanguagePack(Constructor: SpeechRecognitionConstructor, language: string): Promise<boolean> | null {
  if (!Constructor.install) return null;
  try {
    // Call in the button's click stack because browsers require transient user
    // activation before they can download an on-device language pack.
    return Constructor.install({ langs: [language], processLocally: true, quality: 'dictation' });
  } catch {
    return null;
  }
}

async function configureLocalSpeechRecognition(
  recognition: SpeechRecognitionLike,
  installation: Promise<boolean> | null,
): Promise<boolean> {
  if (!installation) {
    recognition.processLocally = false;
    return false;
  }
  try {
    const available = await installation;
    recognition.processLocally = available;
    return available;
  } catch {
    recognition.processLocally = false;
    return false;
  }
}

function isSpeechRecognitionUnavailable(error: string | undefined): boolean {
  return error !== 'no-speech' && error !== 'aborted';
}

function speechErrorMessage(error: string | undefined): string {
  switch (error) {
    case 'not-allowed':
    case 'service-not-allowed':
      return '未获得麦克风权限，请允许浏览器使用麦克风。';
    case 'audio-capture':
      return '未检测到可用麦克风。';
    case 'no-speech':
      return '没有听到语音，请重试。';
    case 'network':
      return '';
    case 'aborted':
      return '';
    default:
      return '语音输入失败，请重试。';
  }
}

function localVoiceWaveformBridge(): VoiceWaveformBridge | undefined {
  if (typeof window === 'undefined' || window.location.pathname !== '/assistant') return undefined;
  return (window as SpeechRecognitionWindow).morde;
}

function localSpeechRecognitionBridge(bridge = localVoiceWaveformBridge()): VoiceWaveformBridge | undefined {
  if (!bridge || !bridge.voiceRecognitionAvailable || !bridge.startVoiceRecognition || !bridge.stopVoiceRecognition ||
    !bridge.cancelVoiceRecognition || !bridge.onVoiceRecognitionEvent) return undefined;
  return bridge;
}

function releaseVoiceRecordingLease(capture: WaveformCapture): void {
  if (!capture.token || capture.tokenReleased || !capture.bridge.endVoiceRecording) return;
  capture.tokenReleased = true;
  void capture.bridge.endVoiceRecording(capture.token).catch(() => undefined);
}

function disposeWaveformCapture(capture: WaveformCapture | null): void {
  if (!capture || capture.disposed) return;
  capture.disposed = true;
  if (capture.frame !== null) cancelAnimationFrame(capture.frame);
  try { capture.source?.disconnect(); } catch { /* The source may already have been disconnected. */ }
  try { capture.analyser?.disconnect(); } catch { /* The analyser may already have been disconnected. */ }
  capture.stream?.getTracks().forEach((track) => track.stop());
  if (capture.context && capture.context.state !== 'closed') void capture.context.close().catch(() => undefined);
  releaseVoiceRecordingLease(capture);
}

/**
 * Morde PC uses the macOS Speech framework's local transcriber; other browser
 * builds keep the existing Web Speech API path and its online-service disclosure.
 */
export function AssistantVoiceInput({ onTranscript, disabled = false, language = 'zh-CN', compact = false }: AssistantVoiceInputProps) {
  const disclosureID = useId();
  const desktopBridge = localVoiceWaveformBridge();
  const speechBridge = localSpeechRecognitionBridge(desktopBridge);
  const desktopVoice = Boolean(desktopBridge);
  const desktopWaveformEnabled = desktopBridge?.voiceWaveformEnabled === true;
  const recognitionRef = useRef<SpeechRecognitionLike | null>(null);
  const nativeAttemptRef = useRef<NativeSpeechAttempt | null>(null);
  const browserFinalSegments = useRef(new Map<number, string>());
  const browserStopping = useRef(false);
  const recordingStartedAt = useRef<number | null>(null);
  const finalizeTimer = useRef<number | null>(null);
  const onTranscriptRef = useRef(onTranscript);
  const waveformCaptureRef = useRef<WaveformCapture | null>(null);
  const waveformGenerationRef = useRef(0);
  const recognitionStartedRef = useRef(false);
  const [phase, setPhase] = useState<VoicePhase>('idle');
  const [elapsed, setElapsed] = useState(0);
  const [unavailable, setUnavailable] = useState(false);
  const [waveformLevel, setWaveformLevel] = useState(0);
  const [waveformVisible, setWaveformVisible] = useState(false);
  const [status, setStatus] = useState('');

  useEffect(() => { onTranscriptRef.current = onTranscript; }, [onTranscript]);

  const clearFinalizeTimer = useCallback(() => {
    if (finalizeTimer.current !== null) window.clearTimeout(finalizeTimer.current);
    finalizeTimer.current = null;
  }, []);

  const startClock = useCallback((startedAt = performance.now()) => {
    if (recordingStartedAt.current !== null) return;
    recordingStartedAt.current = startedAt;
    setElapsed(Math.floor((performance.now() - startedAt) / 1000));
    setPhase('recording');
    setStatus('正在聆听…');
  }, []);

  useEffect(() => {
    if (phase !== 'recording') return;
    const timer = window.setInterval(() => {
      if (recordingStartedAt.current !== null) {
        setElapsed(Math.floor((performance.now() - recordingStartedAt.current) / 1000));
      }
    }, 250);
    return () => window.clearInterval(timer);
  }, [phase]);

  const dismissNativeAttempt = useCallback((attempt: NativeSpeechAttempt) => {
    if (nativeAttemptRef.current !== attempt) return false;
    nativeAttemptRef.current = null;
    clearFinalizeTimer();
    recordingStartedAt.current = null;
    setPhase('idle');
    setWaveformVisible(false);
    setWaveformLevel(0);
    return true;
  }, [clearFinalizeTimer]);

  const commitNativeTranscript = useCallback((attempt: NativeSpeechAttempt) => {
    if (!attempt.stopAccepted || !attempt.terminalSeen || !dismissNativeAttempt(attempt)) return;
    const transcript = attempt.finalSegments.join(' ');
    setStatus(transcript ? '' : '没有可写入的语音。');
    if (transcript) onTranscriptRef.current(transcript);
  }, [dismissNativeAttempt]);

  const receiveNativeEvent = useCallback((attempt: NativeSpeechAttempt, event: LocalSpeechEvent, arrivedAt = performance.now()) => {
    if (nativeAttemptRef.current !== attempt || attempt.sessionID !== event.sessionID) return;
    switch (event.event) {
      case 'ready':
        setUnavailable(false);
        if (!attempt.stopRequested) setStatus('正在准备语音识别…');
        break;
      case 'listening':
        setUnavailable(false);
        if (!attempt.stopRequested) startClock(arrivedAt);
        break;
      case 'transcript': {
        const transcript = typeof event.text === 'string' ? event.text.trim() : '';
        if (event.final && transcript && !attempt.terminalSeen) attempt.finalSegments.push(transcript);
        break;
      }
      case 'waveform':
        if (!attempt.stopRequested && desktopWaveformEnabled &&
            typeof event.level === 'number' && Number.isFinite(event.level)) {
          setWaveformVisible(true);
          setWaveformLevel(Math.max(0, Math.min(1, event.level)));
        }
        break;
      case 'stopped':
        if (attempt.stopSent) {
          attempt.terminalSeen = true;
          commitNativeTranscript(attempt);
        } else if (dismissNativeAttempt(attempt)) {
          setStatus('没有可写入的语音。');
        }
        break;
      case 'error':
        if (!dismissNativeAttempt(attempt)) return;
        setUnavailable(true);
        setStatus('');
        break;
    }
  }, [commitNativeTranscript, desktopWaveformEnabled, dismissNativeAttempt, startClock]);

  useEffect(() => {
    if (!speechBridge) return;
    let mounted = true;
    const unsubscribe = speechBridge.onVoiceRecognitionEvent?.((input) => {
      if (!mounted || !input || typeof input !== 'object') return;
      const event = input as LocalSpeechEvent;
      if (typeof event.sessionID !== 'string' || !event.sessionID) return;
      const attempt = nativeAttemptRef.current;
      if (!attempt) return;
      if (attempt.sessionID === null) {
        // Some native events precede the start response. Never let an old
        // event claim this attempt; buffer and match only the returned id.
        if (attempt.early.length < maxPendingNativeEvents) attempt.early.push({ event, arrivedAt: performance.now() });
        return;
      }
      receiveNativeEvent(attempt, event);
    });
    void speechBridge.voiceRecognitionAvailable?.().then((available) => {
      if (!mounted || nativeAttemptRef.current) return;
      setUnavailable(!available);
    }).catch(() => {
      if (mounted && !nativeAttemptRef.current) setUnavailable(true);
    });
    return () => { mounted = false; unsubscribe?.(); };
  }, [receiveNativeEvent, speechBridge]);

  const disposeActiveRecording = useCallback(() => {
    const recognition = recognitionRef.current;
    recognitionRef.current = null;
    browserFinalSegments.current.clear();
    browserStopping.current = false;
    try { recognition?.abort(); } catch { /* The recognizer may still be preparing to start. */ }
    recognitionStartedRef.current = false;
    const attempt = nativeAttemptRef.current;
    nativeAttemptRef.current = null;
    if (attempt?.sessionID) void speechBridge?.cancelVoiceRecognition?.(attempt.sessionID).catch(() => undefined);
    recordingStartedAt.current = null;
    clearFinalizeTimer();
    waveformGenerationRef.current += 1;
    const capture = waveformCaptureRef.current;
    waveformCaptureRef.current = null;
    disposeWaveformCapture(capture);
  }, [clearFinalizeTimer, speechBridge]);

  useEffect(() => disposeActiveRecording, [disposeActiveRecording]);

  useEffect(() => {
    if (!disabled) return;
    disposeActiveRecording();
    // Reset the UI together with closing the external microphone session.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setPhase('idle');
    setStatus('');
    setWaveformVisible(false);
    setWaveformLevel(0);
  }, [disabled, disposeActiveRecording]);

  const stopWaveform = (expected?: WaveformCapture) => {
    if (expected && waveformCaptureRef.current !== expected) {
      disposeWaveformCapture(expected);
      return;
    }
    waveformGenerationRef.current += 1;
    const capture = waveformCaptureRef.current;
    waveformCaptureRef.current = null;
    disposeWaveformCapture(capture);
    setWaveformVisible(false);
    setWaveformLevel(0);
  };

  const startWaveform = (recognition: SpeechRecognitionLike, capture: WaveformCapture) => {
    const bridge = capture.bridge;
    if (!bridge.voiceWaveformEnabled || !capture.token) return;
    if (!capture.context || !navigator.mediaDevices?.getUserMedia) {
      stopWaveform(capture);
      return;
    }
    const isCurrent = () => waveformCaptureRef.current === capture &&
      waveformGenerationRef.current === capture.generation && recognitionRef.current === recognition && !capture.disposed;

    void (async () => {
      try {
        const stream = await navigator.mediaDevices.getUserMedia({ audio: true, video: false });
        if (!isCurrent()) {
          stream.getTracks().forEach((track) => track.stop());
          return;
        }
        capture.stream = stream;
        const context = capture.context;
        if (!context) throw new Error('Audio context is unavailable');
        const source = context.createMediaStreamSource(stream);
        const analyser = context.createAnalyser();
        analyser.fftSize = 256;
        source.connect(analyser);
        capture.source = source;
        capture.analyser = analyser;
        capture.data = new Uint8Array(new ArrayBuffer(analyser.fftSize));
        await capture.contextResume;
        if (context.state === 'suspended') await context.resume();
        if (!isCurrent() || context.state !== 'running') throw new Error('Audio level meter is unavailable');

        setWaveformVisible(true);
        const updateLevel = () => {
          if (!isCurrent() || !capture.analyser || !capture.data) return;
          capture.analyser.getByteTimeDomainData(capture.data);
          let sumSquares = 0;
          for (const sample of capture.data) {
            const amplitude = (sample - 128) / 128;
            sumSquares += amplitude * amplitude;
          }
          setWaveformLevel(Math.min(1, Math.sqrt(sumSquares / capture.data.length) * 2.5));
          capture.frame = requestAnimationFrame(updateLevel);
        };
        updateLevel();
      } catch {
        if (!isCurrent()) {
          disposeWaveformCapture(capture);
          return;
        }
        stopWaveform(capture);
      }
    })();
  };

  const prepareVoiceRecording = (recognition: SpeechRecognitionLike, bridge: VoiceWaveformBridge, localSpeechInstallation: Promise<boolean> | null) => {
    if (!bridge.beginVoiceRecording || !bridge.endVoiceRecording) return false;
    waveformGenerationRef.current += 1;
    const capture: WaveformCapture = {
      generation: waveformGenerationRef.current, bridge, token: null, tokenReleased: false,
      stream: null, context: null, source: null, analyser: null, data: null, frame: null,
      contextResume: null, disposed: false,
    };
    waveformCaptureRef.current = capture;
    const isCurrent = () => waveformCaptureRef.current === capture &&
      waveformGenerationRef.current === capture.generation && recognitionRef.current === recognition && !capture.disposed;
    const supportedWindow = typeof window === 'undefined' ? undefined : window as SpeechRecognitionWindow;
    const AudioContextConstructor = supportedWindow?.AudioContext ?? supportedWindow?.webkitAudioContext;
    if (bridge.voiceWaveformEnabled && AudioContextConstructor) {
      try {
        capture.context = new AudioContextConstructor();
        // Start the audio context in the click call stack to satisfy autoplay rules.
        capture.contextResume = capture.context.resume().catch(() => undefined);
      } catch { /* Speech recognition can still run without a visual meter. */ }
    }

    setPhase('preparing');
    setStatus('正在准备麦克风…');
    void (async () => {
      try {
        const localRecognitionAvailable = await configureLocalSpeechRecognition(recognition, localSpeechInstallation);
        if (!localRecognitionAvailable) throw new Error('On-device dictation is unavailable');
        // The user can stop while the local language pack is being prepared.
        // Check again before asking the desktop bridge to open the microphone.
        if (!isCurrent()) {
          disposeWaveformCapture(capture);
          return;
        }
        const token = await bridge.beginVoiceRecording!();
        if (typeof token !== 'string' || token.length < 1) throw new Error('Invalid voice recording lease');
        capture.token = token;
        if (!isCurrent()) {
          releaseVoiceRecordingLease(capture);
          disposeWaveformCapture(capture);
          return;
        }
        recognition.start();
        recognitionStartedRef.current = true;
        setUnavailable(false);
        // The browser may never emit SpeechRecognition's onstart event even
        // though start() returned. Start the opt-in local meter independently.
        if (bridge.voiceWaveformEnabled) startWaveform(recognition, capture);
      } catch {
        if (!isCurrent()) {
          releaseVoiceRecordingLease(capture);
          disposeWaveformCapture(capture);
          return;
        }
        recognitionRef.current = null;
        recognitionStartedRef.current = false;
        stopWaveform(capture);
        setPhase('idle');
        setUnavailable(true);
        setStatus('');
      }
    })();
    return true;
  };

  const requestNativeStop = (attempt: NativeSpeechAttempt) => {
    if (nativeAttemptRef.current !== attempt || attempt.stopSent || !attempt.sessionID) return;
    attempt.stopSent = true;
    const sessionID = attempt.sessionID;
    void speechBridge?.stopVoiceRecognition?.(sessionID).then((result) => {
      if (nativeAttemptRef.current !== attempt) return;
      if (result.stopped) {
        attempt.stopAccepted = true;
        commitNativeTranscript(attempt);
      } else if (dismissNativeAttempt(attempt)) {
        setUnavailable(true);
        setStatus('');
      }
    }).catch(() => {
      if (dismissNativeAttempt(attempt)) {
        setUnavailable(true);
        setStatus('');
      }
    });
  };

  const waitForFinalTranscript = () => {
    clearFinalizeTimer();
    setPhase('finalizing');
    setStatus('正在转写…');
    stopWaveform();
    finalizeTimer.current = window.setTimeout(() => {
      disposeActiveRecording();
      setPhase('idle');
      setStatus('转写未完成，请重试。');
    }, finalizeTimeoutMs);
  };

  const toggleRecognition = () => {
    if (phase === 'finalizing' || disabled) return;
    if (phase !== 'idle') {
      if (speechBridge) {
        const attempt = nativeAttemptRef.current;
        if (!attempt) return;
        attempt.stopRequested = true;
        waitForFinalTranscript();
        requestNativeStop(attempt);
        return;
      }
      const recognition = recognitionRef.current;
      if (!recognition) return;
      if (!recognitionStartedRef.current) {
        // No audio session was started while the language pack or microphone
        // lease was pending, so stopping here must not open the microphone.
        disposeActiveRecording();
        setPhase('idle');
        setStatus('');
        return;
      }
      browserStopping.current = true;
      waitForFinalTranscript();
      try { recognition.stop(); } catch {
        disposeActiveRecording();
        setPhase('idle');
        setStatus('转写未完成，请重试。');
      }
      return;
    }

    if (speechBridge) {
      const attempt: NativeSpeechAttempt = {
        sessionID: null, stopRequested: false, stopSent: false, stopAccepted: false, terminalSeen: false, early: [], finalSegments: [],
      };
      nativeAttemptRef.current = attempt;
      setUnavailable(false);
      setPhase('preparing');
      setWaveformVisible(false);
      setWaveformLevel(0);
      setStatus('正在准备语音识别…');
      void speechBridge.startVoiceRecognition?.(language).then(({ sessionID }) => {
        if (typeof sessionID !== 'string' || !sessionID) throw new Error('Invalid local speech session');
        if (nativeAttemptRef.current !== attempt) {
          void speechBridge.cancelVoiceRecognition?.(sessionID).catch(() => undefined);
          return;
        }
        attempt.sessionID = sessionID;
        for (const { event, arrivedAt } of attempt.early) receiveNativeEvent(attempt, event, arrivedAt);
        attempt.early = [];
        if (attempt.stopRequested) requestNativeStop(attempt);
      }).catch(() => {
        if (!dismissNativeAttempt(attempt)) return;
        setUnavailable(true);
        setStatus('');
      });
      return;
    }

    const Constructor = speechRecognitionConstructor();
    if (!Constructor) {
      setUnavailable(true);
      setStatus('');
      return;
    }

    setUnavailable(false);
    setStatus('');
    let activeRecognition: SpeechRecognitionLike | null = null;
    try {
      const localSpeechInstallation = installLocalSpeechLanguagePack(Constructor, language);
      const recognition = new Constructor();
      activeRecognition = recognition;
      recognition.lang = language;
      recognition.continuous = true;
      recognition.interimResults = false;
      browserFinalSegments.current.clear();
      browserStopping.current = false;
      recognition.onstart = () => {
        if (recognitionRef.current === recognition && !browserStopping.current) startClock();
      };
      recognition.onresult = (event) => {
        if (recognitionRef.current !== recognition) return;
        const firstResult = Math.max(0, event.resultIndex ?? 0);
        for (let index = firstResult; index < event.results.length; index += 1) {
          const result = event.results[index];
          const transcript = result?.[0]?.transcript?.trim();
          if (result?.isFinal && transcript) browserFinalSegments.current.set(index, transcript);
        }
      };
      recognition.onerror = (event) => {
        if (recognitionRef.current !== recognition) return;
        disposeActiveRecording();
        setPhase('idle');
        const message = speechErrorMessage(event.error);
        if (isSpeechRecognitionUnavailable(event.error)) {
          setUnavailable(true);
          setStatus('');
        } else setStatus(message);
      };
      recognition.onend = () => {
        if (recognitionRef.current !== recognition) return;
        const transcript = browserStopping.current
          ? [...browserFinalSegments.current].sort(([left], [right]) => left - right).map(([, text]) => text).join(' ')
          : '';
        recognitionRef.current = null;
        browserFinalSegments.current.clear();
        browserStopping.current = false;
        recognitionStartedRef.current = false;
        recordingStartedAt.current = null;
        clearFinalizeTimer();
        stopWaveform();
        setPhase('idle');
        setStatus(transcript ? '' : '没有可写入的语音。');
        if (transcript) onTranscriptRef.current(transcript);
      };
      recognitionRef.current = recognition;
      const bridge = localVoiceWaveformBridge();
      if (bridge) {
        if (prepareVoiceRecording(recognition, bridge, localSpeechInstallation)) return;
        recognitionRef.current = null;
        setPhase('idle');
        setUnavailable(true);
        setStatus('');
        return;
      }
      const startBrowserRecognition = () => {
        if (recognitionRef.current !== recognition) return;
        try {
          setPhase('preparing');
          setStatus('正在准备语音识别…');
          recognition.start();
          recognitionStartedRef.current = true;
          setUnavailable(false);
        } catch {
          recognitionRef.current = null;
          recognitionStartedRef.current = false;
          setPhase('idle');
          setUnavailable(true);
          setStatus('');
        }
      };
      if (localSpeechInstallation) {
        setPhase('preparing');
        setStatus('正在准备语音识别…');
        void configureLocalSpeechRecognition(recognition, localSpeechInstallation).then(startBrowserRecognition);
      } else {
        recognition.processLocally = false;
        startBrowserRecognition();
      }
    } catch {
      if (activeRecognition && recognitionRef.current === activeRecognition) recognitionRef.current = null;
      recognitionStartedRef.current = false;
      stopWaveform();
      setPhase('idle');
      setUnavailable(true);
      setStatus('');
    }
  };

  return (
    <div className="assistant-voice-control" style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0 }}>
      <button
        type="button"
        className={`button button-secondary button-small${compact ? ' assistant-voice-button-compact' : ''}${unavailable ? ' is-unavailable' : ''}`}
        aria-label={phase === 'finalizing' ? '正在转写语音' : phase !== 'idle' ? '停止语音输入' : unavailable ? '语音输入不可用' : '开始语音输入'}
        aria-describedby={disclosureID}
        aria-pressed={phase === 'preparing' || phase === 'recording'}
        title={compact ? undefined : phase === 'preparing' || phase === 'recording' ? '停止录音并转写。' : unavailable ? undefined : desktopVoice ? 'Morde PC 语音只在本机处理。' : '语音识别优先使用本机处理，可能回退到浏览器在线服务。'}
        disabled={disabled || phase === 'finalizing'}
        onClick={toggleRecognition}
        style={compact ? undefined : { minWidth: 76, justifyContent: 'center' }}
      >
        {compact ? <MordeIcon name={phase === 'idle' ? 'microphone' : 'stop'} /> : phase === 'finalizing' ? '正在转写' : phase !== 'idle' ? '停止语音' : '语音输入'}
      </button>
      {phase === 'recording' && !compact && <span className="assistant-voice-elapsed" role="timer" aria-label="录音时长">{elapsedLabel(elapsed)}</span>}
      {waveformVisible && <span className="assistant-voice-waveform" aria-hidden="true" style={{ display: 'inline-flex', alignItems: 'center', gap: 2, height: 18 }}>
        {[0.38, 0.64, 0.9, 0.64, 0.38].map((weight, index) => <span key={index} style={{ display: 'block', width: 2, height: `${Math.max(2, waveformLevel * 16 * weight)}px`, borderRadius: 2, background: 'currentColor' }} />)}
      </span>}
      <span
        className={`assistant-voice-status${(compact || unavailable) ? ' assistant-voice-status-idle' : ''}`}
        aria-label="语音输入状态"
        aria-live="polite"
        aria-atomic="true"
        title={compact ? undefined : status || undefined}
        style={{ display: 'inline-block', flex: '0 1 172px', width: 172, height: '1.2em', minWidth: 0, maxWidth: 172, overflow: 'hidden',
          lineHeight: 1.2, whiteSpace: 'nowrap', textOverflow: 'ellipsis' }}
      >
        {compact ? '\u00a0' : status || '\u00a0'}
      </span>
      <span id={disclosureID} className="sr-only">{desktopVoice
        ? 'Morde PC 在受支持的 macOS 上使用本机语音模型识别；音频不会上传。首次可能从 Apple 下载系统语音模型。仅在点击按钮后开始。'
        : '语音识别优先使用浏览器本机处理；本机语言包不可用时可能回退到在线服务。仅在点击按钮后开始。波形功能仅在本机启用时读取实时音量，不保存或上传麦克风采样。'}</span>
    </div>
  );
}
