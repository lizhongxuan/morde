import AVFoundation
import Foundation
import Speech

/// Converts live input buffers to the format SpeechAnalyzer selected. It does not persist or
/// forward the source samples; when enabled it emits only a bounded RMS level value.
@available(macOS 26.0, *)
final class AudioBufferFeeder: @unchecked Sendable {
    private let converter: AVAudioConverter?
    private let targetFormat: AVAudioFormat
    private let continuation: AsyncStream<AnalyzerInput>.Continuation
    private let waveformEnabled: Bool
    private let emitWaveform: @Sendable (Double) -> Void
    private let onFailure: @Sendable () -> Void
    private let lock = NSLock()
    private var closed = false
    private var failed = false

    init(
        converter: AVAudioConverter?,
        targetFormat: AVAudioFormat,
        continuation: AsyncStream<AnalyzerInput>.Continuation,
        waveformEnabled: Bool,
        emitWaveform: @escaping @Sendable (Double) -> Void,
        onFailure: @escaping @Sendable () -> Void
    ) {
        self.converter = converter
        self.targetFormat = targetFormat
        self.continuation = continuation
        self.waveformEnabled = waveformEnabled
        self.emitWaveform = emitWaveform
        self.onFailure = onFailure
    }

    func close() {
        lock.lock()
        closed = true
        lock.unlock()
    }

    func consume(_ buffer: AVAudioPCMBuffer) {
        lock.lock()
        let mayConsume = !closed && !failed
        lock.unlock()
        guard mayConsume else { return }

        if waveformEnabled {
            let level = rmsLevel(buffer)
            lock.lock()
            if !closed && !failed {
                // `emitWaveform` queues the JSON event while close is excluded by this lock,
                // so the final level cannot overtake the later `stopped` event.
                emitWaveform(level)
            }
            lock.unlock()
        }

        if Self.sameFormat(buffer.format, targetFormat) {
            enqueue(AnalyzerInput(buffer: buffer))
            return
        }
        guard let converter else {
            fail()
            return
        }

        let ratio = targetFormat.sampleRate / max(1, buffer.format.sampleRate)
        let capacity = AVAudioFrameCount(ceil(Double(buffer.frameLength) * ratio)) + 512
        guard let output = AVAudioPCMBuffer(pcmFormat: targetFormat, frameCapacity: capacity) else {
            fail()
            return
        }
        var suppliedInput = false
        var conversionError: NSError?
        let status = converter.convert(to: output, error: &conversionError) { _, inputStatus in
            guard !suppliedInput else {
                inputStatus.pointee = .noDataNow
                return nil
            }
            suppliedInput = true
            inputStatus.pointee = .haveData
            return buffer
        }
        guard conversionError == nil, status != .error else {
            fail()
            return
        }
        guard output.frameLength > 0 else { return }
        enqueue(AnalyzerInput(buffer: output))
    }

    private func enqueue(_ input: AnalyzerInput) {
        switch continuation.yield(input) {
        case .enqueued:
            break
        case .dropped, .terminated:
            fail()
        @unknown default:
            fail()
        }
    }

    private func fail() {
        lock.lock()
        let shouldNotify = !closed && !failed
        failed = true
        lock.unlock()
        if shouldNotify {
            continuation.finish()
            onFailure()
        }
    }

    static func sameFormat(_ lhs: AVAudioFormat, _ rhs: AVAudioFormat) -> Bool {
        lhs.sampleRate == rhs.sampleRate && lhs.channelCount == rhs.channelCount &&
            lhs.commonFormat == rhs.commonFormat && lhs.isInterleaved == rhs.isInterleaved
    }

    private func rmsLevel(_ buffer: AVAudioPCMBuffer) -> Double {
        let frames = Int(buffer.frameLength)
        let channels = Int(buffer.format.channelCount)
        guard frames > 0, channels > 0 else { return 0 }
        var sum = 0.0
        var count = 0

        switch buffer.format.commonFormat {
        case .pcmFormatFloat32:
            guard let samples = buffer.floatChannelData else { return 0 }
            for channel in 0..<channels {
                for frame in 0..<frames {
                    let value = Double(samples[channel][frame])
                    sum += value * value
                }
            }
            count = frames * channels
        case .pcmFormatInt16:
            guard let samples = buffer.int16ChannelData else { return 0 }
            for channel in 0..<channels {
                for frame in 0..<frames {
                    let value = Double(samples[channel][frame]) / Double(Int16.max)
                    sum += value * value
                }
            }
            count = frames * channels
        case .pcmFormatInt32:
            guard let samples = buffer.int32ChannelData else { return 0 }
            for channel in 0..<channels {
                for frame in 0..<frames {
                    let value = Double(samples[channel][frame]) / Double(Int32.max)
                    sum += value * value
                }
            }
            count = frames * channels
        default:
            return 0
        }
        guard count > 0 else { return 0 }
        return min(1, max(0, sqrt(sum / Double(count))))
    }
}
