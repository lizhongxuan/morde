import { useEffect, useId, useRef, useState } from 'react';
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
  const recognitionRef = useRef<SpeechRecognitionLike | null>(null);
  const nativeSessionRef = useRef<string | 'pending' | null>(null);
  const nativeStopPendingRef = useRef<'stop' | 'cancel' | null>(null);
  const onTranscriptRef = useRef(onTranscript);
  const waveformCaptureRef = useRef<WaveformCapture | null>(null);
  const waveformGenerationRef = useRef(0);
  const recognitionStartedRef = useRef(false);
  const [listening, setListening] = useState(false);
  const [unavailable, setUnavailable] = useState(false);
  const [waveformLevel, setWaveformLevel] = useState(0);
  const [waveformVisible, setWaveformVisible] = useState(false);
  const [status, setStatus] = useState('');

  useEffect(() => { onTranscriptRef.current = onTranscript; }, [onTranscript]);

  useEffect(() => {
    if (!speechBridge) return;
    let mounted = true;
    const unsubscribe = speechBridge.onVoiceRecognitionEvent?.((input) => {
      if (!mounted || !input || typeof input !== 'object') return;
      const event = input as LocalSpeechEvent;
      if (typeof event.sessionID !== 'string' || !event.sessionID) return;
      if (nativeSessionRef.current === 'pending') nativeSessionRef.current = event.sessionID;
      if (nativeSessionRef.current !== event.sessionID) return;
      switch (event.event) {
        case 'ready':
          setUnavailable(false);
          setStatus('正在准备语音识别…');
          break;
        case 'listening':
          setUnavailable(false);
          setListening(true);
          setStatus('正在聆听…');
          break;
        case 'transcript': {
          const transcript = event.text?.trim();
          if (event.final && transcript) onTranscriptRef.current(transcript);
          break;
        }
        case 'waveform':
          if (desktopBridge?.voiceWaveformEnabled && typeof event.level === 'number' && Number.isFinite(event.level)) {
            setWaveformVisible(true);
            setWaveformLevel(Math.max(0, Math.min(1, event.level)));
          }
          break;
        case 'stopped':
          nativeSessionRef.current = null;
          nativeStopPendingRef.current = null;
          setListening(false);
          setWaveformVisible(false);
          setWaveformLevel(0);
          setStatus('');
          break;
        case 'error':
          nativeSessionRef.current = null;
          nativeStopPendingRef.current = null;
          setListening(false);
          setWaveformVisible(false);
          setWaveformLevel(0);
          setUnavailable(true);
          setStatus('');
          break;
      }
    });
    void speechBridge.voiceRecognitionAvailable?.().then((available) => {
      if (!mounted) return;
      setUnavailable(!available);
      setStatus('');
    }).catch(() => {
      if (mounted) { setUnavailable(true); setStatus(''); }
    });
    return () => {
      mounted = false;
      unsubscribe?.();
      const sessionID = nativeSessionRef.current;
      nativeSessionRef.current = null;
      nativeStopPendingRef.current = 'cancel';
      if (sessionID && sessionID !== 'pending') void speechBridge.cancelVoiceRecognition?.(sessionID).catch(() => undefined);
    };
  }, []);

  useEffect(() => () => {
    const recognition = recognitionRef.current;
    recognitionRef.current = null;
    try { recognition?.abort(); } catch { /* The recognizer may still be preparing to start. */ }
    recognitionStartedRef.current = false;
    const nativeSessionID = nativeSessionRef.current;
    nativeSessionRef.current = null;
    nativeStopPendingRef.current = 'cancel';
    if (nativeSessionID && nativeSessionID !== 'pending') void speechBridge?.cancelVoiceRecognition?.(nativeSessionID).catch(() => undefined);
    waveformGenerationRef.current += 1;
    const capture = waveformCaptureRef.current;
    waveformCaptureRef.current = null;
    disposeWaveformCapture(capture);
  }, []);

  useEffect(() => {
    if (!disabled) return;
    const recognition = recognitionRef.current;
    recognitionRef.current = null;
    try { recognition?.abort(); } catch { /* The recognizer may still be preparing to start. */ }
    recognitionStartedRef.current = false;
    const nativeSessionID = nativeSessionRef.current;
    nativeSessionRef.current = null;
    nativeStopPendingRef.current = 'cancel';
    if (nativeSessionID && nativeSessionID !== 'pending') void speechBridge?.cancelVoiceRecognition?.(nativeSessionID).catch(() => undefined);
    waveformGenerationRef.current += 1;
    const capture = waveformCaptureRef.current;
    waveformCaptureRef.current = null;
    disposeWaveformCapture(capture);
    setListening(false);
    setWaveformVisible(false);
    setWaveformLevel(0);
  }, [disabled]);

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

    setListening(true);
    setStatus('正在准备麦克风…');
    void (async () => {
      try {
        const localRecognitionAvailable = await configureLocalSpeechRecognition(recognition, localSpeechInstallation);
        if (!localRecognitionAvailable) throw new Error('On-device dictation is unavailable');
        // The user can cancel while the local language pack is being prepared.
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
        setStatus('正在聆听…');
      } catch {
        if (!isCurrent()) {
          releaseVoiceRecordingLease(capture);
          disposeWaveformCapture(capture);
          return;
        }
        recognitionRef.current = null;
        recognitionStartedRef.current = false;
        stopWaveform(capture);
        setListening(false);
        setUnavailable(true);
        setStatus('');
      }
    })();
    return true;
  };

  const toggleRecognition = () => {
    if (listening) {
      if (speechBridge) {
        const nativeSessionID = nativeSessionRef.current;
        if (nativeSessionID === 'pending') {
          nativeStopPendingRef.current = 'stop';
          setStatus('正在完成语音识别…');
        } else if (nativeSessionID) {
          setStatus('正在完成语音识别…');
          void speechBridge.stopVoiceRecognition?.(nativeSessionID).then((result) => {
            if (!result.stopped && nativeSessionRef.current === nativeSessionID) {
              nativeSessionRef.current = null;
              setListening(false);
              setUnavailable(true);
              setStatus('');
            }
          }).catch(() => {
            if (nativeSessionRef.current !== nativeSessionID) return;
            nativeSessionRef.current = null;
            setListening(false);
            setUnavailable(true);
            setStatus('');
          });
        }
        return;
      }
      const recognition = recognitionRef.current;
      const recognitionStarted = recognitionStartedRef.current;
      stopWaveform();
      if (recognitionStarted) recognition?.stop();
      else {
        recognitionRef.current = null;
        try { recognition?.abort(); } catch { /* The recognizer may still be preparing to start. */ }
      }
      recognitionStartedRef.current = false;
      setListening(false);
      setStatus('');
      return;
    }

    if (speechBridge) {
      setUnavailable(false);
      setListening(true);
      setWaveformVisible(false);
      setWaveformLevel(0);
      setStatus('正在准备语音识别…');
      nativeSessionRef.current = 'pending';
      nativeStopPendingRef.current = null;
      void speechBridge.startVoiceRecognition?.(language).then(({ sessionID }) => {
        if (typeof sessionID !== 'string' || !sessionID) throw new Error('Invalid local speech session');
        const current = nativeSessionRef.current;
        if (current !== 'pending' && current !== sessionID) {
          void speechBridge.cancelVoiceRecognition?.(sessionID).catch(() => undefined);
          return;
        }
        nativeSessionRef.current = sessionID;
        const pendingCommand = nativeStopPendingRef.current;
        nativeStopPendingRef.current = null;
        if (pendingCommand === 'cancel') {
          nativeSessionRef.current = null;
          void speechBridge.cancelVoiceRecognition?.(sessionID).catch(() => undefined);
          setListening(false);
          setStatus('语音输入已取消。');
        } else if (pendingCommand === 'stop') {
          void speechBridge.stopVoiceRecognition?.(sessionID).catch(() => {
            if (nativeSessionRef.current === sessionID) {
              nativeSessionRef.current = null;
              setListening(false);
              setUnavailable(true);
              setStatus('');
            }
          });
        }
      }).catch(() => {
        if (nativeSessionRef.current !== 'pending') return;
        nativeSessionRef.current = null;
        nativeStopPendingRef.current = null;
        setListening(false);
        setUnavailable(true);
        setWaveformVisible(false);
        setWaveformLevel(0);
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
      recognition.onresult = (event) => {
        if (recognitionRef.current !== recognition) return;
        const firstResult = Math.max(0, event.resultIndex ?? 0);
        for (let index = firstResult; index < event.results.length; index += 1) {
          const result = event.results[index];
          const transcript = result?.[0]?.transcript?.trim();
          if (result?.isFinal && transcript) onTranscript(transcript);
        }
      };
      recognition.onerror = (event) => {
        if (recognitionRef.current !== recognition) return;
        const message = speechErrorMessage(event.error);
        if (isSpeechRecognitionUnavailable(event.error)) {
          setUnavailable(true);
          setStatus('');
        } else if (message) setStatus(message);
        stopWaveform();
        setListening(false);
        recognitionRef.current = null;
        recognitionStartedRef.current = false;
      };
      recognition.onend = () => {
        if (recognitionRef.current !== recognition) return;
        stopWaveform();
        setListening(false);
        recognitionRef.current = null;
        recognitionStartedRef.current = false;
      };
      recognitionRef.current = recognition;
      const bridge = localVoiceWaveformBridge();
      if (bridge) {
        if (prepareVoiceRecording(recognition, bridge, localSpeechInstallation)) return;
        recognitionRef.current = null;
        setListening(false);
        setUnavailable(true);
        setStatus('');
        return;
      }
      const startBrowserRecognition = () => {
        if (recognitionRef.current !== recognition) return;
        try {
          recognition.start();
          recognitionStartedRef.current = true;
          setUnavailable(false);
          setListening(true);
          setStatus('正在聆听…');
        } catch {
          recognitionRef.current = null;
          recognitionStartedRef.current = false;
          setListening(false);
          setUnavailable(true);
          setStatus('');
        }
      };
      if (localSpeechInstallation) {
        setListening(true);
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
      setListening(false);
      setUnavailable(true);
      setStatus('');
    }
  };

  const cancelRecognition = () => {
    if (speechBridge) {
      const nativeSessionID = nativeSessionRef.current;
      nativeSessionRef.current = null;
      nativeStopPendingRef.current = 'cancel';
      if (nativeSessionID && nativeSessionID !== 'pending') void speechBridge.cancelVoiceRecognition?.(nativeSessionID).catch(() => undefined);
      stopWaveform();
      setListening(false);
      setStatus('语音输入已取消。');
      return;
    }
    const recognition = recognitionRef.current;
    // Invalidate the active generation before abort can synchronously emit
    // result/error/end callbacks. Results already delivered stay in the draft.
    recognitionRef.current = null;
    try { recognition?.abort(); } catch { /* The recognizer may still be preparing to start. */ }
    recognitionStartedRef.current = false;
    stopWaveform();
    setListening(false);
    setStatus('语音输入已取消。');
  };

  return (
    <div className="assistant-voice-control" style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0 }}>
      <button
        type="button"
        className={`button button-secondary button-small${compact ? ' assistant-voice-button-compact' : ''}${unavailable ? ' is-unavailable' : ''}`}
        aria-label={unavailable ? '语音输入不可用' : listening ? '停止语音输入' : '开始语音输入'}
        aria-describedby={disclosureID}
        aria-pressed={listening}
        title={unavailable ? undefined : desktopVoice ? 'Morde PC 语音只在本机处理。' : '语音识别优先使用本机处理，可能回退到浏览器在线服务。'}
        disabled={disabled && !listening}
        onClick={toggleRecognition}
        style={compact ? undefined : { minWidth: 76, justifyContent: 'center' }}
      >
        {compact ? <MordeIcon name="microphone" /> : listening ? '停止语音' : '语音输入'}
      </button>
      {listening && <button
        type="button"
        className="button button-secondary button-small assistant-voice-cancel"
        aria-label="取消语音输入"
        onClick={cancelRecognition}
      >取消</button>}
      {waveformVisible && <span className="assistant-voice-waveform" aria-hidden="true" style={{ display: 'inline-flex', alignItems: 'center', gap: 2, height: 18 }}>
        {[0.38, 0.64, 0.9, 0.64, 0.38].map((weight, index) => <span key={index} style={{ display: 'block', width: 2, height: `${Math.max(2, waveformLevel * 16 * weight)}px`, borderRadius: 2, background: 'currentColor' }} />)}
      </span>}
      <span
        className={`assistant-voice-status${(unavailable || (compact && !status)) ? ' assistant-voice-status-idle' : ''}`}
        aria-label="语音输入状态"
        aria-live="polite"
        aria-atomic="true"
        title={status || undefined}
        style={{ display: 'inline-block', flex: '0 1 172px', width: 172, height: '1.2em', minWidth: 0, maxWidth: 172, overflow: 'hidden',
          lineHeight: 1.2, whiteSpace: 'nowrap', textOverflow: 'ellipsis' }}
      >
        {status || '\u00a0'}
      </span>
      <span id={disclosureID} className="sr-only">{desktopVoice
        ? 'Morde PC 在受支持的 macOS 上使用本机语音模型识别；音频不会上传。首次可能从 Apple 下载系统语音模型。仅在点击按钮后开始。'
        : '语音识别优先使用浏览器本机处理；本机语言包不可用时可能回退到在线服务。仅在点击按钮后开始。波形功能仅在本机启用时读取实时音量，不保存或上传麦克风采样。'}</span>
    </div>
  );
}
