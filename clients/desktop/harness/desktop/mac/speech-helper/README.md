# Morde Speech helper

This macOS helper performs Chinese speech recognition on-device with
`SpeechAnalyzer` and `SpeechTranscriber(locale: zh-CN, preset: .transcription)`. The current
shipping SDK does not expose the `.offlineTranscription` preset shown in the WWDC25 video;
the `SpeechTranscriber` model is Apple's on-device transcriber, and the helper checks that
the device supports the `zh-CN` locale and its `AssetInventory` model before reporting
support. It does not call `SFSpeechRecognizer`, save captured audio, or send captured audio
over the network. Apple may download and manage the local speech model through
`AssetInventory`.

## Build and probe

Run `./build.sh`. The default output is `build/Morde Speech.app` for arm64. The build invokes
`--probe` after bundling; the probe checks the OS version, SpeechTranscriber device support,
and exact `zh-CN` locale support without requesting microphone access. It prints one JSON
line and exits. Use `ARCHS="arm64 x86_64"` for a universal build.

## Runtime JSON protocol

For runtime use, launch the helper app through LaunchServices with
`--socket-path <absolute-path>`. The parent creates and listens on a private AF_UNIX stream
socket before launching the helper. The helper connects to that socket and exchanges UTF-8
JSON Lines in both directions. The parent should put the socket in a mode-0700 user-data
directory and restrict the socket itself to the current user. `--probe` remains a standalone
stdout-only command and does not require a socket.

The parent sends commands on the socket. Start recognition only after a `start` command;
`stop` ends capture and finalizes pending results while keeping the helper available; `cancel`
ends capture, discards pending results, and exits the helper. Socket EOF also cancels startup or
capture, waits for cleanup, and exits. Sample commands:

```json
{"command":"start","locale":"zh-CN"}
{"command":"stop"}
```

On supported systems it emits `ready`, then `stage` events for `microphone_permission`, `asset_status`,
`asset_download` when needed, `analyzer_prepare`, `analyzer_start`, and `audio_capture`. Asset
download and analyzer preparation stages may include a `progress` value from 0 to 1. These
events expose stage names and bounded progress only; they contain no captured audio or raw OS
errors. After initialization the helper emits `listening`, `transcript` events, and `stopped`.
If `MORDE_ENABLE_VOICE_WAVEFORM=1`, it also emits `waveform` events containing only an
instantaneous RMS level from 0 to 1. `transcript.final` distinguishes stable text from a live
revision. `error` events use stable reason codes. The microphone permission is requested only
in response to `start`.

macOS 26+ and a device-supported `zh-CN` SpeechTranscriber model are required. Unsupported
systems and locales fail closed. The first start may download Apple's system-managed
language asset before opening the microphone.
