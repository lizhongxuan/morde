import AppKit
import Foundation
import Speech

@main
struct MordeSpeechMain {
    @MainActor
    static func main() async {
        let arguments = CommandLine.arguments
        let output = SpeechJSONOutput()

        if arguments.contains("--probe") {
            let result = await SpeechCapability.probe()
            output.write(result)
            return
        }

        let app = NSApplication.shared
        _ = app.setActivationPolicy(.accessory)

        let startup = await SpeechCapability.probe()
        output.write(startup)
        guard #available(macOS 26.0, *), startup.supported == true else { return }

        let commands = AsyncStream<SpeechCommand>.makeStream(bufferingPolicy: .unbounded)
        let controller = SpeechSessionController(output: output)
        let commandTask = Task { @MainActor in
            for await command in commands.stream {
                await controller.handle(command)
            }
            await controller.handle(.cancel)
            app.terminate(nil)
        }

        DispatchQueue.global(qos: .userInitiated).async {
            while let line = readLine() {
                guard let data = line.data(using: .utf8),
                      let command = SpeechCommand.parse(data) else {
                    commands.continuation.yield(.invalid)
                    continue
                }
                commands.continuation.yield(command)
            }
            commands.continuation.finish()
        }

        app.run()
        commandTask.cancel()
    }
}
