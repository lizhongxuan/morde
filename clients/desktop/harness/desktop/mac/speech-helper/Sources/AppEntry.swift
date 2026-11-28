import AppKit
import Foundation
import Speech

@main
struct MordeSpeechMain {
    @MainActor
    static func main() {
        let arguments = CommandLine.arguments

        if arguments.contains("--probe") {
            runProbe()
            return
        }

        guard let socketPath = argument("--socket-path", in: arguments) else {
            FileHandle.standardError.write(Data("Morde Speech requires --socket-path for runtime use.\n".utf8))
            exit(2)
        }
        let connection: SpeechSocketConnection
        do {
            connection = try SpeechSocketConnection.connect(path: socketPath)
        } catch {
            FileHandle.standardError.write(Data("Morde Speech could not connect to its local session socket.\n".utf8))
            exit(2)
        }

        let app = NSApplication.shared
        _ = app.setActivationPolicy(.accessory)
        let delegate = SpeechRuntimeAppDelegate(connection: connection)
        app.delegate = delegate
        // Keep AppKit's run loop as the synchronous entry point. Async session work is started
        // from the delegate callback, after AppKit has begun pumping the main run loop.
        app.run()
        connection.close()
    }

    private static func runProbe() {
        let semaphore = DispatchSemaphore(value: 0)
        let result = SpeechProbeResult()
        Task.detached {
            result.store(await SpeechCapability.probe())
            semaphore.signal()
        }
        semaphore.wait()
        if let event = result.load() {
            SpeechJSONOutput.standardOutput().write(event)
        }
    }

    private static func argument(_ name: String, in arguments: [String]) -> String? {
        guard let index = arguments.firstIndex(of: name), index + 1 < arguments.count else { return nil }
        return arguments[index + 1]
    }
}

private final class SpeechProbeResult: @unchecked Sendable {
    private let lock = NSLock()
    private var event: SpeechEvent?

    func store(_ event: SpeechEvent) {
        lock.lock()
        self.event = event
        lock.unlock()
    }

    func load() -> SpeechEvent? {
        lock.lock()
        defer { lock.unlock() }
        return event
    }
}

@MainActor
private final class SpeechRuntimeAppDelegate: NSObject, NSApplicationDelegate {
    private let connection: SpeechSocketConnection
    private let output: SpeechJSONOutput
    private var runtimeTask: Task<Void, Never>?

    init(connection: SpeechSocketConnection) {
        self.connection = connection
        self.output = SpeechJSONOutput(socket: connection)
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        runtimeTask = Task { @MainActor [weak self] in
            await self?.runSession()
        }
    }

    private func runSession() async {
        let commands = AsyncStream<SpeechCommand>.makeStream(bufferingPolicy: .unbounded)
        connection.readLines { data in
            guard let data else {
                commands.continuation.finish()
                return
            }
            commands.continuation.yield(SpeechCommand.parse(data) ?? .invalid)
        }

        let startup = await SpeechCapability.probe()
        output.write(startup)
        guard #available(macOS 26.0, *), startup.supported == true else {
            connection.close()
            NSApp.terminate(nil)
            return
        }

        let controller = SpeechSessionController(output: output)
        var receivedCancel = false
        for await command in commands.stream {
            await controller.handle(command)
            if case .cancel = command {
                receivedCancel = true
                break
            }
        }

        // EOF and an explicit cancel both drain any pending permission/model/analyzer startup
        // and stop capture before the app exits. `stop` is intentionally non-terminal so the
        // parent can reuse a helper after a normal stop.
        if !receivedCancel {
            await controller.handle(.cancel)
        }
        connection.close()
        NSApp.terminate(nil)
    }
}
