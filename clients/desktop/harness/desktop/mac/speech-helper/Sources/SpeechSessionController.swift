import AVFoundation
import AppKit
import Foundation
import Speech

enum SpeechRuntimeFailure: Error {
    case unsupportedLocale
    case unsupportedSystem
    case microphoneDenied
    case microphoneUnavailable
    case modelUnsupported
    case modelInstallFailed
    case audioFormatUnavailable
    case audioConversionFailed
    case recognitionFailed

    var reason: String {
        switch self {
        case .unsupportedLocale: return "locale_unsupported"
        case .unsupportedSystem: return "speech_unavailable"
        case .microphoneDenied: return "microphone_permission_denied"
        case .microphoneUnavailable: return "microphone_unavailable"
        case .modelUnsupported: return "model_unsupported"
        case .modelInstallFailed: return "model_install_failed"
        case .audioFormatUnavailable: return "audio_format_unavailable"
        case .audioConversionFailed: return "audio_conversion_failed"
        case .recognitionFailed: return "recognition_failed"
        }
    }
}

@available(macOS 26.0, *)
@MainActor
final class SpeechSessionController {
    private let output: SpeechJSONOutput
    private let waveformEnabled = ProcessInfo.processInfo.environment["MORDE_ENABLE_VOICE_WAVEFORM"] == "1"
    private var generation = 0
    private var startupTask: Task<Void, Never>?
    private var active: ActiveSpeechSession?

    init(output: SpeechJSONOutput) {
        self.output = output
    }

    func handle(_ command: SpeechCommand) async {
        switch command {
        case .start(let locale):
            start(locale: locale)
        case .stop:
            await stop(cancel: false)
        case .cancel:
            await stop(cancel: true)
        case .invalid:
            output.write(.error("invalid_command"))
        }
    }

    private func start(locale: String) {
        guard locale.caseInsensitiveCompare("zh-CN") == .orderedSame else {
            output.write(.error(SpeechRuntimeFailure.unsupportedLocale.reason))
            return
        }
        guard active == nil, startupTask == nil else {
            output.write(.error("already_started"))
            return
        }
        generation += 1
        let runGeneration = generation
        startupTask = Task { [weak self] in
            await self?.begin(generation: runGeneration)
        }
    }

    private func begin(generation runGeneration: Int) async {
        defer {
            if generation == runGeneration {
                startupTask = nil
            }
        }
        do {
            try Task.checkCancellation()
            guard generation == runGeneration else { return }

            output.write(.stage("microphone_permission"))
            guard await requestMicrophone() else {
                throw SpeechRuntimeFailure.microphoneDenied
            }
            try Task.checkCancellation()
            guard generation == runGeneration else { return }

            let locale = Locale(identifier: "zh-CN")
            // SpeechTranscriber performs its work locally. The WWDC25 video called the
            // preset `offlineTranscription`, but that preset is not present in the shipped
            // SDK; `.transcription` is the supported preset for finalized output.
            let transcriber = SpeechTranscriber(locale: locale, preset: .transcription)
            try await ensureModel(for: transcriber)
            try Task.checkCancellation()
            guard generation == runGeneration else { return }

            try await beginCapture(transcriber: transcriber, generation: runGeneration)
        } catch is CancellationError {
            // A stop/cancel command already moved the generation and reports the terminal event.
        } catch let failure as SpeechRuntimeFailure {
            guard generation == runGeneration else { return }
            output.write(.error(failure.reason))
        } catch {
            guard generation == runGeneration else { return }
            output.write(.error("recognition_failed"))
        }
    }

    private func requestMicrophone() async -> Bool {
        switch AVCaptureDevice.authorizationStatus(for: .audio) {
        case .authorized:
            return true
        case .notDetermined:
            NSApp.activate(ignoringOtherApps: true)
            let request = MicrophonePermissionRequest()
            return await withTaskCancellationHandler {
                await withCheckedContinuation { continuation in
                    guard request.install(continuation) else { return }
                    AVCaptureDevice.requestAccess(for: .audio) { granted in
                        request.resolve(granted)
                    }
                }
            } onCancel: {
                request.resolve(false)
            }
        case .denied, .restricted:
            return false
        @unknown default:
            return false
        }
    }

    private func ensureModel(for transcriber: SpeechTranscriber) async throws {
        output.write(.stage("asset_status"))
        switch await AssetInventory.status(forModules: [transcriber]) {
        case .installed:
            return
        case .unsupported:
            throw SpeechRuntimeFailure.modelUnsupported
        case .supported, .downloading:
            output.write(.stage("asset_download"))
            if let request = try await AssetInventory.assetInstallationRequest(supporting: [transcriber]) {
                let progress = request.progress
                output.write(.stage("asset_download", progress: progress.fractionCompleted))
                let observation = progress.observe(\.fractionCompleted, options: [.initial, .new]) { [output] progress, _ in
                    output.writeAsync(.stage("asset_download", progress: progress.fractionCompleted))
                }
                defer { observation.invalidate() }
                do {
                    try await request.downloadAndInstall()
                    return
                } catch {
                    throw SpeechRuntimeFailure.modelInstallFailed
                }
            }
            for _ in 0..<120 {
                try Task.checkCancellation()
                if await AssetInventory.status(forModules: [transcriber]) == .installed {
                    return
                }
                try await Task.sleep(nanoseconds: 500_000_000)
            }
            throw SpeechRuntimeFailure.modelInstallFailed
        @unknown default:
            throw SpeechRuntimeFailure.modelUnsupported
        }
    }

    private func beginCapture(transcriber: SpeechTranscriber, generation runGeneration: Int) async throws {
        let engine = AVAudioEngine()
        let inputNode = engine.inputNode
        let sourceFormat = inputNode.outputFormat(forBus: 0)
        guard sourceFormat.sampleRate > 0, sourceFormat.channelCount > 0 else {
            throw SpeechRuntimeFailure.microphoneUnavailable
        }
        guard let targetFormat = await SpeechAnalyzer.bestAvailableAudioFormat(
            compatibleWith: [transcriber], considering: sourceFormat
        ) else {
            throw SpeechRuntimeFailure.audioFormatUnavailable
        }
        let converter = AudioBufferFeeder.sameFormat(sourceFormat, targetFormat)
            ? nil
            : AVAudioConverter(from: sourceFormat, to: targetFormat)
        guard AudioBufferFeeder.sameFormat(sourceFormat, targetFormat) || converter != nil else {
            throw SpeechRuntimeFailure.audioFormatUnavailable
        }

        let pair = AsyncStream<AnalyzerInput>.makeStream(bufferingPolicy: .bufferingNewest(24))
        let analyzer = SpeechAnalyzer(modules: [transcriber])
        do {
            let output = self.output
            output.write(.stage("analyzer_prepare"))
            try await analyzer.prepareToAnalyze(in: targetFormat, withProgressReadyHandler: { progress in
                output.writeAsync(.stage("analyzer_prepare", progress: progress.fractionCompleted))
            })
            try Task.checkCancellation()
            output.write(.stage("analyzer_start"))
            try await analyzer.start(inputSequence: pair.stream)
            try Task.checkCancellation()
            guard generation == runGeneration else {
                await analyzer.cancelAndFinishNow()
                return
            }

            let feeder = AudioBufferFeeder(
                converter: converter,
                targetFormat: targetFormat,
                continuation: pair.continuation,
                waveformEnabled: waveformEnabled,
                emitWaveform: { level in output.writeAsync(.waveform(level)) },
                onFailure: { [weak self] in
                    Task { @MainActor [weak self] in
                        await self?.audioInputFailed(generation: runGeneration)
                    }
                }
            )
            inputNode.installTap(onBus: 0, bufferSize: 4096, format: sourceFormat) { buffer, _ in
                feeder.consume(buffer)
            }

            let session = ActiveSpeechSession(
                generation: runGeneration,
                engine: engine,
                inputNode: inputNode,
                analyzer: analyzer,
                transcriber: transcriber,
                continuation: pair.continuation,
                feeder: feeder
            )
            active = session
            session.resultsTask = Task { @MainActor [weak self, weak session] in
                do {
                    for try await result in transcriber.results {
                        guard let self, let session,
                              self.generation == runGeneration,
                              self.active === session else { return }
                        let text = String(result.text.characters).trimmingCharacters(in: .whitespacesAndNewlines)
                        if !text.isEmpty {
                            self.output.write(.transcript(text, final: result.isFinal))
                        }
                    }
                    guard let self, let session, self.active === session, !session.finishing else { return }
                    // Do not let `finish` await this result task; queue cleanup after this task returns.
                    Task { @MainActor [weak self] in
                        await self?.recognitionFailed(generation: runGeneration)
                    }
                } catch {
                    guard let self, let session, self.active === session else { return }
                    // Cleanup awaits `resultsTask`, so schedule it after this catch returns.
                    Task { @MainActor [weak self] in
                        await self?.recognitionFailed(generation: runGeneration)
                    }
                }
            }
            engine.prepare()
            do {
                output.write(.stage("audio_capture"))
                try engine.start()
            } catch {
                throw SpeechRuntimeFailure.microphoneUnavailable
            }
            output.write(.listening())
        } catch {
            if let active, active.generation == runGeneration {
                await finish(active, cancel: true, emitStopped: false)
            } else {
                inputNode.removeTap(onBus: 0)
                engine.stop()
                pair.continuation.finish()
                await analyzer.cancelAndFinishNow()
            }
            throw error
        }
    }

    private func audioInputFailed(generation runGeneration: Int) async {
        guard let active, active.generation == runGeneration, !active.finishing else { return }
        await finish(active, cancel: true, emitStopped: false)
        output.write(.error(SpeechRuntimeFailure.audioConversionFailed.reason))
    }

    private func recognitionFailed(generation runGeneration: Int) async {
        guard let active, active.generation == runGeneration, !active.finishing else { return }
        await finish(active, cancel: true, emitStopped: false)
        output.write(.error(SpeechRuntimeFailure.recognitionFailed.reason))
    }

    private func stop(cancel: Bool) async {
        let pendingStartup = startupTask
        pendingStartup?.cancel()
        startupTask = nil
        if let active {
            await finish(active, cancel: cancel, emitStopped: true)
            if let pendingStartup {
                await pendingStartup.value
            }
            return
        }

        generation += 1
        // Do not let EOF terminate NSApplication while preparation still owns an analyzer
        // or audio engine. Cancellation cleanup runs in `begin` before the task completes.
        if let pendingStartup {
            await pendingStartup.value
        }
        output.write(.stopped())
    }

    private func finish(_ session: ActiveSpeechSession, cancel: Bool, emitStopped: Bool) async {
        guard active === session, !session.finishing else { return }
        session.finishing = true
        session.feeder.close()
        session.inputNode.removeTap(onBus: 0)
        session.engine.stop()
        session.continuation.finish()

        if cancel {
            active = nil
            generation += 1
            await session.analyzer.cancelAndFinishNow()
            session.resultsTask?.cancel()
        } else {
            do {
                try await session.analyzer.finalizeAndFinishThroughEndOfInput()
            } catch {
                output.write(.error("recognition_failed"))
            }
        }
        if let resultsTask = session.resultsTask {
            await resultsTask.value
        }
        if active === session {
            active = nil
            generation += 1
        }
        if emitStopped {
            output.write(.stopped())
        }
    }
}

/// Makes an outstanding TCC permission prompt cancellable from the helper's socket EOF path.
private final class MicrophonePermissionRequest: @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Bool, Never>?
    private var resolved = false
    private var result = false

    /// Returns false when cancellation won before the OS prompt could be requested.
    func install(_ continuation: CheckedContinuation<Bool, Never>) -> Bool {
        lock.lock()
        if resolved {
            let result = self.result
            lock.unlock()
            continuation.resume(returning: result)
            return false
        }
        self.continuation = continuation
        lock.unlock()
        return true
    }

    func resolve(_ result: Bool) {
        lock.lock()
        guard !resolved else {
            lock.unlock()
            return
        }
        resolved = true
        self.result = result
        let continuation = self.continuation
        self.continuation = nil
        lock.unlock()
        continuation?.resume(returning: result)
    }
}

@available(macOS 26.0, *)
@MainActor
private final class ActiveSpeechSession {
    let generation: Int
    let engine: AVAudioEngine
    let inputNode: AVAudioInputNode
    let analyzer: SpeechAnalyzer
    let transcriber: SpeechTranscriber
    let continuation: AsyncStream<AnalyzerInput>.Continuation
    let feeder: AudioBufferFeeder
    var resultsTask: Task<Void, Never>?
    var finishing = false

    init(
        generation: Int,
        engine: AVAudioEngine,
        inputNode: AVAudioInputNode,
        analyzer: SpeechAnalyzer,
        transcriber: SpeechTranscriber,
        continuation: AsyncStream<AnalyzerInput>.Continuation,
        feeder: AudioBufferFeeder
    ) {
        self.generation = generation
        self.engine = engine
        self.inputNode = inputNode
        self.analyzer = analyzer
        self.transcriber = transcriber
        self.continuation = continuation
        self.feeder = feeder
    }
}
