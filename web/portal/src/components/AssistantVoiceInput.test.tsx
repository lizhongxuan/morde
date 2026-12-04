import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AssistantVoiceInput } from './AssistantVoiceInput';

class FakeRecognition {
  static latest: FakeRecognition | null = null;
  static startThrows = false;
  static omitStartEvent = false;
  static install: ((options: { langs: string[]; processLocally: true; quality: 'dictation' }) => Promise<boolean>) | undefined;

  lang = '';
  continuous = false;
  interimResults = true;
  processLocally: boolean | undefined;
  onresult: ((event: { resultIndex?: number; results: ArrayLike<{ isFinal?: boolean; 0?: { transcript?: string } }> }) => void) | null = null;
  onerror: ((event: { error?: string }) => void) | null = null;
  onstart: (() => void) | null = null;
  onend: (() => void) | null = null;
  start = vi.fn(() => {
    if (FakeRecognition.startThrows) throw new Error('start failed');
    if (!FakeRecognition.omitStartEvent) this.onstart?.();
  });
  stop = vi.fn();
  abort = vi.fn();

  constructor() {
    FakeRecognition.latest = this;
  }

  emitFinal(transcript: string) {
    this.onresult?.({ resultIndex: 0, results: [{ isFinal: true, 0: { transcript } }] });
  }

  emitResults(results: Array<{ isFinal: boolean; transcript: string }>, resultIndex = 0) {
    this.onresult?.({ resultIndex, results: results.map((result) => ({ isFinal: result.isFinal, 0: { transcript: result.transcript } })) });
  }
}

class FakeAudioContext {
  static latest: FakeAudioContext | null = null;
  state: 'running' | 'closed' = 'running';
  analyser = {
    fftSize: 256,
    getByteTimeDomainData: vi.fn((data: Uint8Array) => data.fill(160)),
    disconnect: vi.fn(),
  };
  source = { connect: vi.fn(), disconnect: vi.fn() };
  resume = vi.fn(async () => undefined);
  close = vi.fn(async () => { this.state = 'closed'; });
  createMediaStreamSource = vi.fn(() => this.source);
  createAnalyser = vi.fn(() => this.analyser);

  constructor() {
    FakeAudioContext.latest = this;
  }
}

type SpeechRecognitionWindow = Window & {
  SpeechRecognition?: typeof FakeRecognition;
  webkitSpeechRecognition?: typeof FakeRecognition;
  morde?: {
    voiceWaveformEnabled?: boolean;
    beginVoiceRecording?: () => Promise<unknown>;
    endVoiceRecording?: (token: string) => Promise<unknown>;
    voiceRecognitionAvailable?: () => Promise<boolean>;
    startVoiceRecognition?: (locale: string) => Promise<{ sessionID?: string }>;
    stopVoiceRecognition?: (sessionID: string) => Promise<{ stopped: boolean }>;
    cancelVoiceRecognition?: (sessionID: string) => Promise<{ stopped: boolean }>;
    onVoiceRecognitionEvent?: (listener: (event: unknown) => void) => () => void;
  };
};

const supportedWindow = window as unknown as SpeechRecognitionWindow;
const audioContextWindow = window as unknown as { AudioContext?: typeof AudioContext };
const navigatorWithOptionalMediaDevices = navigator as unknown as { mediaDevices?: MediaDevices };
let previousMediaDevices: PropertyDescriptor | undefined;

function fakeStream() {
  const track = { stop: vi.fn() };
  const stream = { getTracks: () => [track] } as unknown as MediaStream;
  return { stream, track };
}

function setMediaDevices(getUserMedia: (constraints: MediaStreamConstraints) => Promise<MediaStream>) {
  Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: { getUserMedia } });
}

function enableLocalSpeechPack() {
  FakeRecognition.install = vi.fn(async () => true);
}

describe('AssistantVoiceInput', () => {
  beforeEach(() => {
    FakeRecognition.latest = null;
    FakeRecognition.startThrows = false;
    FakeRecognition.omitStartEvent = false;
    FakeRecognition.install = undefined;
    FakeAudioContext.latest = null;
    previousMediaDevices = Object.getOwnPropertyDescriptor(navigator, 'mediaDevices');
    window.history.replaceState({}, '', '/assistant');
    supportedWindow.SpeechRecognition = FakeRecognition;
  });

  afterEach(() => {
    cleanup();
    delete supportedWindow.SpeechRecognition;
    delete supportedWindow.webkitSpeechRecognition;
    delete audioContextWindow.AudioContext;
    delete supportedWindow.morde;
    window.history.replaceState({}, '', '/');
    if (previousMediaDevices) Object.defineProperty(navigator, 'mediaDevices', previousMediaDevices);
    else delete navigatorWithOptionalMediaDevices.mediaDevices;
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('starts only after an explicit click and writes once after stop completes', () => {
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} />);

    expect(FakeRecognition.latest).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    const recognition = FakeRecognition.latest;
    expect(recognition).not.toBeNull();
    expect(recognition?.start).toHaveBeenCalledOnce();
    expect(recognition?.lang).toBe('zh-CN');
    expect(recognition?.continuous).toBe(true);
    expect(recognition?.interimResults).toBe(false);
    expect(screen.getByLabelText('语音输入状态')).toHaveTextContent('正在聆听');

    act(() => recognition?.emitFinal('帮我总结这份文件'));
    expect(onTranscript).not.toHaveBeenCalled();
    expect(screen.getAllByRole('button')).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    expect(onTranscript).not.toHaveBeenCalled();
    act(() => recognition?.onend?.());
    expect(onTranscript).toHaveBeenCalledExactlyOnceWith('帮我总结这份文件');
  });

  it('installs the local language pack and uses on-device recognition when supported', async () => {
    const install = vi.fn(async () => true);
    FakeRecognition.install = install;
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    await waitFor(() => expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce());
    expect(install).toHaveBeenCalledWith({ langs: ['zh-CN'], processLocally: true, quality: 'dictation' });
    expect(FakeRecognition.latest?.processLocally).toBe(true);
  });

  it('falls back to browser recognition if the local dictation pack cannot be installed', async () => {
    FakeRecognition.install = vi.fn(async () => false);
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    await waitFor(() => expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce());
    expect(FakeRecognition.install).toHaveBeenCalledWith({ langs: ['zh-CN'], processLocally: true, quality: 'dictation' });
    expect(FakeRecognition.latest?.processLocally).toBe(false);
  });

  it('does not open the desktop microphone when local dictation is unavailable', async () => {
    FakeRecognition.install = vi.fn(async () => false);
    const beginVoiceRecording = vi.fn(async () => 'should-not-open-token');
    supportedWindow.morde = {
      voiceWaveformEnabled: false,
      beginVoiceRecording,
      endVoiceRecording: vi.fn(async () => ({ released: true })),
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    const button = await screen.findByRole('button', { name: '语音输入不可用' });
    expect(button).toHaveClass('is-unavailable');
    expect(beginVoiceRecording).not.toHaveBeenCalled();
    expect(FakeRecognition.latest?.start).not.toHaveBeenCalled();
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
  });

  it('shows the native voice control in red with no reminder text when local recognition is unavailable', async () => {
    const bridge = {
      voiceRecognitionAvailable: vi.fn(async () => false),
      startVoiceRecognition: vi.fn(async () => ({ sessionID: 'native-session' })),
      stopVoiceRecognition: vi.fn(async () => ({ stopped: true })),
      cancelVoiceRecognition: vi.fn(async () => ({ stopped: true })),
      onVoiceRecognitionEvent: vi.fn(() => () => undefined),
    };
    supportedWindow.morde = bridge;
    render(<AssistantVoiceInput onTranscript={vi.fn()} compact />);

    const button = await screen.findByRole('button', { name: '语音输入不可用' });
    expect(button).toHaveClass('is-unavailable');
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
    expect(FakeRecognition.latest).toBeNull();
    expect(bridge.startVoiceRecognition).not.toHaveBeenCalled();
  });

  function fakeNativeBridge() {
    let receive: ((event: unknown) => void) | undefined;
    const bridge = {
      voiceRecognitionAvailable: vi.fn(async () => true),
      startVoiceRecognition: vi.fn<(locale: string) => Promise<{ sessionID: string }>>(async () => ({ sessionID: 'native-session' })),
      stopVoiceRecognition: vi.fn<(sessionID: string) => Promise<{ stopped: boolean }>>(async () => ({ stopped: true })),
      cancelVoiceRecognition: vi.fn<(sessionID: string) => Promise<{ stopped: boolean }>>(async () => ({ stopped: true })),
      onVoiceRecognitionEvent: vi.fn((listener: (event: unknown) => void) => { receive = listener; return () => { receive = undefined; }; }),
    };
    supportedWindow.morde = bridge;
    return { bridge, emit: (event: unknown) => receive?.(event) };
  }

  it('native records on listening, waits for a confirmed stop, and delivers one combined transcript', async () => {
    const { bridge, emit } = fakeNativeBridge();
    let approveStop: ((value: { stopped: boolean }) => void) | undefined;
    bridge.stopVoiceRecognition.mockImplementation(() => new Promise((resolve) => { approveStop = resolve; }));
    const onTranscript = vi.fn();
    vi.useFakeTimers();
    render(<AssistantVoiceInput onTranscript={onTranscript} compact />);
    await act(async () => {});
    await act(async () => fireEvent.click(screen.getByRole('button', { name: '开始语音输入' })));
    expect(bridge.startVoiceRecognition).toHaveBeenCalledExactlyOnceWith('zh-CN');
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    expect(screen.getAllByRole('button')).toHaveLength(1);
    act(() => vi.advanceTimersByTime(5000));
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    act(() => emit({ sessionID: 'native-session', event: 'listening' }));
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
    act(() => vi.advanceTimersByTime(2300));
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    act(() => {
      emit({ sessionID: 'native-session', event: 'transcript', text: '临时片段', final: false });
      emit({ sessionID: 'native-session', event: 'transcript', text: '第一段', final: true });
      emit({ sessionID: 'native-session', event: 'transcript', text: '第二段', final: true });
    });
    expect(onTranscript).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    expect(bridge.stopVoiceRecognition).toHaveBeenCalledExactlyOnceWith('native-session');
    expect(bridge.cancelVoiceRecognition).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '正在转写语音' })).toBeDisabled();
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    act(() => {
      emit({ sessionID: 'native-session', event: 'transcript', text: '第三段', final: true });
      emit({ sessionID: 'native-session', event: 'stopped' });
    });
    expect(onTranscript).not.toHaveBeenCalled();
    await act(async () => approveStop?.({ stopped: true }));
    expect(onTranscript).toHaveBeenCalledExactlyOnceWith('第一段 第二段 第三段');
    act(() => emit({ sessionID: 'native-session', event: 'transcript', text: '迟到文本', final: true }));
    expect(onTranscript).toHaveBeenCalledOnce();
    expect(FakeRecognition.latest).toBeNull();
  });

  it('ignores stale native events while a new attempt is pending; stops the matching attempt only', async () => {
    const { bridge, emit } = fakeNativeBridge();
    let acknowledge: ((value: { sessionID: string }) => void) | undefined;
    bridge.startVoiceRecognition.mockImplementation(() => new Promise((resolve) => { acknowledge = resolve; }));
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} compact />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    act(() => {
      emit({ sessionID: 'old', event: 'transcript', text: '错误草稿', final: true });
      emit({ sessionID: 'old', event: 'stopped' });
      emit({ sessionID: 'new', event: 'listening' });
    });
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    expect(bridge.stopVoiceRecognition).not.toHaveBeenCalled();
    await act(async () => acknowledge?.({ sessionID: 'new' }));
    expect(bridge.stopVoiceRecognition).toHaveBeenCalledExactlyOnceWith('new');
    act(() => {
      emit({ sessionID: 'new', event: 'transcript', text: '新草稿', final: true });
      emit({ sessionID: 'new', event: 'stopped' });
    });
    expect(onTranscript).toHaveBeenCalledExactlyOnceWith('新草稿');
  });

  it('uses the receipt time of an early matching listening event', async () => {
    const { bridge, emit } = fakeNativeBridge();
    let acknowledge: ((value: { sessionID: string }) => void) | undefined;
    bridge.startVoiceRecognition.mockImplementation(() => new Promise((resolve) => { acknowledge = resolve; }));
    vi.useFakeTimers();
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);
    await act(async () => {});
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    act(() => vi.advanceTimersByTime(5000));
    act(() => emit({ sessionID: 'exact', event: 'listening' }));
    act(() => vi.advanceTimersByTime(2000));
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    await act(async () => acknowledge?.({ sessionID: 'exact' }));
    expect(screen.getByRole('timer')).toHaveTextContent('00:02');
  });

  it('cancels a native attempt that acknowledges after switching drafts', async () => {
    const { bridge, emit } = fakeNativeBridge();
    let acknowledge: ((value: { sessionID: string }) => void) | undefined;
    bridge.startVoiceRecognition.mockImplementationOnce(() => new Promise((resolve) => { acknowledge = resolve; }));
    const firstDraft = vi.fn();
    const secondDraft = vi.fn();
    const view = render(<AssistantVoiceInput key="first" onTranscript={firstDraft} compact />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    view.rerender(<AssistantVoiceInput key="second" onTranscript={secondDraft} compact />);
    await act(async () => acknowledge?.({ sessionID: 'old' }));
    expect(bridge.cancelVoiceRecognition).toHaveBeenCalledExactlyOnceWith('old');
    act(() => emit({ sessionID: 'old', event: 'transcript', text: '不能泄漏', final: true }));
    expect(firstDraft).not.toHaveBeenCalled();
    expect(secondDraft).not.toHaveBeenCalled();
  });

  it('does not commit buffered native speech if finalization fails', async () => {
    const { bridge, emit } = fakeNativeBridge();
    bridge.stopVoiceRecognition.mockResolvedValue({ stopped: false });
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} compact />);
    await act(async () => fireEvent.click(screen.getByRole('button', { name: '开始语音输入' })));
    act(() => emit({ sessionID: 'native-session', event: 'transcript', text: '未确认文字', final: true }));
    await act(async () => fireEvent.click(screen.getByRole('button', { name: '停止语音输入' })));
    act(() => emit({ sessionID: 'native-session', event: 'stopped' }));
    expect(onTranscript).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '语音输入不可用' })).toBeEnabled();
  });

  it('does not open the desktop microphone if stopped while the local pack is installing', async () => {
    let resolveInstall: ((available: boolean) => void) | undefined;
    FakeRecognition.install = vi.fn(() => new Promise<boolean>((resolve) => { resolveInstall = resolve; }));
    const beginVoiceRecording = vi.fn(async () => 'should-not-open-token');
    supportedWindow.morde = {
      voiceWaveformEnabled: false,
      beginVoiceRecording,
      endVoiceRecording: vi.fn(async () => ({ released: true })),
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    expect(screen.getAllByRole('button')).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));

    await act(async () => { resolveInstall?.(true); });

    expect(beginVoiceRecording).not.toHaveBeenCalled();
    expect(FakeRecognition.latest?.start).not.toHaveBeenCalled();
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
  });

  it('browser starts its timer on onstart, not while awaiting microphone permission', () => {
    FakeRecognition.omitStartEvent = true;
    vi.useFakeTimers();
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    act(() => vi.advanceTimersByTime(7000));
    expect(screen.queryByRole('timer')).not.toBeInTheDocument();
    act(() => FakeRecognition.latest?.onstart?.());
    expect(screen.getByRole('timer')).toHaveTextContent('00:00');
    act(() => vi.advanceTimersByTime(2000));
    expect(screen.getByRole('timer')).toHaveTextContent('00:02');
  });

  it('keeps the same browser microphone control through stop and finalization', () => {
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} />);
    const button = screen.getByRole('button', { name: '开始语音输入' });
    fireEvent.click(button);
    const recognition = FakeRecognition.latest;
    expect(screen.getByRole('button', { name: '停止语音输入' })).toBe(button);
    fireEvent.click(button);

    expect(recognition?.stop).toHaveBeenCalledOnce();
    expect(recognition?.abort).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '正在转写语音' })).toBeDisabled();
    expect(onTranscript).not.toHaveBeenCalled();
    act(() => {
      recognition?.emitFinal('停止前的收尾文字');
      recognition?.onend?.();
      recognition?.onend?.();
    });
    expect(onTranscript).toHaveBeenCalledExactlyOnceWith('停止前的收尾文字');
    expect(screen.getByRole('button', { name: '开始语音输入' })).toBe(button);
  });

  it('browser deduplicates indexed final segments and ignores interim text', () => {
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const recognition = FakeRecognition.latest;
    act(() => recognition?.emitResults([
      { isFinal: true, transcript: '第一段' }, { isFinal: false, transcript: '未定稿' },
    ]));
    act(() => recognition?.emitResults([
      { isFinal: true, transcript: '第一段' }, { isFinal: true, transcript: '第二段' },
    ]));
    expect(onTranscript).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    act(() => recognition?.onend?.());
    expect(onTranscript).toHaveBeenCalledExactlyOnceWith('第一段 第二段');
  });

  it('ignores old browser events after a new attempt and drops final text on error', () => {
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const first = FakeRecognition.latest;
    act(() => first?.onend?.());
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const second = FakeRecognition.latest;
    expect(second).not.toBe(first);

    act(() => {
      first?.emitFinal('旧录音文字');
      first?.onend?.();
      second?.emitFinal('新录音文字');
    });
    expect(screen.getByRole('button', { name: '停止语音输入' })).toHaveAttribute('aria-pressed', 'true');
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    act(() => {
      second?.onerror?.({ error: 'network' });
      second?.onend?.();
    });
    expect(onTranscript).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '语音输入不可用' })).toBeEnabled();
  });

  it('times out a browser stop that never finishes without writing buffered text', () => {
    vi.useFakeTimers();
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const recognition = FakeRecognition.latest;
    act(() => recognition?.emitFinal('不应写入'));
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    act(() => vi.advanceTimersByTime(8000));
    expect(recognition?.abort).toHaveBeenCalledOnce();
    act(() => recognition?.onend?.());
    expect(onTranscript).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '开始语音输入' })).toBeEnabled();
  });

  it('uses the WebKit-prefixed API and configured language', () => {
    delete supportedWindow.SpeechRecognition;
    supportedWindow.webkitSpeechRecognition = FakeRecognition;
    render(<AssistantVoiceInput onTranscript={vi.fn()} language="en-US" />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    expect(FakeRecognition.latest?.lang).toBe('en-US');
    expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce();
  });

  it('does not start recognition when the control is disabled', () => {
    render(<AssistantVoiceInput onTranscript={vi.fn()} disabled />);

    expect(screen.getByRole('button', { name: '开始语音输入' })).toBeDisabled();
    expect(FakeRecognition.latest).toBeNull();
  });

  it('keeps the real microphone meter off when the local setting is absent', async () => {
    const getUserMedia = vi.fn(async () => fakeStream().stream);
    const beginVoiceRecording = vi.fn(async () => 'recognition-token');
    enableLocalSpeechPack();
    setMediaDevices(getUserMedia);
    audioContextWindow.AudioContext = FakeAudioContext as unknown as typeof AudioContext;
    supportedWindow.morde = { voiceWaveformEnabled: false, beginVoiceRecording, endVoiceRecording: vi.fn(async () => ({})) };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    await waitFor(() => expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce());

    expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce();
    expect(beginVoiceRecording).toHaveBeenCalledOnce();
    expect(getUserMedia).not.toHaveBeenCalled();
    expect(document.querySelector('.assistant-voice-waveform')).toBeNull();
  });

  it('does not request the desktop microphone lease outside the Assistant route', () => {
    window.history.replaceState({}, '', '/projects');
    const beginVoiceRecording = vi.fn(async () => 'project-token');
    supportedWindow.morde = {
      voiceWaveformEnabled: true,
      beginVoiceRecording,
      endVoiceRecording: vi.fn(async () => ({ released: true })),
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    expect(beginVoiceRecording).not.toHaveBeenCalled();
    expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce();
    expect(document.querySelector('.assistant-voice-waveform')).toBeNull();
  });

  it('renders audio-derived levels and releases the microphone when stopped', async () => {
    const { stream, track } = fakeStream();
    const getUserMedia = vi.fn(async () => stream);
    const beginVoiceRecording = vi.fn(async () => 'audio-token');
    const endVoiceRecording = vi.fn(async () => ({ released: true }));
    enableLocalSpeechPack();
    setMediaDevices(getUserMedia);
    audioContextWindow.AudioContext = FakeAudioContext as unknown as typeof AudioContext;
    supportedWindow.morde = { voiceWaveformEnabled: true, beginVoiceRecording, endVoiceRecording };
    const callbacks: FrameRequestCallback[] = [];
    vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => { callbacks.push(callback); return callbacks.length; });
    vi.stubGlobal('cancelAnimationFrame', vi.fn());
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const waveform = await waitFor(() => {
      const element = document.querySelector('.assistant-voice-waveform');
      expect(element).not.toBeNull();
      return element as HTMLElement;
    });

    expect(getUserMedia).toHaveBeenCalledWith({ audio: true, video: false });
    expect(beginVoiceRecording).toHaveBeenCalledOnce();
    expect(FakeAudioContext.latest?.analyser.getByteTimeDomainData).toHaveBeenCalled();
    expect(waveform.firstElementChild).toHaveStyle({ height: '3.8px' });

    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));

    expect(track.stop).toHaveBeenCalledOnce();
    expect(FakeAudioContext.latest?.close).toHaveBeenCalledOnce();
    expect(endVoiceRecording).toHaveBeenCalledWith('audio-token');
    expect(document.querySelector('.assistant-voice-waveform')).toBeNull();
  });

  it('starts the local meter when the browser omits the recognition start event', async () => {
    FakeRecognition.omitStartEvent = true;
    const { stream, track } = fakeStream();
    const getUserMedia = vi.fn(async () => stream);
    const endVoiceRecording = vi.fn(async () => ({ released: true }));
    enableLocalSpeechPack();
    setMediaDevices(getUserMedia);
    audioContextWindow.AudioContext = FakeAudioContext as unknown as typeof AudioContext;
    supportedWindow.morde = {
      voiceWaveformEnabled: true,
      beginVoiceRecording: vi.fn(async () => 'no-start-event-token'),
      endVoiceRecording,
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const waveform = await waitFor(() => {
      const element = document.querySelector('.assistant-voice-waveform');
      expect(element).not.toBeNull();
      return element as HTMLElement;
    });

    expect(getUserMedia).toHaveBeenCalledWith({ audio: true, video: false });
    expect(waveform.firstElementChild).toHaveStyle({ height: '3.8px' });
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    expect(track.stop).toHaveBeenCalledOnce();
    expect(endVoiceRecording).toHaveBeenCalledWith('no-start-event-token');
  });

  it('keeps speech recognition running and hides the meter when microphone capture fails', async () => {
    const getUserMedia = vi.fn(async () => { throw new Error('microphone busy'); });
    const endVoiceRecording = vi.fn(async () => ({ released: true }));
    enableLocalSpeechPack();
    setMediaDevices(getUserMedia);
    audioContextWindow.AudioContext = FakeAudioContext as unknown as typeof AudioContext;
    supportedWindow.morde = {
      voiceWaveformEnabled: true,
      beginVoiceRecording: vi.fn(async () => 'busy-token'),
      endVoiceRecording,
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    await waitFor(() => expect(endVoiceRecording).toHaveBeenCalledWith('busy-token'));

    expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce();
    expect(screen.getByRole('button', { name: '停止语音输入' })).toHaveAttribute('aria-pressed', 'true');
    expect(document.querySelector('.assistant-voice-waveform')).toBeNull();
  });

  it('releases the waveform lease when local audio metering is unavailable', async () => {
    const endVoiceRecording = vi.fn(async () => ({ released: true }));
    const getUserMedia = vi.fn(async () => fakeStream().stream);
    enableLocalSpeechPack();
    setMediaDevices(getUserMedia);
    supportedWindow.morde = {
      voiceWaveformEnabled: true,
      beginVoiceRecording: vi.fn(async () => 'unavailable-token'),
      endVoiceRecording,
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    await waitFor(() => expect(endVoiceRecording).toHaveBeenCalledWith('unavailable-token'));

    expect(FakeRecognition.latest?.start).toHaveBeenCalledOnce();
    expect(screen.getByRole('button', { name: '停止语音输入' })).toHaveAttribute('aria-pressed', 'true');
    expect(getUserMedia).not.toHaveBeenCalled();
    expect(document.querySelector('.assistant-voice-waveform')).toBeNull();
  });

  it('stops a getUserMedia stream that resolves after voice input was stopped', async () => {
    const { stream, track } = fakeStream();
    let resolveMedia: ((value: MediaStream) => void) | undefined;
    const getUserMedia = vi.fn(() => new Promise<MediaStream>((resolve) => { resolveMedia = resolve; }));
    const endVoiceRecording = vi.fn(async () => ({ released: true }));
    setMediaDevices(getUserMedia);
    audioContextWindow.AudioContext = FakeAudioContext as unknown as typeof AudioContext;
    enableLocalSpeechPack();
    supportedWindow.morde = {
      voiceWaveformEnabled: true,
      beginVoiceRecording: vi.fn(async () => 'late-token'),
      endVoiceRecording,
    };
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    await waitFor(() => expect(getUserMedia).toHaveBeenCalledOnce());
    fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
    resolveMedia?.(stream);
    await waitFor(() => expect(track.stop).toHaveBeenCalledOnce());

    expect(endVoiceRecording).toHaveBeenCalledWith('late-token');
    expect(document.querySelector('.assistant-voice-waveform')).toBeNull();
  });

  it.each(['stop', 'unmount'] as const)(
    'does not start recognition and releases a pending voice recording lease after %s',
    async (interruption) => {
      let resolveLease: ((token: string) => void) | undefined;
      const beginVoiceRecording = vi.fn(() => new Promise<string>((resolve) => { resolveLease = resolve; }));
      const endVoiceRecording = vi.fn(async () => ({ released: true }));
      enableLocalSpeechPack();
      supportedWindow.morde = { voiceWaveformEnabled: false, beginVoiceRecording, endVoiceRecording };
      const onTranscript = vi.fn();
      const view = render(<AssistantVoiceInput onTranscript={onTranscript} />);

      fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
      const recognition = FakeRecognition.latest;
      expect(recognition?.start).not.toHaveBeenCalled();
      await waitFor(() => expect(beginVoiceRecording).toHaveBeenCalledOnce());

      if (interruption === 'stop') fireEvent.click(screen.getByRole('button', { name: '停止语音输入' }));
      else view.unmount();

      await act(async () => {
        resolveLease?.(`late-${interruption}-token`);
      });

      await waitFor(() => expect(endVoiceRecording).toHaveBeenCalledWith(`late-${interruption}-token`));
      expect(recognition?.start).not.toHaveBeenCalled();
      expect(onTranscript).not.toHaveBeenCalled();
    },
  );

  it('returns to idle when the browser ends recognition unexpectedly', () => {
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    act(() => FakeRecognition.latest?.onend?.());

    expect(screen.getByRole('button', { name: '开始语音输入' })).toHaveAttribute('aria-pressed', 'false');
  });

  it('marks the voice control unavailable when browser recognition cannot start', () => {
    FakeRecognition.startThrows = true;
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    const button = screen.getByRole('button', { name: '语音输入不可用' });
    expect(button).toHaveClass('is-unavailable');
    expect(button).toHaveAttribute('aria-pressed', 'false');
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
  });

  it('marks the voice control unavailable when the browser has no speech recognition API', () => {
    delete supportedWindow.SpeechRecognition;
    render(<AssistantVoiceInput onTranscript={vi.fn()} />);
    const status = screen.getByLabelText('语音输入状态');
    const initialHeight = status.getBoundingClientRect().height;

    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    expect(screen.getByRole('button', { name: '语音输入不可用' })).toHaveClass('is-unavailable');
    expect(status).toHaveClass('assistant-voice-status-idle');
    expect(status.textContent?.trim()).toBe('');
    expect(status.style.height).toBe('1.2em');
    expect(status.getBoundingClientRect().height).toBe(initialHeight);
  });

  it('marks denied microphone permission red without showing a status message', () => {
    const onTranscript = vi.fn();
    render(<AssistantVoiceInput onTranscript={onTranscript} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    act(() => FakeRecognition.latest?.onerror?.({ error: 'not-allowed' }));

    expect(screen.getByRole('button', { name: '语音输入不可用' })).toHaveClass('is-unavailable');
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
    expect(onTranscript).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '语音输入不可用' })).toBeEnabled();
  });

  it('marks browser network recognition failures red without showing status text', () => {
    render(<AssistantVoiceInput onTranscript={vi.fn()} compact />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));

    act(() => FakeRecognition.latest?.onerror?.({ error: 'network' }));

    expect(screen.getByRole('button', { name: '语音输入不可用' })).toHaveClass('is-unavailable');
    expect(screen.getByLabelText('语音输入状态')).toHaveClass('assistant-voice-status-idle');
    expect(screen.getByLabelText('语音输入状态').textContent?.trim()).toBe('');
  });

  it('keeps the red state until a retry starts successfully', () => {
    render(<AssistantVoiceInput onTranscript={vi.fn()} compact />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    act(() => FakeRecognition.latest?.onerror?.({ error: 'network' }));

    fireEvent.click(screen.getByRole('button', { name: '语音输入不可用' }));

    expect(screen.getByRole('button', { name: '停止语音输入' })).not.toHaveClass('is-unavailable');
  });

  it('aborts browser recognition and ignores late callbacks when the component unmounts', () => {
    const onTranscript = vi.fn();
    const view = render(<AssistantVoiceInput onTranscript={onTranscript} />);
    fireEvent.click(screen.getByRole('button', { name: '开始语音输入' }));
    const recognition = FakeRecognition.latest;

    view.unmount();

    expect(recognition?.abort).toHaveBeenCalledOnce();
    act(() => {
      recognition?.emitFinal('窗口关闭后的迟到文字');
      recognition?.onerror?.({ error: 'aborted' });
      recognition?.onend?.();
    });
    expect(onTranscript).not.toHaveBeenCalled();
  });
});
