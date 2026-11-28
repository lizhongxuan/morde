import AVFoundation
import Foundation
import Speech

struct SpeechEvent: Encodable, Sendable {
    let event: String
    var supported: Bool?
    var locale: String?
    var text: String?
    var final: Bool?
    var reason: String?
    var level: Double?

    static func ready(supported: Bool, reason: String? = nil) -> SpeechEvent {
        SpeechEvent(event: "ready", supported: supported, locale: "zh-CN", text: nil, final: nil, reason: reason, level: nil)
    }

    static func listening() -> SpeechEvent {
        SpeechEvent(event: "listening", supported: nil, locale: "zh-CN", text: nil, final: nil, reason: nil, level: nil)
    }

    static func transcript(_ text: String, final: Bool) -> SpeechEvent {
        SpeechEvent(event: "transcript", supported: nil, locale: nil, text: text, final: final, reason: nil, level: nil)
    }

    static func waveform(_ level: Double) -> SpeechEvent {
        SpeechEvent(event: "waveform", supported: nil, locale: nil, text: nil, final: nil, reason: nil, level: min(1, max(0, level)))
    }

    static func stopped() -> SpeechEvent {
        SpeechEvent(event: "stopped", supported: nil, locale: nil, text: nil, final: nil, reason: nil, level: nil)
    }

    static func error(_ reason: String) -> SpeechEvent {
        SpeechEvent(event: "error", supported: nil, locale: nil, text: nil, final: nil, reason: reason, level: nil)
    }
}

final class SpeechJSONOutput: @unchecked Sendable {
    private let queue = DispatchQueue(label: "io.morde.client.speech.stdout")
    private let encoder = JSONEncoder()

    func write(_ event: SpeechEvent) {
        queue.sync {
            writeImmediately(event)
        }
    }

    func writeAsync(_ event: SpeechEvent) {
        queue.async { [self] in writeImmediately(event) }
    }

    private func writeImmediately(_ event: SpeechEvent) {
        guard var data = try? encoder.encode(event) else { return }
        data.append(0x0a)
        FileHandle.standardOutput.write(data)
    }
}

enum SpeechCommand: Sendable {
    case start(locale: String)
    case stop
    case cancel
    case invalid

    static func parse(_ data: Data) -> SpeechCommand? {
        guard let value = try? JSONDecoder().decode(Envelope.self, from: data) else { return nil }
        switch value.command {
        case "start":
            return .start(locale: value.locale ?? "")
        case "stop":
            return .stop
        case "cancel":
            return .cancel
        default:
            return .invalid
        }
    }

    private struct Envelope: Decodable {
        let command: String
        let locale: String?
    }
}

enum SpeechCapability {
    static func probe() async -> SpeechEvent {
        guard #available(macOS 26.0, *) else {
            return .ready(supported: false, reason: "unsupported_os")
        }
        return await probeCurrentSystem()
    }

    @available(macOS 26.0, *)
    private static func probeCurrentSystem() async -> SpeechEvent {
        switch AVCaptureDevice.authorizationStatus(for: .audio) {
        case .authorized, .notDetermined:
            break
        case .denied, .restricted:
            return .ready(supported: false, reason: "microphone_permission_denied")
        @unknown default:
            return .ready(supported: false, reason: "microphone_permission_unavailable")
        }
        guard SpeechTranscriber.isAvailable else {
            return .ready(supported: false, reason: "speech_unavailable")
        }
        let supportedLocales = await SpeechTranscriber.supportedLocales
        guard supportedLocales.contains(where: { $0.identifier(.bcp47).caseInsensitiveCompare("zh-CN") == .orderedSame }) else {
            return .ready(supported: false, reason: "locale_unsupported")
        }
        let transcriber = SpeechTranscriber(locale: Locale(identifier: "zh-CN"), preset: .transcription)
        switch await AssetInventory.status(forModules: [transcriber]) {
        case .installed, .supported, .downloading:
            break
        case .unsupported:
            return .ready(supported: false, reason: "model_unsupported")
        @unknown default:
            return .ready(supported: false, reason: "model_unsupported")
        }
        return .ready(supported: true)
    }
}
