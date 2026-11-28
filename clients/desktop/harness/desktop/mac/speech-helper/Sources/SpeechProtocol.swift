import AVFoundation
import Darwin
import Foundation
import Speech

struct SpeechEvent: Encodable, Sendable {
    let event: String
    var supported: Bool?
    var locale: String?
    var text: String?
    var final: Bool?
    var reason: String?
    var stage: String?
    var progress: Double?
    var level: Double?

    static func ready(supported: Bool, reason: String? = nil) -> SpeechEvent {
        SpeechEvent(event: "ready", supported: supported, locale: "zh-CN", text: nil, final: nil, reason: reason, stage: nil, progress: nil, level: nil)
    }

    static func stage(_ stage: String, progress: Double? = nil) -> SpeechEvent {
        SpeechEvent(event: "stage", supported: nil, locale: nil, text: nil, final: nil, reason: nil,
                    stage: stage, progress: progress.map { min(1, max(0, $0)) }, level: nil)
    }

    static func listening() -> SpeechEvent {
        SpeechEvent(event: "listening", supported: nil, locale: "zh-CN", text: nil, final: nil, reason: nil, stage: nil, progress: nil, level: nil)
    }

    static func transcript(_ text: String, final: Bool) -> SpeechEvent {
        SpeechEvent(event: "transcript", supported: nil, locale: nil, text: text, final: final, reason: nil, stage: nil, progress: nil, level: nil)
    }

    static func waveform(_ level: Double) -> SpeechEvent {
        SpeechEvent(event: "waveform", supported: nil, locale: nil, text: nil, final: nil, reason: nil, stage: nil, progress: nil,
                    level: min(1, max(0, level)))
    }

    static func stopped() -> SpeechEvent {
        SpeechEvent(event: "stopped", supported: nil, locale: nil, text: nil, final: nil, reason: nil, stage: nil, progress: nil, level: nil)
    }

    static func error(_ reason: String) -> SpeechEvent {
        SpeechEvent(event: "error", supported: nil, locale: nil, text: nil, final: nil, reason: reason, stage: nil, progress: nil, level: nil)
    }
}

/// Serializes events so audio, analyzer progress, and lifecycle callbacks never interleave
/// bytes on the JSON Lines transport.
final class SpeechJSONOutput: @unchecked Sendable {
    private let queue = DispatchQueue(label: "io.morde.client.speech.output")
    private let encoder = JSONEncoder()
    private let writeLine: @Sendable (Data) -> Void

    init(writeLine: @escaping @Sendable (Data) -> Void) {
        self.writeLine = writeLine
    }

    static func standardOutput() -> SpeechJSONOutput {
        SpeechJSONOutput { data in FileHandle.standardOutput.write(data) }
    }

    convenience init(socket: SpeechSocketConnection) {
        self.init { data in socket.writeLine(data) }
    }

    func write(_ event: SpeechEvent) {
        queue.sync { writeImmediately(event) }
    }

    func writeAsync(_ event: SpeechEvent) {
        queue.async { [self] in writeImmediately(event) }
    }

    private func writeImmediately(_ event: SpeechEvent) {
        guard var data = try? encoder.encode(event) else { return }
        data.append(0x0a)
        writeLine(data)
    }
}

/// One connected AF_UNIX stream. Its read side yields bounded newline-delimited commands;
/// its write side emits complete newline-delimited events under a lock.
final class SpeechSocketConnection: @unchecked Sendable {
    private static let maximumLineBytes = 4096
    private let descriptor: Int32
    private let lock = NSLock()
    private var closed = false

    private init(descriptor: Int32) {
        self.descriptor = descriptor
    }

    static func connect(path: String) throws -> SpeechSocketConnection {
        guard path.hasPrefix("/"), !path.contains("\0") else { throw SpeechSocketError.invalidPath }
        let pathBytes = Array(path.utf8CString)
        var address = sockaddr_un()
        let pathCapacity = MemoryLayout.size(ofValue: address.sun_path)
        guard pathBytes.count <= pathCapacity else { throw SpeechSocketError.invalidPath }
        let addressLength = MemoryLayout<UInt8>.size + MemoryLayout<sa_family_t>.size + pathBytes.count
        guard addressLength <= Int(UInt8.max) else { throw SpeechSocketError.invalidPath }

        let socketFD = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard socketFD >= 0 else { throw SpeechSocketError.connectionFailed }

        var noSignalPipe: Int32 = 1
        _ = setsockopt(socketFD, SOL_SOCKET, SO_NOSIGPIPE, &noSignalPipe, socklen_t(MemoryLayout<Int32>.size))

        address.sun_len = UInt8(addressLength)
        address.sun_family = sa_family_t(AF_UNIX)
        withUnsafeMutableBytes(of: &address.sun_path) { pathBuffer in
            for (index, byte) in pathBytes.enumerated() {
                pathBuffer[index] = UInt8(bitPattern: byte)
            }
        }

        let result = withUnsafePointer(to: &address) { addressPointer in
            addressPointer.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.connect(socketFD, $0, socklen_t(addressLength))
            }
        }
        guard result == 0 else {
            _ = Darwin.close(socketFD)
            throw SpeechSocketError.connectionFailed
        }
        return SpeechSocketConnection(descriptor: socketFD)
    }

    func writeLine(_ data: Data) {
        lock.lock()
        defer { lock.unlock() }
        guard !closed else { return }

        var offset = 0
        while offset < data.count {
            let bytesWritten = data.withUnsafeBytes { buffer -> Int in
                guard let baseAddress = buffer.baseAddress else { return -1 }
                return Darwin.send(descriptor, baseAddress.advanced(by: offset), data.count - offset, 0)
            }
            if bytesWritten < 0 && errno == EINTR { continue }
            guard bytesWritten > 0 else {
                closeLocked()
                return
            }
            offset += bytesWritten
        }
    }

    func readLines(_ receive: @escaping @Sendable (Data?) -> Void) {
        DispatchQueue.global(qos: .userInitiated).async { [self] in
            var pending: [UInt8] = []
            var oversizedLine = false
            var chunk = [UInt8](repeating: 0, count: 4096)

            while true {
                let bytesRead = chunk.withUnsafeMutableBytes { buffer in
                    Darwin.read(descriptor, buffer.baseAddress, buffer.count)
                }
                if bytesRead < 0 && errno == EINTR { continue }
                guard bytesRead > 0 else { break }

                for byte in chunk.prefix(bytesRead) {
                    if byte == 0x0a {
                        receive(oversizedLine ? Data() : Data(pending))
                        pending.removeAll(keepingCapacity: true)
                        oversizedLine = false
                    } else if !oversizedLine {
                        if pending.count >= Self.maximumLineBytes {
                            pending.removeAll(keepingCapacity: true)
                            oversizedLine = true
                        } else {
                            pending.append(byte)
                        }
                    }
                }
            }

            if !pending.isEmpty || oversizedLine { receive(Data()) }
            receive(nil)
        }
    }

    func close() {
        lock.lock()
        defer { lock.unlock() }
        closeLocked()
    }

    private func closeLocked() {
        guard !closed else { return }
        closed = true
        _ = Darwin.shutdown(descriptor, SHUT_RDWR)
        _ = Darwin.close(descriptor)
    }
}

private enum SpeechSocketError: Error {
    case invalidPath
    case connectionFailed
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
