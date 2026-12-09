import CryptoKit
import Network
import XCTest

private final class IOS03NoRedirectURLSessionDelegate: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

private func ios03HTTPResponseMatchesOrigin(_ response: HTTPURLResponse, origin: URL) -> Bool {
    guard let responseURL = response.url,
          let expected = URLComponents(url: origin, resolvingAgainstBaseURL: false),
          let actual = URLComponents(url: responseURL, resolvingAgainstBaseURL: false),
          let expectedScheme = expected.scheme?.lowercased(),
          let actualScheme = actual.scheme?.lowercased(),
          let expectedHost = expected.host?.lowercased(),
          let actualHost = actual.host?.lowercased() else { return false }
    func effectivePort(_ components: URLComponents) -> Int? {
        if let port = components.port { return port }
        switch components.scheme?.lowercased() {
        case "https": return 443
        case "http": return 80
        default: return nil
        }
    }
    return expectedScheme == actualScheme && expectedHost == actualHost &&
        effectivePort(expected) == effectivePort(actual) &&
        actual.user == nil && actual.password == nil
}

private final class IOS03LocalPortalStartup {
    private let lock = NSLock()
    private var resolvedPort: UInt16?
    private var failure: String?

    func resolve(_ port: NWEndpoint.Port?) {
        lock.lock(); defer { lock.unlock() }
        resolvedPort = port?.rawValue
    }

    func fail(_ error: NWError) {
        lock.lock(); defer { lock.unlock() }
        failure = String(describing: error)
    }

    func result() -> (UInt16?, String?) {
        lock.lock(); defer { lock.unlock() }
        return (resolvedPort, failure)
    }
}

/// A simulator-local HTTP Portal fixture. The app's HTTPS URLProtocol fixture
/// is not consistently consulted by the native login URLSession on current
/// simulator runtimes, so these focused tests serve the same deterministic
/// responses over the simulator's loopback interface instead.
private final class IOS03ExternalWaitPortalFixture {
    private struct Response {
        let status: Int
        let body: Data
        let headers: [String: String]
    }

    private let listener: NWListener
    private let queue = DispatchQueue(label: "morde.ios03.external-wait-portal-fixture")
    private let resultConfirmationFixture: Bool
    private let privacyTaskFixture: Bool
    private let externalWaitTransitionFixture: Bool
    private let stepWaitFixture: Bool
    private let confirmationLock = NSLock()
    private var confirmationRequestCount = 0
    private var privacyTaskStage = 0
    private var externalWaitStage = 0
    private var externalWaitEventRequests = 0
    private var externalWaitTaskSnapshotRequests = 0
    private(set) var origin = ""

    init(resultConfirmationFixture: Bool = false, privacyTaskFixture: Bool = false,
         externalWaitTransitionFixture: Bool = false, stepWaitFixture: Bool = false) throws {
        self.resultConfirmationFixture = resultConfirmationFixture
        self.privacyTaskFixture = privacyTaskFixture
        self.externalWaitTransitionFixture = externalWaitTransitionFixture
        self.stepWaitFixture = stepWaitFixture
        let listener = try NWListener(using: .tcp, on: .any)
        self.listener = listener
        let started = DispatchSemaphore(value: 0)
        let startup = IOS03LocalPortalStartup()
        listener.stateUpdateHandler = { state in
            switch state {
            case .ready:
                startup.resolve(listener.port)
                started.signal()
            case .failed(let error):
                startup.fail(error)
                started.signal()
            default:
                break
            }
        }
        listener.newConnectionHandler = { [weak self] connection in
            self?.serve(connection)
        }
        listener.start(queue: queue)
        guard started.wait(timeout: .now() + 5) == .success else {
            listener.cancel()
            throw NSError(domain: "MordeUITests.ExternalWaitFixture", code: 1,
                          userInfo: [NSLocalizedDescriptionKey: "Timed out starting the simulator-local Portal fixture."])
        }
        let (port, failure) = startup.result()
        guard let port, failure == nil else {
            listener.cancel()
            throw NSError(domain: "MordeUITests.ExternalWaitFixture", code: 2,
                          userInfo: [NSLocalizedDescriptionKey: "Could not bind the simulator-local Portal fixture: \(failure ?? "no port")"])
        }
        origin = "http://127.0.0.1:\(port)"
    }

    func stop() { listener.cancel() }

    func recordedResultConfirmationRequests() -> Int {
        confirmationLock.lock(); defer { confirmationLock.unlock() }
        return confirmationRequestCount
    }

    func advancePrivacyTask(to stage: Int) {
        confirmationLock.lock(); privacyTaskStage = stage; confirmationLock.unlock()
    }

    func advanceExternalWait(to stage: Int) {
        confirmationLock.lock(); externalWaitStage = stage; confirmationLock.unlock()
    }

    func externalWaitEventRequestCount() -> Int {
        confirmationLock.lock(); defer { confirmationLock.unlock() }
        return externalWaitEventRequests
    }

    func externalWaitTaskSnapshotRequestCount() -> Int {
        confirmationLock.lock(); defer { confirmationLock.unlock() }
        return externalWaitTaskSnapshotRequests
    }

    private func currentPrivacyTaskStage() -> Int {
        confirmationLock.lock(); defer { confirmationLock.unlock() }
        return privacyTaskStage
    }

    private func currentExternalWaitStage() -> Int {
        confirmationLock.lock(); defer { confirmationLock.unlock() }
        return externalWaitStage
    }

    private func recordExternalWaitEventRequest() {
        confirmationLock.lock(); externalWaitEventRequests += 1; confirmationLock.unlock()
    }

    private func recordExternalWaitTaskSnapshotRequest() {
        confirmationLock.lock(); externalWaitTaskSnapshotRequests += 1; confirmationLock.unlock()
    }

    private func serve(_ connection: NWConnection) {
        connection.stateUpdateHandler = { [weak self, weak connection] state in
            guard case .ready = state, let self, let connection else { return }
            self.receiveRequest(on: connection)
        }
        connection.start(queue: queue)
    }

    private func receiveRequest(on connection: NWConnection, buffered: Data = Data()) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) { [weak self, weak connection] data, _, isComplete, error in
            guard let self, let connection else { return }
            var accumulated = buffered
            if let data { accumulated.append(data) }
            if let request = Self.parseRequest(accumulated) {
                self.respond(to: request, on: connection)
            } else if error != nil || isComplete || accumulated.count > 256 * 1024 {
                connection.cancel()
            } else {
                self.receiveRequest(on: connection, buffered: accumulated)
            }
        }
    }

    private func respond(to request: (method: String, path: String), on connection: NWConnection) {
        let response = response(method: request.method, path: request.path)
        let reason = response.status == 200 ? "OK" : response.status == 204 ? "No Content" : "Not Found"
        var headers = response.headers
        headers["Content-Type"] = headers["Content-Type"] ?? "application/json"
        headers["Content-Length"] = String(response.body.count)
        headers["Connection"] = "close"
        let headerText = (["HTTP/1.1 \(response.status) \(reason)"] +
            headers.map { "\($0.key): \($0.value)" } + ["", ""]).joined(separator: "\r\n")
        var bytes = Data(headerText.utf8)
        bytes.append(response.body)
        connection.send(content: bytes, completion: .contentProcessed { _ in connection.cancel() })
    }

    private static func parseRequest(_ data: Data) -> (method: String, path: String)? {
        let separator = Data("\r\n\r\n".utf8)
        guard let boundary = data.range(of: separator),
              let headerText = String(data: data[..<boundary.lowerBound], encoding: .utf8),
              let requestLine = headerText.components(separatedBy: "\r\n").first else { return nil }
        let parts = requestLine.split(separator: " ")
        guard parts.count >= 2 else { return nil }
        let contentLength = headerText.components(separatedBy: "\r\n").dropFirst().first { line in
            line.lowercased().hasPrefix("content-length:")
        }.flatMap { Int($0.components(separatedBy: ":").dropFirst().joined(separator: ":").trimmingCharacters(in: .whitespaces)) } ?? 0
        guard data.count >= boundary.upperBound + contentLength else { return nil }
        return (String(parts[0]), String(parts[1].split(separator: "?", maxSplits: 1).first ?? ""))
    }

    private static func json(_ value: Any) -> Data {
        (try? JSONSerialization.data(withJSONObject: value)) ?? Data("{}".utf8)
    }

    private static func page(_ items: [[String: Any]]) -> Data {
        json(["items": items, "next_cursor": NSNull()])
    }

    private func response(method: String, path: String) -> Response {
        let emptyPage = Self.page([])
        if method == "GET", path == "/api/capabilities" {
            let resultConfirmationFeature = resultConfirmationFixture ? ",\"conversation_result_confirmations_v1\"" : ""
            return Response(status: 200, body: Data(#"{"service_instance_id":"00000000-0000-0000-0000-000000000001","api_version":"1","supported_features":["password_login","client_installations","ordered_client_login","task_api","cloud_tasks","workspace_sync"\#(resultConfirmationFeature)]}"#.utf8), headers: [:])
        }
        if method == "POST", path == "/api/auth/login" {
            let body = Data(#"{"user":{"id":"u_localtest1","name":"morde-test-user"}}"#.utf8)
            return Response(status: 200, body: body, headers: [
                "Set-Cookie": "ch_portal=chs_t7654321_\(String(repeating: "A", count: 43)); Path=/; Expires=Fri, 01 Jan 2100 00:00:00 GMT; HttpOnly; SameSite=Strict",
            ])
        }
        if method == "POST", path == "/api/auth/client-login" {
            let body = Data(#"{"installation_id":"i0000001","client_credential":"local-client-credential","client_expires_at":"2100-01-01T00:00:00Z","user":{"id":"u_localtest1","name":"morde-test-user"}}"#.utf8)
            return Response(status: 200, body: body, headers: [:])
        }
        if method == "GET", path == "/api/me" {
            return Response(status: 200, body: Data(#"{"id":"u_localtest1","name":"morde-test-user"}"#.utf8), headers: [:])
        }
        if (method == "GET" && path == "/api/me/main-conversation") ||
            (method == "POST" && path == "/api/me/main-conversation/ensure") {
            return Response(status: 200, body: Data(#"{"status":"ready","conversation_id":"c1234567","version":1}"#.utf8), headers: [:])
        }
        if method == "GET", path == "/api/me/preferences" {
            return Response(status: 200, body: Data(#"{"assistant_name":"morde","selected_model_id":null,"default_host_id":null,"updated_at":null}"#.utf8), headers: [:])
        }
        if method == "GET", path == "/api/model-connections" {
            return Response(status: 200, body: Data(#"{"items":[{"id":"p1234567","shared":true,"checked_at":"2026-11-04T00:00:00Z"}]}"#.utf8), headers: [:])
        }
        if method == "GET", path == "/api/models" {
            return Response(status: 200, body: Data(#"{"items":[{"id":"p1234567","name":"Local fixture model","capabilities":{"text":true,"tools":true}}],"default_model_configured":true,"default_model_id":"p1234567","configuration_status":"ready"}"#.utf8), headers: [:])
        }
        if method == "GET", path == "/api/conversations" {
            return Response(status: 200, body: Data(#"{"items":[{"id":"c1234567","host_id":null,"title":"Local external wait fixture","is_main":true}],"next_cursor":null}"#.utf8), headers: [:])
        }
        if method == "GET", path == "/api/conversations/c1234567/messages" {
            if privacyTaskFixture {
                return Response(status: 200, body: Data(#"{"items":[{"id":"m0000201","conversation_id":"c1234567","sequence":1,"task_id":"q0000202","role":"user","content":"请处理这个本地测试任务","delivery_status":"applied","created_at":"2026-11-04T00:00:00Z"}],"next_cursor":null}"#.utf8), headers: [:])
            }
            if resultConfirmationFixture {
                return Response(status: 200, body: Data(#"{"items":[{"id":"m0000201","conversation_id":"c1234567","task_id":null,"role":"user","content":"Confirm the synthetic result.","status":"completed","created_at":"2026-11-04T00:00:00Z"},{"id":"m0000202","conversation_id":"c1234567","task_id":null,"related_task_id":"q0000202","role":"assistant","content":"The synthetic task is complete.","delivery_status":"applied","output_status":"completed","output_task_revision":1,"created_at":"2026-11-04T00:00:01Z"}],"next_cursor":null}"#.utf8), headers: [:])
            }
            return Response(status: 200, body: Data(#"{"items":[{"id":"m0000201","conversation_id":"c1234567","task_id":null,"role":"user","content":"Wait for the connector and demo workspace.","status":"completed","created_at":"2026-11-04T00:00:00Z"}],"next_cursor":null}"#.utf8), headers: [:])
        }
        if method == "GET", path == "/api/conversations/c1234567/tasks" || path == "/api/tasks" {
            if externalWaitTransitionFixture {
                recordExternalWaitTaskSnapshotRequest()
                let stage = currentExternalWaitStage()
                var items = [Self.externalWaitTask(stage: stage)]
                if stepWaitFixture { items.append(Self.stepWaitTask) }
                return Response(status: 200, body: Self.page(items), headers: [:])
            }
            if stepWaitFixture {
                return Response(status: 200, body: Self.page(Self.tasks + [Self.stepWaitTask]), headers: [:])
            }
            if privacyTaskFixture {
                let stage = currentPrivacyTaskStage()
                let items = path == "/api/tasks" || stage == 0 ? [Self.privacyTask(stage)] : []
                return Response(status: 200, body: Self.page(items), headers: [:])
            }
            if resultConfirmationFixture { return Response(status: 200, body: Self.page([Self.resultConfirmationTask]), headers: [:]) }
            return Response(status: 200, body: Self.page(Self.tasks), headers: [:])
        }
        if resultConfirmationFixture, method == "POST", path == "/api/conversation-result-confirmations" {
            confirmationLock.lock(); confirmationRequestCount += 1; confirmationLock.unlock()
            return Response(status: 204, body: Data(), headers: [:])
        }
        if resultConfirmationFixture, method == "GET", path == "/api/tasks/q0000202" {
            return Response(status: 200, body: Self.json(Self.resultConfirmationTask), headers: [:])
        }
        if privacyTaskFixture, method == "GET", path == "/api/tasks/q0000202" {
            return Response(status: 200, body: Self.json(Self.privacyTask(currentPrivacyTaskStage())), headers: [:])
        }
        if privacyTaskFixture, method == "GET", path == "/api/tasks/q0000202/events" {
            let stage = currentPrivacyTaskStage()
            let body = stage == 0 ? ": keep-alive\n\n" :
                "id: 8\nevent: task.status\ndata: {\"task_id\":\"q0000202\",\"sequence\":8,\"type\":\"task.status\",\"created_at\":\"2026-11-04T00:00:08Z\",\"payload\":{}}\n\n"
            return Response(status: 200, body: Data(body.utf8), headers: ["Content-Type": "text/event-stream"])
        }
        if externalWaitTransitionFixture, method == "GET", path == "/api/tasks/q0000201/events" {
            recordExternalWaitEventRequest()
            let body = currentExternalWaitStage() == 0 ? ": keep-alive\n\n" :
                "id: 5\nevent: task.status\ndata: {\"task_id\":\"q0000201\",\"sequence\":5,\"type\":\"task.status\",\"created_at\":\"2026-11-04T00:00:08Z\",\"payload\":{\"status\":\"queued\"}}\n\n"
            return Response(status: 200, body: Data(body.utf8), headers: ["Content-Type": "text/event-stream"])
        }
        if externalWaitTransitionFixture, method == "GET", path == "/api/tasks/q0000201" {
            recordExternalWaitTaskSnapshotRequest()
            return Response(status: 200, body: Self.json(Self.externalWaitTask(stage: currentExternalWaitStage())), headers: [:])
        }
        if stepWaitFixture, method == "GET", path == "/api/tasks/q0000203" {
            return Response(status: 200, body: Self.json(Self.stepWaitTask), headers: [:])
        }
        if method == "GET", let task = Self.tasks.first(where: { item in
            guard let id = item["id"] as? String else { return false }
            return path == "/api/tasks/\(id)"
        }) {
            return Response(status: 200, body: Self.json(task), headers: [:])
        }
        if method == "GET", path == "/api/hosts" || path == "/api/shared-hosts" ||
            path == "/api/workspaces" || path == "/api/notifications" || path == "/api/projects" {
            return Response(status: 200, body: emptyPage, headers: [:])
        }
        if method == "POST" {
            return Response(status: 202, body: Data("{}".utf8), headers: [:])
        }
        return Response(status: 200, body: emptyPage, headers: [:])
    }

    private static let tasks: [[String: Any]] = {
        let active: [String: Any] = [
            "id": "q0000201", "conversation_id": "c1234567", "host_id": NSNull(),
            "execution_location": "server", "workspace_id": NSNull(), "input_revision": NSNull(),
            "objective": "Task A coordinator", "status": "queued", "event_sequence": 4,
            "current_revision": 2, "desired_revision": 2, "current_revision_started": true,
            "current_step": "Waiting for the connector and workspace conditions",
            "waiting_reason": "external_conditions", "step_count": 0, "completed_step_count": 0,
            "external_wait": [
                "task_revision": 2, "wait_sequence": 17, "state": "active",
                "requirements": ["Connector authorization is restored", "The demo workspace is available"],
                "wake_event_types": ["connector_state_changed", "device_online", "external_confirmation",
                                     "resource_changed", "workspace_changed"],
                "recheck_at": "2030-04-05T06:07:08Z", "expires_at": "2030-04-06T06:07:08Z",
                "expiry_action": "pause",
            ],
            "updated_at": "2026-11-04T00:00:00Z",
        ]
        let stale: [String: Any] = [
            "id": "q0000202", "conversation_id": "c1234567", "host_id": NSNull(),
            "execution_location": "server", "workspace_id": NSNull(), "input_revision": NSNull(),
            "objective": "Task B research", "status": "queued", "event_sequence": 7,
            "current_revision": 1, "desired_revision": 1, "current_revision_started": true,
            "waiting_reason": "external_conditions", "step_count": 0, "completed_step_count": 0,
            "external_wait": [
                "task_revision": 0, "wait_sequence": 99, "state": "active",
                "requirements": ["MISMATCHED REVISION MUST STAY HIDDEN"],
                "wake_event_types": ["external_confirmation"], "recheck_at": NSNull(),
                "expires_at": "2030-04-06T06:07:08Z", "expiry_action": "resume",
            ],
            "updated_at": "2026-11-04T00:00:00Z",
        ]
        return [active, stale]
    }()

    private static func externalWaitTask(stage: Int) -> [String: Any] {
        var task = tasks[0]
        task["event_sequence"] = stage == 0 ? 4 : 5
        task["external_wait"] = [
            "task_revision": 2, "wait_sequence": 17, "state": stage == 0 ? "active" : "ready",
            "requirements": ["Connector authorization is restored", "The demo workspace is available"],
            "wake_event_types": ["connector_state_changed", "device_online", "external_confirmation",
                                 "resource_changed", "workspace_changed"],
            "recheck_at": "2030-04-05T06:07:08Z", "expires_at": "2030-04-06T06:07:08Z",
            "expiry_action": "pause",
        ]
        return task
    }

    private static let stepWaitTask: [String: Any] = [
        "id": "q0000203", "conversation_id": "c1234567", "host_id": NSNull(),
        "execution_location": "server", "workspace_id": NSNull(), "input_revision": NSNull(),
        "objective": "Wait for the synthetic connector status", "status": "queued", "event_sequence": 3,
        "current_revision": 1, "desired_revision": 1, "current_revision_started": true,
        "current_step": "Wait for connector authorization", "waiting_reason": "plan_step_waits", "step_count": 2,
        "completed_step_count": 1,
        "steps": [
            ["id": "s0000202", "sequence": 1, "kind": "agent", "status": "succeeded",
             "title": "Check the local connector", "summary": "The first step completed.",
             "created_at": "2026-11-04T00:00:01Z"],
            ["id": "s0000203", "sequence": 2, "kind": "wait", "status": "queued",
             "title": "Wait for connector authorization", "summary": "The step is waiting for the configured condition.",
             "created_at": "2026-11-04T00:00:02Z"],
        ],
        "artifacts": [], "updated_at": "2026-11-04T00:00:03Z",
    ]

    private static let resultConfirmationTask: [String: Any] = [
        "id": "q0000202", "owner_id": "u_localtest1", "initiator_id": "u_localtest1",
        "conversation_id": "c1234567", "host_id": NSNull(), "execution_location": "server",
        "workspace_id": NSNull(), "input_revision": NSNull(), "objective": "Synthetic result confirmation",
        "display_title": "Synthetic result confirmation", "status": "completed", "event_sequence": 7,
        "current_revision": 1, "desired_revision": 1, "current_revision_started": true,
        "result": "The synthetic task is complete.", "result_message_pending": false,
        "result_message_published": true,
        "outcome": ["version": 1, "state": "published", "task_revision": 1, "kind": "final",
                    "message_id": "m0000202", "confirmation": ["state": "pending", "confirmed_at": NSNull()]],
        "current_step": NSNull(), "waiting_reason": NSNull(), "step_count": 1,
        "completed_step_count": 1, "steps": [], "artifacts": [], "updated_at": "2026-11-04T00:00:02Z",
    ]

    private static func privacyTask(_ stage: Int) -> [String: Any] {
        let blocked = stage >= 2
        var task: [String: Any] = [
            "id": "q0000202", "owner_id": "u_localtest1", "initiator_id": "u_localtest1",
            "conversation_id": "c1234567", "host_id": NSNull(), "execution_location": "server",
            "objective": blocked ? "任务内容暂不可查看" : "Synthetic privacy task",
            "status": stage == 0 ? "running" : "completed", "event_sequence": stage == 0 ? 7 : stage == 1 ? 8 : 9,
            "current_revision": 1, "desired_revision": 1, "current_revision_started": true,
            "result_message_pending": !blocked, "result_message_published": false,
            "step_count": 0, "completed_step_count": 0, "updated_at": "2026-11-04T00:00:08Z",
        ]
        if blocked {
            task["conversation_delivery_blocked_reason"] = "privacy_context_blocked"
        } else {
            task["assistant_message"] = ["id": "m0000202", "conversation_id": "c1234567",
                "task_id": "q0000202", "role": "assistant", "content": "本地测试：旧的私密结果",
                "status": "interrupted", "task_revision": 1]
        }
        return task
    }
}

final class IOS03SimulatorAcceptanceUITests: XCTestCase {
    private var localPortalFixtureServer: IOS03ExternalWaitPortalFixture?

    override func tearDown() {
        localPortalFixtureServer?.stop()
        localPortalFixtureServer = nil
        super.tearDown()
    }

    private struct TaskActivityConfiguration {
        let origin: URL
        let username: String
        let password: String
        let taskID: String
        let objective: String
        let stepTitle: String
    }

    private struct TaskActivityFixtureConfiguration {
        let token: String
        let scenario: String
        let progressTitle: String
    }

    private struct TaskActivityBootstrap: Decodable {
        let username: String
        let password: String
        let activityToken: String

        enum CodingKeys: String, CodingKey {
            case username, password
            case activityToken = "activity_token"
        }
    }

    private struct TaskActivityFixtureRun: Decodable {
        let name: String
        let objective: String
        let stage: String
        let taskID: String?

        enum CodingKeys: String, CodingKey {
            case name, objective, stage
            case taskID = "task_id"
        }
    }

    private struct TaskActivityFixtureStatus: Decodable {
        let runs: [TaskActivityFixtureRun]
        let activeEventStreams: [String: [String: Int]]

        enum CodingKeys: String, CodingKey {
            case runs
            case activeEventStreams = "active_event_streams"
        }
    }

    private func openComputerFiles(_ app: XCUIApplication, hostID: String) {
        let host = app.buttons["morde.resources.host.open.\(hostID)"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()
        let workbench = app.descendants(matching: .any)["morde.computer.webview"]
        XCTAssertTrue(workbench.waitForExistence(timeout: 10))
        let files = workbench.buttons["文件"]
        XCTAssertTrue(files.waitForExistence(timeout: 20))
        files.tap()
        XCTAssertTrue(app.scrollViews["morde.workspace.files"].waitForExistence(timeout: 10))
    }

    func testLoginAndReadComputerResources() throws {
        guard let account = ProcessInfo.processInfo.environment["MORDE_IOS03_TEST_USER"],
              let password = ProcessInfo.processInfo.environment["MORDE_IOS03_TEST_PASSWORD"],
              let serverAddress = ProcessInfo.processInfo.environment["MORDE_IOS03_TEST_SERVER"] else {
            throw XCTSkip("Set local IOS-03 test credentials in the test action environment.")
        }

        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchArguments = ["-morde.server", serverAddress, "-AppleLanguages", "(zh-Hans)",
                              "-AppleLocale", "zh_CN"]
        app.launch()

        let accountField = app.textFields["morde.auth.username"]
        XCTAssertTrue(accountField.waitForExistence(timeout: 10))
        accountField.tap()
        accountField.typeText(account)

        let passwordField = app.secureTextFields["morde.auth.password"]
        passwordField.tap()
        passwordField.typeText(password)
        app.buttons["morde.auth.submit"].tap()

        let resources = app.buttons["morde.nav.tab.resources"]
        XCTAssertTrue(resources.waitForExistence(timeout: 20), "Sign-in should open the Morde navigation shell.")
        resources.tap()

        let resourceScroll = app.scrollViews["morde.resources.scroll"]
        XCTAssertTrue(resourceScroll.waitForExistence(timeout: 10))
        let hosts = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@",
                                                      "morde.resources.host.open."))
        let emptyState = app.descendants(matching: .any)["morde.resources.empty.cloudComputers"]
        let loadError = app.descendants(matching: .any)["morde.resources.loadError"]
        let loadCompleted = NSPredicate { _, _ in hosts.count > 0 || emptyState.exists || loadError.exists }
        let loadedExpectation = XCTNSPredicateExpectation(predicate: loadCompleted, object: app)
        XCTAssertEqual(XCTWaiter.wait(for: [loadedExpectation], timeout: 20), .completed,
                       "The cloud-computer list should resolve to rows or an explicit empty/error state.")
        XCTAssertFalse(loadError.exists, "Reading cloud-computer resources should not show a load error.")
        XCTAssertTrue(hosts.count > 0 || emptyState.exists,
                      "The signed-in account should show its cloud computers or the empty state.")
    }

    @MainActor
    func testTaskActivityShowsSharedPortalTask() throws {
        let configuration = try taskActivityConfiguration(loopbackOnly: false)
        let app = openTaskActivityDetail(configuration)
        let currentStep = app.descendants(matching: .any).matching(NSPredicate(
            format: "label CONTAINS %@", configuration.stepTitle
        )).firstMatch
        XCTAssertTrue(currentStep.waitForExistence(timeout: 20), "The same Task's persisted activity should appear on iOS.")
    }

    @MainActor
    func testRecoveryUnknownFromSharedLocalPortalIsVisibleOnNativeIOS() async throws {
        let (configuration, fixture, session) = try await localRecoveryUnknownTaskActivity()
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
        XCTAssertEqual(taskStatus.label, "操作结果待核对",
                       "A recovery result without a final answer must remain unknown, not failed or completed.")
        let unknownStep = app.descendants(matching: .any).matching(NSPredicate(
            format: "label CONTAINS %@", configuration.stepTitle
        )).firstMatch
        XCTAssertTrue(unknownStep.waitForExistence(timeout: 20),
                      "The current unknown work item should remain visible in the Task timeline.")
        XCTAssertFalse(app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.approve."
        )).firstMatch.exists, "An unresolved recovery result is not an approval request.")

        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.chat"].tap()
        let recoveryStatus = app.staticTexts["morde.chat.message.taskRecovery.status.\(configuration.taskID)"]
        XCTAssertTrue(recoveryStatus.waitForExistence(timeout: 20),
                      "The original user message should explain that no final answer was returned.")
        XCTAssertTrue(recoveryStatus.label.contains("尚未返回最终答复"))
        XCTAssertTrue(recoveryStatus.label.contains("结果未确认"))
        let lastWork = app.staticTexts["morde.chat.message.taskRecovery.lastWork.\(configuration.taskID)"]
        XCTAssertTrue(lastWork.waitForExistence(timeout: 10))
        XCTAssertTrue(lastWork.label.contains("合成文字处理完成"),
                      "The recovery card should show the persisted last successful work item.")
        XCTAssertFalse(app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.chat.message.retry-processing."
        )).firstMatch.exists, "A Task-linked unknown result must not expose message-route retry.")

        XCTAssertFalse(app.buttons["morde.chat.message.taskRecovery.open.\(configuration.taskID)"].exists,
                       "Recovery details are opened from the independent task list, not from a chat message.")
        app.buttons["morde.nav.tab.tasks"].tap()
        let taskRow = app.buttons["morde.tasks.row.\(configuration.taskID)"]
        XCTAssertTrue(taskRow.waitForExistence(timeout: 15),
                      "The unresolved Task should remain available in the task list.")
        taskRow.tap()
        XCTAssertTrue(app.staticTexts["morde.task.originalObjective"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["morde.task.originalObjective"].label.hasPrefix("跨端活动验收"),
                      "The independent task list must open the same shared Task.")
        let openedTaskStatus = app.staticTexts["morde.task.status"]
        XCTAssertTrue(openedTaskStatus.waitForExistence(timeout: 10))
        XCTAssertTrue(openedTaskStatus.label.contains("操作结果待核对"))
        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.chat"].tap()
        XCTAssertTrue(recoveryStatus.waitForExistence(timeout: 10),
                      "Opening task details must not replace the selected conversation.")

        let verifyRequest = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/verify/recovery-unknown", method: "GET")
        XCTAssertEqual(verifyRequest.1.statusCode, 200,
                       "The local fixture should confirm that both real clients read the same Task state.")
    }

    @MainActor
    func testApprovalWaitingFromSharedLocalPortalIsVisibleOnNativeIOS() async throws {
        let (configuration, fixture, session) = try await localApprovalTaskActivity()
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(taskStatus.label.contains("等你审批"),
                      "An approval-waiting Task must remain waiting rather than appear failed.")
        XCTAssertFalse(taskStatus.label.contains("失败"))

        let approvalTitle = app.staticTexts["确认合成测试操作"]
        XCTAssertTrue(approvalTitle.waitForExistence(timeout: 10))
        let approvalObject = app.staticTexts["morde.task.approval.object"]
        XCTAssertTrue(approvalObject.waitForExistence(timeout: 10))
        XCTAssertEqual(approvalObject.label, "本地合成资源")
        XCTAssertTrue(app.staticTexts["此测试任务需要用户授权后继续。"].exists)

        let approve = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.approve."
        )).firstMatch
        let reject = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.reject."
        )).firstMatch
        XCTAssertTrue(approve.exists, "The pending synthetic approval should expose its approve action.")
        XCTAssertTrue(reject.exists, "The pending synthetic approval should expose its reject action.")

        let verifyRequest = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/verify/approval", method: "GET")
        XCTAssertEqual(verifyRequest.1.statusCode, 200,
                       "The local fixture should confirm matching PC and iOS reads of the approval wait.")
    }

    @MainActor
    func testIOSApprovalRevocationRemovesStaleActionsFromNativeTask() async throws {
        let (configuration, fixture, session) = try await localApprovalTaskActivity(scenario: "approval-revoked")
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(taskStatus.label.contains("等你审批"), taskStatus.label)
        let approve = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.approve."
        )).firstMatch
        let reject = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.reject."
        )).firstMatch
        XCTAssertTrue(approve.waitForExistence(timeout: 10))
        XCTAssertTrue(reject.exists)

        try await waitForTaskActivityWatcher(configuration: configuration, fixture: fixture,
                                             session: session, expectedStage: "waiting_user")
        let (_, revokeResponse) = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/advance/approval-revoked/revoke", method: "POST")
        XCTAssertEqual(revokeResponse.statusCode, 204,
                       "The local fixture should revoke execution authorization while approval is pending.")

        let approveRemoved = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                       object: approve)
        let rejectRemoved = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                      object: reject)
        XCTAssertEqual(XCTWaiter.wait(for: [approveRemoved, rejectRemoved], timeout: 30), .completed,
                       "Once the pending approval is cancelled, neither decision may remain available.")
    }

    @MainActor
    func testIOSSharedHostGrantRevocationRemovesStaleApprovalActions() async throws {
        let (configuration, fixture, session) = try await localApprovalTaskActivity(scenario: "approval-host-member-revoked")
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(taskStatus.label.contains("等你审批"), taskStatus.label)
        let approve = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.approve."
        )).firstMatch
        let reject = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.reject."
        )).firstMatch
        XCTAssertTrue(approve.waitForExistence(timeout: 10))
        XCTAssertTrue(reject.exists)

        try await waitForTaskActivityWatcher(configuration: configuration, fixture: fixture,
                                             session: session, expectedStage: "waiting_user")
        let (_, revokeResponse) = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/advance/approval-host-member-revoked/revoke", method: "POST")
        XCTAssertEqual(revokeResponse.statusCode, 204,
                       "The local PostgreSQL fixture should revoke the shared Host grant while approval is pending.")

        let approveRemoved = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                       object: approve)
        let rejectRemoved = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                      object: reject)
        XCTAssertEqual(XCTWaiter.wait(for: [approveRemoved, rejectRemoved], timeout: 30), .completed,
                       "After shared Host access is revoked, neither stale approval decision may remain available.")
        let stopping = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "exists == true AND (label CONTAINS %@ OR label CONTAINS %@)", "正在停止", "已取消"),
            object: taskStatus)
        XCTAssertEqual(XCTWaiter.wait(for: [stopping], timeout: 20), .completed,
                       "The same Task must display its authorized stopping state after the shared Host grant is revoked.")
        XCTAssertFalse(taskStatus.label.contains("等你审批"),
                       "A Task fenced by Host grant revocation must stop showing the approval wait.")
        XCTAssertFalse(taskStatus.label.contains("完成"),
                       "Revocation must not make the Task appear complete.")

        let verifyRequest = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/verify/approval-host-member-revoked", method: "GET")
        XCTAssertEqual(verifyRequest.1.statusCode, 200,
                       "The fixture should verify that PC and iOS read the same Host-revoked Task state.")
    }

    @MainActor
    func testIOSApprovalResumesTheSameTaskAndPCReadsItsCompletedState() async throws {
        let (configuration, fixture, session) = try await localApprovalTaskActivity(scenario: "approval-resume")
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(taskStatus.label.contains("等你审批"), taskStatus.label)
        let approve = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.task.approval.approve."
        )).firstMatch
        XCTAssertTrue(approve.waitForExistence(timeout: 10))
        approve.tap()

        let completedStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(completedStatus.waitForExistence(timeout: 20))
        let completed = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label CONTAINS %@", "已完成"), object: completedStatus)
        XCTAssertEqual(XCTWaiter.wait(for: [completed], timeout: 40), .completed,
                       "The approved Task should resume and finish on the server.")

        var verified = false
        for _ in 0..<60 {
            let verifyRequest = try await taskActivityFixtureRequest(
                configuration: configuration, fixture: fixture, session: session,
                path: "/__morde_fixture/verify/approval-resume", method: "GET")
            if verifyRequest.1.statusCode == 200 {
                verified = true
                break
            }
            XCTAssertEqual(verifyRequest.1.statusCode, 409,
                           "The fixture should wait only for PC to read the same completed Task.")
            try await Task.sleep(nanoseconds: 500_000_000)
        }
        XCTAssertTrue(verified,
                      "The local fixture should confirm that PC and iOS both read the same completed Task.")
    }

    @MainActor
    func testPCApprovedTaskIsVisibleAsCompletedOnNativeIOS() async throws {
        let (configuration, fixture, session) = try await localApprovalTaskActivity(
            scenario: "approval-resume", expectedStage: "completed")
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let completedStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(completedStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(completedStatus.label.contains("已完成"), completedStatus.label)

        let verifyRequest = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/verify/approval-resume", method: "GET")
        XCTAssertEqual(verifyRequest.1.statusCode, 200,
                       "The local fixture should confirm that PC and iOS read the same completed Task.")
    }

    @MainActor
    func testInterruptedAssistantMessageFromSharedLocalPortalIsVisibleOnNativeIOS() async throws {
        let (configuration, fixture, session, _) = try await localInterruptedTaskActivity()
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
        let visibleStopStates = ["正在停止，等待服务端确认", "停止请求已处理，等待任务状态更新",
                                 "停止状态待确认", "已取消"]
        XCTAssertTrue(visibleStopStates.contains(taskStatus.label),
                      "The same Task should show its accepted stop or cancelled state, not a completed result. Got: \(taskStatus.label)")

        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.chat"].tap()
        let transcript = app.scrollViews["morde.chat.transcript"]
        XCTAssertTrue(transcript.waitForExistence(timeout: 20))

        let expectedPartialReply = "跨端活动验收：流式回复第一段"
        let partialReplies = app.staticTexts.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND label CONTAINS %@",
            "morde.chat.message.content.", expectedPartialReply
        ))
        let partialReply = partialReplies.firstMatch
        for _ in 0..<4 where !partialReply.exists {
            transcript.swipeUp()
            _ = partialReply.waitForExistence(timeout: 3)
        }
        XCTAssertTrue(partialReply.waitForExistence(timeout: 20),
                      "The interrupted assistant message should retain its partial text in the same conversation.")
        XCTAssertEqual(partialReply.label, expectedPartialReply,
                       "The saved assistant message should contain only the text emitted before PC cancellation.")
        XCTAssertTrue(partialReply.identifier.hasPrefix("morde.chat.message.content."),
                      "The partial reply should be rendered from its persisted conversation message.")
        XCTAssertTrue(app.staticTexts["回复已中断"].waitForExistence(timeout: 10),
                      "The persisted assistant message should clearly show that generation was interrupted.")

        let verifyRequest = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/verify/interrupted", method: "GET")
        XCTAssertEqual(verifyRequest.1.statusCode, 200,
                       "The local fixture should confirm that PC and native iOS read the same Task and interrupted message.")
    }

    @MainActor
    func testInterruptedAssistantMessageCancelledFromNativeIOSIsVisibleOnPC() async throws {
        let (configuration, fixture, session, initialStage) = try await localInterruptedTaskActivity(expectedStage: nil)
        defer { session.invalidateAndCancel() }

        let app = openTaskActivityDetail(configuration, expectedObjectivePrefix: "跨端活动验收")
        defer { app.terminate() }

        let expectedPartialReply = "跨端活动验收：流式回复第一段"
        let partialReplies = app.staticTexts.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND label CONTAINS %@",
            "morde.chat.message.content.", expectedPartialReply
        ))
        let partialReply = partialReplies.firstMatch
        if initialStage == "streaming" {
            app.buttons["morde.task.back"].tap()
            app.buttons["morde.nav.tab.chat"].tap()
            let transcript = app.scrollViews["morde.chat.transcript"]
            XCTAssertTrue(transcript.waitForExistence(timeout: 20))
            for _ in 0..<4 where !partialReply.exists {
                transcript.swipeUp()
                _ = partialReply.waitForExistence(timeout: 3)
            }
            XCTAssertTrue(partialReply.waitForExistence(timeout: 20),
                          "The active assistant stream should show the text already emitted by the shared Task.")
            XCTAssertEqual(partialReply.label, expectedPartialReply)

            let openTaskDetails = app.buttons["morde.taskDetail.open"]
            XCTAssertTrue(openTaskDetails.waitForExistence(timeout: 15),
                          "The conversation should expose the same running Task's native detail view.")
            openTaskDetails.tap()
            let cancelTask = app.buttons["morde.task.action.cancel"]
            XCTAssertTrue(cancelTask.waitForExistence(timeout: 15),
                          "The native Task detail should expose cancellation for the running Task.")
            cancelTask.tap()
            let confirmCancel = app.buttons.matching(NSPredicate(format: "label == %@", "取消任务"))
                .element(boundBy: 1)
            XCTAssertTrue(confirmCancel.waitForExistence(timeout: 5),
                          "iOS should require explicit confirmation before cancelling the Task.")
            confirmCancel.tap()

            let interruptDeadline = Date().addingTimeInterval(30)
            var interruptedRun: TaskActivityFixtureRun?
            while Date() < interruptDeadline {
                let status = try await taskActivityFixtureStatus(configuration: configuration, fixture: fixture,
                                                                  session: session)
                if let run = status.runs.first(where: { $0.name == "interrupted" }),
                   run.taskID == configuration.taskID, run.stage == "interrupted" {
                    interruptedRun = run
                    break
                }
                try await Task.sleep(nanoseconds: 300_000_000)
            }
            XCTAssertNotNil(interruptedRun,
                            "The loopback service should persist the native iOS stop request as an interrupted stream.")

            let taskStatus = app.staticTexts["morde.task.status"]
            XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
            let visibleStopStates = ["正在停止，等待服务端确认", "停止请求已处理，等待任务状态更新",
                                     "停止状态待确认", "已取消"]
            XCTAssertTrue(visibleStopStates.contains(where: { taskStatus.label.hasPrefix($0) }),
                          "iOS should show the accepted stop state rather than a completed result. Got: \(taskStatus.label)")
            app.buttons["morde.task.back"].tap()
        } else {
            let taskStatus = app.staticTexts["morde.taskDynamics.status"]
            XCTAssertTrue(taskStatus.waitForExistence(timeout: 20))
            let visibleStopStates = ["正在停止，等待服务端确认", "停止请求已处理，等待任务状态更新",
                                     "停止状态待确认", "已取消"]
            XCTAssertTrue(visibleStopStates.contains(where: { taskStatus.label.hasPrefix($0) }),
                          "The interrupted Task should show its accepted stop state. Got: \(taskStatus.label)")
            app.buttons["morde.task.back"].tap()
        }

        app.buttons["morde.nav.tab.chat"].tap()
        let refreshedTranscript = app.scrollViews["morde.chat.transcript"]
        XCTAssertTrue(refreshedTranscript.waitForExistence(timeout: 20))
        for _ in 0..<4 where !partialReply.exists {
            refreshedTranscript.swipeUp()
            _ = partialReply.waitForExistence(timeout: 3)
        }
        XCTAssertTrue(partialReply.waitForExistence(timeout: 20),
                      "The interrupted assistant message should remain visible after returning to the conversation.")
        XCTAssertEqual(partialReply.label, expectedPartialReply,
                       "The native stop must preserve the exact already displayed prefix.")
        XCTAssertTrue(app.staticTexts["回复已中断"].waitForExistence(timeout: 10),
                      "The native client should label the saved partial assistant reply as interrupted.")

        let verifyRequest = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/verify/interrupted", method: "GET")
        XCTAssertEqual(verifyRequest.1.statusCode, 200,
                       "The local fixture should confirm that PC and native iOS read the same interrupted Task and message.")
    }

    @MainActor
    func testTaskActivityShowsLiveProgressFromLocalPortalSSE() async throws {
        let configuration = try taskActivityConfiguration(loopbackOnly: false)
        let fixture = try taskActivityFixtureConfiguration(stepTitle: configuration.stepTitle)
        let app = openTaskActivityDetail(configuration)

        let existingStep = app.descendants(matching: .any).matching(NSPredicate(
            format: "label CONTAINS %@", configuration.stepTitle
        )).firstMatch
        XCTAssertTrue(existingStep.waitForExistence(timeout: 20),
                      "The seeded Task step should be visible before advancing the fixture.")

        let liveWorkItemQuery = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND label CONTAINS %@",
            "morde.taskDynamics.workItem.", fixture.progressTitle
        ))
        let liveStepQuery = app.staticTexts.matching(NSPredicate(
            format: "label == %@", fixture.progressTitle
        ))
        guard !liveWorkItemQuery.firstMatch.exists else {
            XCTFail("The fixture progress event must be new for this Task.")
            return
        }

        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 8
        let fixtureSession = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        defer { fixtureSession.invalidateAndCancel() }

        try await waitForTaskActivityWatcher(configuration: configuration, fixture: fixture,
                                             session: fixtureSession)
        try await advanceTaskActivityFixture(configuration: configuration, fixture: fixture,
                                             session: fixtureSession)

        XCTAssertTrue(liveWorkItemQuery.firstMatch.waitForExistence(timeout: 30),
                      "The new work item should appear in the native task detail after the SSE update.")
        XCTAssertTrue(liveStepQuery.firstMatch.waitForExistence(timeout: 30),
                      "The event snapshot should update the native Task step list.")
    }

    @MainActor
    func testTaskActivitySSEReconnectsWithoutLosingHistoryOrRegressingCursor() async throws {
        let configuration = try taskActivityConfiguration(loopbackOnly: true)
        let fixture = try taskActivityFixtureConfiguration(stepTitle: configuration.stepTitle)
        guard fixture.scenario == "stream", configuration.objective == "跨端活动验收：流式" else {
            XCTFail("The reconnect acceptance test requires the real local Portal stream Task fixture.")
            return
        }

        let app = openTaskActivityDetail(configuration)
        let existingStep = app.staticTexts.matching(NSPredicate(
            format: "label == %@", configuration.stepTitle
        )).firstMatch
        XCTAssertTrue(existingStep.waitForExistence(timeout: 20),
                      "The persisted Task step should be visible before the SSE disconnect.")

        let liveWorkItemQuery = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND label CONTAINS %@",
            "morde.taskDynamics.workItem.", fixture.progressTitle
        ))
        let liveStepQuery = app.staticTexts.matching(NSPredicate(
            format: "label == %@", fixture.progressTitle
        ))
        XCTAssertFalse(liveWorkItemQuery.firstMatch.exists,
                       "The progress work item must be new so it can be checked after reconnection.")

        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 8
        let fixtureSession = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        defer { fixtureSession.invalidateAndCancel() }
        defer { app.terminate() }

        try await waitForTaskActivityWatcher(configuration: configuration, fixture: fixture,
                                             session: fixtureSession)
        try await advanceTaskActivityFixture(configuration: configuration, fixture: fixture,
                                             session: fixtureSession)
        XCTAssertTrue(liveWorkItemQuery.firstMatch.waitForExistence(timeout: 30),
                      "The progress work item should appear before the fixture disconnects both clients.")
        XCTAssertTrue(liveStepQuery.firstMatch.waitForExistence(timeout: 30),
                      "The persisted progress step should be visible before the fixture disconnects both clients.")

        try await waitForTaskActivityWatchers(configuration: configuration, fixture: fixture,
                                              session: fixtureSession, expectedClients: ["browser", "ios"])
        try await disconnectTaskActivityFixture(configuration: configuration, fixture: fixture,
                                                session: fixtureSession)
        try await waitForTaskActivityReconnectVerification(configuration: configuration, fixture: fixture,
                                                           session: fixtureSession)
        try await waitForTaskActivityWatchers(configuration: configuration, fixture: fixture,
                                              session: fixtureSession, expectedClients: ["browser", "ios"])

        XCTAssertTrue(liveWorkItemQuery.firstMatch.waitForExistence(timeout: 5),
                      "The progress work item must remain visible after both clients reconnect.")
        XCTAssertTrue(liveStepQuery.firstMatch.waitForExistence(timeout: 5),
                      "The Task step snapshot must retain the record after both clients reconnect.")
        XCTAssertTrue(existingStep.waitForExistence(timeout: 5),
                      "An older Task record must remain visible after SSE reconnection.")
    }

    @MainActor
    func testE02ReadsExistingPCConversationWithoutSending() throws {
        let environment = ProcessInfo.processInfo.environment
        let checksMainConversation = environment["MORDE_E02_MAIN_CONVERSATION"] == "1"
        guard let username = environment["MORDE_E02_TEST_USERNAME"], !username.isEmpty,
              let password = environment["MORDE_E02_TEST_PASSWORD"], !password.isEmpty,
              (checksMainConversation || !(environment["MORDE_E02_CONVERSATION_ID"] ?? "").isEmpty),
              let expectedText = environment["MORDE_E02_EXPECTED_TEXT"], !expectedText.isEmpty,
              let configuredOrigin = environment["MORDE_E02_PORTAL_ORIGIN"],
              var components = URLComponents(string: configuredOrigin),
              components.scheme?.lowercased() == "https",
              components.host?.lowercased() == "portal.120.25.178.93.sslip.io",
              components.port == nil || components.port == 443,
              components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil,
              components.path.isEmpty || components.path == "/" else {
            throw XCTSkip("Set E-02 test credentials, the target Portal origin, conversation, and expected text.")
        }
        components.path = ""
        guard let portalOrigin = components.string else {
            throw XCTSkip("The E-02 Portal origin is invalid.")
        }

        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchArguments = ["-morde.server", portalOrigin]
        app.launch()

        let usernameField = app.textFields["morde.auth.username"]
        let authenticatedMenu = app.buttons["morde.nav.menu"]
        let authenticationGate = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier == %@ OR identifier == %@", "morde.auth.username", "morde.nav.menu"
        )).firstMatch
        XCTAssertTrue(authenticationGate.waitForExistence(timeout: 20),
                      "The app should show the configured Portal sign-in screen or an authenticated session.")
        if usernameField.exists {
            usernameField.tap()
            usernameField.typeText(username)
            let passwordField = app.secureTextFields["morde.auth.password"]
            XCTAssertTrue(passwordField.waitForExistence(timeout: 5))
            passwordField.tap()
            passwordField.typeText(password)
            app.buttons["morde.auth.submit"].tap()
        } else {
            XCTAssertTrue(authenticatedMenu.exists,
                          "An existing authenticated session should still expose native chat navigation.")
        }

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 40),
                      "The native client should finish sign-in and open chat.")
        let menu = app.buttons["morde.nav.menu"]
        XCTAssertTrue(menu.waitForExistence(timeout: 10))
        menu.tap()
        if checksMainConversation {
            let mainConversation = app.buttons["morde.nav.drawer.chat"]
            XCTAssertTrue(mainConversation.waitForExistence(timeout: 30),
                          "The signed-in account should expose its primary chat route in the drawer.")
            mainConversation.tap()
        } else {
            let conversationID = environment["MORDE_E02_CONVERSATION_ID"]!
            let conversation = app.buttons["morde.nav.drawer.conversation-\(conversationID)"]
            XCTAssertTrue(conversation.waitForExistence(timeout: 30),
                          "The PC conversation should be available in the same account's native conversation list.")
            conversation.tap()
        }

        let existingMessages = app.staticTexts.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND label CONTAINS %@",
            "morde.chat.message.content.", expectedText
        ))
        let existingMessage = existingMessages.firstMatch
        let transcript = app.scrollViews["morde.chat.transcript"]
        XCTAssertTrue(transcript.waitForExistence(timeout: 15),
                      "The native client should expose the selected conversation transcript.")
        _ = existingMessage.waitForExistence(timeout: 5)
        for _ in 0..<8 where !existingMessage.exists {
            transcript.swipeDown()
            if existingMessage.waitForExistence(timeout: 1) { break }
            let loadEarlier = app.buttons["morde.chat.messages.loadEarlier"]
            if loadEarlier.isHittable {
                loadEarlier.tap()
                _ = existingMessage.waitForExistence(timeout: 5)
            }
        }
        XCTAssertTrue(existingMessage.waitForExistence(timeout: 40),
                      "The PC message should load into the native client's conversation history.")
        XCTAssertEqual(existingMessages.count, 1,
                       "The same PC message should appear only once in the native history.")
        XCTAssertTrue(existingMessage.label.contains(expectedText),
                      "The native client should render the expected text from the persisted PC message.")
        XCTAssertTrue(composer.exists)
        XCTAssertEqual(composer.value as? String, composer.placeholderValue,
                       "The read-only cross-client check must leave the composer empty.")
    }

    @MainActor
    func testC10PortalMessagePersistsAcrossAppRestart() async throws {
        guard let username = ProcessInfo.processInfo.environment["MORDE_C10_TEST_USERNAME"],
              !username.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              let password = ProcessInfo.processInfo.environment["MORDE_C10_TEST_PASSWORD"],
              !password.isEmpty else {
            throw XCTSkip("Set MORDE_C10_TEST_USERNAME and MORDE_C10_TEST_PASSWORD for the local Portal acceptance test.")
        }

        let configuredPortalOrigin = ProcessInfo.processInfo.environment["MORDE_C10_PORTAL_ORIGIN"]
        let portalOrigin: String
        if let configuredPortalOrigin {
            guard configuredPortalOrigin == configuredPortalOrigin.trimmingCharacters(in: .whitespacesAndNewlines),
                  var components = URLComponents(string: Self.repairLoopbackSchemeSeparator(configuredPortalOrigin)),
                  let scheme = components.scheme?.lowercased(), ["http", "https"].contains(scheme),
                  let host = components.host?.lowercased(), ["127.0.0.1", "localhost"].contains(host),
                  components.user == nil, components.password == nil,
                  components.query == nil, components.fragment == nil,
                  components.path.isEmpty || components.path == "/",
                  components.port.map({ (1...65_535).contains($0) }) ?? true,
                  components.url != nil else {
                XCTFail("MORDE_C10_PORTAL_ORIGIN must be an http(s) origin on 127.0.0.1 or localhost.")
                return
            }
            components.scheme = scheme
            components.host = host
            components.path = ""
            portalOrigin = components.string!
        } else {
            portalOrigin = "http://127.0.0.1:24131"
        }
        let offlineRetryAcceptance = ProcessInfo.processInfo.environment["MORDE_C10_OFFLINE_RETRY"] == "1"
        let serverArguments = ["-morde.server", portalOrigin]
        let portalBaseURL = URL(string: portalOrigin)!
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 30
        let portalSession = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        defer { portalSession.invalidateAndCancel() }

        func portalJSON(_ path: String, method: String = "GET", bearerCredential: String? = nil,
                        headers: [String: String] = [:], requestBody: [String: Any]? = nil,
                        expectedStatus: Int = 200) async throws -> [String: Any] {
            guard let url = URL(string: path, relativeTo: portalBaseURL)?.absoluteURL else {
                XCTFail("Could not construct the local Portal API URL.")
                return [:]
            }
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.httpShouldHandleCookies = false
            request.cachePolicy = .reloadIgnoringLocalCacheData
            request.setValue("application/json", forHTTPHeaderField: "Accept")
            if let bearerCredential {
                request.setValue("Bearer \(bearerCredential)", forHTTPHeaderField: "Authorization")
            }
            for (name, value) in headers {
                request.setValue(value, forHTTPHeaderField: name)
            }
            if let requestBody {
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
                request.httpBody = try JSONSerialization.data(withJSONObject: requestBody)
            }

            let (data, response) = try await portalSession.data(for: request)
            guard let httpResponse = response as? HTTPURLResponse else {
                XCTFail("The local Portal API did not return an HTTP response.")
                return [:]
            }
            guard httpResponse.statusCode == expectedStatus else {
                XCTFail("Portal API \(method) \(path) returned HTTP \(httpResponse.statusCode); expected \(expectedStatus).")
                return [:]
            }
            guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                XCTFail("The local Portal API response was not a JSON object.")
                return [:]
            }
            return object
        }

        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchArguments = offlineRetryAcceptance
            ? serverArguments + ["-morde.portalMessageTransportFailureFixture",
                                 "-morde.portalMessageTransportFailureOrigin", portalOrigin]
            : serverArguments
        app.launch()

        let usernameField = app.textFields["morde.auth.username"]
        let authenticationGate = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier == %@ OR identifier == %@", "morde.auth.username", "morde.nav.menu")).firstMatch
        XCTAssertTrue(authenticationGate.waitForExistence(timeout: 20),
                      "The Portal app should show either sign-in or its authenticated route.")
        if app.buttons["morde.nav.menu"].exists {
            signOutCurrentMordeAccount(app)
        }

        XCTAssertTrue(usernameField.waitForExistence(timeout: 15), "The real Portal sign-in form should be visible.")
        usernameField.tap()
        if let currentUsername = usernameField.value as? String,
           currentUsername != usernameField.placeholderValue {
            usernameField.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: currentUsername.count))
        }
        usernameField.typeText(username)
        let passwordField = app.secureTextFields["morde.auth.password"]
        passwordField.tap()
        passwordField.typeText(password)
        app.buttons["morde.auth.submit"].tap()

        let chatComposer = app.textFields["morde.chat.composer"]
        let chatTab = app.buttons["morde.nav.tab.chat"]
        if !chatComposer.waitForExistence(timeout: 5), chatTab.waitForExistence(timeout: 10) {
            chatTab.tap()
        }
        XCTAssertTrue(chatComposer.waitForExistence(timeout: 30),
                      "Real Portal login should open the authenticated chat composer.")

        if let expectedExistingMessage = ProcessInfo.processInfo.environment["MORDE_C10_EXPECTED_EXISTING_MESSAGE"] {
            let existingMessage = app.staticTexts.matching(NSPredicate(format: "label == %@", expectedExistingMessage))
            XCTAssertTrue(existingMessage.firstMatch.waitForExistence(timeout: 30),
                          "The iOS client should load a message already sent from the same account's PC client.")
            XCTAssertEqual(existingMessage.count, 1,
                           "A message sent from the same account's PC client should appear once on iOS.")
        }

        let marker = "C10-Portal-\(UUID().uuidString)"
        let messageText = ProcessInfo.processInfo.environment["MORDE_C10_MESSAGE_TEXT"]
            ?? "\(marker) Create a new task to reply with a short acknowledgment."
        let composer = app.textFields["morde.chat.composer"]
        composer.tap()
        composer.typeText(messageText)
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 20), .completed,
                       "The Portal composer should enable sending the unique marker.")
        send.tap()

        let messageContents = app.staticTexts.matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.chat.message.content."))
        let sentMessageQuery = app.staticTexts.matching(NSPredicate(format: "label == %@", messageText))
        XCTAssertTrue(sentMessageQuery.firstMatch.waitForExistence(timeout: 30),
                      "The submitted marker should appear in the Portal conversation.")
        XCTAssertEqual(sentMessageQuery.count, 1, "The submitted marker should appear only once before restart.")

        let contentIdentifierPrefix = "morde.chat.message.content."
        let sentMessage = sentMessageQuery.firstMatch
        guard sentMessage.identifier.hasPrefix(contentIdentifierPrefix) else {
            XCTFail("The persisted message should expose its client message ID.")
            return
        }
        let clientMessageID = String(sentMessage.identifier.dropFirst(contentIdentifierPrefix.count))

        if offlineRetryAcceptance {
            XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 15))
            XCTAssertFalse(app.staticTexts["已发送"].exists)
            var retryStatus = try await portalJSON("/__morde_fixture/message-receipt-retry-status")
            XCTAssertEqual(retryStatus["client_offline_before_retry"] as? Bool, true)
            XCTAssertEqual(retryStatus["client_message_id"] as? String, "")
            XCTAssertEqual(retryStatus["post_attempts"] as? Int, 0)
            XCTAssertEqual(retryStatus["server_accepted"] as? Bool, false)

            app.terminate()
            app.launchArguments = serverArguments
            app.launch()
            XCTAssertTrue(app.textFields["morde.chat.composer"].waitForExistence(timeout: 40))
            XCTAssertTrue(app.staticTexts["morde.chat.message.content.\(clientMessageID)"].waitForExistence(timeout: 40))
            XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 10))
            retryStatus = try await portalJSON("/__morde_fixture/message-receipt-retry-status")
            XCTAssertEqual(retryStatus["post_attempts"] as? Int, 0,
                           "Restart and connectivity restoration must not resubmit the uncertain message.")
            XCTAssertFalse(app.staticTexts["已发送"].exists)

            let retry = app.buttons.matching(NSPredicate(
                format: "identifier BEGINSWITH %@", "morde.chat.message.retry.")).firstMatch
            XCTAssertTrue(retry.waitForExistence(timeout: 10))
            retry.tap()
            let sentStatus = app.staticTexts["morde.chat.message.status.\(clientMessageID)"]
            let accepted = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", "已发送"),
                                                       object: sentStatus)
            XCTAssertEqual(XCTWaiter.wait(for: [accepted], timeout: 40), .completed)
            XCTAssertEqual(app.staticTexts.matching(identifier:
                "morde.chat.message.content.\(clientMessageID)").count, 1,
                "The original user message should render once; its text may also appear in the result evidence.")
            retryStatus = try await portalJSON("/__morde_fixture/message-receipt-retry-status")
            XCTAssertEqual(retryStatus["post_attempts"] as? Int, 1,
                           "Only the explicit retry should reach the Portal after the offline send.")
            XCTAssertEqual(retryStatus["client_message_id"] as? String, clientMessageID)
            XCTAssertEqual(retryStatus["first_attempt_rejected"] as? Bool, false)
            XCTAssertEqual(retryStatus["first_response_lost"] as? Bool, false)
            XCTAssertEqual(retryStatus["server_accepted"] as? Bool, true)
            XCTAssertGreaterThan(retryStatus["reconciliation_checks"] as? Int ?? 0, 0)
            return
        }

        app.terminate()
        XCTAssertEqual(app.state, .notRunning, "The app should stay closed while the Portal finishes processing the message.")
        try await Task.sleep(nanoseconds: 15_000_000_000)

        let capabilities = try await portalJSON("/api/capabilities")
        guard let serviceInstanceID = capabilities["service_instance_id"] as? String,
              let supportedFeatures = capabilities["supported_features"] as? [String],
              ["ordered_client_login", "available_models", "task_api", "conversation_auto_routing_v1"]
                .allSatisfy({ supportedFeatures.contains($0) }) else {
            XCTFail("The local Portal must advertise ordered login, available models, Task API, and conversation auto-routing.")
            return
        }

        let peerClientInstanceID = UUID().uuidString.lowercased()
        let peerLogin = try await portalJSON("/api/auth/client-login", method: "POST",
            headers: ["Idempotency-Key": UUID().uuidString],
            requestBody: [
                "name": username,
                "password": password,
                "platform": "ios",
                "display_name": "C10 second simulator client \(peerClientInstanceID.prefix(8))",
                "client_instance_id": peerClientInstanceID,
                "attempt_generation": 1,
            ])
        guard let peerCredential = peerLogin["client_credential"] as? String,
              let user = peerLogin["user"] as? [String: Any],
              let actorID = user["id"] as? String,
              !peerCredential.isEmpty, !actorID.isEmpty else {
            XCTFail("Ordered login should return a second installation credential for the same Portal account.")
            return
        }

        let scopedHeaders = [
            "X-Morde-Actor-ID": actorID,
            "X-Morde-Service-Instance-ID": serviceInstanceID,
        ]
        let mainConversation = try await portalJSON("/api/me/main-conversation", bearerCredential: peerCredential)
        guard mainConversation["status"] as? String == "ready",
              let conversationID = mainConversation["conversation_id"] as? String,
              !conversationID.isEmpty else {
            XCTFail("The second Portal installation should read the same ready main conversation.")
            return
        }

        let availableModels = try await portalJSON("/api/available-models", bearerCredential: peerCredential)
        let availableModelIDs = Set((availableModels["items"] as? [[String: Any]] ?? [])
            .compactMap { $0["id"] as? String })
        let modelConnections = try await portalJSON("/api/model-connections", bearerCredential: peerCredential)
        let personalModels = (modelConnections["items"] as? [[String: Any]] ?? []).filter { model in
            model["shared"] as? Bool == false && model["has_api_key"] as? Bool == true &&
                availableModelIDs.contains(model["id"] as? String ?? "")
        }
        guard let personalModelID = personalModels.first?["id"] as? String else {
            XCTFail("The account needs an available checked personal text model for the second installation message.")
            return
        }

        let historyPath = "/api/conversations/\(conversationID)/messages?limit=100"
        let firstHistory = try await portalJSON(historyPath, bearerCredential: peerCredential, headers: scopedHeaders)
        let firstHistoryItems = firstHistory["items"] as? [[String: Any]] ?? []
        let firstHistoryMatches = firstHistoryItems.filter {
            $0["role"] as? String == "user" &&
                $0["client_message_id"] as? String == clientMessageID &&
                $0["content"] as? String == messageText
        }
        guard firstHistoryMatches.count == 1 else {
            XCTFail("The first iOS installation message should appear exactly once in the shared Portal history.")
            return
        }

        let peerMessageID = UUID().uuidString
        let peerMessageText = "C10-Portal-peer-\(UUID().uuidString) Create an independent task to reply with a short acknowledgment."
        let acceptedPeerMessage = try await portalJSON(historyPath, method: "POST", bearerCredential: peerCredential,
            headers: scopedHeaders.merging(["Idempotency-Key": peerMessageID]) { _, new in new },
            requestBody: [
                "client_message_id": peerMessageID,
                "previous_client_message_id": clientMessageID,
                "model_id": personalModelID,
                "content": peerMessageText,
            ], expectedStatus: 202)
        guard let acceptedPeerBody = acceptedPeerMessage["message"] as? [String: Any],
              let peerServerMessageID = acceptedPeerBody["id"] as? String,
              acceptedPeerBody["client_message_id"] as? String == peerMessageID else {
            XCTFail("The second installation message should receive a durable Portal message receipt.")
            return
        }

        try await Task.sleep(nanoseconds: 15_000_000_000)
        XCTAssertEqual(app.state, .notRunning, "The iOS app should remain closed while the second Portal message runs.")

        var completedHistoryItems: [[String: Any]]?
        var completedPeerReply: [String: Any]?
        for _ in 0..<90 {
            let history = try await portalJSON(historyPath, bearerCredential: peerCredential, headers: scopedHeaders)
            let items = history["items"] as? [[String: Any]] ?? []
            let firstMatches = items.filter {
                $0["role"] as? String == "user" && $0["client_message_id"] as? String == clientMessageID &&
                    $0["content"] as? String == messageText
            }
            let peerMatches = items.filter {
                $0["role"] as? String == "user" && $0["client_message_id"] as? String == peerMessageID &&
                    $0["content"] as? String == peerMessageText
            }
            if firstMatches.count > 1 || peerMatches.count > 1 {
                XCTFail("A client message ID should have only one persisted history entry.")
                break
            }
            if firstMatches.count == 1, peerMatches.count == 1,
               let peerMessage = peerMatches.first,
               let sequence = (peerMessage["sequence"] as? NSNumber)?.intValue {
                let peerTaskID = peerMessage["task_id"] as? String
                let reply = items.first { candidate in
                    let candidateSequence = (candidate["sequence"] as? NSNumber)?.intValue ?? 0
                    guard candidate["role"] as? String == "assistant",
                          candidateSequence > sequence,
                          let content = candidate["content"] as? String,
                          !content.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return false }
                    let outputStatus = candidate["output_status"] as? String
                    guard outputStatus == nil || outputStatus == "completed" else { return false }
                    let sourceMatches = (candidate["sources"] as? [[String: Any]] ?? []).contains {
                        $0["user_message_id"] as? String == peerServerMessageID
                    }
                    let sameTask = peerTaskID.map { taskID in
                        !taskID.isEmpty && (candidate["task_id"] as? String == taskID)
                    } ?? false
                    return sourceMatches || sameTask
                }
                if let reply {
                    completedHistoryItems = items
                    completedPeerReply = reply
                    break
                }
            }
            try await Task.sleep(nanoseconds: 2_000_000_000)
        }

        guard let finalHistoryItems = completedHistoryItems,
              let peerReply = completedPeerReply,
              let peerReplyID = peerReply["id"] as? String,
              let peerReplyText = peerReply["content"] as? String,
              let peerReplySource = (peerReply["sources"] as? [[String: Any]])?.first(where: {
                  $0["user_message_id"] as? String == peerServerMessageID
              }),
              let peerReplyTaskID = peerReplySource["task_id"] as? String,
              let peerReplyTaskRevision = (peerReplySource["task_revision"] as? NSNumber)?.intValue,
              let peerReplyEventSequence = (peerReplySource["event_sequence"] as? NSNumber)?.intValue,
              !peerReplyText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            XCTFail("The second installation message and its completed reply should be present in Portal history while iOS is closed.")
            return
        }
        XCTAssertEqual(finalHistoryItems.filter {
            $0["role"] as? String == "user" && $0["client_message_id"] as? String == clientMessageID &&
                $0["content"] as? String == messageText
        }.count, 1, "The first iOS message should exist once in the server history.")
        XCTAssertEqual(finalHistoryItems.filter {
            $0["role"] as? String == "user" && $0["client_message_id"] as? String == peerMessageID &&
                $0["content"] as? String == peerMessageText
        }.count, 1, "The second installation message should exist once in the server history.")
        XCTAssertEqual(finalHistoryItems.filter { $0["id"] as? String == peerReplyID }.count, 1,
                       "The second installation reply should exist once in the server history.")

        app.launchArguments = serverArguments
        app.launch()

        if !chatComposer.waitForExistence(timeout: 5), chatTab.waitForExistence(timeout: 10) {
            chatTab.tap()
        }
        XCTAssertTrue(chatComposer.waitForExistence(timeout: 40),
                      "The same Portal account should return to chat after relaunch.")
        let restoredMessage = app.staticTexts["morde.chat.message.content.\(clientMessageID)"]
        XCTAssertTrue(restoredMessage.waitForExistence(timeout: 60),
                      "The original Portal message should be restored from server conversation history.")
        XCTAssertEqual(restoredMessage.label, messageText,
                       "The original client message ID should render its content exactly once after restart.")
        let restoredPeerMessageQuery = app.staticTexts.matching(NSPredicate(format: "label == %@", peerMessageText))
        XCTAssertTrue(restoredPeerMessageQuery.firstMatch.waitForExistence(timeout: 60),
                      "The second installation message should reconcile into the iOS conversation after relaunch.")
        XCTAssertEqual(restoredPeerMessageQuery.count, 1,
                       "The second installation message should appear exactly once after relaunch.")
        XCTAssertTrue(app.staticTexts["morde.chat.message.status.\(clientMessageID)"].waitForExistence(timeout: 30),
                      "The original server-accepted client message status should survive restart.")
        XCTAssertTrue(app.staticTexts["morde.chat.message.status.\(peerMessageID)"].waitForExistence(timeout: 30),
                      "The second installation client message should be reconciled with its server status.")

        let restoredReplyQuery = app.staticTexts.matching(identifier:
            "morde.chat.message.source.\(peerReplyTaskID).r\(peerReplyTaskRevision).e\(peerReplyEventSequence)")
        XCTAssertTrue(restoredReplyQuery.firstMatch.waitForExistence(timeout: 60),
                      "The second installation cloud reply should remain readable after relaunch.")
        XCTAssertEqual(restoredReplyQuery.count, 1,
                       "The cloud reply should appear exactly once in the relaunched iOS conversation.")
        XCTAssertTrue(restoredReplyQuery.firstMatch.label.contains(peerReplyText),
                      "The restored task result card should contain the final Agent reply text.")
    }

    @MainActor
    func testC20PortalConcurrentResultReviewPersistsAcrossAppRestart() async throws {
        guard let username = ProcessInfo.processInfo.environment["MORDE_C20_TEST_USERNAME"],
              !username.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              let password = ProcessInfo.processInfo.environment["MORDE_C20_TEST_PASSWORD"],
              !password.isEmpty else {
            throw XCTSkip("Set local synthetic C20 credentials for the Portal acceptance test.")
        }

        let configuredOrigin = ProcessInfo.processInfo.environment["MORDE_C20_PORTAL_ORIGIN"]
            ?? "http://127.0.0.1:24941"
        guard configuredOrigin == configuredOrigin.trimmingCharacters(in: .whitespacesAndNewlines),
              var components = URLComponents(string: Self.repairLoopbackSchemeSeparator(configuredOrigin)),
              let scheme = components.scheme?.lowercased(), ["http", "https"].contains(scheme),
              let host = components.host?.lowercased(), ["127.0.0.1", "localhost"].contains(host),
              components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil,
              components.path.isEmpty || components.path == "/",
              components.port.map({ (1...65_535).contains($0) }) ?? true,
              components.url != nil else {
            XCTFail("The C20 Portal acceptance origin must be a local loopback origin.")
            return
        }
        components.scheme = scheme
        components.host = host
        components.path = ""
        let portalOrigin = components.string!
        let portalBaseURL = URL(string: portalOrigin)!
        let serverArguments = ["-morde.server", portalOrigin, "-AppleLanguages", "(zh-Hans)"]
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.timeoutIntervalForRequest = 30
        let portalSession = URLSession(configuration: sessionConfiguration)
        defer { portalSession.invalidateAndCancel() }

        func portalJSON(_ path: String, method: String = "GET", bearerCredential: String? = nil,
                        headers: [String: String] = [:], requestBody: [String: Any]? = nil,
                        expectedStatus: Int = 200) async throws -> [String: Any] {
            guard let url = URL(string: path, relativeTo: portalBaseURL)?.absoluteURL else {
                throw URLError(.badURL)
            }
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.httpShouldHandleCookies = false
            request.cachePolicy = .reloadIgnoringLocalCacheData
            request.setValue("application/json", forHTTPHeaderField: "Accept")
            if method != "GET" { request.setValue(portalOrigin, forHTTPHeaderField: "Origin") }
            if let bearerCredential {
                request.setValue("Bearer \(bearerCredential)", forHTTPHeaderField: "Authorization")
            }
            for (name, value) in headers { request.setValue(value, forHTTPHeaderField: name) }
            if let requestBody {
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
                request.httpBody = try JSONSerialization.data(withJSONObject: requestBody)
            }
            let (data, response) = try await portalSession.data(for: request)
            guard let httpResponse = response as? HTTPURLResponse,
                  httpResponse.statusCode == expectedStatus,
                  let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw URLError(.cannotParseResponse)
            }
            return object
        }

        let capabilities = try await portalJSON("/api/capabilities")
        guard let serviceInstanceID = capabilities["service_instance_id"] as? String,
              let features = capabilities["supported_features"] as? [String],
              ["task_api", "conversation_auto_routing_v1"].allSatisfy(features.contains) else {
            XCTFail("The local Portal must expose Task API and conversation auto-routing.")
            return
        }
        let clientInstanceID = UUID().uuidString.lowercased()
        let login = try await portalJSON("/api/auth/client-login", method: "POST",
            headers: ["Idempotency-Key": UUID().uuidString], requestBody: [
                "name": username,
                "password": password,
                "platform": "ios",
                "display_name": "C20 simulator \(clientInstanceID.prefix(8))",
                "client_instance_id": clientInstanceID,
                "attempt_generation": 1,
            ])
        guard let credential = login["client_credential"] as? String,
              let user = login["user"] as? [String: Any],
              let actorID = user["id"] as? String,
              !credential.isEmpty, !actorID.isEmpty else {
            XCTFail("The local synthetic account must support a second iOS installation for server readback.")
            return
        }
        let webSession = try await portalJSON("/api/auth/client-web-session", method: "POST", bearerCredential: credential)
        guard let webCredential = webSession["web_session_credential"] as? String, !webCredential.isEmpty else {
            XCTFail("The local synthetic iOS account must support its Portal web session.")
            return
        }
        let portalCookie = "ch_portal=\(webCredential)"
        let executionHeaders = ["Cookie": portalCookie]
        let execution = try await portalJSON("/api/execution", headers: executionHeaders)
        if execution["state"] as? String != "enabled" {
            guard let epoch = (execution["epoch"] as? NSNumber)?.int64Value, epoch > 0 else {
                XCTFail("The local synthetic account must expose its execution-control epoch.")
                return
            }
            let enabledExecution = try await portalJSON("/api/execution/enable", method: "POST", headers: [
                "Cookie": portalCookie,
                "Idempotency-Key": UUID().uuidString,
            ], requestBody: ["expected_epoch": epoch])
            XCTAssertEqual(enabledExecution["state"] as? String, "enabled",
                           "The C20 test must enable its synthetic account through the Portal control API.")
        }
        let scopedHeaders = [
            "X-Morde-Actor-ID": actorID,
            "X-Morde-Service-Instance-ID": serviceInstanceID,
        ]
        let ensuredMainConversation = try await portalJSON("/api/me/main-conversation/ensure", method: "POST",
            bearerCredential: credential, headers: ["Idempotency-Key": UUID().uuidString])
        let mainConversation = try await portalJSON("/api/me/main-conversation", bearerCredential: credential)
        guard ensuredMainConversation["status"] as? String == "ready",
              mainConversation["status"] as? String == "ready",
              let conversationID = mainConversation["conversation_id"] as? String,
              !conversationID.isEmpty,
              ensuredMainConversation["conversation_id"] as? String == conversationID else {
            XCTFail("The synthetic account needs a persisted ready main conversation.")
            return
        }
        let historyPath = "/api/conversations/\(conversationID)/messages?limit=100"

        func history() async throws -> [[String: Any]] {
            let response = try await portalJSON(historyPath, bearerCredential: credential, headers: scopedHeaders)
            return response["items"] as? [[String: Any]] ?? []
        }
        func task(_ taskID: String) async throws -> [String: Any] {
            try await portalJSON("/api/tasks/\(taskID)", bearerCredential: credential, headers: scopedHeaders)
        }
        func waitForTaskID(messageID: String) async throws -> String {
            for _ in 0..<90 {
                let response = try await portalJSON("\(historyPath)&client_message_id=\(messageID)",
                    bearerCredential: credential, headers: scopedHeaders)
                let items = response["items"] as? [[String: Any]] ?? []
                if let message = items.first(where: { $0["client_message_id"] as? String == messageID }) {
                    if message["routing_status"] as? String == "failed" {
                        let reason = message["routing_failure_reason"] as? String ?? "unknown"
                        throw NSError(domain: "Morde C20 Portal routing", code: 1,
                                      userInfo: [NSLocalizedDescriptionKey: "Conversation routing failed: \(reason)"])
                    }
                    if let taskID = message["task_id"] as? String, !taskID.isEmpty { return taskID }
                }
                try await Task.sleep(nanoseconds: 1_000_000_000)
            }
            throw URLError(.timedOut)
        }
        func waitForTask(_ taskID: String, matches: ([String: Any]) -> Bool) async throws -> [String: Any] {
            for _ in 0..<180 {
                let current = try await task(taskID)
                if matches(current) { return current }
                try await Task.sleep(nanoseconds: 1_000_000_000)
            }
            throw URLError(.timedOut)
        }
        func number(_ value: Any?) -> Int64? { (value as? NSNumber)?.int64Value }
        func submitFromChat(_ app: XCUIApplication, _ content: String, targetTaskID: String? = nil,
                            selectTarget: Bool = true) async throws -> String {
            if let targetTaskID, selectTarget { selectChatTaskTarget(app, taskID: targetTaskID) }
            let composer = app.textFields["morde.chat.composer"]
            XCTAssertTrue(composer.waitForExistence(timeout: 20))
            composer.tap()
            composer.typeText(content)
            let submit: XCUIElement
            if targetTaskID != nil {
                let enqueue = app.buttons["morde.chat.enqueueTask"]
                XCTAssertTrue(enqueue.waitForExistence(timeout: 10),
                              "A revision must be submitted to the selected active Task.")
                XCTAssertTrue(enqueue.isEnabled)
                submit = enqueue
            } else {
                submit = app.buttons["morde.task.send"]
                XCTAssertTrue(submit.waitForExistence(timeout: 15))
            }
            XCTAssertTrue(submit.isEnabled)
            submit.tap()
            let message = app.staticTexts.matching(NSPredicate(format: "label == %@", content)).firstMatch
            if !message.waitForExistence(timeout: 5) {
                let transcript = app.scrollViews["morde.chat.transcript"]
                for _ in 0..<4 where !message.exists {
                    transcript.swipeDown()
                    _ = message.waitForExistence(timeout: 3)
                }
            }
            XCTAssertTrue(message.exists, "The Portal conversation should show the submitted message.")
            let prefix = "morde.chat.message.content."
            if message.identifier.hasPrefix(prefix) {
                return String(message.identifier.dropFirst(prefix.count))
            }
            for _ in 0..<10 {
                if let matched = try await history().first(where: { $0["content"] as? String == content }),
                   let messageID = matched["client_message_id"] as? String, !messageID.isEmpty { return messageID }
                try await Task.sleep(nanoseconds: 500_000_000)
            }
            throw URLError(.cannotParseResponse)
        }

        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchArguments = serverArguments
        app.launch()
        let authenticationGate = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier == %@ OR identifier == %@", "morde.auth.username", "morde.nav.menu")).firstMatch
        XCTAssertTrue(authenticationGate.waitForExistence(timeout: 20))
        if app.buttons["morde.nav.menu"].exists { signOutCurrentMordeAccount(app) }
        let usernameField = app.textFields["morde.auth.username"]
        XCTAssertTrue(usernameField.waitForExistence(timeout: 15))
        usernameField.tap()
        usernameField.typeText(username)
        let passwordField = app.secureTextFields["morde.auth.password"]
        passwordField.tap()
        passwordField.typeText(password)
        app.buttons["morde.auth.submit"].tap()
        let composer = app.textFields["morde.chat.composer"]
        let chatTab = app.buttons["morde.nav.tab.chat"]
        if !composer.waitForExistence(timeout: 5), chatTab.waitForExistence(timeout: 10) { chatTab.tap() }
        XCTAssertTrue(composer.waitForExistence(timeout: 30), "The local Portal login should open chat.")

        let runID = UUID().uuidString.lowercased()
        let startA = "C20-A-HOLD \(runID): Start a long-running task and delegate one short result to a child agent. Keep the task active until I revise it."
        let startB = "C20-B-HOLD \(runID): Start an independent long-running task with its own child agent; do not modify Task A."
        let reviseA = "C20-A-REV2 \(runID): Revise Task A to include the latest instruction \(runID), then finish that revision."
        let messageA = try await submitFromChat(app, startA)
        let taskAID = try await waitForTaskID(messageID: messageA)
        let taskAStarted = try await waitForTask(taskAID) { $0["status"] as? String == "running" }
        let initialDesiredRevision = try XCTUnwrap(number(taskAStarted["desired_revision"]))
        XCTAssertEqual(taskAStarted["conversation_id"] as? String, conversationID)
        print("C20_G2_GATE A_RUNNING task=\(taskAID) desired_revision=\(initialDesiredRevision) marker=C20-A-HOLD")

        let messageB = try await submitFromChat(app, startB)
        let taskBID = try await waitForTaskID(messageID: messageB)
        XCTAssertNotEqual(taskBID, taskAID, "B must be an independent Task in the same conversation.")
        let taskBStarted = try await waitForTask(taskBID) { $0["status"] as? String == "waiting_user" }
        XCTAssertEqual(taskBStarted["conversation_id"] as? String, conversationID)
        XCTAssertEqual(taskBStarted["status"] as? String, "waiting_user",
                       "The synthetic B task must wait at a durable clarification before it is stopped.")
        let taskAWhileBStarts = try await task(taskAID)
        XCTAssertEqual(taskAWhileBStarts["status"] as? String, "running",
                       "A must still be running when B starts.")
        print("C20_G2_GATE A_B_ACTIVE task_a=\(taskAID) task_b=\(taskBID) status_b=waiting_user marker=C20-B-HOLD")

        selectChatTaskTarget(app, taskID: taskAID)
        let taskAReadyForRevision = try await waitForTask(taskAID) {
            guard $0["status"] as? String == "running",
                  let jobs = $0["child_jobs"] as? [[String: Any]], !jobs.isEmpty else { return false }
            return jobs.contains { $0["status"] as? String == "succeeded" }
        }
        XCTAssertEqual(taskAReadyForRevision["status"] as? String, "running",
                       "The completed initial child must leave A active before its revision.")
        let revisionMessage = try await submitFromChat(app, reviseA, targetTaskID: taskAID, selectTarget: false)
        let revisedA = try await waitForTask(taskAID) {
            (number($0["desired_revision"]) ?? initialDesiredRevision) > initialDesiredRevision &&
                $0["status"] as? String == "running"
        }
        XCTAssertEqual(revisedA["conversation_id"] as? String, conversationID)
        XCTAssertEqual(revisedA["status"] as? String, "running",
                       "The revised A Task must remain active while the held child work is pending.")
        let routedRevisionTaskID = try await waitForTaskID(messageID: revisionMessage)
        XCTAssertEqual(routedRevisionTaskID, taskAID,
                       "The revision message must stay attached to Task A.")
        print("C20_G2_GATE A_REVISED task=\(taskAID) desired_revision=\(number(revisedA["desired_revision"]) ?? 0) marker=C20-A-REV2")

        let stopB = assertChatLongPressMenuOffersStopTask(app, taskID: taskBID)
        XCTAssertTrue(stopB.waitForExistence(timeout: 5))
        stopB.tap()
        let stoppingB = try await waitForTask(taskBID) {
            ["cancelling", "cancelled"].contains($0["status"] as? String ?? "")
        }
        print("C20_G2_RELEASE B marker=C20-B-HOLD task=\(taskBID) status=\(stoppingB["status"] as? String ?? "unknown")")
        _ = try await waitForTask(taskBID) { $0["status"] as? String == "cancelled" }
        var taskAAfterStop = try await task(taskAID)
        XCTAssertEqual(taskAAfterStop["status"] as? String, "running",
                       "Stopping B must leave A's execution tree alone.")
        let taskAWithChild = try await waitForTask(taskAID) {
            let requiredRevision = number($0["desired_revision"]) ?? Int64.max
            guard let jobs = $0["child_jobs"] as? [[String: Any]] else { return false }
            return jobs.contains {
                $0["status"] as? String == "succeeded" &&
                    (number($0["task_revision"]) ?? -1) >= requiredRevision
            }
        }
        let successfulChildJob = try XCTUnwrap((taskAWithChild["child_jobs"] as? [[String: Any]])?.first {
            $0["status"] as? String == "succeeded" &&
                (number($0["task_revision"]) ?? -1) >= (number(taskAWithChild["desired_revision"]) ?? Int64.max)
        })
        let childJobID = try XCTUnwrap(successfulChildJob["job_id"] as? String)
        taskAAfterStop = try await task(taskAID)
        XCTAssertEqual(taskAAfterStop["status"] as? String, "running",
                       "A must stay running after its child finishes and before release.")
        print("C20_G2_RELEASE A marker=C20-A-REV2 task=\(taskAID) status=\(taskAAfterStop["status"] as? String ?? "unknown") desired_revision=\(number(taskAAfterStop["desired_revision"]) ?? 0) child_job=succeeded")

        let publishedA = try await waitForTask(taskAID) {
            guard let review = $0["result_review"] as? [String: Any] else { return false }
            return review["state"] as? String == "published" &&
                (review["reply_message_id"] as? String)?.isEmpty == false
        }
        guard let review = publishedA["result_review"] as? [String: Any],
              let sourceTaskID = review["source_task_id"] as? String,
              let sourceRevision = number(review["source_task_revision"]),
              let sourceSequence = number(review["source_event_sequence"]),
              let replyMessageID = review["reply_message_id"] as? String else {
            XCTFail("Published K2 result review must identify the source revision, event, and reply.")
            return
        }
        let currentRevision = try XCTUnwrap(number(publishedA["current_revision"]))
        let desiredRevision = try XCTUnwrap(number(publishedA["desired_revision"]))
        XCTAssertGreaterThan(desiredRevision, initialDesiredRevision,
                             "The Task must retain the newer requested revision.")
        XCTAssertGreaterThanOrEqual(currentRevision, desiredRevision,
                                     "The result review must come from the latest requested revision.")
        XCTAssertEqual(sourceTaskID, taskAID)
        XCTAssertEqual(sourceRevision, currentRevision,
                       "The coordinator reply must cite the Task A revision that completed.")
        XCTAssertGreaterThanOrEqual(sourceRevision, desiredRevision)
        XCTAssertTrue((publishedA["child_jobs"] as? [[String: Any]])?.contains {
            $0["job_id"] as? String == childJobID && $0["status"] as? String == "succeeded"
        } == true, "Task A must retain the successful child result through publication.")
        var finalHistory = try await history()
        var replyMatches = finalHistory.filter { $0["id"] as? String == replyMessageID }
        for _ in 0..<30 where replyMatches.count != 1 {
            try await Task.sleep(nanoseconds: 1_000_000_000)
            finalHistory = try await history()
            replyMatches = finalHistory.filter { $0["id"] as? String == replyMessageID }
        }
        XCTAssertEqual(replyMatches.count, 1, "The result review must publish exactly one final assistant message.")
        let reply = try XCTUnwrap(replyMatches.first)
        XCTAssertEqual(reply["role"] as? String, "assistant")
        let replyText = try XCTUnwrap(reply["content"] as? String)
        let sources = reply["sources"] as? [[String: Any]] ?? []
        XCTAssertTrue(sources.contains {
            $0["task_id"] as? String == sourceTaskID &&
            number($0["task_revision"]) == sourceRevision &&
            number($0["event_sequence"]) == sourceSequence
        }, "The final reply must preserve the K2 task, revision, and event source.")
        for messageID in [messageA, messageB, revisionMessage] {
            XCTAssertEqual(finalHistory.filter { $0["client_message_id"] as? String == messageID }.count, 1,
                           "Each iOS client message should be persisted once.")
        }

        app.terminate()
        app.launchArguments = serverArguments
        app.launch()
        XCTAssertTrue(composer.waitForExistence(timeout: 40), "The signed-in iOS app should restore the same chat.")
        let restoredA = app.staticTexts.matching(NSPredicate(format: "label == %@", startA))
        let restoredB = app.staticTexts.matching(NSPredicate(format: "label == %@", startB))
        let restoredRevision = app.staticTexts.matching(NSPredicate(format: "label == %@", reviseA))
        XCTAssertTrue(restoredA.firstMatch.waitForExistence(timeout: 40))
        XCTAssertEqual(restoredA.count, 1)
        XCTAssertEqual(restoredB.count, 1)
        XCTAssertEqual(restoredRevision.count, 1)
        let sourceIdentifier = "morde.chat.message.source.\(sourceTaskID).r\(sourceRevision).e\(sourceSequence)"
        let restoredReply = app.staticTexts.matching(identifier: sourceIdentifier)
        XCTAssertTrue(restoredReply.firstMatch.waitForExistence(timeout: 60),
                      "The published result source should be restored from the Portal after app restart.")
        XCTAssertEqual(restoredReply.count, 1,
                       "A final task result should not reappear as both a Task snapshot and a published message.")
        XCTAssertTrue(restoredReply.firstMatch.label.contains("任务 \(taskAID)"))
        let restoredReplyContent = app.staticTexts.matching(
            identifier: "morde.chat.message.content.\(replyMessageID)")
        XCTAssertTrue(restoredReplyContent.firstMatch.waitForExistence(timeout: 60),
                      "The final coordinator reply should be restored separately from its source card.")
        XCTAssertEqual(restoredReplyContent.count, 1)
        XCTAssertTrue(restoredReplyContent.firstMatch.label.contains(replyText))

        app.buttons["morde.nav.tab.tasks"].tap()
        let taskARow = app.buttons["morde.tasks.row.\(taskAID)"]
        let taskBRow = app.buttons["morde.tasks.row.\(taskBID)"]
        XCTAssertTrue(taskARow.waitForExistence(timeout: 30))
        XCTAssertTrue(taskBRow.waitForExistence(timeout: 20))
        XCTAssertTrue(app.staticTexts["morde.tasks.row.status.\(taskAID)"].label.contains("已完成"))
        XCTAssertTrue(app.staticTexts["morde.tasks.row.status.\(taskBID)"].label.contains("已取消"))
        taskARow.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.resultReview"].waitForExistence(timeout: 20),
                      "The restored K2 task detail should decode and show its published result review.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.childJobs"].exists,
                      "The restored Task should keep its child job status in the K2 projection.")
        let completedChildJob = app.descendants(matching: .any)["morde.task.childJob.\(childJobID)"]
        let taskDetailScroll = app.scrollViews["morde.task.detailScroll"]
        XCTAssertTrue(taskDetailScroll.waitForExistence(timeout: 10))
        for _ in 0..<8 where !completedChildJob.exists { taskDetailScroll.swipeUp() }
        XCTAssertTrue(completedChildJob.waitForExistence(timeout: 15),
                      "The restored child-job projection should retain the successful child result.")
        XCTAssertTrue(completedChildJob.label.contains("已完成"))
        let sourceLine = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@ AND label CONTAINS %@",
            sourceTaskID, String(sourceSequence))).firstMatch
        XCTAssertTrue(sourceLine.exists, "Task detail should keep the result's source Task and event sequence.")
        finalHistory = try await history()
        XCTAssertEqual(finalHistory.filter { $0["id"] as? String == replyMessageID }.count, 1,
                       "Reloading the iOS app must not duplicate the published assistant reply on the server.")
    }

    @MainActor
    func testMordeG3RealPortalFetchesSyntheticPCFile() async throws {
        let environment = ProcessInfo.processInfo.environment
        guard let configuredOrigin = environment["MORDE_G3_PORTAL_ORIGIN"], !configuredOrigin.isEmpty,
              let username = environment["MORDE_G3_USERNAME"], !username.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              let password = environment["MORDE_G3_PASSWORD"], !password.isEmpty else {
            throw XCTSkip("Set MORDE_G3_PORTAL_ORIGIN, MORDE_G3_USERNAME, and MORDE_G3_PASSWORD for local G3 acceptance.")
        }

        // Xcode's test runner can collapse the scheme separator in injected
        // environment values (for example, http://127.0.0.1:24951 becomes
        // http:/127.0.0.1:24951). Repair only that exact single-slash form for
        // the two loopback hostnames allowed by this test; all other input is
        // parsed and validated as supplied.
        let collapsedLoopbackPrefixes = [
            "http:/127.0.0.1:", "https:/127.0.0.1:",
            "http:/localhost:", "https:/localhost:"
        ]
        let configuredOriginLowercased = configuredOrigin.lowercased()
        let collapsedPrefix = collapsedLoopbackPrefixes.first {
            configuredOriginLowercased.hasPrefix($0)
        }
        let parsingOrigin: String
        if let collapsedPrefix {
            let authoritySuffix = String(configuredOrigin.dropFirst(collapsedPrefix.count))
            let scheme = collapsedPrefix.hasPrefix("https:") ? "https" : "http"
            let loopbackHost = collapsedPrefix.contains("127.0.0.1") ? "127.0.0.1" : "localhost"
            parsingOrigin = "\(scheme)://\(loopbackHost):\(authoritySuffix)"
        } else {
            parsingOrigin = configuredOrigin
        }
        let originComponents = URLComponents(string: parsingOrigin)
        let originScheme = originComponents?.scheme?.lowercased()
        let originHost = originComponents?.host?.lowercased()
        let originChecks = [
            "trim": configuredOrigin == configuredOrigin.trimmingCharacters(in: .whitespacesAndNewlines),
            "parsed": originComponents != nil,
            "scheme": originScheme.map { ["http", "https"].contains($0) } ?? false,
            "host": originHost.map { ["127.0.0.1", "localhost"].contains($0) } ?? false,
            "userinfo": originComponents?.user == nil && originComponents?.password == nil,
            "query_fragment": originComponents?.query == nil && originComponents?.fragment == nil,
            "path": originComponents.map { $0.path.isEmpty || $0.path == "/" } ?? false,
            "port": originComponents?.port.map { (1...65_535).contains($0) } ?? (originComponents != nil),
            "url": originComponents?.url != nil,
        ]
        func safeOriginPart(_ value: String?) -> String {
            guard let value else { return "<nil>" }
            guard value.unicodeScalars.allSatisfy({ !CharacterSet.controlCharacters.contains($0) }) else {
                return "<redacted-control-bytes>"
            }
            return String(value.prefix(80))
        }
        let hostDiagnostic = originChecks["userinfo"] == true ? safeOriginPart(originHost) : "<redacted-userinfo>"
        let pathDiagnostic = originChecks["userinfo"] == true ? safeOriginPart(originComponents?.path) : "<redacted-userinfo>"
        guard originChecks.values.allSatisfy({ $0 }), var components = originComponents,
              let scheme = originScheme, let host = originHost else {
            XCTFail("MORDE_G3_PORTAL_ORIGIN failed loopback validation: \(originChecks), xcode_separator_repaired=\(collapsedPrefix != nil), host=\(hostDiagnostic), path=\(pathDiagnostic)")
            return
        }
        components.scheme = scheme
        components.host = host
        components.path = ""
        let portalOrigin = components.string!
        let portalBaseURL = URL(string: portalOrigin)!
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 30
        let portalSession = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        defer { portalSession.invalidateAndCancel() }

        func portalResponse(_ path: String, method: String = "GET", bearerCredential: String? = nil,
                            headers: [String: String] = [:], requestBody: [String: Any]? = nil) async throws ->
            (Data, HTTPURLResponse) {
            guard let url = URL(string: path, relativeTo: portalBaseURL)?.absoluteURL else {
                throw URLError(.badURL)
            }
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.httpShouldHandleCookies = false
            request.cachePolicy = .reloadIgnoringLocalCacheData
            request.setValue("application/json", forHTTPHeaderField: "Accept")
            if method != "GET" { request.setValue(portalOrigin, forHTTPHeaderField: "Origin") }
            if let bearerCredential {
                request.setValue("Bearer \(bearerCredential)", forHTTPHeaderField: "Authorization")
            }
            for (name, value) in headers { request.setValue(value, forHTTPHeaderField: name) }
            if let requestBody {
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
                request.httpBody = try JSONSerialization.data(withJSONObject: requestBody)
            }
            let (data, response) = try await portalSession.data(for: request)
            guard let httpResponse = response as? HTTPURLResponse,
                  ios03HTTPResponseMatchesOrigin(httpResponse, origin: portalBaseURL) else {
                throw URLError(.badServerResponse)
            }
            return (data, httpResponse)
        }

        func portalJSON(_ path: String, method: String = "GET", bearerCredential: String? = nil,
                        headers: [String: String] = [:], requestBody: [String: Any]? = nil) async throws -> [String: Any] {
            let (data, httpResponse) = try await portalResponse(path, method: method,
                bearerCredential: bearerCredential, headers: headers, requestBody: requestBody)
            guard httpResponse.statusCode == 200,
                  let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw URLError(.cannotParseResponse)
            }
            return object
        }

        func portalBytes(_ path: String, headers: [String: String]) async throws -> Data {
            guard let url = URL(string: path, relativeTo: portalBaseURL)?.absoluteURL else {
                throw URLError(.badURL)
            }
            var request = URLRequest(url: url)
            request.httpShouldHandleCookies = false
            request.cachePolicy = .reloadIgnoringLocalCacheData
            request.setValue("application/octet-stream", forHTTPHeaderField: "Accept")
            for (name, value) in headers { request.setValue(value, forHTTPHeaderField: name) }
            let (data, response) = try await portalSession.data(for: request)
            guard let httpResponse = response as? HTTPURLResponse,
                  ios03HTTPResponseMatchesOrigin(httpResponse, origin: portalBaseURL),
                  httpResponse.statusCode == 200 else {
                throw URLError(.cannotParseResponse)
            }
            return data
        }

        func validResourceID(_ value: String, prefix: UInt8) -> Bool {
            let bytes = Array(value.utf8)
            return bytes.count == 8 && bytes.first == prefix &&
                bytes.dropFirst().allSatisfy { (48...57).contains($0) || (97...122).contains($0) }
        }

        func validMessageID(_ value: String) -> Bool {
            let bytes = Array(value.utf8)
            return (8...128).contains(bytes.count) && bytes.allSatisfy {
                (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0) ||
                    [45, 46, 95, 126].contains($0)
            }
        }

        func waitForClientMessageID(conversationID: String, content: String,
                                    headers: [String: String]) async throws -> String {
            for _ in 0..<30 {
                let response = try await portalJSON(
                    "/api/conversations/\(conversationID)/messages?limit=100", headers: headers)
                let messages = response["items"] as? [[String: Any]] ?? []
                if let message = messages.first(where: {
                    $0["role"] as? String == "user" && $0["content"] as? String == content
                }), let messageID = message["client_message_id"] as? String, validMessageID(messageID) {
                    return messageID
                }
                try await Task.sleep(nanoseconds: 500_000_000)
            }
            throw URLError(.timedOut)
        }

        func waitForTaskID(conversationID: String, messageID: String,
                           headers: [String: String]) async throws -> String {
            for _ in 0..<90 {
                let response = try await portalJSON(
                    "/api/conversations/\(conversationID)/messages?limit=100&client_message_id=\(messageID)",
                    headers: headers)
                let messages = response["items"] as? [[String: Any]] ?? []
                if let message = messages.first(where: { $0["client_message_id"] as? String == messageID }) {
                    if message["routing_status"] as? String == "failed" {
                        let allowedReasons: Set<String> = [
                            "model_unavailable", "routing_context_unavailable",
                            "routing_action_unavailable", "message_too_long"
                        ]
                        let reportedReason = message["routing_failure_reason"] as? String
                        let safeReason = reportedReason.flatMap { allowedReasons.contains($0) ? $0 : nil } ?? "unknown"
                        throw NSError(domain: "Morde G3 Portal routing", code: 1,
                                      userInfo: [NSLocalizedDescriptionKey:
                                                    "Conversation routing failed: \(safeReason)"])
                    }
                    if let taskID = message["task_id"] as? String, validResourceID(taskID, prefix: 113) {
                        return taskID
                    }
                }
                try await Task.sleep(nanoseconds: 1_000_000_000)
            }
            throw URLError(.timedOut)
        }

        func waitForCompletedTask(_ taskID: String, headers: [String: String]) async throws -> [String: Any] {
            for _ in 0..<180 {
                let task = try await portalJSON("/api/tasks/\(taskID)", headers: headers)
                let status = task["status"] as? String
                if status == "completed" { return task }
                if status == "waiting_user" {
                    let reason = task["waiting_reason"] as? String ?? "unknown"
                    throw NSError(domain: "Morde G3 Task", code: 409,
                                  userInfo: [NSLocalizedDescriptionKey: "Task is waiting for user action (\(reason))."])
                }
                if status == "failed" || status == "cancelled" {
                    throw URLError(.cannotConnectToHost)
                }
                try await Task.sleep(nanoseconds: 1_000_000_000)
            }
            throw URLError(.timedOut)
        }

        func waitForCompletedFileFetch(taskID: String, headers: [String: String]) async throws -> [String: Any] {
            for _ in 0..<180 {
                let response = try await portalJSON("/api/tasks/\(taskID)/file-fetches", headers: headers)
                let items = response["items"] as? [[String: Any]] ?? []
                if let item = items.first(where: { $0["relative_path"] as? String == "reports/summary.txt" }),
                   let fetchID = item["fetch_id"] as? String, validResourceID(fetchID, prefix: 111) {
                    let current = try await portalJSON(
                        "/api/tasks/\(taskID)/file-fetches/\(fetchID)", headers: headers)
                    let status = current["status"] as? String
                    if status == "completed" { return current }
                    if status == "failed" || status == "cancelled" {
                        throw URLError(.cannotConnectToHost)
                    }
                }
                try await Task.sleep(nanoseconds: 1_000_000_000)
            }
            throw URLError(.timedOut)
        }

        let capabilities = try await portalJSON("/api/capabilities")
        guard let serviceInstanceID = capabilities["service_instance_id"] as? String,
              !serviceInstanceID.isEmpty,
              let features = capabilities["supported_features"] as? [String],
              ["task_api", "cloud_tasks", "conversation_auto_routing_v1"].allSatisfy(features.contains) else {
            XCTFail("The local Portal must expose Task API, cloud Tasks, and conversation auto-routing.")
            return
        }
        let clientInstanceID = UUID().uuidString.lowercased()
        let login = try await portalJSON("/api/auth/client-login", method: "POST",
            headers: ["Idempotency-Key": UUID().uuidString], requestBody: [
                "name": username,
                "password": password,
                "platform": "ios",
                "display_name": "G3 simulator \(clientInstanceID.prefix(8))",
                "client_instance_id": clientInstanceID,
                "attempt_generation": 1,
            ])
        guard let credential = login["client_credential"] as? String,
              let user = login["user"] as? [String: Any],
              let actorID = user["id"] as? String,
              !credential.isEmpty, !actorID.isEmpty else {
            XCTFail("The local Portal did not create an iOS API session for the configured test account.")
            return
        }
        let webSession = try await portalJSON("/api/auth/client-web-session", method: "POST",
            bearerCredential: credential)
        guard let webCredential = webSession["web_session_credential"] as? String,
              !webCredential.isEmpty,
              webCredential.utf8.allSatisfy({ (48...57).contains($0) || (65...90).contains($0) ||
                  (97...122).contains($0) || [45, 95].contains($0) }) else {
            XCTFail("The local Portal did not create a safe Portal Session for the configured test account.")
            return
        }
        let portalCookie = "ch_portal=\(webCredential)"
        let scopedHeaders = [
            "X-Morde-Actor-ID": actorID,
            "X-Morde-Service-Instance-ID": serviceInstanceID,
        ]
        let portalSessionHeaders = scopedHeaders.merging(["Cookie": portalCookie]) { _, new in new }
        let (ownerLoginData, ownerLoginResponse) = try await portalResponse("/api/auth/login", method: "POST",
            requestBody: ["name": username, "password": password])
        guard ownerLoginResponse.statusCode == 200,
              let ownerLogin = try JSONSerialization.jsonObject(with: ownerLoginData) as? [String: Any],
              let ownerUser = ownerLogin["user"] as? [String: Any],
              ownerUser["id"] as? String == actorID else {
            XCTFail("The local Portal did not create a regular owner session for the configured test account.")
            return
        }
        let ownerHeaderFields: [String: String] = Dictionary(uniqueKeysWithValues:
            ownerLoginResponse.allHeaderFields.compactMap { item -> (String, String)? in
            guard let name = item.key as? String, let value = item.value as? String else { return nil }
            return (name, value)
        })
        let ownerCookies = HTTPCookie.cookies(withResponseHeaderFields: ownerHeaderFields, for: portalBaseURL)
        let cookieDomain = ownerCookies.first(where: { $0.name == "ch_portal" })?.domain.lowercased()
        let ownerCookieHost: String? = cookieDomain.map {
            $0.hasPrefix(".") ? String($0.dropFirst()) : $0
        }
        let portalHost = portalBaseURL.host?.lowercased()
        guard let ownerCookie = ownerCookies.first(where: { $0.name == "ch_portal" }),
              ownerCookieHost == portalHost,
              ownerCookie.isHTTPOnly, ownerCookie.path == "/",
              portalBaseURL.scheme?.lowercased() != "https" || ownerCookie.isSecure,
              ownerCookie.value.range(of: #"^chs_[a-z0-9]{8}_[A-Za-z0-9_-]{43}$"#,
                  options: .regularExpression) != nil,
              ownerCookie.expiresDate.map({ $0 > Date() }) == true else {
            XCTFail("The local Portal did not return a valid short-lived owner session cookie.")
            return
        }
        let ownerSessionHeaders = scopedHeaders.merging(["Cookie": "ch_portal=\(ownerCookie.value)"]) { _, new in new }
        let ownerIdentity = try await portalJSON("/api/me", headers: ownerSessionHeaders)
        XCTAssertEqual(ownerIdentity["id"] as? String, actorID,
                       "The regular Portal session must represent the same account as the iOS installation.")
        let currentExecution = try await portalJSON("/api/execution", headers: portalSessionHeaders)
        if currentExecution["state"] as? String != "enabled" {
            guard let epoch = (currentExecution["epoch"] as? NSNumber)?.int64Value, epoch > 0 else {
                XCTFail("The local test account did not expose an execution-control epoch.")
                return
            }
            let enabledExecution = try await portalJSON("/api/execution/enable", method: "POST", headers: [
                "Idempotency-Key": UUID().uuidString,
            ].merging(portalSessionHeaders) { _, new in new }, requestBody: ["expected_epoch": epoch])
            XCTAssertEqual(enabledExecution["state"] as? String, "enabled")
        }
        let (conversationData, conversationResponse) = try await portalResponse("/api/conversations", method: "POST",
            headers: portalSessionHeaders.merging(["Idempotency-Key": UUID().uuidString]) { _, new in new },
            requestBody: ["title": "C30 G3 \(UUID().uuidString)"])
        guard [200, 201].contains(conversationResponse.statusCode),
              let conversation = try JSONSerialization.jsonObject(with: conversationData) as? [String: Any],
              let conversationID = conversation["id"] as? String,
              conversation["is_main"] as? Bool == false,
              validResourceID(conversationID, prefix: 99) else {
            XCTFail("The local test account did not provide an isolated side conversation.")
            return
        }
        let hostPage = try await portalJSON("/api/hosts", headers: portalSessionHeaders)
        let ownedHosts = (hostPage["items"] as? [[String: Any]] ?? []).filter {
            $0["owner_id"] as? String == actorID
        }
        // Reuse the account's default Host when the isolated fixture lacks a dedicated G3Synthetic Host.
        guard let targetHost = ownedHosts.first(where: { $0["name"] as? String == "G3Synthetic" }) ?? ownedHosts.first,
              let targetHostName = targetHost["name"] as? String,
              !targetHostName.isEmpty else {
            XCTFail("The local fixture must expose an owned Host.")
            return
        }

        let expectedBytes = Data("Morde G3 synthetic summary\n".utf8)
        let expectedHash = SHA256.hash(data: expectedBytes).map { String(format: "%02x", $0) }.joined()
        let messageText = "G3-\(UUID().uuidString.lowercased()) G3_FETCH_PATH:reports/summary.txt"
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchArguments = ["-morde.server", portalOrigin, "-AppleLanguages", "(en)", "-AppleLocale", "en_US"]
        app.launch()
        if app.buttons["morde.nav.menu"].waitForExistence(timeout: 5) {
            signOutCurrentMordeAccount(app)
        }
        let expiredSignIn = app.buttons["morde.auth.expiredSignIn"]
        if expiredSignIn.waitForExistence(timeout: 5) { expiredSignIn.tap() }
        let usernameField = app.textFields["morde.auth.username"]
        let composer = app.textFields["morde.chat.composer"]
        if usernameField.waitForExistence(timeout: 10) {
            usernameField.tap()
            if let currentUsername = usernameField.value as? String,
               currentUsername != usernameField.placeholderValue {
                usernameField.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: currentUsername.count))
            }
            usernameField.typeText(username)
            let passwordField = app.secureTextFields["morde.auth.password"]
            passwordField.tap()
            if let currentPassword = passwordField.value as? String,
               currentPassword != passwordField.placeholderValue {
                passwordField.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: currentPassword.count))
            }
            passwordField.typeText(password)
            let signIn = app.buttons["morde.auth.submit"]
            XCTAssertTrue(signIn.waitForExistence(timeout: 5))
            XCTAssertTrue(signIn.isEnabled, "The real Portal login form should have both credentials before submission.")
            signIn.tap()
        }
        let chatTab = app.buttons["morde.nav.tab.chat"]
        if !composer.waitForExistence(timeout: 5), chatTab.waitForExistence(timeout: 10) { chatTab.tap() }
        XCTAssertTrue(composer.waitForExistence(timeout: 30), "The real Portal should open chat.")
        let menu = app.buttons["morde.nav.menu"]
        XCTAssertTrue(menu.waitForExistence(timeout: 10))
        menu.tap()
        let conversationRow = app.buttons["morde.nav.drawer.conversation-\(conversationID)"]
        XCTAssertTrue(conversationRow.waitForExistence(timeout: 15), "The isolated conversation should appear in the drawer.")
        conversationRow.tap()
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        let actions = app.descendants(matching: .any)["morde.chat.actions"]
        XCTAssertTrue(actions.waitForExistence(timeout: 10))
        actions.press(forDuration: 1)
        let taskOptions = app.buttons["morde.chat.action.taskOptions"]
        XCTAssertTrue(taskOptions.waitForExistence(timeout: 5))
        taskOptions.tap()
        let hostTarget = app.descendants(matching: .any)["morde.chat.hostTarget"]
        XCTAssertTrue(hostTarget.waitForExistence(timeout: 10))
        hostTarget.tap()
        let authorizedHost = app.buttons.containing(NSPredicate(format: "label CONTAINS %@", targetHostName)).firstMatch
        XCTAssertTrue(authorizedHost.waitForExistence(timeout: 10), "The owned Host must be selectable.")
        authorizedHost.tap()
        XCTAssertTrue(hostTarget.label.contains(targetHostName), "The selected Host must remain in Task options.")
        app.buttons["morde.chat.taskOptions.done"].tap()
        composer.tap()
        composer.typeText(messageText)
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 15))
        XCTAssertTrue(send.isEnabled)
        send.tap()
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label == %@", messageText))
            .firstMatch.waitForExistence(timeout: 30), "The unique file request should appear in the real conversation.")

        let messageID = try await waitForClientMessageID(
            conversationID: conversationID, content: messageText, headers: portalSessionHeaders)
        let taskID = try await waitForTaskID(
            conversationID: conversationID, messageID: messageID, headers: portalSessionHeaders)
        let task = try await waitForCompletedTask(taskID, headers: portalSessionHeaders)
        XCTAssertEqual(task["conversation_id"] as? String, conversationID)
        let (clientFileFetchData, clientFileFetchResponse) = try await portalResponse(
            "/api/tasks/\(taskID)/file-fetches", headers: portalSessionHeaders)
        _ = clientFileFetchData
        XCTAssertEqual(clientFileFetchResponse.statusCode, 404,
                       "An installation-bound client web session must not read the owner file-fetch list.")
        let fetch = try await waitForCompletedFileFetch(taskID: taskID, headers: ownerSessionHeaders)
        let fetchID = try XCTUnwrap(fetch["fetch_id"] as? String)
        XCTAssertEqual(fetch["task_id"] as? String, taskID)
        XCTAssertFalse((fetch["source_device_name"] as? String ?? "").isEmpty,
                       "The completed fetch must identify its source PC.")
        XCTAssertEqual(fetch["relative_path"] as? String, "reports/summary.txt")
        XCTAssertEqual(fetch["status"] as? String, "completed")
        XCTAssertEqual((fetch["size_bytes"] as? NSNumber)?.intValue, expectedBytes.count)
        XCTAssertEqual((fetch["confirmed_bytes"] as? NSNumber)?.intValue, expectedBytes.count)
        XCTAssertEqual(fetch["source_sha256"] as? String, expectedHash)
        let directoryName = try XCTUnwrap(fetch["source_directory_name"] as? String)
        XCTAssertFalse(directoryName.isEmpty)
        XCTAssertLessThanOrEqual(directoryName.utf8.count, 100)
        XCTAssertNotEqual(directoryName, ".")
        XCTAssertNotEqual(directoryName, "..")
        XCTAssertFalse(directoryName.contains("/"))
        XCTAssertFalse(directoryName.contains("\\"))
        XCTAssertTrue(directoryName.unicodeScalars.allSatisfy { !CharacterSet.controlCharacters.contains($0) })

        let actualBytes = try await portalBytes(
            "/api/tasks/\(taskID)/file-fetches/\(fetchID)/content", headers: ownerSessionHeaders)
        let actualHash = SHA256.hash(data: actualBytes).map { String(format: "%02x", $0) }.joined()
        XCTAssertEqual(actualBytes, expectedBytes)
        XCTAssertEqual(actualHash, expectedHash)

        app.buttons["morde.nav.tab.tasks"].tap()
        let taskRow = app.buttons["morde.tasks.row.\(taskID)"]
        XCTAssertTrue(taskRow.waitForExistence(timeout: 30))
        taskRow.tap()
        let fetchStatus = app.staticTexts["morde.task.fileFetch.status.\(fetchID)"]
        XCTAssertTrue(fetchStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(fetchStatus.label.localizedCaseInsensitiveContains("received"))
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.directory.\(fetchID)"].label.contains(directoryName))
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.path.\(fetchID)"].label.contains("reports/summary.txt"))
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.size.\(fetchID)"].label.contains(String(expectedBytes.count)))
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.sha256.\(fetchID)"].label.contains(expectedHash))
        XCTAssertEqual(actualBytes.count, expectedBytes.count)
    }

    @MainActor
    func testMordeG3PortalRestartRestoresSameTaskAndFileVersion() throws {
        let environment = ProcessInfo.processInfo.environment
        guard let username = environment["MORDE_G3_USERNAME"], !username.isEmpty,
              let password = environment["MORDE_G3_PASSWORD"], !password.isEmpty,
              let taskID = environment["MORDE_C40_TASK_ID"], !taskID.isEmpty,
              let fetchID = environment["MORDE_C40_FETCH_ID"], !fetchID.isEmpty,
              let expectedHash = environment["MORDE_C40_EXPECTED_SHA256"], expectedHash.count == 64 else {
            throw XCTSkip("Set local synthetic Portal credentials and C40 restart evidence for the recovery test.")
        }
        let configuredOrigin = environment["MORDE_G3_PORTAL_ORIGIN"] ?? "http://127.0.0.1:25051"
        let portalOrigin = Self.repairLoopbackSchemeSeparator(configuredOrigin)
        guard let components = URLComponents(string: portalOrigin),
              let scheme = components.scheme?.lowercased(), ["http", "https"].contains(scheme),
              let host = components.host?.lowercased(), ["127.0.0.1", "localhost"].contains(host),
              components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil,
              components.path.isEmpty || components.path == "/" else {
            XCTFail("The C40 recovery test requires a local loopback Portal origin.")
            return
        }

        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchArguments = ["-morde.server", portalOrigin, "-AppleLanguages", "(en)", "-AppleLocale", "en_US"]
        app.launch()
        let usernameField = app.textFields["morde.auth.username"]
        if usernameField.waitForExistence(timeout: 5) {
            usernameField.tap()
            usernameField.typeText(username)
            let passwordField = app.secureTextFields["morde.auth.password"]
            passwordField.tap()
            passwordField.typeText(password)
            app.buttons["morde.auth.submit"].tap()
        }

        let tasksTab = app.buttons["morde.nav.tab.tasks"]
        XCTAssertTrue(tasksTab.waitForExistence(timeout: 30), "The G3 account should restore its task list after Portal restart.")
        tasksTab.tap()
        let taskRow = app.buttons["morde.tasks.row.\(taskID)"]
        XCTAssertTrue(taskRow.waitForExistence(timeout: 30), "The same completed Task should remain in the account history.")
        taskRow.tap()
        XCTAssertTrue(app.staticTexts["morde.task.objective"].waitForExistence(timeout: 15))
        let fetchStatus = app.staticTexts["morde.task.fileFetch.status.\(fetchID)"]
        XCTAssertTrue(fetchStatus.waitForExistence(timeout: 20))
        XCTAssertTrue(fetchStatus.label.localizedCaseInsensitiveContains("received"))
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.path.\(fetchID)"].label.contains("reports/summary.txt"))
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.sha256.\(fetchID)"].label.contains(expectedHash))
    }

    @MainActor
    func testMordeG3PortalOfflineOutboxStaysWithOriginalAccount() async throws {
        let environment = ProcessInfo.processInfo.environment
        guard let configuredOrigin = environment["MORDE_G3_PORTAL_ORIGIN"],
              let accountAName = environment["MORDE_C40_ACCOUNT_A_USERNAME"],
              let accountAPassword = environment["MORDE_C40_ACCOUNT_A_PASSWORD"],
              let accountBName = environment["MORDE_C40_ACCOUNT_B_USERNAME"],
              let accountBPassword = environment["MORDE_C40_ACCOUNT_B_PASSWORD"],
              !accountAName.isEmpty, !accountAPassword.isEmpty, !accountBName.isEmpty, !accountBPassword.isEmpty else {
            throw XCTSkip("Set the local G3 Portal origin and two local C40 synthetic accounts.")
        }
        let portalOrigin = Self.repairLoopbackSchemeSeparator(configuredOrigin)
        guard let components = URLComponents(string: portalOrigin),
              let scheme = components.scheme?.lowercased(), ["http", "https"].contains(scheme),
              let host = components.host?.lowercased(), Self.isLocalPortalHost(host),
              components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil,
              components.path.isEmpty || components.path == "/" else {
            XCTFail("The C40 account-isolation test requires a local loopback Portal origin.")
            return
        }
        var originComponents = components
        originComponents.scheme = scheme
        originComponents.host = host
        originComponents.path = ""
        let normalizedOrigin = originComponents.string!
        let baseURL = URL(string: normalizedOrigin)!
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        let session = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        defer { session.invalidateAndCancel() }

        func portalResponse(_ path: String, method: String = "GET", cookie: String? = nil,
                            body: [String: Any]? = nil) async throws -> (Data, HTTPURLResponse) {
            guard let url = URL(string: path, relativeTo: baseURL)?.absoluteURL else { throw URLError(.badURL) }
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.httpShouldHandleCookies = false
            request.cachePolicy = .reloadIgnoringLocalCacheData
            request.setValue("application/json", forHTTPHeaderField: "Accept")
            if method != "GET" { request.setValue(normalizedOrigin, forHTTPHeaderField: "Origin") }
            if let cookie { request.setValue("ch_portal=\(cookie)", forHTTPHeaderField: "Cookie") }
            if let body {
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
                request.httpBody = try JSONSerialization.data(withJSONObject: body)
            }
            let (data, response) = try await session.data(for: request)
            guard let httpResponse = response as? HTTPURLResponse,
                  ios03HTTPResponseMatchesOrigin(httpResponse, origin: baseURL) else {
                throw URLError(.badServerResponse)
            }
            return (data, httpResponse)
        }

        func portalJSON(_ path: String, cookie: String) async throws -> [String: Any] {
            let (data, response) = try await portalResponse(path, cookie: cookie)
            guard response.statusCode == 200,
                  let value = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw URLError(.cannotParseResponse)
            }
            return value
        }

        func loginCookie(_ name: String, _ password: String) async throws -> String {
            let (data, response) = try await portalResponse("/api/auth/login", method: "POST",
                body: ["name": name, "password": password])
            guard response.statusCode == 200,
                  let login = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                  login["user"] is [String: Any] else { throw URLError(.userAuthenticationRequired) }
            let headers = Dictionary(uniqueKeysWithValues: response.allHeaderFields.compactMap { item -> (String, String)? in
                guard let name = item.key as? String, let value = item.value as? String else { return nil }
                return (name, value)
            })
            guard let cookie = HTTPCookie.cookies(withResponseHeaderFields: headers, for: baseURL)
                    .first(where: { $0.name == "ch_portal" }), !cookie.value.isEmpty else {
                throw URLError(.userAuthenticationRequired)
            }
            return cookie.value
        }

        func serverMessageCount(_ content: String, cookie: String) async throws -> Int {
            let conversations = try await portalJSON("/api/conversations?limit=100", cookie: cookie)
            guard let main = (conversations["items"] as? [[String: Any]])?.first(where: {
                $0["is_main"] as? Bool == true
            }), let conversationID = main["id"] as? String else { throw URLError(.cannotParseResponse) }
            let messages = try await portalJSON("/api/conversations/\(conversationID)/messages?limit=100", cookie: cookie)
            return (messages["items"] as? [[String: Any]] ?? []).filter {
                $0["role"] as? String == "user" && $0["content"] as? String == content
            }.count
        }

        let message = "C40 account-scoped offline message \(UUID().uuidString)"
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        if app.state != .notRunning { app.terminate() }
        app.launchArguments = ["-morde.server", normalizedOrigin,
            "-morde.portalMessageTransportFailureFixture",
            "-morde.portalMessageTransportFailureOrigin", normalizedOrigin,
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN"]
        app.launch()
        if app.buttons["morde.nav.menu"].waitForExistence(timeout: 5) {
            signOutCurrentMordeAccount(app)
            XCTAssertTrue(app.textFields["morde.auth.username"].waitForExistence(timeout: 60),
                          "The previous account must finish signing out before this test starts.")
        }
        if app.buttons["morde.auth.expiredSignIn"].waitForExistence(timeout: 3) {
            app.buttons["morde.auth.expiredSignIn"].tap()
        }

        func signIn(_ name: String, _ password: String) -> Bool {
            if app.buttons["morde.auth.expiredSignIn"].waitForExistence(timeout: 3) {
                app.buttons["morde.auth.expiredSignIn"].tap()
            }
            let username = app.textFields["morde.auth.username"]
            XCTAssertTrue(username.waitForExistence(timeout: 15))
            username.tap()
            if let value = username.value as? String, value != username.placeholderValue {
                username.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: value.count))
            }
            username.typeText(name)
            let passwordField = app.secureTextFields["morde.auth.password"]
            passwordField.tap()
            if let value = passwordField.value as? String, value != passwordField.placeholderValue {
                passwordField.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: value.count))
            }
            passwordField.typeText(password)
            let submit = app.buttons["morde.auth.submit"]
            XCTAssertTrue(submit.waitForExistence(timeout: 5))
            XCTAssertTrue(submit.isEnabled)
            submit.tap()
            let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
            let allowLocalNetwork = springboard.alerts.buttons
                .matching(NSPredicate(format: "label IN %@", ["Allow", "允许"])).firstMatch
            if allowLocalNetwork.waitForExistence(timeout: 5) { allowLocalNetwork.tap() }
            let menu = app.buttons["morde.nav.menu"]
            let chatTab = app.buttons["morde.nav.tab.chat"]
            guard chatTab.waitForExistence(timeout: 60) else {
                let alertText = app.alerts.firstMatch.staticTexts.allElementsBoundByIndex
                    .map(\.label).filter { !$0.isEmpty }.joined(separator: " | ")
                XCTFail("Sign-in did not reach an authenticated route; alert text: \(alertText.isEmpty ? "<none>" : alertText), loginForm=\(app.textFields["morde.auth.username"].exists), composer=\(app.textFields["morde.chat.composer"].exists)")
                return false
            }
            if !menu.exists { chatTab.tap() }
            guard menu.waitForExistence(timeout: 10) else {
                XCTFail("Sign-in reached the app but the chat navigation menu did not appear.")
                return false
            }
            chatTab.tap()
            guard app.textFields["morde.chat.composer"].waitForExistence(timeout: 30) else {
                XCTFail("Sign-in reached the app shell but the chat composer did not load.")
                return false
            }
            return true
        }

        func signOutAndWaitForLogin() {
            signOutCurrentMordeAccount(app)
            XCTAssertTrue(app.textFields["morde.auth.username"].waitForExistence(timeout: 60),
                          "Sign-out must complete before changing accounts or relaunching the app.")
        }

        guard signIn(accountAName, accountAPassword) else { return }
        let accountACookie = try await loginCookie(accountAName, accountAPassword)
        let composerA = app.textFields["morde.chat.composer"]
        composerA.tap()
        composerA.typeText(message)
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        XCTAssertTrue(send.isEnabled)
        send.tap()
        XCTAssertTrue(app.staticTexts[message].waitForExistence(timeout: 20))
        XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 20))
        let beforeSwitchCount = try await serverMessageCount(message, cookie: accountACookie)
        XCTAssertEqual(beforeSwitchCount, 0, "The failed transport request must remain only in Account A's local outbox.")

        signOutAndWaitForLogin()
        guard signIn(accountBName, accountBPassword) else { return }
        XCTAssertFalse(app.staticTexts[message].exists,
                       "Account B must not display Account A's queued message.")
        let accountBCookie = try await loginCookie(accountBName, accountBPassword)
        let accountBCount = try await serverMessageCount(message, cookie: accountBCookie)
        XCTAssertEqual(accountBCount, 0, "Account B must not receive Account A's queued message on the Portal.")

        signOutAndWaitForLogin()
        app.terminate()
        app.launchArguments = ["-morde.server", normalizedOrigin,
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN"]
        app.launch()
        guard signIn(accountAName, accountAPassword) else { return }
        XCTAssertTrue(app.staticTexts[message].waitForExistence(timeout: 60))
        XCTAssertTrue(app.staticTexts["已发送"].waitForExistence(timeout: 60),
                      "Returning to Account A with connectivity restored must reconcile the saved outbox item.")
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", message)).count, 1)
        let afterRecoveryCount = try await serverMessageCount(message, cookie: accountACookie)
        XCTAssertEqual(afterRecoveryCount, 1, "The same queued client message must be accepted exactly once.")

        _ = try? await portalResponse("/api/auth/logout", method: "POST", cookie: accountACookie)
        _ = try? await portalResponse("/api/auth/logout", method: "POST", cookie: accountBCookie)
    }

    func testMordeDesignNavigationRoutes() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture", "-morde.localExecutionFixture"])
        let menu = app.buttons["morde.nav.menu"]
        XCTAssertTrue(app.buttons["morde.nav.tab.chat"].isSelected)
        XCTAssertFalse(app.buttons["morde.chat.taskTarget"].exists,
                       "Task target selection must stay in the approved long-press/menu entry.")
        attachScreen(app, named: "MDA-01-chat-bottom-navigation")
        for tab in ["chat", "tasks", "approvals", "resources"] {
            XCTAssertTrue(app.buttons["morde.nav.tab.\(tab)"].exists, "Missing \(tab) tab")
        }
        XCTAssertFalse(app.buttons["项目"].exists)
        XCTAssertFalse(app.buttons["通知"].exists)

        app.buttons["morde.nav.tab.tasks"].tap()
        XCTAssertTrue(app.buttons["morde.tasks.newTask"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.buttons["morde.nav.tab.tasks"].isSelected)
        attachScreen(app, named: "MDA-01-tasks-bottom-navigation")
        menu.tap()
        XCTAssertTrue(app.buttons["morde.nav.drawer.eventChain"].waitForExistence(timeout: 5))
        app.buttons["morde.nav.drawer.eventChain"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.eventChain.empty"].waitForExistence(timeout: 10) ||
                      app.descendants(matching: .any)["morde.eventChain.taskTitle"].waitForExistence(timeout: 10))
        for tab in ["chat", "tasks", "approvals", "resources"] {
            XCTAssertFalse(app.buttons["morde.nav.tab.\(tab)"].isSelected,
                           "The event-chain page does not select a primary tab.")
        }

        menu.tap()
        app.buttons["morde.nav.drawer.friends"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.placeholder.friends"].waitForExistence(timeout: 10))
        for tab in ["chat", "tasks", "approvals", "resources"] {
            XCTAssertFalse(app.buttons["morde.nav.tab.\(tab)"].isSelected,
                           "The friends placeholder does not select a primary tab.")
        }
        XCTAssertFalse(app.buttons["morde.friends.add"].exists,
                       "Friend actions stay hidden until the feature is implemented.")
        attachScreen(app, named: "MDA-09-friends-placeholder")
        menu.tap()
        app.buttons["morde.nav.drawer.codexSessions"].tap()
        XCTAssertTrue(app.buttons["morde.codex.refresh"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["没有可用的已授权 PC 安装。"].waitForExistence(timeout: 10),
                      "The empty Codex sessions state must render after installations load.")
        for tab in ["chat", "tasks", "approvals", "resources"] {
            XCTAssertFalse(app.buttons["morde.nav.tab.\(tab)"].isSelected,
                           "The Codex sessions page does not select a primary tab.")
        }
        attachScreen(app, named: "MDA-10-codex-sessions")
        XCTAssertTrue(menu.waitForExistence(timeout: 5))

        menu.tap()
        let settings = app.buttons["设置"]
        XCTAssertTrue(settings.waitForExistence(timeout: 5))
        settings.tap()
        for row in ["account", "connectors", "devices", "credentials", "permissions",
                    "approvalRules", "notifications", "appearance", "about"] {
            XCTAssertTrue(app.descendants(matching: .any)["morde.settings.row.\(row)"].waitForExistence(timeout: 5),
                          "Missing settings row \(row)")
        }
        XCTAssertTrue(app.buttons["morde.settings.executionControl"].exists)
        for tab in ["chat", "tasks", "approvals", "resources"] {
            XCTAssertFalse(app.buttons["morde.nav.tab.\(tab)"].isSelected,
                           "The settings page does not select a primary tab.")
        }
        attachScreen(app, named: "MDA-13 settings root")
    }

    func testMordeDrawerGeometrySearchAndConversationPagination() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture"])

        let menu = app.buttons["morde.nav.menu"]
        XCTAssertTrue(menu.waitForExistence(timeout: 10))
        XCTAssertEqual(menu.frame.minX, 22, accuracy: 1)
        XCTAssertEqual(menu.frame.width, 38, accuracy: 1)

        let tabFrames = ["chat", "tasks", "approvals", "resources"].map {
            app.buttons["morde.nav.tab.\($0)"].frame
        }
        XCTAssertEqual(tabFrames.map(\.width).max()! - tabFrames.map(\.width).min()!, 0, accuracy: 1)
        XCTAssertTrue(zip(tabFrames, tabFrames.dropFirst()).allSatisfy { $0.0.minX < $0.1.minX })

        menu.tap()
        let settings = app.buttons["morde.nav.drawer.settings"]
        let newChat = app.buttons["morde.nav.drawer.newChat"]
        let search = app.textFields["morde.nav.drawer.search"]
        let searchContainer = app.descendants(matching: .any)["morde.nav.drawer.search.container"]
        XCTAssertTrue(settings.waitForExistence(timeout: 5))
        XCTAssertTrue(newChat.exists)
        XCTAssertTrue(searchContainer.exists)
        attachScreen(app, named: "MDA-01-drawer-geometry-open")
        XCTAssertEqual(settings.frame.width, 38, accuracy: 1)
        XCTAssertEqual(newChat.frame.width, 38, accuracy: 1)
        XCTAssertEqual(searchContainer.frame.midY, settings.frame.midY, accuracy: 1)
        XCTAssertEqual(searchContainer.frame.midY, newChat.frame.midY, accuracy: 1)
        XCTAssertGreaterThanOrEqual(search.frame.height, 38, "The editable hit target must cover the designed 38 pt capsule.")

        let firstPageConversation = app.buttons["morde.nav.drawer.conversation-c2345678"]
        XCTAssertTrue(firstPageConversation.waitForExistence(timeout: 10))
        XCTAssertEqual(firstPageConversation.images.count, 0,
                       "Side chats use the text-only rows shown in the design.")
        let secondPageConversation = app.buttons["morde.nav.drawer.conversation-c3456789"]
        let drawerScroll = app.scrollViews["morde.nav.drawer.scroll"]
        XCTAssertTrue(drawerScroll.exists)
        for _ in 0..<5 where !secondPageConversation.exists {
            drawerScroll.swipeUp()
        }
        XCTAssertTrue(secondPageConversation.waitForExistence(timeout: 15),
                      "Opening the drawer should load the next conversation page when its last row appears.")
        XCTAssertFalse(app.buttons["morde.nav.drawer.projects"].exists,
                       "The legacy project-management route is not part of the approved design drawer.")
        XCTAssertFalse(app.buttons["项目"].exists)
        XCTAssertFalse(app.buttons["通知"].exists)

        XCTAssertTrue(waitForHittable(search))
        search.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 5))
        search.typeText("Needle")
        for _ in 0..<5 where !secondPageConversation.exists {
            drawerScroll.swipeUp()
        }
        XCTAssertTrue(secondPageConversation.waitForExistence(timeout: 5))
        XCTAssertFalse(firstPageConversation.exists, "Search should filter conversation rows as text changes.")
        search.typeText("\n")
        XCTAssertTrue(settings.exists, "Submitting the live filter must not dismiss the drawer.")
    }

    func testMordeTaskListClearsStaleRowsAfterPermissionRevocationAndRefreshRecovers() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesPermissionRecoveryFixture",
        ], loginName: "task-permission-recovery-user", resetExistingAccount: true)
        app.buttons["morde.nav.tab.tasks"].tap()

        let task = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        XCTAssertTrue(task.label.contains("Permission scoped local task"))

        let taskList = app.scrollViews["morde.tasks.list"]
        XCTAssertTrue(taskList.exists)
        let permissionError = app.descendants(matching: .any)["morde.tasks.loadError"]
        let moreTasks = app.buttons["morde.tasks.more"]
        XCTAssertTrue(waitForHittable(moreTasks, timeout: 10),
                      "The first page should expose its server pagination control.")
        moreTasks.tap()
        XCTAssertTrue(permissionError.waitForExistence(timeout: 15),
                      "Loading the next page after the initial rows should surface the revoked permission.")
        XCTAssertFalse(task.exists,
                       "A 403 while loading a later page clears task rows from the account after access is revoked.")
        XCTAssertFalse(app.buttons["Retry loading"].exists,
                       "The task list recovers through pull to refresh without a separate retry button.")
        attachScreen(app, named: "MDA-03 task list after permission revocation")

        let retryStart = taskList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.05))
        let retryEnd = taskList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.65))
        retryStart.press(forDuration: 0.05, thenDragTo: retryEnd)
        XCTAssertTrue(task.waitForExistence(timeout: 15),
                      "A later successful refresh should reload tasks after permission is restored.")
        XCTAssertFalse(permissionError.exists)
        attachScreen(app, named: "MDA-03 task list after permission restoration")
    }

    func testMordeChatShowsConcurrentTasksAndK2ResultProvenance() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ], resetExistingAccount: true)

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        XCTAssertTrue(composer.isEnabled, "Task status must not block an independent conversation message.")
        XCTAssertTrue(app.staticTexts["Task A coordinator"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Task B research"].waitForExistence(timeout: 15),
                      "Each Task in the same conversation should keep its own status row.")
        XCTAssertEqual(app.staticTexts["morde.chat.task.validation.q0000201"].label, "待复核",
                       "An omitted validation object defaults conservatively to pending.")
        XCTAssertEqual(app.staticTexts["morde.chat.task.validation.q0000202"].label, "通过",
                       "The chat card shows the overall validation state only.")
        XCTAssertFalse(app.staticTexts["morde.task.validation.explanation"].exists,
                       "Validation explanations stay in Task details.")

        XCTAssertFalse(app.staticTexts["Synthetic hidden task step"].exists,
                       "Task steps should remain in Task details instead of expanding inside the main conversation.")
        XCTAssertFalse(app.staticTexts["q0000202 · 所需修订 1"].exists,
                       "Dependency details should stay in Task details.")
        XCTAssertFalse(app.staticTexts["等待依赖任务"].exists)
        XCTAssertFalse(app.staticTexts["Read source material"].exists)
        XCTAssertFalse(app.staticTexts["等待整理结果"].exists)
        let source = app.descendants(matching: .any)["morde.chat.message.source.q0000202.r1.e7"]
        XCTAssertTrue(source.waitForExistence(timeout: 15))
        XCTAssertTrue(source.label.contains("Raw child task result from local research."))
        attachScreen(app, named: "C20 concurrent tasks and source provenance")

        let coordinator = app.descendants(matching: .any).matching(identifier: "morde.chat.taskSummary")
            .containing(.staticText, identifier: "morde.chat.task.validation.q0000201").firstMatch
        let openCoordinator = coordinator.buttons["morde.taskDetail.open"]
        XCTAssertTrue(openCoordinator.waitForExistence(timeout: 15))
        openCoordinator.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.dependencies"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["q0000202 · 所需修订 1"].exists)
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.childJobs"].exists)
        XCTAssertTrue(app.staticTexts["Read source material"].exists)
        XCTAssertTrue(app.staticTexts["Synthetic hidden task step"].exists,
                      "Task details should continue to show the complete step list.")
        XCTAssertEqual(app.staticTexts["morde.task.validation.state"].label, "待复核")
        XCTAssertEqual(app.staticTexts["morde.task.validation.explanation"].label,
                       "独立复核尚未完成，不代表验证通过。")
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.resultReview"].exists)
        XCTAssertTrue(app.staticTexts["来源 q0000202 · 修订 1 · 事件 7"].exists)
        attachScreen(app, named: "C20 task detail with K2 relationships")
    }

    func testPublishedAssistantResultKeepsTaskDetailsInParallelTaskList() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-morde.localTaskPublishedResultLinkFixture",
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ], resetExistingAccount: true)

        let result = app.staticTexts["Coordinator reply using the research result."]
        XCTAssertTrue(result.waitForExistence(timeout: 15), "The published assistant reply should appear in its conversation.")
        XCTAssertFalse(app.buttons["morde.chat.message.taskResult.open.q0000202"].exists,
                       "Assistant result messages should not navigate into Task dynamics.")
        XCTAssertFalse(app.buttons["morde.chat.message.taskResult.open.q0000201"].exists,
                       "Task dynamics remain independent from message result provenance.")

        app.buttons["morde.nav.tab.tasks"].tap()
        let taskRow = app.buttons["morde.tasks.row.q0000202"]
        XCTAssertTrue(taskRow.waitForExistence(timeout: 15),
                      "The published result Task should remain accessible from the task list.")
        taskRow.tap()
        let objective = app.staticTexts["morde.task.objective"]
        XCTAssertTrue(objective.waitForExistence(timeout: 15), "The independent task list should open the Task detail screen.")
        XCTAssertEqual(objective.label, "Task B research")
        XCTAssertTrue(app.staticTexts["morde.task.status"].waitForExistence(timeout: 15),
                      "The same authorized Task's live dynamics should load after navigation.")
        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.chat"].tap()
        XCTAssertTrue(result.exists,
                      "Navigating through Tasks must leave the current conversation selected.")
    }

    func testPublishedTaskResultCanBeConfirmedInNativeChat() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ], resetExistingAccount: true, useResultConfirmationHTTPFixture: true)

        let confirm = app.buttons["morde.chat.task-result.confirm.q0000202"]
        XCTAssertTrue(confirm.waitForExistence(timeout: 15),
                      "A published final result should offer an explicit receipt confirmation.")
        confirm.tap()

        let confirmed = app.descendants(matching: .any)["morde.chat.task-result.confirmed.q0000202"]
        XCTAssertTrue(confirmed.waitForExistence(timeout: 10),
                      "The native chat should reflect the confirmed receipt after the server accepts it.")
        XCTAssertEqual(localPortalFixtureServer?.recordedResultConfirmationRequests(), 1,
                       "The confirmation action should send exactly one request to the local Portal fixture.")
    }

    func testMordeChatShowsExternalWaitOutcomeInChinese() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-morde.localTaskExternalWaitFixture",
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ], useExternalWaitHTTPFixture: true)

        let waitCard = app.descendants(matching: .any)["morde.chat.task.externalWait"].firstMatch
        XCTAssertTrue(waitCard.waitForExistence(timeout: 15),
                      "The current-revision external wait should be shown in the conversation Task card.")
        for expected in [
            "等待外部条件", "待满足条件：", "Connector authorization is restored",
            "The demo workspace is available", "下次检查：", "连接器状态变化", "电脑重新上线",
            "收到外部确认", "关联资源变化", "工作区变化", "等待期限：", "任务会暂停，由你决定是否继续。",
        ] {
            let text = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", expected)).firstMatch
            XCTAssertTrue(text.waitForExistence(timeout: 10), "Expected external-wait detail: \(expected)")
        }
        let visibleLabels = app.staticTexts.allElementsBoundByIndex.map(\.label)
        XCTAssertFalse(visibleLabels.contains("MISMATCHED REVISION MUST STAY HIDDEN"),
                       "A stale external_wait revision must be omitted from the Task card.")
        XCTAssertFalse(visibleLabels.contains(where: {
            $0.contains("q0000201") || $0.contains("connector_state_changed") ||
                $0.contains("wait_sequence") || $0.contains("task_revision")
        }), "Internal task and event identifiers must not be presented to the user.")
    }

    func testMordeChatShowsExternalWaitOutcomeInEnglish() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-morde.localTaskExternalWaitFixture",
            "-AppleLanguages", "(en)", "-AppleLocale", "en_US",
        ], useExternalWaitHTTPFixture: true)

        let waitCard = app.descendants(matching: .any)["morde.chat.task.externalWait"].firstMatch
        XCTAssertTrue(waitCard.waitForExistence(timeout: 15),
                      "The current-revision external wait should be shown in the conversation Task card.")
        for expected in [
            "Waiting for an external condition", "Blocked requirements:", "Connector authorization is restored",
            "The demo workspace is available", "Next recheck:", "Connector status changed",
            "Computer back online", "External confirmation received", "Related resource changed",
            "Workspace changed", "Wait expires:", "you decide whether it continues.",
        ] {
            let text = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", expected)).firstMatch
            XCTAssertTrue(text.waitForExistence(timeout: 10), "Expected external-wait detail: \(expected)")
        }
        let visibleLabels = app.staticTexts.allElementsBoundByIndex.map(\.label)
        XCTAssertFalse(visibleLabels.contains("MISMATCHED REVISION MUST STAY HIDDEN"),
                       "A stale external_wait revision must be omitted from the Task card.")
        XCTAssertFalse(visibleLabels.contains(where: {
            $0.contains("q0000201") || $0.contains("connector_state_changed") ||
                $0.contains("wait_sequence") || $0.contains("task_revision")
        }), "Internal task and event identifiers must not be presented to the user.")
    }

    func testMordeChatRefreshesExternalWaitAfterWakeAndReconnect() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-morde.localTaskExternalWaitFixture",
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ], useExternalWaitHTTPFixture: true, useExternalWaitTransitionFixture: true)

        let activeWait = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "等待外部条件")).firstMatch
        XCTAssertTrue(activeWait.waitForExistence(timeout: 20),
                      "The current Task should first show that its external requirement is still pending.")
        guard let fixture = localPortalFixtureServer else { return XCTFail("Missing isolated local fixture") }
        let eventDeadline = Date().addingTimeInterval(12)
        while fixture.externalWaitEventRequestCount() == 0 && Date() < eventDeadline {
            Thread.sleep(forTimeInterval: 0.1)
        }
        XCTAssertGreaterThan(fixture.externalWaitEventRequestCount(), 0,
                             "The client should establish its Task event subscription before the wake signal.")

        let snapshotsBeforeWake = fixture.externalWaitTaskSnapshotRequestCount()
        fixture.advanceExternalWait(to: 1)
        let readyWait = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "等待服务端复查")).firstMatch
        XCTAssertTrue(readyWait.waitForExistence(timeout: 20),
                      "The wake event should cause the client to refresh the Task into its recheck-ready state.")
        XCTAssertGreaterThan(fixture.externalWaitTaskSnapshotRequestCount(), snapshotsBeforeWake,
                             "The event must trigger a fresh Task snapshot from the Portal.")
        let unverified = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "条件是否满足仍待核实")).firstMatch
        XCTAssertTrue(unverified.exists,
                      "A wake event only schedules a recheck; it must not be presented as verified or completed.")
        XCTAssertFalse(app.staticTexts["已完成"].exists,
                       "The Task must remain nonterminal until the server rechecks the condition.")

        app.terminate()
        app.launch()
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "等待服务端复查"))
            .firstMatch.waitForExistence(timeout: 20),
            "After relaunch, the client should reconnect to the persisted ready-to-recheck state.")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "条件是否满足仍待核实"))
            .firstMatch.exists,
            "Reconnecting must not turn an unverified condition into a completed result.")
        XCTAssertFalse(app.staticTexts["已完成"].exists)
    }

    func testMordeChatAndTaskDetailsExplainStepWait() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-morde.localTaskStepWaitFixture",
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ], useExternalWaitHTTPFixture: true, useStepWaitFixture: true)

        let waitingStatus = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "等待步骤条件")).firstMatch
        XCTAssertTrue(waitingStatus.waitForExistence(timeout: 20),
                      "The chat should distinguish a Task waiting on a plan step from a completed Task.")
        XCTAssertTrue(app.staticTexts["Wait for connector authorization"].exists,
                      "The chat should show which step is waiting.")
        XCTAssertFalse(app.staticTexts["已完成"].exists)

        app.buttons["morde.nav.tab.tasks"].tap()
        let taskRow = app.buttons["morde.tasks.row.q0000203"]
        XCTAssertTrue(taskRow.waitForExistence(timeout: 20),
                      "The waiting Task should remain available to inspect in the Task list.")
        taskRow.tap()
        let taskStatus = app.staticTexts["morde.task.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(taskStatus.label.contains("等待步骤条件"))
        let waitingStep = app.descendants(matching: .any)["morde.task.step.s0000203"]
        XCTAssertTrue(waitingStep.waitForExistence(timeout: 15),
                      "Task details should show the actual step that is blocked on the configured condition.")
        XCTAssertTrue(waitingStep.label.contains("Wait for connector authorization"))
        XCTAssertTrue(waitingStep.label.contains("已排队"),
                      "The step details should retain its wait/queued fact rather than claim completion.")
    }

    func testMordeStoppingTaskBLeavesTaskARunning() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskK2Fixture", "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ])
        XCTAssertTrue(app.staticTexts["Task A coordinator"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Task B research"].exists)

        let stopB = assertChatLongPressMenuOffersStopTask(app, taskID: "q0000202")
        XCTAssertTrue(stopB.waitForExistence(timeout: 5))
        stopB.tap()

        app.buttons["morde.nav.tab.tasks"].tap()
        let taskAStatus = app.staticTexts["morde.tasks.row.status.q0000201"]
        let taskBStatus = app.staticTexts["morde.tasks.row.status.q0000202"]
        XCTAssertTrue(taskAStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(taskBStatus.waitForExistence(timeout: 15))
        let taskBStopped = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label == %@", "已取消"), object: taskBStatus)
        XCTAssertEqual(XCTWaiter.wait(for: [taskBStopped], timeout: 15), .completed,
                       "The task list presents terminal Task B as stopped.")
        XCTAssertTrue(taskAStatus.label.contains("执行中"),
                      "Stopping Task B must leave Task A running.")
        XCTAssertEqual(taskBStatus.label, "已取消")
    }

    func testMordeBusyConcurrentTasksAcceptIndependentMessage() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskK2Fixture"])
        XCTAssertTrue(app.staticTexts["Task A coordinator"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Task B research"].exists)

        let composer = app.textFields["morde.chat.composer"]
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(composer.waitForExistence(timeout: 10))
        XCTAssertTrue(composer.isEnabled)
        composer.tap()
        composer.typeText("Independent message while both tasks run")
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        XCTAssertTrue(send.isEnabled)
        send.tap()

        XCTAssertTrue(app.staticTexts["Independent message while both tasks run"].waitForExistence(timeout: 20),
                      "An active conversation Task must not block sending an unassigned independent message.")
        XCTAssertTrue(app.staticTexts["Task A coordinator"].exists)
        XCTAssertTrue(app.staticTexts["Task B research"].exists)
    }

    func testMordeApprovalInboxRefreshesAfterPCDecisionWhileOpen() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localApprovalPollingFixture"])
        app.buttons["morde.nav.tab.approvals"].tap()

        let approval = app.buttons["mif.approval.approve.q0000101:r0000001:1"]
        let range = app.staticTexts["mif.approval.range"]
        XCTAssertTrue(approval.waitForExistence(timeout: 20))
        XCTAssertEqual(range.label, "1–1 / 1")

        let empty = app.descendants(matching: .any)["mif.approval.empty.container"]
        XCTAssertTrue(empty.waitForExistence(timeout: 20),
                      "The inbox should refresh a decision made on PC without leaving the screen.")
        XCTAssertFalse(approval.exists)
        XCTAssertFalse(range.exists)
    }

    func testMordeTaskDetailShowsRealStepsWithoutBudget() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture"])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        attachScreen(app, named: "Current conversation and running task")
        task.tap()

        XCTAssertTrue(app.staticTexts["morde.task.objective"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Read task snapshot"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Review current changes"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", "当前"))
            .firstMatch.waitForExistence(timeout: 15),
            "The current step should expose its timeline marker to accessibility.")
        for tab in ["chat", "tasks", "approvals", "resources"] {
            XCTAssertFalse(app.buttons["morde.nav.tab.\(tab)"].isSelected,
                           "Task details do not select a primary tab in the design.")
        }
        let completedEvent = app.descendants(matching: .any)["morde.task.event.1"]
        XCTAssertTrue(completedEvent.waitForExistence(timeout: 15))
        XCTAssertEqual(completedEvent.value as? String, "已完成",
                       "A completed event stays completed even while its Task is still running.")
        XCTAssertTrue(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
        attachScreen(app, named: "MDA-04 task detail with aligned title and summary spacing")
    }

    func testMordeTaskDetailShowsMainAndSubagentActivitySeparateFromApproval() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskAgentActivityFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let task = app.buttons["morde.tasks.row.q7654321"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let taskStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(taskStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(taskStatus.label.contains("执行中"), "The synthetic Task remains active while both agents are visible.")

        let mainAgent = app.descendants(matching: .any)["morde.taskDynamics.agent.main-session"]
        XCTAssertTrue(mainAgent.waitForExistence(timeout: 15))
        XCTAssertTrue(mainAgent.label.contains("MAIN"))
        XCTAssertTrue(mainAgent.label.contains("模型 · 活动已开始"), mainAgent.label)

        let subagent = app.descendants(matching: .any)["morde.taskDynamics.agent.subagent-session"]
        XCTAssertTrue(subagent.waitForExistence(timeout: 15))
        XCTAssertTrue(subagent.label.contains("SUBAGENT 01"))
        XCTAssertTrue(subagent.label.contains("工具 · 等待响应"), subagent.label)

        let mainGroup = app.descendants(matching: .any)["morde.taskDynamics.agentGroup.main-session"]
        let subagentGroup = app.descendants(matching: .any)["morde.taskDynamics.agentGroup.subagent-session"]
        XCTAssertTrue(mainGroup.descendants(matching: .any)["morde.taskDynamics.workItem.s7654321"].exists,
                      "The main step should remain grouped under MAIN.")
        XCTAssertTrue(subagentGroup.descendants(matching: .any)["morde.taskDynamics.workItem.s7654322"].exists,
                      "The waiting tool step should remain grouped under SUBAGENT 01.")

        let mainActivity = mainGroup.descendants(matching: .any)["morde.task.activityItem.r7654321"]
        XCTAssertTrue(mainActivity.waitForExistence(timeout: 15),
                      "The latest activity record should appear in the existing MAIN group.")
        let subagentSummary = subagentGroup.descendants(matching: .any)["morde.task.activityItem.r7654324"]
        XCTAssertTrue(subagentSummary.waitForExistence(timeout: 15))
        XCTAssertFalse(subagentGroup.descendants(matching: .any)["morde.task.activityItem.r7654322"].exists,
                       "A tool activity with the same stable step ID should not duplicate the existing tool work item.")
        let unassignedGroup = app.descendants(matching: .any)["morde.taskDynamics.agentGroup.unassigned"]
        XCTAssertTrue(unassignedGroup.waitForExistence(timeout: 15),
                      "An unknown state with no agent attribution stays in the dynamics unassigned group.")
        XCTAssertTrue(unassignedGroup.descendants(matching: .any)["morde.task.activityItem.r7654325"].exists,
                      "The unknown attribution record should remain inside its unassigned group.")

        XCTAssertFalse(app.staticTexts["morde.task.approval.object"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.approve.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.reject.r0000001"].exists)
        XCTAssertFalse(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "审批")).firstMatch.exists,
                        "A tool waiting state must not create an approval card or label.")

        mainActivity.tap()
        let activityContent = app.descendants(matching: .any)["morde.task.activityDetail.content"]
        XCTAssertTrue(activityContent.waitForExistence(timeout: 15))
        XCTAssertTrue(activityContent.label.contains("Synthetic detail page one."))
        let more = app.buttons["morde.task.activityDetail.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        more.tap()
        XCTAssertTrue(activityContent.waitForExistence(timeout: 10))
        XCTAssertTrue(activityContent.label.contains("Synthetic detail page two."),
                      "The native activity detail should append its cursor page.")
        app.buttons["morde.task.activityDetail.back"].tap()
        XCTAssertTrue(mainActivity.waitForExistence(timeout: 10),
                      "Returning from activity detail should restore the existing task timeline position.")
    }

    func testTaskActivityResumesInterruptedIncrementalPageWithoutLosingHistory() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture",
            "-morde.localTaskAgentActivityFixture", "-morde.localTaskActivityReconnectFixture"],
            resetExistingAccount: true)
        app.buttons["morde.nav.tab.tasks"].tap()
        let task = app.buttons["morde.tasks.row.q7654321"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let group = app.descendants(matching: .any)["morde.taskDynamics.agentGroup.main-session"]
        let original = group.descendants(matching: .any)["morde.task.activityItem.r7654321"]
        let firstUpdate = group.descendants(matching: .any)["morde.task.activityItem.r7654326"]
        let secondUpdate = group.descendants(matching: .any)["morde.task.activityItem.r7654327"]
        XCTAssertTrue(original.waitForExistence(timeout: 15))
        XCTAssertTrue(firstUpdate.waitForExistence(timeout: 20), "The first incremental page must be visible.")
        let disconnected = app.staticTexts["morde.task.activity.feedError.main-session"]
        XCTAssertTrue(disconnected.waitForExistence(timeout: 10), "The interrupted page must surface an error.")
        XCTAssertTrue(original.exists, "The old record must remain visible while the connection is unavailable.")
        XCTAssertTrue(firstUpdate.exists, "The already received page must survive the failed continuation.")
        XCTAssertTrue(secondUpdate.waitForExistence(timeout: 20),
                      "The fixture permits recovery only from the exact interrupted cursor.")
        XCTAssertTrue(original.exists)
        XCTAssertTrue(firstUpdate.exists)
        XCTAssertEqual(group.descendants(matching: .any).matching(identifier: "morde.task.activityItem.r7654326").count, 1)
        XCTAssertEqual(group.descendants(matching: .any).matching(identifier: "morde.task.activityItem.r7654327").count, 1)

        let more = app.buttons["morde.task.activity.more.main-session"]
        let scroll = app.scrollViews["morde.task.detailScroll"]
        for _ in 0..<5 where !more.isHittable { scroll.swipeUp() }
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        more.tap()
        let older = group.descendants(matching: .any)["morde.task.activityItem.r7654330"]
        XCTAssertTrue(older.waitForExistence(timeout: 10), "Older records remain loadable after reconnection.")
        XCTAssertTrue(original.exists)
        XCTAssertTrue(firstUpdate.exists)
        XCTAssertTrue(secondUpdate.exists)

        XCUIDevice.shared.press(.home)
        app.activate()
        XCTAssertTrue(original.waitForExistence(timeout: 10), "Foregrounding must preserve the original record.")
        XCTAssertTrue(firstUpdate.exists)
        XCTAssertTrue(secondUpdate.exists)
        XCTAssertTrue(older.exists)
    }

    func testTaskActivityRevocationRemovesPreviouslyVisibleContentAndMetadata() {
        assertTaskActivityRevocationRemovesPreviouslyVisibleContentAndMetadata(
            fixture: "-morde.localTaskActivityRevocationFixture")
    }

    func testTaskActivityRestrictedContentRemovesPreviouslyVisibleContentAndMetadata() {
        assertTaskActivityRevocationRemovesPreviouslyVisibleContentAndMetadata(
            fixture: "-morde.localTaskActivityRestrictedContentFixture")
    }

    private func assertTaskActivityRevocationRemovesPreviouslyVisibleContentAndMetadata(fixture: String) {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture",
            "-morde.localTaskAgentActivityFixture", fixture],
            resetExistingAccount: true)
        app.buttons["morde.nav.tab.tasks"].tap()
        let task = app.buttons["morde.tasks.row.q7654321"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let activity = app.descendants(matching: .any)["morde.task.activityItem.r7654321"]
        XCTAssertTrue(activity.waitForExistence(timeout: 15))
        activity.tap()
        let content = app.descendants(matching: .any)["morde.task.activityDetail.content"]
        let privateTitle = app.staticTexts["Local synthetic activity summary"]
        XCTAssertTrue(content.waitForExistence(timeout: 15))
        XCTAssertTrue(content.label.contains("Synthetic detail page one."))
        XCTAssertTrue(privateTitle.exists)
        let more = app.buttons["morde.task.activityDetail.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        more.tap()

        let restricted = app.staticTexts["morde.task.activityDetail.revoked"]
        XCTAssertTrue(restricted.waitForExistence(timeout: 15), "A denied content page must close the visible record.")
        XCTAssertFalse(content.exists, "Previously loaded content must be cleared after revocation.")
        XCTAssertFalse(privateTitle.exists, "Previously authorized record metadata must also be hidden.")
        XCTAssertFalse(more.exists)
    }

    func testTaskActivityDoesNotSurviveAccountSwitchForSameTaskAndRecordIDs() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localAccountIsolationFixture",
            "-morde.localEventChainAccountIsolationFixture", "-morde.localTaskActivityAccountIsolationFixture"],
            loginName: "account-a", resetExistingAccount: true)
        app.buttons["morde.nav.tab.tasks"].tap()
        let accountATask = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(accountATask.waitForExistence(timeout: 15))
        accountATask.tap()
        let activity = app.descendants(matching: .any)["morde.task.activityItem.r0000001"]
        XCTAssertTrue(activity.waitForExistence(timeout: 15))
        XCTAssertTrue(activity.label.contains("account-a-private-activity"))
        activity.tap()
        let content = app.descendants(matching: .any)["morde.task.activityDetail.content"]
        XCTAssertTrue(content.waitForExistence(timeout: 10))
        XCTAssertTrue(content.label.contains("account-a-private-content"))
        let more = app.buttons["morde.task.activityDetail.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        more.tap()
        let pageInFlight = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == false"), object: more)
        XCTAssertEqual(XCTWaiter.wait(for: [pageInFlight], timeout: 5), .completed,
                       "Account A's second content page must still be in flight when switching accounts.")
        app.buttons["morde.task.activityDetail.back"].tap()
        app.buttons["morde.task.back"].tap()
        signOutCurrentMordeAccount(app)

        signInLocalFixtureAccount(app, name: "account-b")
        let tasksTab = app.buttons["morde.nav.tab.tasks"]
        XCTAssertTrue(tasksTab.waitForExistence(timeout: 20))
        tasksTab.tap()
        let accountBTask = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(accountBTask.waitForExistence(timeout: 15))
        accountBTask.tap()
        XCTAssertTrue(activity.waitForExistence(timeout: 15))
        XCTAssertTrue(activity.label.contains("account-b-private-activity"))
        XCTAssertFalse(app.staticTexts["account-a-private-activity"].exists)
        activity.tap()
        XCTAssertTrue(content.waitForExistence(timeout: 10))
        XCTAssertTrue(content.label.contains("account-b-private-content"))
        XCTAssertFalse(content.label.contains("account-a-private-content"))
        let lateResponseReleased = expectation(description: "Account A's delayed activity page was released after B loaded")
        DispatchQueue.global().asyncAfter(deadline: .now() + 6) { lateResponseReleased.fulfill() }
        wait(for: [lateResponseReleased], timeout: 8)
        XCTAssertTrue(content.label.contains("account-b-private-content"))
        XCTAssertFalse(content.label.contains("account-a-late-private-content"),
                       "A late page from Account A must never appear in Account B's detail.")
    }

    func testMordeTaskTerminalDetailsKeepStatusStepsAndApprovedActions() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesStatusFixture", "-morde.localTaskTerminalResultTransitionFixture",
        ])
        func openResult(_ taskID: String, status: String) {
            let card = app.descendants(matching: .any).matching(identifier: "morde.chat.taskSummary")
                .containing(.staticText, identifier: "morde.chat.task.validation.\(taskID)").firstMatch
            let open = card.buttons["morde.taskDetail.open"]
            XCTAssertTrue(open.waitForExistence(timeout: 15))
            open.tap()
            let settled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label CONTAINS %@", status),
                                                     object: app.staticTexts["morde.task.status"])
            XCTAssertEqual(XCTWaiter.wait(for: [settled], timeout: 20), .completed,
                           "The already-open conversation task detail must show its verified terminal state.")
        }
        openResult("q0000005", status: "已完成")

        let completedStatus = app.staticTexts["morde.task.status"]
        XCTAssertTrue(completedStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(completedStatus.label.contains("已完成"))
        XCTAssertTrue(completedStatus.label.contains("Local completed result"))
        XCTAssertEqual(app.staticTexts["morde.task.validation.state"].label, "通过",
                       "The PASS fixture exercises local UI rendering only.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.step.s0000005"].exists)
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.activity.emptyHistory"].waitForExistence(timeout: 10))
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
        attachScreen(app, named: "MDA-04 completed task detail")

        app.buttons["morde.task.back"].tap()
        openResult("q0000006", status: "失败")

        let failedStatus = app.staticTexts["morde.task.status"]
        XCTAssertTrue(failedStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(failedStatus.label.contains("失败"))
        XCTAssertTrue(failedStatus.label.contains("Review failed output"))
        XCTAssertEqual(app.staticTexts["morde.task.validation.state"].label, "失败",
                       "The FAIL fixture exercises local UI rendering only.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.step.s0000007"].exists)
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.activity.emptyHistory"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.buttons["morde.task.action.retry:b0000001"].waitForExistence(timeout: 10),
                      "A failed batch item keeps the existing retry action in Task detail.")
        XCTAssertFalse(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
        attachScreen(app, named: "MDA-04 failed task detail with existing retry action")

        app.buttons["morde.task.back"].tap()
        openResult("q0000007", status: "已取消")

        let cancelledStatus = app.staticTexts["morde.task.status"]
        XCTAssertTrue(cancelledStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(cancelledStatus.label.contains("已取消"))
        XCTAssertTrue(cancelledStatus.label.contains("Local cancelled result"))
        let cancelledStepSummary = app.staticTexts.matching(
            NSPredicate(format: "label CONTAINS %@", "The local task was cancelled.")).firstMatch
        XCTAssertTrue(cancelledStepSummary.waitForExistence(timeout: 10))
        XCTAssertTrue(cancelledStepSummary.label.contains("已取消"),
                      "A cancelled task step must not be presented as an unknown status.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.activity.emptyHistory"].waitForExistence(timeout: 10))
        XCTAssertFalse(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.resume"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.retry:b0000001"].exists)
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
        attachScreen(app, named: "MDA-04 cancelled task detail without task actions")
    }

    func testMordeTaskWaitingDetailsShowApprovalAndClarificationControls() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskDetailRequestsFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let approvalTask = app.buttons["morde.tasks.row.q0000101"]
        XCTAssertTrue(approvalTask.waitForExistence(timeout: 15))
        approvalTask.tap()

        let approvalStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(approvalStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(approvalStatus.label.contains("等你审批"))
        XCTAssertTrue(app.staticTexts["Review local change"].exists)
        XCTAssertTrue(app.buttons["morde.task.approval.reject.r0000001"].exists)
        XCTAssertTrue(app.buttons["morde.task.approval.approve.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.clarification.submit"].exists)
        attachScreen(app, named: "MDA-04 waiting approval task detail")

        app.buttons["morde.task.back"].tap()
        let clarificationTask = app.buttons["morde.tasks.row.q0000102"]
        XCTAssertTrue(clarificationTask.waitForExistence(timeout: 10))
        clarificationTask.tap()

        let clarificationStatus = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(clarificationStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(clarificationStatus.label.contains("等待你补充信息"))
        let question = app.staticTexts["morde.task.clarification.question"]
        XCTAssertTrue(question.waitForExistence(timeout: 10))
        XCTAssertEqual(question.label, "A synthetic clarification, not an approval.")
        let answer = app.textFields["morde.task.clarification.answer"]
        let submit = app.buttons["morde.task.clarification.submit"]
        XCTAssertTrue(answer.exists)
        XCTAssertTrue(submit.exists)
        XCTAssertFalse(app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent"].exists,
                       "An ordinary clarification must remain text-only.")
        XCTAssertFalse(submit.isEnabled, "An empty answer must not be submitted.")
        XCTAssertFalse(app.buttons["morde.task.approval.approve.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.reject.r0000001"].exists)
        answer.tap()
        answer.typeText("Synthetic response")
        XCTAssertTrue(submit.isEnabled, "A nonempty answer should enable the existing submit action.")
        attachScreen(app, named: "MDA-04 waiting clarification task detail")
        submit.tap()
        let answeredStatus = app.staticTexts["morde.taskDynamics.status"]
        let completed = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label CONTAINS %@", "已完成"),
                                                  object: answeredStatus)
        XCTAssertEqual(XCTWaiter.wait(for: [completed], timeout: 15), .completed,
                       "The text-only answer should submit without a file-delivery field.")
    }

    func testMordeRouteFileDeliveryClarificationCanBeAnsweredWhileRunningPausingOrPaused() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesRouteClarificationFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let submit = app.buttons["morde.task.clarification.submit"]
        func selectIntent(_ option: XCUIElement, in picker: XCUIElement) {
            for _ in 0..<2 {
                if !option.exists { picker.tap() }
                XCTAssertTrue(option.waitForExistence(timeout: 5))
                option.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
                let ready = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: submit)
                if XCTWaiter.wait(for: [ready], timeout: 4) == .completed { return }
            }
            XCTFail("Sending the answer must become available after selecting a delivery intent.")
        }

        let initialIntentTask = app.buttons["morde.tasks.row.q0000103"]
        XCTAssertTrue(initialIntentTask.waitForExistence(timeout: 15))
        initialIntentTask.tap()
        let initialPicker = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent"]
        XCTAssertTrue(initialPicker.waitForExistence(timeout: 10))
        let initialAnswer = app.textFields["morde.task.clarification.answer"]
        initialAnswer.tap()
        initialAnswer.typeText("Only a chat answer is needed.")
        app.buttons["morde.task.clarification.keyboardDone"].tap()
        initialPicker.tap()
        let chatOnlyOption = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent.none"]
        XCTAssertTrue(chatOnlyOption.waitForExistence(timeout: 5))
        selectIntent(chatOnlyOption, in: initialPicker)
        submit.tap()
        let initialCompleted = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label CONTAINS %@", "已完成"),
            object: app.staticTexts["morde.taskDynamics.status"])
        XCTAssertEqual(XCTWaiter.wait(for: [initialCompleted], timeout: 15), .completed,
                       "The initial file-intent clarification must submit `none`.")

        app.buttons["morde.task.back"].tap()
        let routeTask = app.buttons["morde.tasks.row.q0000104"]
        XCTAssertTrue(routeTask.waitForExistence(timeout: 10))
        routeTask.tap()
        XCTAssertTrue(app.staticTexts["morde.taskDynamics.status"].label.contains("执行中"),
                      "The route update fixture should remain an active Task.")
        let routePicker = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent"]
        XCTAssertTrue(routePicker.waitForExistence(timeout: 10),
                      "A route file-delivery clarification must appear while the Task is running.")
        let routeAnswer = app.textFields["morde.task.clarification.answer"]
        routeAnswer.tap()
        routeAnswer.typeText("Please deliver a file.")
        app.buttons["morde.task.clarification.keyboardDone"].tap()
        routePicker.tap()
        let deliverFileOption = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent.required"]
        XCTAssertTrue(deliverFileOption.waitForExistence(timeout: 5))
        selectIntent(deliverFileOption, in: routePicker)
        submit.tap()
        let routeCompleted = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label CONTAINS %@", "已完成"),
            object: app.staticTexts["morde.taskDynamics.status"])
        XCTAssertEqual(XCTWaiter.wait(for: [routeCompleted], timeout: 15), .completed,
                       "The active route clarification must submit `required` with its exact call ID.")

        app.buttons["morde.task.back"].tap()
        let pausingTask = app.buttons["morde.tasks.row.q0000105"]
        XCTAssertTrue(pausingTask.waitForExistence(timeout: 10))
        pausingTask.tap()
        let pausingPicker = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent"]
        XCTAssertTrue(pausingPicker.waitForExistence(timeout: 10),
                      "A route file-delivery clarification must remain available while the Task is pausing.")
        XCTAssertTrue(app.staticTexts["morde.task.clarification.workspaceGuidance"].exists)
        let pausingAnswer = app.textFields["morde.task.clarification.answer"]
        pausingAnswer.tap()
        pausingAnswer.typeText("No file is needed.")
        app.buttons["morde.task.clarification.keyboardDone"].tap()
        pausingPicker.tap()
        XCTAssertFalse(app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent.required"].exists,
                       "File delivery must be unavailable without a bound Workspace.")
        let pausingNone = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent.none"]
        XCTAssertTrue(pausingNone.exists)
        selectIntent(pausingNone, in: pausingPicker)
        submit.tap()
        let pausingCompleted = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label CONTAINS %@", "已完成"),
            object: app.staticTexts["morde.taskDynamics.status"])
        XCTAssertEqual(XCTWaiter.wait(for: [pausingCompleted], timeout: 15), .completed,
                       "The route clarification must remain answerable while the Task is pausing.")

        app.buttons["morde.task.back"].tap()
        let pausedTask = app.buttons["morde.tasks.row.q0000106"]
        XCTAssertTrue(pausedTask.waitForExistence(timeout: 10))
        pausedTask.tap()
        let pausedPicker = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent"]
        XCTAssertTrue(pausedPicker.waitForExistence(timeout: 10),
                      "A route file-delivery clarification must remain available while the Task is paused.")
        XCTAssertTrue(app.staticTexts["morde.taskDynamics.status"].label.contains("暂停"))
        let pausedAnswer = app.textFields["morde.task.clarification.answer"]
        pausedAnswer.tap()
        pausedAnswer.typeText("Only a chat answer is needed.")
        app.buttons["morde.task.clarification.keyboardDone"].tap()
        pausedPicker.tap()
        let pausedNone = app.descendants(matching: .any)["morde.task.clarification.fileDeliveryIntent.none"]
        XCTAssertTrue(pausedNone.waitForExistence(timeout: 5))
        selectIntent(pausedNone, in: pausedPicker)
        submit.tap()
        let pausedCompleted = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label CONTAINS %@", "已完成"),
            object: app.staticTexts["morde.taskDynamics.status"])
        XCTAssertEqual(XCTWaiter.wait(for: [pausedCompleted], timeout: 15), .completed,
                       "The route clarification must remain answerable while the Task is paused.")
        app.terminate()
    }

    func testMordeTaskFileFetchShowsSafeProgressAndDoesNotBlockIndependentMessages() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture", "-morde.localTaskFileFetchFixture", "-morde.localTaskSequentialSendFixture",
            "-AppleLanguages", "(en)", "-AppleLocale", "en_US",
        ], resetExistingAccount: true, localFixturePort: 49731)
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let waiting = app.staticTexts["morde.task.fileFetch.status.o0000001"]
        XCTAssertTrue(waiting.waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Source device · Local Work Mac"].exists)
        XCTAssertTrue(app.staticTexts["Source device offline"].exists)
        XCTAssertTrue(app.staticTexts["Authorized directory · Reference Materials"].exists)
        XCTAssertTrue(app.staticTexts["Relative path · docs/source.pdf"].exists,
                      "The relative path is shown separately from the authorized directory name.")
        XCTAssertTrue(app.staticTexts["Source snapshot bbbbbbbbbbbb"].exists)
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.size.o0000003"].exists,
                      "A completed result displays its total file size.")
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.sha256.o0000003"].exists,
                      "A completed result exposes its verified SHA-256 digest.")
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.directory.o0000001"].label.contains("Not provided"),
                      "A missing directory name is explicit and is never inferred from the relative path.")

        XCTAssertEqual(waiting.label, "Waiting for PC to reconnect")
        let transferProgress = app.staticTexts["morde.task.fileFetch.progress.o0000002"]
        XCTAssertTrue(transferProgress.waitForExistence(timeout: 10))
        XCTAssertTrue(transferProgress.label.contains("Transfer progress"),
                      "A related file transfer should show its own byte progress.")

        let parseFailure = app.staticTexts["morde.task.fileFetch.parseStatus.o0000004"]
        XCTAssertTrue(parseFailure.waitForExistence(timeout: 10))
        XCTAssertTrue(parseFailure.label.contains("transfer completed"),
                      "A parser failure must remain distinct from transfer failure.")
        let transferFailure = app.staticTexts["morde.task.fileFetch.failureReason.o0000005"]
        XCTAssertTrue(transferFailure.exists)
        XCTAssertTrue(transferFailure.label.localizedCaseInsensitiveContains("changed"),
                      "A sanitized source-change failure reason should be shown separately from parser status.")
        let retainedCopy = app.staticTexts["morde.task.fileFetch.copyStatus.o0000003"]
        XCTAssertTrue(retainedCopy.waitForExistence(timeout: 10))
        XCTAssertTrue(retainedCopy.label.contains("Cloud copy retained until"))

        let visibleLabels = app.descendants(matching: .any).allElementsBoundByIndex
            .map(\.label).joined(separator: " ")
        for forbidden in ["/Users/", "/private/", "/tmp/", "file://", "chs_t", "ticket"] {
            XCTAssertFalse(visibleLabels.localizedCaseInsensitiveContains(forbidden),
                           "File task UI must not expose absolute paths or transfer/session credentials.")
        }

        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.tasks"].tap()
        let otherTask = app.buttons["morde.tasks.row.q0000002"]
        XCTAssertTrue(otherTask.waitForExistence(timeout: 10),
                      "An offline file request must not lock the task list.")
        otherTask.tap()
        XCTAssertTrue(app.scrollViews["morde.task.detailScroll"].waitForExistence(timeout: 10),
                      "An unrelated task should open while the file request is waiting.")
        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.chat"].tap()
        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 10))
        XCTAssertTrue(composer.isEnabled,
                      "A PC-offline file wait must not disable unrelated conversation messages.")
        let independentMessage = "Independent message while the PC file is waiting"
        composer.tap()
        composer.typeText(independentMessage + "\n")
        XCTAssertTrue(app.staticTexts[independentMessage].waitForExistence(timeout: 20))
        let accepted = app.staticTexts.matching(NSPredicate(format: "label IN %@", ["Sent", "已发送"])).firstMatch
        XCTAssertTrue(accepted.waitForExistence(timeout: 20), "The independent message must have a Portal receipt.")

        app.buttons["morde.nav.tab.chat"].tap()
        XCTAssertTrue(task.waitForExistence(timeout: 10))
        task.tap()
        let scroll = app.scrollViews["morde.task.detailScroll"]
        XCTAssertTrue(scroll.waitForExistence(timeout: 10))
        let cancel = app.buttons["morde.task.fileFetch.cancel.o0000001"]
        XCTAssertTrue(cancel.waitForExistence(timeout: 10))
        cancel.tap()
        let confirmCancel = app.buttons.matching(identifier: "morde.task.fileFetch.confirmCancel").firstMatch
        XCTAssertTrue(confirmCancel.waitForExistence(timeout: 5))
        confirmCancel.tap()

        let acceptedOrCancelled = XCTNSPredicateExpectation(
            predicate: NSPredicate { _, _ in
                ["Cancellation pending", "File request cancelled"].contains(waiting.label)
            }, object: waiting)
        XCTAssertEqual(XCTWaiter.wait(for: [acceptedOrCancelled], timeout: 8), .completed,
                       "The response should expose cancellation acceptance or its confirmed final state.")
        if waiting.label == "Cancellation pending" {
            XCTAssertEqual(cancel.label, "Cancellation pending")
            XCTAssertFalse(cancel.isEnabled, "An accepted cancellation cannot be submitted again.")
        }
        let cancelled = XCTNSPredicateExpectation(
            predicate: NSPredicate { _, _ in waiting.label == "File request cancelled" }, object: waiting)
        XCTAssertEqual(XCTWaiter.wait(for: [cancelled], timeout: 12), .completed,
                       "Cancellation acceptance must eventually become a confirmed cancelled state.")
        XCTAssertFalse(cancel.exists, "The final cancelled state should no longer offer cancellation.")
    }

    func testMordeTaskWaitingOtherReasonDoesNotShowApprovalControls() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskDetailRequestsFixture",
            "-morde.localTaskPagesOtherWaitReasonFixture",
        ], resetExistingAccount: true)
        app.buttons["morde.nav.tab.tasks"].tap()

        let task = app.buttons["morde.tasks.row.q0000101"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let status = app.staticTexts["morde.taskDynamics.status"]
        XCTAssertTrue(status.waitForExistence(timeout: 15))
        XCTAssertTrue(status.label.contains("操作结果待核对"))
        XCTAssertFalse(app.buttons["morde.task.approval.approve.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.reject.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.clarification.submit"].exists)
        attachScreen(app, named: "MDA-04 task waiting for operation result review")
    }

    func testMordeRestrictedTaskHistoryKeepsAuthorizedStoppingStatus() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture", "-morde.localTaskPagesTaskDetailRequestsFixture",
            "-morde.localStatusOnlyRevocationFixture", "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()
        let row = app.buttons["morde.tasks.row.q0000101"]
        XCTAssertTrue(row.waitForExistence(timeout: 15))
        row.tap()

        let status = app.staticTexts["morde.taskDynamics.status"]
        let stopped = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label CONTAINS %@", "正在停止"), object: status)
        XCTAssertEqual(XCTWaiter.wait(for: [stopped], timeout: 20), .completed)
        XCTAssertTrue(app.staticTexts["morde.task.activity.restricted"].waitForExistence(timeout: 10))
        XCTAssertEqual(app.staticTexts["morde.task.objective"].label, "Local approval fixture")
        XCTAssertFalse(app.descendants(matching: .any)["morde.task.loadError"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.approve.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.reject.r0000001"].exists)
        XCTAssertFalse(app.staticTexts["Accept the local fixture action?"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
    }

    func testMordeTaskDetailShowsPermissionErrorWithoutTaskActions() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskDetailRequestsFixture",
            "-morde.localTaskPagesTaskDetailReentryFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let task = app.buttons["morde.tasks.row.q0000102"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let loadError = app.descendants(matching: .any)["morde.task.loadError"]
        XCTAssertTrue(loadError.waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons["morde.task.loadError.retry"].exists,
                       "A failed detail read has no extra retry button.")
        XCTAssertFalse(app.buttons["Retry loading"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
        XCTAssertFalse(app.buttons["morde.task.approval.approve.r0000001"].exists)
        XCTAssertFalse(app.buttons["morde.task.clarification.submit"].exists)
        attachScreen(app, named: "MDA-04 task detail permission denied")

        app.buttons["morde.task.back"].tap()
        XCTAssertTrue(task.waitForExistence(timeout: 10))
        task.tap()
        XCTAssertTrue(app.staticTexts["morde.task.clarification.question"].waitForExistence(timeout: 15),
                      "Reentering the detail must perform a fresh request and recover the transient failure.")
        XCTAssertFalse(app.buttons["morde.task.loadError.retry"].exists)
        XCTAssertFalse(app.buttons["Retry loading"].exists)
        attachScreen(app, named: "MDA-04 task detail recovered after reentry")
    }

    func testMordeTaskDetailTimelineFailureHasNoRetryButtonAndRecoversAutomatically() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesEventChainTimelineFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()
        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()

        let timelineError = app.descendants(matching: .any)["morde.eventChain.timelineError"]
        XCTAssertTrue(timelineError.waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons["Retry loading"].exists,
                       "A task event connection failure must not add a retry button.")
        let recoveredEvent = app.staticTexts["Recovered event"]
        XCTAssertTrue(recoveredEvent.waitForExistence(timeout: 25),
                      "The event stream already reconnects automatically after a transient failure.")
        XCTAssertFalse(app.buttons["Retry loading"].exists)
        attachScreen(app, named: "MDA-04 task detail timeline recovered without retry button")
    }

    func testMordeTaskDetailReconnectsAfter204WhenSnapshotIsStillActive() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTimelineNoContentRecoveryFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let task = app.buttons["morde.tasks.row.q0000101"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        XCTAssertTrue(app.staticTexts["Event before empty response"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Recovered after 204"].waitForExistence(timeout: 20),
                      "The task snapshot remains active after 204, so the event stream should reconnect with its cursor.")
        attachScreen(app, named: "MDA-04 task event stream recovered after 204")
    }

    func testMordeTaskDetailUnconfirmedHistoryHasNoRetryButton() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesEventChainTimelineFixture",
            "-morde.localTaskPagesTimelineUnconfirmedFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()
        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()

        let history = app.staticTexts["尚未确认任务事件历史。"]
        XCTAssertTrue(history.waitForExistence(timeout: 15))
        XCTAssertFalse(app.staticTexts["morde.eventChain.noHistory"].exists)
        XCTAssertFalse(app.buttons["Retry loading"].exists,
                       "Unconfirmed history remains an informational state without an extra button.")
        attachScreen(app, named: "MDA-04 unconfirmed task history without retry button")
    }

    func testMordeTaskApprovalLocksTaskActionsWhileSubmitting() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000101"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskDetailRequestsFixture",
            "-morde.localTaskPagesApprovalDelayFixture",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let approve = app.buttons["morde.task.approval.approve.r0000001"]
        let reject = app.buttons["morde.task.approval.reject.r0000001"]
        let cancel = app.buttons["morde.task.action.cancel"]
        XCTAssertTrue(approve.waitForExistence(timeout: 15))
        XCTAssertTrue(reject.exists)
        XCTAssertTrue(cancel.exists)
        attachScreen(app, named: "MDA-04 waiting approval actions before submission")

        approve.tap()
        XCTAssertFalse(approve.isEnabled, "Approve must lock while its request is in flight.")
        XCTAssertFalse(reject.isEnabled, "Reject must lock while its request is in flight.")
        XCTAssertFalse(cancel.isEnabled, "Task cancellation must lock while its approval is in flight.")
        attachScreen(app, named: "MDA-04 approval submission locks competing task actions")

        let settled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"), object: approve)
        XCTAssertEqual(XCTWaiter.wait(for: [settled], timeout: 15), .completed,
                       "The confirmed approval must refresh the task detail and remove its pending decision.")
        XCTAssertTrue(app.staticTexts["morde.task.status"].label.contains("已完成"))
        XCTAssertFalse(cancel.exists, "A completed task must no longer expose cancellation.")
        attachScreen(app, named: "MDA-04 approved task detail after refresh")
    }

    func testMordeTaskApprovalPermissionRevocationHidesStaleActions() {
        assertMordeTaskApprovalFailureRefreshesSameTask(
            fixture: "-morde.localTaskPagesApprovalPermissionDeniedFixture",
            statusCode: 403)
    }

    func testMordeTaskApprovalUnauthorizedHidesStaleActions() {
        assertMordeTaskApprovalFailureRefreshesSameTask(
            fixture: "-morde.localTaskPagesApprovalUnauthorizedFixture",
            statusCode: 401)
    }

    func testMordeTaskApprovalNotFoundHidesStaleActions() {
        assertMordeTaskApprovalFailureRefreshesSameTask(
            fixture: "-morde.localTaskPagesApprovalNotFoundFixture",
            statusCode: 404)
    }

    private func assertMordeTaskApprovalFailureRefreshesSameTask(fixture: String, statusCode: Int) {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskDetailRequestsFixture",
            fixture,
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let task = app.buttons["morde.tasks.row.q0000101"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let approve = app.buttons["morde.task.approval.approve.r0000001"]
        let reject = app.buttons["morde.task.approval.reject.r0000001"]
        XCTAssertTrue(approve.waitForExistence(timeout: 15))
        XCTAssertTrue(reject.exists)
        approve.tap()

        let status = app.staticTexts["morde.taskDynamics.status"]
        if statusCode == 401 {
            XCTAssertTrue(app.buttons["morde.auth.expiredSignIn"].waitForExistence(timeout: 15),
                          "An expired session must request sign-in before any further Task read.")
            XCTAssertFalse(status.exists, "A 401 must not retain a Task projection under an expired session.")
        } else {
            XCTAssertTrue(status.waitForExistence(timeout: 15))
            let stopped = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label CONTAINS %@", "停止状态待确认"),
                                                    object: status)
            XCTAssertEqual(XCTWaiter.wait(for: [stopped], timeout: 15), .completed,
                           "An approval HTTP \(statusCode) response must refresh the same Task status.")
        }
        XCTAssertFalse(approve.exists,
                       "A revoked approval permission must remove the stale approve action.")
        XCTAssertFalse(reject.exists,
                       "A revoked approval permission must remove the competing reject action.")
        app.terminate()
    }

    func testMordeTaskClarificationLocksTaskActionsWhileSubmitting() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000102"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskDetailRequestsFixture",
            "-morde.localTaskPagesClarificationDelayFixture",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let answer = app.textFields["morde.task.clarification.answer"]
        let submit = app.buttons["morde.task.clarification.submit"]
        let cancel = app.buttons["morde.task.action.cancel"]
        XCTAssertTrue(answer.waitForExistence(timeout: 15))
        answer.tap()
        answer.typeText("Synthetic response")
        app.buttons["morde.task.clarification.keyboardDone"].tap()
        XCTAssertTrue(submit.isEnabled)
        XCTAssertTrue(cancel.exists)
        attachScreen(app, named: "MDA-04 waiting clarification actions before submission")

        submit.tap()
        XCTAssertFalse(submit.isEnabled, "Clarification submission must lock while its request is in flight.")
        XCTAssertFalse(answer.isEnabled, "The answer must not change while its request is in flight.")
        XCTAssertFalse(cancel.isEnabled, "Task cancellation must lock while clarification is in flight.")
        attachScreen(app, named: "MDA-04 clarification submission locks competing task actions")

        let settled = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "exists == false"),
            object: app.staticTexts["morde.task.clarification.question"])
        XCTAssertEqual(XCTWaiter.wait(for: [settled], timeout: 15), .completed,
                       "The confirmed answer must refresh the task detail and clear its clarification request.")
        XCTAssertTrue(app.staticTexts["morde.task.status"].label.contains("已完成"))
        XCTAssertFalse(cancel.exists, "A completed task must no longer expose cancellation.")
        attachScreen(app, named: "MDA-04 clarified task detail after refresh")
    }

    func testMordeTaskDetailDropsLateResponseAfterAccountSwitch() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localAccountIsolationFixture",
            "-morde.localEventChainAccountIsolationFixture",
            "-morde.localTaskDetailLateDeliveryFixture",
        ], loginName: "account-a", resetExistingAccount: true)
        app.buttons["morde.nav.tab.tasks"].tap()

        let accountATask = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(accountATask.waitForExistence(timeout: 15))
        accountATask.tap()
        XCTAssertTrue(app.staticTexts["正在加载任务…"].waitForExistence(timeout: 10),
                      "Account A's detail response should remain in flight during the account switch.")
        XCTAssertFalse(app.staticTexts["account-a-private-task-detail"].exists)
        attachScreen(app, named: "MDA-04 account A task detail loading before account switch")

        app.buttons["morde.task.back"].tap()
        signOutCurrentMordeAccount(app)
        let objective = app.staticTexts["morde.task.objective"]
        let username = app.textFields["morde.auth.username"]
        XCTAssertTrue(username.waitForExistence(timeout: 10))
        username.tap()
        username.typeText("account-b")
        let password = app.secureTextFields["morde.auth.password"]
        password.tap()
        password.typeText("local-password")
        app.buttons["morde.auth.submit"].tap()

        let tasksTab = app.buttons["morde.nav.tab.tasks"]
        XCTAssertTrue(tasksTab.waitForExistence(timeout: 20), "Account B should restore an authenticated route.")
        if !objective.exists {
            tasksTab.tap()
            let accountBTask = app.buttons["morde.tasks.row.q0000001"]
            XCTAssertTrue(accountBTask.waitForExistence(timeout: 15))
            accountBTask.tap()
        }
        XCTAssertTrue(objective.waitForExistence(timeout: 15))
        XCTAssertEqual(objective.label, "account-b-private-task-detail")
        XCTAssertFalse(app.staticTexts["account-a-private-task-detail"].exists)

        let lateResponseReleased = expectation(description: "Account A's late task detail response was released")
        DispatchQueue.global().asyncAfter(deadline: .now() + 20) { lateResponseReleased.fulfill() }
        wait(for: [lateResponseReleased], timeout: 22)
        XCTAssertEqual(objective.label, "account-b-private-task-detail",
                       "A late detail response from Account A must not replace Account B's task.")
        XCTAssertFalse(app.staticTexts["account-a-private-task-detail"].exists)
        attachScreen(app, named: "MDA-04 account B task detail after account A late response")
    }

    func testMordeTaskDetailPauseLocksActionsAndRefreshesStatus() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskActionDelayFixture",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let pause = app.buttons["morde.task.action.pause"]
        let cancel = app.buttons["morde.task.action.cancel"]
        XCTAssertTrue(pause.waitForExistence(timeout: 15))
        XCTAssertTrue(cancel.exists)
        attachScreen(app, named: "MDA-04-task-running-actions")

        pause.tap()
        let bothActionsDisabled = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "isEnabled == false"), object: cancel)
        XCTAssertEqual(XCTWaiter.wait(for: [bothActionsDisabled], timeout: 2), .completed,
                       "The shared in-flight action must disable the competing cancel action.")
        XCTAssertFalse(pause.isEnabled)

        let resume = app.buttons["morde.task.action.resume"]
        XCTAssertTrue(resume.waitForExistence(timeout: 15),
                      "The accepted pause must refresh the detail and expose Resume.")
        XCTAssertFalse(pause.exists)
        XCTAssertTrue(app.staticTexts["morde.task.status"].label.contains("已暂停"))
        attachScreen(app, named: "MDA-04-task-paused-actions")
    }

    func testMordeTaskDetailRetriesUnknownPauseThroughTheExistingAction() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesTaskActionUnknownRetryFixture",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let pause = app.buttons["morde.task.action.pause"]
        XCTAssertTrue(pause.waitForExistence(timeout: 15))
        pause.tap()

        let unknownResult = app.staticTexts["任务操作结果未知；请重试相同操作或刷新 Task 状态确认。"]
        XCTAssertTrue(unknownResult.waitForExistence(timeout: 15))
        XCTAssertTrue(pause.isEnabled,
                      "The existing pause action should allow the same operation to be retried after an unknown result.")
        XCTAssertTrue(app.staticTexts["morde.task.status"].label.contains("运行中"),
                      "The UI must keep the last confirmed Task state until the retry is accepted.")
        XCTAssertFalse(app.buttons["Retry loading"].exists,
                       "Failure feedback must not add a separate retry control.")
        attachScreen(app, named: "MDA-04 task action result unknown")

        pause.tap()
        let resume = app.buttons["morde.task.action.resume"]
        XCTAssertTrue(resume.waitForExistence(timeout: 15),
                      "Retrying through the same action should refresh the accepted paused state.")
        XCTAssertFalse(unknownResult.exists)
        XCTAssertTrue(app.staticTexts["morde.task.status"].label.contains("已暂停"))
        attachScreen(app, named: "MDA-04 task action recovered after retry")
    }

    func testMordeTaskListShowsConfirmedEmptyState() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesEmptyFixture"])
        app.buttons["morde.nav.tab.tasks"].tap()

        let menu = app.buttons["morde.nav.menu"]
        let title = app.staticTexts["任务"]
        let newTask = app.buttons["morde.tasks.newTask"]
        XCTAssertTrue(menu.waitForExistence(timeout: 15))
        XCTAssertTrue(title.exists)
        XCTAssertTrue(newTask.exists)
        XCTAssertEqual(menu.frame.minX, 22, accuracy: 1)
        XCTAssertEqual(menu.frame.width, 38, accuracy: 1)
        XCTAssertEqual(title.frame.minX, menu.frame.maxX + 10, accuracy: 1)
        XCTAssertEqual(newTask.frame.maxX, app.frame.width - 22, accuracy: 1)
        XCTAssertTrue(app.descendants(matching: .any)["morde.tasks.empty"].waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons.matching(NSPredicate(format: "identifier CONTAINS %@", "morde.tasks.row.")).firstMatch.exists)
    }

    func testMordeTaskListShowsStepCountsFromSummary() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesStepCountsFixture"])
        app.buttons["morde.nav.tab.tasks"].tap()

        let stepDetail = app.staticTexts["morde.tasks.row.detail.q0000001"]
        XCTAssertTrue(stepDetail.waitForExistence(timeout: 15))
        XCTAssertEqual(stepDetail.label, "5 步 · 2 步完成")
        attachScreen(app, named: "MDA-03-task-summary-step-counts")
    }

    func testMordeTaskListUsesSharedTitleAndKeepsLegacyLabels() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesDesignRowsFixture", "-morde.localNamedTaskFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        XCTAssertTrue(app.buttons["morde.tasks.row.q0000002"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["修复回调：支付超时"].exists)
        XCTAssertFalse(app.staticTexts["修复支付回调超时"].exists)
        XCTAssertTrue(app.buttons["morde.tasks.row.q0000003"].exists)
        XCTAssertTrue(app.staticTexts["机型兼容测试"].exists)
    }

    func testMordeTaskListRendersFiveDesignRowsWithoutExtraActions() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesDesignRowsFixture"])
        app.buttons["morde.nav.tab.tasks"].tap()

        let expectedRows = [
            ("q0000001", "发布 v2.4.1"),
            ("q0000002", "修复支付回调超时"),
            ("q0000003", "机型兼容测试"),
            ("q0000004", "依赖安全升级"),
            ("q0000005", "周报数据汇总"),
        ]
        for (taskID, title) in expectedRows {
            XCTAssertTrue(app.buttons["morde.tasks.row.\(taskID)"].waitForExistence(timeout: 15),
                          "Missing design-shaped task row \(taskID)")
            XCTAssertTrue(app.staticTexts[title].exists)
            XCTAssertTrue(app.staticTexts["morde.tasks.row.detail.\(taskID)"].exists,
                          "Each sample row should show its real step/result detail.")
            XCTAssertTrue(app.staticTexts["morde.tasks.row.status.\(taskID)"].exists)
        }
        XCTAssertEqual(app.staticTexts["morde.tasks.row.detail.q0000001"].label, "5 步 · 4 步完成")
        XCTAssertEqual(app.staticTexts["morde.tasks.row.status.q0000001"].label, "等你审批")
        XCTAssertEqual(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "morde.tasks.row.")).count, 5)
        XCTAssertFalse(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.resume"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
        XCTAssertFalse(app.staticTexts.matching(
            NSPredicate(format: "label CONTAINS %@", "预算")).firstMatch.exists)
        attachScreen(app, named: "MDA-03-five-design-rows")
    }

    func testMordeTaskListRendersKnownAndUnknownStatusesWithoutActions() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesStatusFixture",
            "-morde.localTaskPagesLongListFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let taskList = app.scrollViews["morde.tasks.list"]
        XCTAssertTrue(taskList.waitForExistence(timeout: 10))
        let expectedStatuses = [
            ("q0000001", "已排队"), ("q0000002", "执行中"),
            ("q0000003", "等你确认"), ("q0000004", "已暂停"),
            ("q0000005", "已完成"), ("q0000006", "任务失败"),
            ("q0000007", "已取消"), ("q0000008", "状态未知"),
        ]
        let more = app.buttons["morde.tasks.more"]
        func reveal(_ row: XCUIElement) {
            for _ in 0..<12 where !row.exists {
                if more.isHittable { more.tap() } else { taskList.swipeUp() }
            }
        }
        for (taskID, expectedLabel) in expectedStatuses {
            let status = app.staticTexts["morde.tasks.row.status.\(taskID)"]
            reveal(status)
            XCTAssertTrue(status.waitForExistence(timeout: 10), "Missing status for \(taskID)")
            XCTAssertEqual(status.label, expectedLabel, "Unexpected status for \(taskID)")
            let summary = app.staticTexts["morde.tasks.row.detail.\(taskID)"]
            XCTAssertEqual(summary.label, taskID == "q0000002" ? "正在处理你的请求。" : "没有记录的步骤",
                           "A zero-step summary must describe the current state without inventing completed work.")
        }
        XCTAssertFalse(app.buttons["morde.task.action.pause"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.resume"].exists)
        XCTAssertFalse(app.buttons["morde.task.action.cancel"].exists)
        attachScreen(app, named: "MDA-03-task-list-known-and-unknown-statuses")

        let lastTaskRow = app.buttons["morde.tasks.row.q0000020"]
        reveal(lastTaskRow)
        for _ in 0..<3 { taskList.swipeUp() }
        XCTAssertTrue(lastTaskRow.waitForExistence(timeout: 5))
        XCTAssertFalse(more.exists)
        let tabBarButton = app.buttons["morde.nav.tab.chat"]
        XCTAssertTrue(lastTaskRow.isHittable, "The last row should be visible after scrolling to the content end.")
        XCTAssertEqual(tabBarButton.frame.minY - 5 - lastTaskRow.frame.maxY, 30, accuracy: 3,
                       "At the content end, the last row should sit 30 pt above the floating tab bar capsule.")
        attachScreen(app, named: "MDA-03 task list at final-row tail gap")
    }

    func testMordeTaskListContinuesAfterAnEmptyIntermediatePage() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesEmptyIntermediateFixture"])
        app.buttons["morde.nav.tab.tasks"].tap()

        let taskList = app.scrollViews["morde.tasks.list"]
        XCTAssertTrue(taskList.waitForExistence(timeout: 10))
        XCTAssertFalse(app.descendants(matching: .any)["morde.tasks.empty"].exists)
        let more = app.buttons["morde.tasks.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10))
        more.tap()
        let nextPageTask = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(nextPageTask.waitForExistence(timeout: 15),
                      "More tasks should use the server cursor even when the previous page was empty.")
        XCTAssertFalse(more.exists)
    }

    func testMordeTaskListRecoversFromLoadFailureWithPullToRefresh() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesRetryFixture"])
        app.buttons["morde.nav.tab.tasks"].tap()

        let loadError = app.descendants(matching: .any)["morde.tasks.loadError"]
        XCTAssertTrue(loadError.waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons["morde.tasks.loadError.retry"].exists)
        let taskList = app.scrollViews["morde.tasks.list"]
        XCTAssertTrue(taskList.exists)
        let refreshStart = taskList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.02))
        let refreshEnd = taskList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.75))
        refreshStart.press(forDuration: 0.1, thenDragTo: refreshEnd)
        XCTAssertTrue(app.descendants(matching: .any)["morde.tasks.empty"].waitForExistence(timeout: 20))
    }

    func testMordeTaskListRecoversFromLoadFailureWithLegacyUIKitBounceFallback() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesRetryFixture",
            "-morde.forceLegacyScrollBounceFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()

        let loadError = app.descendants(matching: .any)["morde.tasks.loadError"]
        XCTAssertTrue(loadError.waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons["morde.tasks.loadError.retry"].exists)
        let taskList = app.scrollViews["morde.tasks.list"]
        XCTAssertTrue(taskList.exists)
        let refreshStart = taskList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.02))
        let refreshEnd = taskList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.75))
        refreshStart.press(forDuration: 0.1, thenDragTo: refreshEnd)
        XCTAssertTrue(app.descendants(matching: .any)["morde.tasks.empty"].waitForExistence(timeout: 20))
    }

    func testMordeEventChainShowsRealEmptyStateAndReturnsToChat() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesEmptyFixture"])
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.eventChain"].tap()

        XCTAssertTrue(app.descendants(matching: .any)["morde.eventChain.empty"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["事件链"].exists)
        XCTAssertTrue(app.staticTexts["当前没有可用的任务"].exists)
        XCTAssertFalse(app.staticTexts["morde.eventChain.taskTitle"].exists)
        XCTAssertFalse(app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "morde.eventChain.event.")).firstMatch.exists)
        attachScreen(app, named: "MDA-05-event-chain-empty-task-state")

        app.buttons["morde.nav.tab.chat"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.chat.actions"].waitForExistence(timeout: 10))
    }

    func testMordeEventChainShowsConfirmedNoHistoryForLinkedTask() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesEventChainEmptyTimelineFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()

        let taskTitle = app.staticTexts["morde.eventChain.taskTitle"]
        XCTAssertTrue(taskTitle.waitForExistence(timeout: 15))
        XCTAssertEqual(taskTitle.label, "本地事件链验收")
        XCTAssertTrue(app.staticTexts["morde.eventChain.noHistory"].waitForExistence(timeout: 15))
        XCTAssertFalse(app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "morde.eventChain.event.")).firstMatch.exists)
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
        attachScreen(app, named: "MDA-05-event-chain-no-history")
    }

    func testMordeEventChainTimelineDensityAndStatusesMatchPrototype() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localEventChainVisualFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()

        let titles = [
            "Goal confirmed", "Plan prepared", "Repository reviewed", "Changes written",
            "Tests passed", "Approval needed", "Rollout queued",
        ]
        let titlePredicate = NSPredicate(format: "label IN %@", titles)
        let eventTitles = app.staticTexts.matching(titlePredicate)
        XCTAssertTrue(app.staticTexts["morde.eventChain.taskTitle"].waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["Rollout queued"].waitForExistence(timeout: 20))
        XCTAssertEqual(eventTitles.count, titles.count)
        XCTAssertEqual(app.descendants(matching: .any)
            .matching(NSPredicate(format: "label == %@", "已完成")).count, 5)
        XCTAssertEqual(app.descendants(matching: .any)
            .matching(NSPredicate(format: "label == %@", "当前")).count, 1)
        XCTAssertEqual(app.descendants(matching: .any)
            .matching(NSPredicate(format: "label == %@", "已排队")).count, 1)
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
        attachScreen(app, named: "MDA-05-event-chain-seven-row-timeline")
    }

    func testMordeEventChainMarksFailedEvents() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localEventChainVisualFixture",
            "-morde.localEventChainFailureFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()
        XCTAssertTrue(app.staticTexts["Repository reviewed"].waitForExistence(timeout: 20))
        XCTAssertEqual(app.descendants(matching: .any)
            .matching(NSPredicate(format: "label == %@", "失败")).count, 1)
        let failureSummary = app.staticTexts.matching(
            NSPredicate(format: "label CONTAINS %@", "Project files checked.")).firstMatch
        XCTAssertTrue(failureSummary.exists)
        XCTAssertTrue(failureSummary.label.hasPrefix("失败"))
        attachScreen(app, named: "MDA-05-event-chain-failed-event")
    }

    func testMordeEventChainRecoversExpiredCursorAndDeduplicatesEvents() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesEventChainTimelineFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()

        let taskTitle = app.staticTexts["morde.eventChain.taskTitle"]
        XCTAssertTrue(taskTitle.waitForExistence(timeout: 15))
        XCTAssertEqual(taskTitle.label, "Local task timeline fixture")
        let recoveredEvents = app.staticTexts.matching(NSPredicate(format: "label == %@", "Recovered event"))
        XCTAssertTrue(recoveredEvents.firstMatch.waitForExistence(timeout: 25))
        XCTAssertEqual(recoveredEvents.count, 1)
        XCTAssertFalse(app.staticTexts["Private budget field"].exists)
    }

    func testMordeEventChainShowsNetworkErrorWithoutRetryButton() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localEventChainNetworkFailureFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 15))
        eventChain.tap()

        let taskTitle = app.staticTexts["morde.eventChain.taskTitle"]
        XCTAssertTrue(taskTitle.waitForExistence(timeout: 15))
        XCTAssertEqual(taskTitle.label, "Local task timeline fixture")
        XCTAssertTrue(app.descendants(matching: .any)["morde.eventChain.timelineError"]
            .waitForExistence(timeout: 15), "The event request failure should remain visible on the loaded task.")
        XCTAssertFalse(app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "morde.eventChain.event.")).firstMatch.exists)
        XCTAssertFalse(app.alerts.firstMatch.exists,
                       "An event-chain stream error should stay inline and must not replace the task with an alert.")
        XCTAssertFalse(app.buttons["Retry loading"].exists,
                       "The event-chain page should use its existing pull-to-refresh instead of adding a button.")
        attachScreen(app, named: "MDA-05-event-chain-network-error")
    }

    func testMordeEventChainSwitchingAccountsDoesNotShowPreviousAccountData() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localAccountIsolationFixture",
            "-morde.localEventChainAccountIsolationFixture",
            "-morde.localEventChainLateDeliveryFixture",
        ], loginName: "account-a", resetExistingAccount: true)
        signOutCurrentMordeAccount(app)
        signInLocalFixtureAccount(app, name: "account-a")
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000001", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000001"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 10))
        eventChain.tap()
        let taskTitle = app.staticTexts["morde.eventChain.taskTitle"]
        XCTAssertTrue(taskTitle.waitForExistence(timeout: 15))
        XCTAssertEqual(taskTitle.label, "account-a-private-task-detail")
        XCTAssertTrue(app.descendants(matching: .any)["morde.eventChain.timelineLoading"].waitForExistence(timeout: 15),
                      "Account A's event stream should still be pending before sign-out.")
        attachScreen(app, named: "MDA-05-event-chain-loading")

        signOutCurrentMordeAccount(app)
        signInLocalFixtureAccount(app, name: "account-b")
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000001", requestID: "r0000001")
        XCTAssertTrue(eventChain.waitForExistence(timeout: 10))
        eventChain.tap()
        XCTAssertTrue(taskTitle.waitForExistence(timeout: 15))
        XCTAssertEqual(taskTitle.label, "account-b-private-task-detail")
        let accountBEvent = app.staticTexts["account-b-private-event"]
        XCTAssertTrue(accountBEvent.waitForExistence(timeout: 15))
        let accountBEventMarker = app.descendants(matching: .any)
            .matching(NSPredicate(format: "label == %@", "已完成")).firstMatch
        XCTAssertTrue(accountBEventMarker.waitForExistence(timeout: 5))
        XCTAssertEqual(accountBEventMarker.label, "已完成",
                       "The event marker should reflect this event's succeeded status, not the running task status.")
        let accountBEventSummary = app.staticTexts.matching(
            NSPredicate(format: "label CONTAINS %@", "Synthetic account-b task event.")).firstMatch
        XCTAssertTrue(accountBEventSummary.exists)
        XCTAssertTrue(accountBEventSummary.label.hasPrefix("已完成"),
                      "Step status text should use the event's succeeded state rather than report an unknown task status.")

        // The fixture attempts Account A's delayed delivery after cancellation; it must not enter Account B's timeline.
        XCTAssertFalse(app.staticTexts["account-a-private-event"].waitForExistence(timeout: 11))
        attachScreen(app, named: "MDA-05-account-B-event-chain-after-late-response")
        XCTAssertTrue(accountBEvent.exists)
        XCTAssertFalse(app.staticTexts["account-a-private-task-detail"].exists)
        XCTAssertFalse(app.staticTexts["account-a-private-event"].exists)
    }

    private func openApprovalDetails(_ app: XCUIApplication, taskID: String, requestID: String,
                                     file: StaticString = #filePath, line: UInt = #line) {
        let details = app.buttons["mif.approval.details.\(taskID):\(requestID):1"]
        XCTAssertTrue(details.waitForExistence(timeout: 15), file: file, line: line)
        details.tap()
    }

    func testMordeApprovalInboxShowsOnlyConfirmedDecisions() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesApprovalRefreshPendingFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        let range = app.staticTexts["mif.approval.range"]
        XCTAssertTrue(range.waitForExistence(timeout: 20))
        XCTAssertEqual(range.label, "1–1 / 1", "Exactly one confirmed approval is on this page.")
        XCTAssertTrue(app.buttons["mif.approval.reject.q0000101:r0000001:1"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.buttons["mif.approval.approve.q0000101:r0000001:1"].exists)
        XCTAssertFalse(app.descendants(matching: .any)["mif.approval.partial"].exists)
        attachScreen(app, named: "MDA-06-single-confirmed-approval-before-decision")
        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertEqual(eventChain.label, "看事件链 ›")
        app.buttons["关闭"].tap()
        let approve = app.buttons["mif.approval.approve.q0000101:r0000001:1"]
        approve.tap()
        let decisionSubmitted = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                          object: approve)
        XCTAssertEqual(XCTWaiter.wait(for: [decisionSubmitted], timeout: 10), .completed,
                       "The accepted decision should replace the response buttons while task status refreshes.")
        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        XCTAssertTrue(eventChain.exists, "While the refreshed Task still reports this request pending, its event chain remains available.")
        eventChain.tap()
        XCTAssertEqual(app.staticTexts["morde.eventChain.taskTitle"].waitForExistence(timeout: 15), true)
        XCTAssertEqual(app.staticTexts["morde.eventChain.taskTitle"].label, "Local approval fixture")
    }

    func testMordeApprovalEventChainLinkHidesAfterTaskStatusIsConfirmed() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture"])
        app.buttons["morde.nav.tab.approvals"].tap()

        openApprovalDetails(app, taskID: "q0000101", requestID: "r0000001")
        let eventChain = app.buttons["mif.approval.timeline.q0000101"]
        XCTAssertTrue(eventChain.waitForExistence(timeout: 20))
        app.buttons["关闭"].tap()
        app.buttons["mif.approval.approve.q0000101:r0000001:1"].tap()
        let empty = app.descendants(matching: .any)["mif.approval.empty.container"]
        XCTAssertTrue(empty.waitForExistence(timeout: 15),
                      "The refreshed inbox should confirm there are no remaining requests.")
        XCTAssertFalse(app.buttons["mif.approval.details.q0000101:r0000001:1"].exists)
        XCTAssertFalse(eventChain.exists)
    }

    func testMordeApprovalCountIsHiddenWhenTaskDetailsArePartial() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesApprovalPartialFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        XCTAssertTrue(app.descendants(matching: .any)["mif.approval.partial"].waitForExistence(timeout: 20))
        XCTAssertFalse(app.staticTexts["mif.approval.range"].exists,
                       "A partial task-detail read must not be presented as a confirmed count.")
        XCTAssertTrue(app.buttons["mif.approval.approve.q0000101:r0000001:1"].exists)
        XCTAssertFalse(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.approve.q0000102:")
        ).firstMatch.exists)
    }

    func testMordeApprovalInboxShowsUnconfirmedStateWhenTaskListFails() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesApprovalLoadFailureFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        XCTAssertTrue(app.staticTexts["mif.approval.unconfirmed"].waitForExistence(timeout: 15))
        XCTAssertFalse(app.staticTexts["mif.approval.range"].exists,
                       "A failed approval-list request must not show a confirmed zero count.")
        XCTAssertFalse(app.descendants(matching: .any)["mif.approval.empty.container"].exists,
                       "An unavailable list must not be presented as a confirmed empty inbox.")
        XCTAssertFalse(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.approve.")
        ).firstMatch.exists)
        XCTAssertFalse(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.reject.")
        ).firstMatch.exists)
        attachScreen(app, named: "MDA-06-approval-list-unconfirmed")

        let approvalsList = app.scrollViews["mif.approval.list"]
        XCTAssertTrue(approvalsList.exists)
        let refreshStart = approvalsList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.02))
        let refreshEnd = approvalsList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.78))
        refreshStart.press(forDuration: 0.1, thenDragTo: refreshEnd)

        let empty = app.descendants(matching: .any)["mif.approval.empty.container"]
        XCTAssertTrue(empty.waitForExistence(timeout: 20),
                      "Pull-to-refresh should confirm an empty inbox after the first request failed.")
        XCTAssertFalse(app.staticTexts["mif.approval.range"].exists)
        XCTAssertFalse(app.staticTexts["mif.approval.unconfirmed"].exists)
    }

    func testMordeApprovalInboxDoesNotDecideMediaWithoutPreview() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture",
            "-morde.localTaskMediaFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        let mediaRequest = app.buttons["mif.approval.details.q1234567:r1234567:1"]
        XCTAssertTrue(mediaRequest.waitForExistence(timeout: 20))
        XCTAssertTrue(mediaRequest.label.contains("Save generated image?"))
        XCTAssertTrue(app.staticTexts[
            "媒体审批必须在带预览的任务视图中处理；此收件箱不支持批准或拒绝。"
        ].exists)
        XCTAssertFalse(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.approve.q1234567:")
        ).firstMatch.exists)
        XCTAssertFalse(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.reject.q1234567:")
        ).firstMatch.exists)
        mediaRequest.tap()
        XCTAssertTrue(app.buttons["mif.approval.timeline.q1234567"].exists)
        XCTAssertFalse(app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.approve.")).firstMatch.exists)
        XCTAssertFalse(app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mif.approval.reject.")).firstMatch.exists)
        attachScreen(app, named: "MDA-06-media-approval-preview-required")
    }

    func testMordeApprovalRejectSubmitsAndRemovesPendingActions() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskPagesFixture"])
        app.buttons["morde.nav.tab.approvals"].tap()

        let reject = app.buttons["mif.approval.reject.q0000101:r0000001:1"]
        let approve = app.buttons["mif.approval.approve.q0000101:r0000001:1"]
        XCTAssertTrue(reject.waitForExistence(timeout: 20))
        reject.tap()

        XCTAssertTrue(app.descendants(matching: .any)["mif.approval.action-result"]
            .waitForExistence(timeout: 20), "An accepted rejection should be shown as submitted.")
        let rejectionSettled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                         object: reject)
        XCTAssertEqual(XCTWaiter.wait(for: [rejectionSettled], timeout: 20), .completed,
                       "A submitted rejection should remove the pending decision action.")
        XCTAssertFalse(approve.exists, "The opposite decision must not remain available after rejection.")
    }

    func testMordeApprovalRetriesUnknownResponseWithSameDecision() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesApprovalRetryWithoutCommitFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        let approve = app.buttons["mif.approval.approve.q0000101:r0000001:1"]
        XCTAssertTrue(approve.waitForExistence(timeout: 20))
        approve.tap()

        XCTAssertTrue(app.descendants(matching: .any)["mif.approval.action-result"]
            .waitForExistence(timeout: 20), "A lost first response must be shown as unconfirmed.")
        XCTAssertTrue(approve.waitForExistence(timeout: 15),
                      "The pending approval must remain available for an explicit retry.")
        approve.tap()

        let responseAccepted = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                         object: approve)
        XCTAssertEqual(XCTWaiter.wait(for: [responseAccepted], timeout: 20), .completed,
                       "Retrying the same decision should settle the synthetic approval once.")
    }

    func testMordeApprovalConflictRefreshesAndRemovesStaleDecision() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture",
            "-morde.localTaskApprovalConflictFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        let approve = app.buttons["mif.approval.approve.q1234567:r1234567:1"]
        let range = app.staticTexts["mif.approval.range"]
        XCTAssertTrue(approve.waitForExistence(timeout: 20))
        XCTAssertEqual(range.label, "1–1 / 1")
        approve.tap()

        let staleDecisionRemoved = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                              object: approve)
        XCTAssertEqual(XCTWaiter.wait(for: [staleDecisionRemoved], timeout: 20), .completed,
                       "A version conflict followed by a completed task refresh must remove the stale decision.")
        let empty = app.descendants(matching: .any)["mif.approval.empty.container"]
        XCTAssertTrue(empty.waitForExistence(timeout: 10),
                      "The refreshed server task state should confirm an empty inbox.")
        XCTAssertFalse(range.exists)
    }

    func testMordeApprovalDisablesBothDecisionsWhileSubmitting() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskPagesApprovalDelayFixture",
        ])
        app.buttons["morde.nav.tab.approvals"].tap()

        let approve = app.buttons["mif.approval.approve.q0000101:r0000001:1"]
        let reject = app.buttons["mif.approval.reject.q0000101:r0000001:1"]
        XCTAssertTrue(approve.waitForExistence(timeout: 20))
        XCTAssertTrue(reject.exists)
        approve.tap()

        let approveDisabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == false"),
                                                        object: approve)
        let rejectDisabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == false"),
                                                       object: reject)
        XCTAssertEqual(XCTWaiter.wait(for: [approveDisabled, rejectDisabled], timeout: 2), .completed,
                       "Submitting either decision must disable both competing actions until the server responds.")
    }

    func testMordeWorkItemsRouteShowsDesignFiltersAndCreateForm() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localWorkItemFixture"])
        app.buttons["morde.nav.menu"].tap()

        let workItems = app.buttons["morde.nav.drawer.workItems"]
        XCTAssertTrue(workItems.waitForExistence(timeout: 10))
        workItems.tap()

        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        let create = app.buttons["morde.workItems.create.open"]
        XCTAssertTrue(create.waitForExistence(timeout: 10))
        projectPicker.tap()
        let readOnlyProject = app.buttons["morde.workItems.project.j0000002"]
        XCTAssertTrue(readOnlyProject.waitForExistence(timeout: 5))
        readOnlyProject.tap()
        XCTAssertFalse(create.isEnabled, "A viewer must not be able to open the create form.")

        projectPicker.tap()
        let project = app.buttons["morde.workItems.project.j0000001"]
        XCTAssertTrue(project.waitForExistence(timeout: 5))
        project.tap()
        XCTAssertTrue(create.isEnabled, "The editable project owner should be able to create work items.")

        for filter in ["all", "bug", "request", "unclaimed"] {
            XCTAssertTrue(app.buttons["morde.workItems.filter.\(filter)"].waitForExistence(timeout: 10),
                          "Missing \(filter) work item filter")
        }
        let defect = app.descendants(matching: .any)["morde.workItems.row.title.j1000001"]
        let request = app.descendants(matching: .any)["morde.workItems.row.title.j1000002"]
        let unclaimed = app.descendants(matching: .any)["morde.workItems.row.title.j1000004"]
        XCTAssertTrue(defect.waitForExistence(timeout: 15))
        XCTAssertTrue(request.waitForExistence(timeout: 15))
        XCTAssertTrue(unclaimed.waitForExistence(timeout: 15))

        attachScreen(app, named: "MDA-08-work-items-list")

        app.buttons["morde.workItems.filter.bug"].tap()
        XCTAssertTrue(defect.exists, "Bug filter should show the defect row.")
        XCTAssertFalse(request.exists, "Bug filter should hide the request row.")
        XCTAssertFalse(unclaimed.exists, "Bug filter should hide an unclassified row.")
        app.buttons["morde.workItems.filter.request"].tap()
        XCTAssertFalse(defect.exists, "Request filter should hide the defect row.")
        XCTAssertTrue(request.exists, "Request filter should show the request row.")
        XCTAssertFalse(unclaimed.exists, "Request filter should hide an unclassified row.")
        app.buttons["morde.workItems.filter.unclaimed"].tap()
        XCTAssertFalse(defect.exists, "Unclaimed filter should hide an assigned row.")
        XCTAssertFalse(request.exists, "Unclaimed filter should hide an assigned row.")
        XCTAssertTrue(unclaimed.exists, "Unclaimed filter should show the unassigned row.")
        app.buttons["morde.workItems.filter.all"].tap()

        XCTAssertTrue(create.waitForExistence(timeout: 15))
        XCTAssertTrue(waitForHittable(create))
        create.tap()

        XCTAssertTrue(app.textFields["morde.workItems.create.title"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.buttons["morde.workItems.create.category.bug"].exists)
        XCTAssertTrue(app.buttons["morde.workItems.create.category.request"].exists)
        attachScreen(app, named: "MDA-08-work-item-create-form")
    }

    func testMordeWorkItemsLongListEndsAboveFloatingTabBar() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localWorkItemFixture",
            "-morde.localWorkItemLongListFixture",
        ])
        app.buttons["morde.nav.menu"].tap()
        let workItems = app.buttons["morde.nav.drawer.workItems"]
        XCTAssertTrue(workItems.waitForExistence(timeout: 10))
        workItems.tap()

        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        projectPicker.tap()
        let project = app.buttons["morde.workItems.project.j0000001"]
        XCTAssertTrue(project.waitForExistence(timeout: 5))
        project.tap()

        let workItemScroll = app.scrollViews["morde.workItems.scroll"]
        let lastRow = app.descendants(matching: .any)["morde.workItems.row.j1000020"]
        XCTAssertTrue(workItemScroll.waitForExistence(timeout: 10))
        XCTAssertTrue(lastRow.waitForExistence(timeout: 15))
        for _ in 0..<15 { workItemScroll.swipeUp() }
        XCTAssertTrue(lastRow.isHittable, "The last fixture row should be visible at the content end.")
        let tabBarButton = app.buttons["morde.nav.tab.chat"]
        XCTAssertEqual(tabBarButton.frame.minY - 5 - lastRow.frame.maxY, 30, accuracy: 3,
                       "The final work item should sit 30 pt above the floating tab bar capsule.")
        attachScreen(app, named: "MDA-08 work items at final-row tail gap")
    }

    func testMordeWorkItemsProjectEmptyStateShowsDesignCopy() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localWorkItemFixture",
            "-morde.localWorkItemEmptyStateFixture",
        ])
        app.buttons["morde.nav.menu"].tap()
        let workItems = app.buttons["morde.nav.drawer.workItems"]
        XCTAssertTrue(workItems.waitForExistence(timeout: 10))
        workItems.tap()

        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        projectPicker.tap()
        app.buttons["morde.workItems.project.j0000001"].tap()

        XCTAssertTrue(app.staticTexts["这一类暂时没有"].waitForExistence(timeout: 15))
        XCTAssertFalse(app.descendants(matching: .any)["morde.workItems.row.title.j1000001"].exists)
        attachScreen(app, named: "MDA-08-project-empty-state")
    }

    func testMordeWorkItemsFilterEmptyStateShowsDesignCopy() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localWorkItemFixture"])
        app.buttons["morde.nav.menu"].tap()
        let workItems = app.buttons["morde.nav.drawer.workItems"]
        XCTAssertTrue(workItems.waitForExistence(timeout: 10))
        workItems.tap()

        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        projectPicker.tap()
        app.buttons["morde.workItems.project.j0000002"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.workItems.row.title.j2000001"]
            .waitForExistence(timeout: 15))

        let unclaimedFilter = app.buttons["morde.workItems.filter.unclaimed"]
        XCTAssertTrue(unclaimedFilter.waitForExistence(timeout: 5))
        unclaimedFilter.tap()
        XCTAssertTrue(app.staticTexts["这一类暂时没有"].waitForExistence(timeout: 10))
        XCTAssertFalse(app.descendants(matching: .any)["morde.workItems.row.title.j2000001"].exists)
        attachScreen(app, named: "MDA-08-filter-empty-state")
    }

    func testMordeWorkItemCreateFailureKeepsFormAndInput() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localWorkItemFixture",
            "-morde.localWorkItemCreateFailureFixture",
        ])
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.workItems"].tap()

        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        projectPicker.tap()
        app.buttons["morde.workItems.project.j0000001"].tap()
        let create = app.buttons["morde.workItems.create.open"]
        XCTAssertTrue(create.waitForExistence(timeout: 10))
        create.tap()

        let title = app.textFields["morde.workItems.create.title"]
        XCTAssertTrue(title.waitForExistence(timeout: 10))
        title.tap()
        title.typeText("Keep this title after failure")
        let keyboardDone = app.buttons["morde.workItems.keyboardDone"]
        if keyboardDone.waitForExistence(timeout: 2) { keyboardDone.tap() }

        let submit = app.buttons["morde.workItems.create.submit"]
        XCTAssertTrue(waitForHittable(submit, timeout: 10))
        submit.tap()
        let error = app.staticTexts["morde.workItems.create.error"]
        XCTAssertTrue(error.waitForExistence(timeout: 15))
        XCTAssertTrue(app.textFields["morde.workItems.create.title"].exists,
                      "A failed create must leave the form open.")
        XCTAssertEqual(app.textFields["morde.workItems.create.title"].value as? String,
                       "Keep this title after failure")
    }

    func testMordeWorkItemListFailuresRecoverOnPullToRefreshWithoutRetryButtons() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localWorkItemFixture",
            "-morde.localWorkItemListFailureFixture",
        ])
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.workItems"].tap()

        let scroll = app.scrollViews["morde.workItems.scroll"]
        XCTAssertTrue(scroll.waitForExistence(timeout: 10))
        XCTAssertTrue(app.descendants(matching: .any)["morde.workItems.projects.loadError"]
            .waitForExistence(timeout: 15))
        let retryButtons = app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] 'retry' OR label CONTAINS '重试'")
        )
        XCTAssertEqual(retryButtons.count, 0, "Project list errors should not add a separate Retry button.")
        attachScreen(app, named: "MDA-08-project-list-failure-without-retry")

        let refreshStart = scroll.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.02))
        let refreshEnd = scroll.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.75))
        refreshStart.press(forDuration: 0.1, thenDragTo: refreshEnd)
        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 20),
                      "Pull-to-refresh should recover the project list.")

        projectPicker.tap()
        app.buttons["morde.workItems.project.j0000001"].tap()
        XCTAssertTrue(app.staticTexts["morde.workItems.conversations.loadError"]
            .waitForExistence(timeout: 15))
        XCTAssertTrue(app.descendants(matching: .any)["morde.workItems.list.loadError"]
            .waitForExistence(timeout: 15))
        XCTAssertEqual(retryButtons.count, 0,
                       "Conversation and work-item list errors should rely on pull-to-refresh.")
        attachScreen(app, named: "MDA-08-conversation-and-work-item-failure-without-retry")

        let secondRefreshStart = scroll.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.02))
        let secondRefreshEnd = scroll.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.75))
        secondRefreshStart.press(forDuration: 0.1, thenDragTo: secondRefreshEnd)
        XCTAssertTrue(app.descendants(matching: .any)["morde.workItems.row.title.j1000001"]
            .waitForExistence(timeout: 20),
            "Pull-to-refresh should recover both the shared-conversation and work-item lists.")
        XCTAssertFalse(app.staticTexts["morde.workItems.conversations.loadError"].exists)
        XCTAssertFalse(app.descendants(matching: .any)["morde.workItems.list.loadError"].exists)
        XCTAssertEqual(retryButtons.count, 0)
    }

    func testMordeWorkItemCreateSubmitsToSelectedProject() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localWorkItemFixture"])
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.workItems"].tap()

        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        projectPicker.tap()
        app.buttons["morde.workItems.project.j0000001"].tap()
        let create = app.buttons["morde.workItems.create.open"]
        XCTAssertTrue(create.waitForExistence(timeout: 10))
        create.tap()

        let title = app.textFields["morde.workItems.create.title"]
        XCTAssertTrue(title.waitForExistence(timeout: 10))
        title.tap()
        title.typeText("Created in the selected project")
        let description = app.descendants(matching: .any)["morde.workItems.create.description"]
        XCTAssertTrue(description.waitForExistence(timeout: 5))
        description.tap()
        description.typeText("Synthetic create submission proof")
        let keyboardDone = app.buttons["morde.workItems.keyboardDone"]
        if keyboardDone.waitForExistence(timeout: 2) { keyboardDone.tap() }

        let requestCategory = app.buttons["morde.workItems.create.category.request"]
        XCTAssertTrue(requestCategory.waitForExistence(timeout: 5))
        requestCategory.tap()
        let submit = app.buttons["morde.workItems.create.submit"]
        XCTAssertTrue(waitForHittable(submit, timeout: 10))
        submit.tap()

        let createdTitle = app.descendants(matching: .any)["morde.workItems.row.title.j1000003"]
        XCTAssertTrue(createdTitle.waitForExistence(timeout: 20),
                      "A successful create should add the returned work item to the selected project's list.")
        XCTAssertEqual(createdTitle.label, "Created in the selected project")
        XCTAssertTrue(app.staticTexts["Synthetic create submission proof"].exists,
                      "The optional description should be preserved in the created item.")
        XCTAssertFalse(app.textFields["morde.workItems.create.title"].exists,
                       "A successful create should dismiss the creation sheet.")
    }

    func testMordeTaskListDropsLatePageAfterAccountSwitch() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localAccountIsolationFixture",
            "-morde.localDelayedAccountResponseFixture",
        ], loginName: "account-a")
        app.buttons["morde.nav.tab.tasks"].tap()

        XCTAssertTrue(app.buttons["morde.tasks.row.q0000001"].waitForExistence(timeout: 15))
        let moreTasks = app.buttons["morde.tasks.more"]
        XCTAssertTrue(moreTasks.waitForExistence(timeout: 10))
        moreTasks.tap()
        let loadingPage = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == false"),
                                                    object: moreTasks)
        XCTAssertEqual(XCTWaiter.wait(for: [loadingPage], timeout: 5), .completed,
                      "Account A's second page should be in flight before switching accounts.")

        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.settings"].tap()
        let drawerScrim = app.buttons["morde.nav.drawer.scrim"]
        let drawerClosed = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                     object: drawerScrim)
        XCTAssertEqual(XCTWaiter.wait(for: [drawerClosed], timeout: 5), .completed,
                       "Wait for the navigation drawer to close before tapping a settings row.")
        let accountSettings = app.buttons["morde.settings.row.account"]
        XCTAssertTrue(waitForHittable(accountSettings, timeout: 10),
                      "Wait until the settings route has finished opening before choosing the account page.")
        accountSettings.coordinate(withNormalizedOffset: CGVector(dx: 0.92, dy: 0.5)).tap()
        XCTAssertTrue(app.staticTexts["账号"].waitForExistence(timeout: 10),
                      "The account detail page should be visible before signing out.")
        let signOut = app.buttons["morde.account.signOut"]
        let bottomTab = app.buttons["morde.nav.tab.approvals"]
        let accountList = app.collectionViews.firstMatch.exists ? app.collectionViews.firstMatch :
            (app.tables.firstMatch.exists ? app.tables.firstMatch : app.scrollViews.firstMatch)
        XCTAssertTrue(accountList.waitForExistence(timeout: 5), "The account settings list should be scrollable.")
        for _ in 0..<8 where signOut.frame.maxY >= bottomTab.frame.minY {
            accountList.swipeUp()
        }
        XCTAssertTrue(signOut.isHittable, "The sign-out action should be visible after scrolling the account list.")
        XCTAssertLessThan(signOut.frame.maxY, bottomTab.frame.minY,
                          "The sign-out action must sit above the custom bottom navigation before tapping.")
        signOut.tap()
        let confirmSignOut = app.descendants(matching: .any)
            .matching(identifier: "morde.account.signOut.confirm").firstMatch
        XCTAssertTrue(confirmSignOut.waitForExistence(timeout: 5),
                      "The native sign-out confirmation should be visible.")
        confirmSignOut.tap()

        signInLocalFixtureAccount(app, name: "account-b")
        XCTAssertTrue(app.buttons["morde.nav.menu"].waitForExistence(timeout: 20))
        app.buttons["morde.nav.tab.tasks"].tap()
        XCTAssertTrue(app.buttons["morde.tasks.row.q0000002"].waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons["morde.tasks.row.q0000001"].exists)

        // The fixture releases Account A's pending page after 12 seconds.
        let latePageReleased = expectation(description: "The delayed Account A page has been released")
        DispatchQueue.global().asyncAfter(deadline: .now() + 13) { latePageReleased.fulfill() }
        wait(for: [latePageReleased], timeout: 14)
        XCTAssertFalse(app.buttons["morde.tasks.row.q0000003"].exists,
                       "A late page from Account A must not appear in Account B's task list.")
        XCTAssertFalse(app.staticTexts["account-a-late-private-task"].exists)
    }

    func testMordeChatLongPressActionsOpenTaskOptionsAndImporter() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app)

        let actions = app.descendants(matching: .any)["morde.chat.actions"]
        XCTAssertTrue(actions.waitForExistence(timeout: 10))
        actions.press(forDuration: 1)
        let taskOptions = app.buttons["morde.chat.action.taskOptions"]
        XCTAssertTrue(taskOptions.waitForExistence(timeout: 5))
        XCTAssertTrue(app.buttons["morde.chat.action.voiceInput"].exists)
        XCTAssertTrue(app.buttons["morde.chat.action.attachments"].exists)
        taskOptions.tap()
        if !app.descendants(matching: .any)["morde.task.model"].exists {
            app.collectionViews.firstMatch.swipeUp()
        }
        XCTAssertTrue(app.descendants(matching: .any)["morde.task.model"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.descendants(matching: .any)["morde.chat.taskTarget"].exists,
                      "The Task target selector remains available inside Task options.")
        app.buttons["morde.chat.taskOptions.done"].tap()

        actions.press(forDuration: 1)
        let addAttachment = app.buttons["morde.chat.action.attachments"]
        XCTAssertTrue(addAttachment.waitForExistence(timeout: 5))
        addAttachment.tap()
        let cancelEnglish = app.buttons["Cancel"]
        let cancelChinese = app.buttons["取消"]
        XCTAssertTrue(cancelEnglish.waitForExistence(timeout: 10) || cancelChinese.exists,
                      "The image/PDF document picker did not open")
    }

    func testMordeSettingsRoutesAndHonestUnavailableRows() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localHubFixture"])
        app.buttons["morde.nav.menu"].tap()
        app.buttons["设置"].tap()

        let back = app.buttons["返回"]
        let settingsTitle = app.staticTexts["设置"]
        XCTAssertTrue(back.waitForExistence(timeout: 5))
        XCTAssertEqual(back.frame.minX, 22, accuracy: 1)
        XCTAssertEqual(back.frame.width, 38, accuracy: 1)
        XCTAssertEqual(settingsTitle.frame.minX, back.frame.maxX + 10, accuracy: 1)
        XCTAssertEqual(app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "morde.settings.row.")
        ).count, 10)
        XCTAssertTrue(app.buttons["morde.settings.row.personalMemory"].exists)
        XCTAssertFalse(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "已用")).firstMatch.exists)
        let accountRow = app.buttons["morde.settings.row.account"]
        XCTAssertTrue(accountRow.exists)
        XCTAssertEqual(accountRow.frame.minX, 22, accuracy: 1)
        XCTAssertEqual(accountRow.frame.width, app.frame.width - 44, accuracy: 1)
        XCTAssertEqual(accountRow.frame.height, 45, accuracy: 3)

        accountRow.tap()
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS[c] %@", "Morde"))
            .firstMatch.waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["服务地址"].exists)
        XCTAssertTrue(app.buttons["morde.account.manageInstallations"].exists)
        XCTAssertTrue(app.buttons["morde.account.signOut"].exists)
        attachScreen(app, named: "MDA-13-account-detail")
        app.buttons["返回"].tap()

        let devicesRow = app.buttons["morde.settings.row.devices"]
        XCTAssertTrue(devicesRow.waitForExistence(timeout: 5))
        devicesRow.tap()
        XCTAssertTrue(app.staticTexts["设备"].waitForExistence(timeout: 10))
        let relayURL = app.textFields["morde.hub.open.url"]
        XCTAssertTrue(relayURL.waitForExistence(timeout: 10))
        relayURL.tap()
        relayURL.typeText("https://example.com")
        let openOnDevice = app.buttons["morde.hub.open.request"]
        XCTAssertTrue(openOnDevice.waitForExistence(timeout: 10))
        openOnDevice.tap()
        let cancelRemoteOpen = app.buttons["morde.hub.open.cancel"].firstMatch
        XCTAssertTrue(cancelRemoteOpen.waitForExistence(timeout: 5))
        attachScreen(app, named: "MDA-13-device-detail")
        cancelRemoteOpen.tap()
        app.buttons["返回"].tap()

        for row in ["connectors", "permissions", "approvalRules", "appearance"] {
            let settingsRow = app.buttons["morde.settings.row.\(row)"]
            XCTAssertTrue(settingsRow.waitForExistence(timeout: 5))
            XCTAssertTrue(waitForHittable(settingsRow), "Settings row \(row) is covered by a transition")
            settingsRow.tap()
            XCTAssertTrue(app.staticTexts["暂未实现"].waitForExistence(timeout: 5),
                          "Settings row \(row) did not open its unavailable state")
            app.buttons["返回"].tap()
            XCTAssertTrue(settingsRow.waitForExistence(timeout: 5))
        }

        let notifications = app.buttons["morde.settings.row.notifications"]
        XCTAssertTrue(waitForHittable(notifications), "Settings must offer the task notification list")
        notifications.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.notifications.list"].waitForExistence(timeout: 5))
        XCTAssertTrue(app.staticTexts["当前没有通知。"].waitForExistence(timeout: 10))
        XCTAssertFalse(app.staticTexts["暂未实现"].exists)
        app.buttons["返回"].tap()
        app.buttons["morde.settings.row.about"].tap()
        XCTAssertTrue(app.staticTexts["Morde iOS"].waitForExistence(timeout: 5))
    }

    func testMordeGlobalExecutionControlConfirmsAndCanBeReenabled() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localExecutionFixture"])
        app.buttons["morde.nav.menu"].tap()
        app.buttons["设置"].tap()

        let execution = app.buttons["morde.settings.executionControl"]
        XCTAssertTrue(execution.waitForExistence(timeout: 10))
        let enabledLabel = NSPredicate(format: "label == %@ AND isEnabled == true", "急停全部任务")
        let enabled = XCTNSPredicateExpectation(predicate: enabledLabel, object: execution)
        XCTAssertEqual(XCTWaiter.wait(for: [enabled], timeout: 10), .completed)
        execution.tap()

        XCTAssertTrue(app.staticTexts["急停全部云端任务？"].waitForExistence(timeout: 5))
        let confirmations = app.buttons.matching(NSPredicate(format: "label == %@", "急停全部任务"))
        XCTAssertGreaterThan(confirmations.count, 1)
        confirmations.element(boundBy: confirmations.count - 1).tap()

        let reenableLabel = NSPredicate(format: "label == %@ AND isEnabled == true", "重新启用全部任务")
        let reenable = XCTNSPredicateExpectation(predicate: reenableLabel, object: execution)
        XCTAssertEqual(XCTWaiter.wait(for: [reenable], timeout: 20), .completed)
        execution.tap()
        let enabledAgain = XCTNSPredicateExpectation(predicate: enabledLabel, object: execution)
        XCTAssertEqual(XCTWaiter.wait(for: [enabledAgain], timeout: 10), .completed)
    }

    func testMordeResourceHostRouteBrowsesSyntheticManifest() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture",
                                                   "-morde.localHostWorkbenchFixture",
                                                   "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN"],
                        resetExistingAccount: true)
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        XCTAssertTrue(host.label.contains("电脑文件已就绪"), "Show the binding's confirmed file readiness on its computer.")
        let syncingHost = app.buttons["morde.resources.host.open.h0000003"]
        XCTAssertTrue(syncingHost.waitForExistence(timeout: 5))
        XCTAssertTrue(syncingHost.label.contains("电脑文件同步中"), "Show the server's pending sync state on its computer.")
        XCTAssertTrue(app.staticTexts["云端电脑"].exists)
        XCTAssertFalse(app.staticTexts["云端主机"].exists)
        let cloudPhoneStatus = app.descendants(matching: .any)["morde.resources.empty.cloudPhones"]
        XCTAssertTrue(cloudPhoneStatus.exists,
                      "Client device records must not be presented as cloud phone runtime entries.")
        XCTAssertFalse(app.staticTexts["云手机"].exists)
        XCTAssertFalse(app.staticTexts["Cloud phones"].exists)
        XCTAssertLessThan(host.frame.minY, cloudPhoneStatus.frame.minY)
        XCTAssertTrue(app.descendants(matching: .any)["morde.resources.empty.aiTools"].exists,
                      "Connector metadata must not be presented as live AI tool status.")
        let resourceScroll = app.scrollViews["morde.resources.scroll"]
        XCTAssertTrue(resourceScroll.waitForExistence(timeout: 5))
        attachScreen(app, named: "MDA-07 resources initial viewport")
        let aiToolsEmpty = app.descendants(matching: .any)["morde.resources.empty.aiTools"]
        for _ in 0..<12 { resourceScroll.swipeUp() }
        XCTAssertTrue(aiToolsEmpty.isHittable, "The last resource section should be visible at the content end.")
        let tabBarButton = app.buttons["morde.nav.tab.chat"]
        XCTAssertEqual(tabBarButton.frame.minY - 5 - aiToolsEmpty.frame.maxY, 30, accuracy: 3,
                       "The final resource row should sit 30 pt above the floating tab bar capsule.")
        attachScreen(app, named: "MDA-07 resources at final-row tail gap")
        for _ in 0..<12 where !host.isHittable { resourceScroll.swipeDown() }
        XCTAssertTrue(host.isHittable, "The computer row should return to view when scrolling back up.")
        let addResource = app.buttons["morde.resources.add"]
        XCTAssertTrue(addResource.exists)
        XCTAssertTrue(addResource.isEnabled)
        XCTAssertEqual(addResource.label, "添加资源")
        addResource.tap()
        let addUnavailable = app.staticTexts["morde.resources.add.unavailable"]
        XCTAssertTrue(addUnavailable.waitForExistence(timeout: 5))
        XCTAssertEqual(addUnavailable.label, "暂未实现")
        XCTAssertLessThan(addUnavailable.frame.midY, app.frame.midY,
                          "Transient add feedback should appear near the header, as in the HTML prototype.")
        attachScreen(app, named: "MDA-07 resource add transient top toast")
        XCTAssertFalse(app.alerts.firstMatch.exists,
                       "The prototype add action is transient feedback and must not add a dismissal button.")
        host.tap()
        let workbench = app.descendants(matching: .any)["morde.computer.webview"]
        XCTAssertTrue(workbench.waitForExistence(timeout: 10))
        let filesButton = workbench.buttons["文件"]
        XCTAssertTrue(filesButton.waitForExistence(timeout: 20))
        filesButton.tap()
        let workspaceFiles = app.scrollViews["morde.workspace.files"]
        XCTAssertTrue(workspaceFiles.waitForExistence(timeout: 10))
        let workspaceTitle = app.descendants(matching: .any)["morde.workspace.title"]
        XCTAssertTrue(workspaceTitle.waitForExistence(timeout: 10))
        XCTAssertFalse(app.pickers["Workspace"].exists)
        XCTAssertFalse(app.buttons["选择文件"].exists)
        XCTAssertFalse(app.buttons["比较来源版本与当前版本"].exists)
        attachScreen(app, named: "MDA-14 Workspace root title and file row spacing")

        workspaceTitle.press(forDuration: 1)
        let uploadMenuItem = app.buttons["上传文件"]
        let historyMenuItem = app.buttons["版本比较与恢复"]
        XCTAssertTrue(uploadMenuItem.waitForExistence(timeout: 5))
        XCTAssertTrue(historyMenuItem.exists)
        uploadMenuItem.tap()
        XCTAssertTrue(app.buttons["选择文件"].waitForExistence(timeout: 5))
        app.buttons["完成"].tap()

        workspaceTitle.press(forDuration: 1)
        let openHistory = app.buttons["版本比较与恢复"]
        XCTAssertTrue(openHistory.waitForExistence(timeout: 5))
        openHistory.tap()
        XCTAssertTrue(app.textFields["恢复来源版本号"].waitForExistence(timeout: 5))
        app.buttons["完成"].tap()

        workspaceFiles.swipeUp()
        XCTAssertTrue(app.staticTexts["README.md"].waitForExistence(timeout: 10))
        app.buttons["morde.workspace.directory.docs"].tap()
        workspaceFiles.swipeUp()
        XCTAssertTrue(app.staticTexts["guide.md"].waitForExistence(timeout: 10))
        app.buttons["morde.workspace.directory.docs/empty"].tap()
        XCTAssertTrue(app.staticTexts["此目录当前没有文件。"].waitForExistence(timeout: 10))
        app.buttons["morde.workspace.breadcrumb.parent"].tap()
        XCTAssertTrue(app.staticTexts["guide.md"].waitForExistence(timeout: 10))
        app.buttons["morde.workspace.breadcrumb.parent"].tap()
        XCTAssertTrue(app.staticTexts["README.md"].waitForExistence(timeout: 10))
        app.buttons["morde.workspace.back"].tap()
        XCTAssertTrue(app.buttons["morde.computer.close"].waitForExistence(timeout: 5))
        app.buttons["morde.computer.close"].tap()
        XCTAssertTrue(app.buttons["morde.nav.tab.resources"].waitForExistence(timeout: 5))
    }

    func testMordeWorkspaceFileActionsStayInRowMenu() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture",
                                                   "-morde.localHostWorkbenchFixture"])
        app.buttons["morde.nav.tab.resources"].tap()
        openComputerFiles(app, hostID: "h0000001")

        let fileActions = app.buttons["README.md 的操作"]
        XCTAssertTrue(fileActions.waitForExistence(timeout: 10))
        let workspaceScreenshot = XCTAttachment(screenshot: app.screenshot())
        workspaceScreenshot.name = "Morde Workspace file list"
        workspaceScreenshot.lifetime = .keepAlways
        add(workspaceScreenshot)
        XCTAssertFalse(app.buttons["下载并校验"].exists,
                       "File actions should stay inside the row menu instead of adding persistent row controls.")
        XCTAssertFalse(app.buttons["重命名"].exists)
        XCTAssertFalse(app.buttons["移动"].exists)
        XCTAssertFalse(app.buttons["删除电脑文件"].exists)

        fileActions.tap()
        let download = app.buttons["下载并校验"]
        let rename = app.buttons["重命名"]
        let move = app.buttons["移动"]
        let delete = app.buttons["删除电脑文件"]
        XCTAssertTrue(download.waitForExistence(timeout: 5))
        XCTAssertTrue(rename.exists)
        XCTAssertTrue(move.exists)
        XCTAssertTrue(delete.exists)
        XCTAssertTrue(download.isEnabled)
        XCTAssertTrue(rename.isEnabled)
        XCTAssertTrue(move.isEnabled)
        XCTAssertTrue(delete.isEnabled)

        rename.tap()
        let renamePrompt = app.alerts.firstMatch
        XCTAssertTrue(renamePrompt.waitForExistence(timeout: 5))
        XCTAssertTrue(renamePrompt.textFields["新文件名"].exists)
        renamePrompt.buttons["取消"].tap()

        fileActions.tap()
        move.tap()
        let movePrompt = app.alerts.firstMatch
        XCTAssertTrue(movePrompt.waitForExistence(timeout: 5))
        XCTAssertTrue(movePrompt.textFields["目标相对路径"].exists)
        movePrompt.buttons["取消"].tap()

        fileActions.tap()
        delete.tap()
        let deleteConfirmation = app.buttons["删除并提交新检查点"]
        XCTAssertTrue(deleteConfirmation.waitForExistence(timeout: 5))
    }

    func testMordeWorkspaceRejectsUnsafeManifestPaths() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture",
                                                   "-morde.localHostWorkbenchFixture",
                                                   "-morde.localWorkspaceInvalidManifestFixture"])
        app.buttons["morde.nav.tab.resources"].tap()
        openComputerFiles(app, hostID: "h0000001")

        let manifestError = app.staticTexts.matching(
            NSPredicate(format: "label BEGINSWITH %@", "文件清单暂不可用：")
        ).firstMatch
        XCTAssertTrue(manifestError.waitForExistence(timeout: 10))
        XCTAssertFalse(app.staticTexts["escape.md"].exists,
                       "An unsafe manifest path must not be rendered as a file row.")
        XCTAssertFalse(app.buttons["README.md 的操作"].exists)
        XCTAssertFalse(app.buttons["Retry"].exists)
        XCTAssertTrue(app.buttons["morde.workspace.back"].exists)
    }

    func testMordeWorkspaceRejectsFileDirectoryPathConflicts() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture",
                                                   "-morde.localHostWorkbenchFixture",
                                                   "-morde.localWorkspacePathConflictFixture"])
        app.buttons["morde.nav.tab.resources"].tap()
        openComputerFiles(app, hostID: "h0000001")

        let manifestError = app.staticTexts.matching(
            NSPredicate(format: "label BEGINSWITH %@", "文件清单暂不可用：")
        ).firstMatch
        XCTAssertTrue(manifestError.waitForExistence(timeout: 10))
        XCTAssertFalse(app.staticTexts["docs"].exists,
                       "A file path cannot also be the parent of a manifest directory.")
        XCTAssertFalse(app.buttons["morde.workspace.directory.docs"].exists)
        XCTAssertTrue(app.buttons["morde.workspace.back"].exists)
    }

    func testMordeWorkspaceStopsRepeatedManifestCursor() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture",
                                                   "-morde.localHostWorkbenchFixture",
                                                   "-morde.localWorkspaceManifestCursorLoopFixture"])
        app.buttons["morde.nav.tab.resources"].tap()
        openComputerFiles(app, hostID: "h0000001")

        XCTAssertTrue(app.staticTexts["README.md"].waitForExistence(timeout: 10))
        let manifestError = app.staticTexts.matching(
            NSPredicate(format: "label BEGINSWITH %@", "文件清单暂不可用：")
        ).firstMatch
        XCTAssertTrue(manifestError.waitForExistence(timeout: 10))
        XCTAssertFalse(app.staticTexts["second-page.md"].exists,
                       "A repeated cursor page must not be appended or retried forever.")
        XCTAssertTrue(app.buttons["morde.workspace.back"].exists)
    }

    func testMordeReadOnlyWorkspaceDisablesCloudMutations() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture",
                                                   "-morde.localHostWorkbenchFixture",
                                                   "-morde.localWorkspaceReadOnlyFixture"])
        app.buttons["morde.nav.tab.resources"].tap()
        openComputerFiles(app, hostID: "h0000001")

        let fileActions = app.buttons["README.md 的操作"]
        XCTAssertTrue(fileActions.waitForExistence(timeout: 10))
        fileActions.tap()
        let download = app.buttons["下载并校验"]
        let rename = app.buttons["重命名"]
        let move = app.buttons["移动"]
        let delete = app.buttons["删除电脑文件"]
        XCTAssertTrue(download.waitForExistence(timeout: 5))
        XCTAssertTrue(download.isEnabled, "Read-only workspaces allow reading visible file content.")
        XCTAssertFalse(rename.isEnabled)
        XCTAssertFalse(move.isEnabled)
        XCTAssertFalse(delete.isEnabled)
    }

    func testMordeResourcePermissionMessageRequiresRunningSharedHost() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture"])
        app.buttons["morde.nav.tab.resources"].tap()

        let runningWithoutPermission = app.descendants(matching: .any)["morde.resources.host.h0000009"]
        XCTAssertTrue(runningWithoutPermission.waitForExistence(timeout: 15))
        XCTAssertTrue(runningWithoutPermission.staticTexts["你没有权限查看此电脑。"].exists)

        let stoppedWithoutPermission = app.descendants(matching: .any)["morde.resources.host.h0000010"]
        XCTAssertTrue(stoppedWithoutPermission.waitForExistence(timeout: 15))
        XCTAssertEqual(app.staticTexts["morde.resources.host.status.h0000010"].label, "已停止")
        XCTAssertFalse(stoppedWithoutPermission.staticTexts["你没有权限查看此电脑。"].exists,
                       "A stopped host should show its real state, not a permission failure.")
    }

    func testMordeResourceHostSharingUsesOwnerLongPressAndMemberAPI() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture"])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 15))
        let share = app.buttons["morde.resources.host.share.h0000001"]
        XCTAssertFalse(share.exists, "Host sharing should not add a permanent row button.")
        host.press(forDuration: 1)
        XCTAssertTrue(share.waitForExistence(timeout: 5))
        share.tap()

        XCTAssertTrue(app.staticTexts["u7654321"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["morde.hostShare.leasePolicy"].exists,
                      "The sheet should explain that permission lasts until owner revocation while each control lease remains limited.")
        let recipient = app.textFields["morde.hostShare.userID"]
        recipient.tap()
        recipient.typeText("u1234567")
        app.buttons["morde.hostShare.grant"].tap()
        XCTAssertTrue(app.staticTexts["u1234567"].waitForExistence(timeout: 10))
        let permissions = app.staticTexts["morde.hostShare.member.permissions.u1234567"]
        XCTAssertTrue(permissions.waitForExistence(timeout: 10))
        XCTAssertTrue(permissions.label.localizedCaseInsensitiveContains("control") || permissions.label.contains("控制"),
                      "The member list should show that this recipient has desktop-control permission.")

        app.buttons["morde.hostShare.revoke.u1234567"].tap()
        let revoke = app.buttons.matching(identifier: "morde.hostShare.confirmRevoke").firstMatch
        XCTAssertTrue(revoke.waitForExistence(timeout: 5))
        revoke.tap()
        let removedRecipient = app.staticTexts["u1234567"]
        let removed = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"), object: removedRecipient)
        XCTAssertEqual(XCTWaiter.wait(for: [removed], timeout: 10), .completed)
    }

    func testMordeResourceOrdinaryStateMatchesDesignDensity() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceAcceptanceFixture",
            "-morde.localResourceDesignVisualFixture",
            "-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 15))
        XCTAssertTrue(host.label.contains("PC-01"))
        XCTAssertTrue(host.label.contains("电脑文件已就绪"))
        XCTAssertFalse(host.label.contains("morde 仓库"), "The cloud-computer row should show file readiness, not the internal Workspace name.")
        XCTAssertEqual(app.staticTexts["morde.resources.host.status.h0000001"].label, "运行中")
        XCTAssertFalse(app.buttons["morde.resources.host.open.h0000002"].exists,
                       "This visual fixture intentionally shows one ordinary Host state.")
        XCTAssertFalse(app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "morde.resources.workspace.open.")).firstMatch.exists,
                       "Computer files are reached through the owning computer, not a separate Workspace list.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.resources.empty.cloudPhones"].exists)
        XCTAssertTrue(app.descendants(matching: .any)["morde.resources.empty.aiTools"].exists)
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label CONTAINS[c] %@", "剩余")).count, 0,
                       "A Host row must not display a lease or control countdown.")
        attachScreen(app, named: "MDA-07 ordinary resource state")
    }

    func testMordeResourceHostLifecycleStatesMatchServer() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture"])
        app.buttons["morde.nav.tab.resources"].tap()

        for (hostID, expectedStatus) in [
            ("h0000011", "启动中"),
            ("h0000012", "停止中"),
            ("h0000013", "失败"),
            ("h0000014", "删除中"),
        ] {
            let status = app.staticTexts["morde.resources.host.status.\(hostID)"]
            XCTAssertTrue(status.waitForExistence(timeout: 15), "Missing host status for \(hostID)")
            XCTAssertEqual(status.label, expectedStatus)
        }
    }

    func testMordeResourcePullToRefreshRecoversAfterListFailure() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceRefreshRecoveryFixture"])
        app.buttons["morde.nav.tab.resources"].tap()

        let refreshError = app.descendants(matching: .any)["morde.resources.loadError"]
        XCTAssertTrue(refreshError.waitForExistence(timeout: 15))
        let host = app.buttons["morde.resources.host.open.h0000008"]
        XCTAssertFalse(host.exists)
        let resourceList = app.scrollViews["morde.resources.scroll"]
        XCTAssertTrue(resourceList.exists)
        let pullStart = resourceList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.08))
        let pullEnd = resourceList.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.85))
        pullStart.press(forDuration: 0.1, thenDragTo: pullEnd)
        XCTAssertTrue(host.waitForExistence(timeout: 20))
        XCTAssertFalse(refreshError.exists)
    }

    func testMordeResourcePreferenceFailureKeepsConfirmedEmptySections() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceConfirmedEmptyFixture",
            "-morde.localResourceDefaultHostPreferenceFailureFixture",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        XCTAssertTrue(app.descendants(matching: .any)["morde.resources.empty.cloudComputers"]
            .waitForExistence(timeout: 15))
        XCTAssertFalse(app.descendants(matching: .any)["morde.resources.empty.workspaces"].exists)
        XCTAssertTrue(app.descendants(matching: .any)["morde.resources.empty.cloudPhones"].exists)
        XCTAssertTrue(app.descendants(matching: .any)["morde.resources.empty.aiTools"].exists)
        XCTAssertFalse(app.alerts["请求失败"].exists)
    }

    func testMordeComputerRouteAcceptsSyntheticTicketAndReturnsToResources() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceAcceptanceFixture",
            "-morde.localHostWorkbenchFixture",
            "-morde.localResourceUserControlFixture",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()

        XCTAssertTrue(app.buttons["morde.computer.close"].waitForExistence(timeout: 10))
        let title = app.staticTexts["morde.computer.title"]
        XCTAssertTrue(title.waitForExistence(timeout: 10))
        XCTAssertEqual(title.label, "全由你掌控")
        let subtitle = app.staticTexts["morde.computer.subtitle"]
        XCTAssertTrue(subtitle.exists)
        XCTAssertTrue(subtitle.label.contains("云端电脑 Running host"))
        let workbench = app.descendants(matching: .any)["morde.computer.webview"]
        XCTAssertTrue(workbench.waitForExistence(timeout: 10))
        XCTAssertTrue(workbench.staticTexts["新标签页"].waitForExistence(timeout: 20),
                      "The local Workbench fixture should load before checking the current control badge.")
        XCTAssertTrue(app.staticTexts["由你控制"].waitForExistence(timeout: 5))
        XCTAssertTrue(app.buttons["morde.computer.capture"].exists)
        XCTAssertTrue(app.buttons["morde.computer.stopTask"].exists)
        XCTAssertFalse(app.buttons["morde.computer.stopTask"].isEnabled)
        XCTAssertTrue(app.buttons["morde.computer.controlAction"].exists)
        attachScreen(app, named: "MDA-15 concise cloud computer header")

        app.buttons["morde.computer.close"].tap()
        XCTAssertTrue(app.buttons["morde.nav.tab.resources"].waitForExistence(timeout: 5))
        XCTAssertTrue(app.buttons["morde.resources.host.open.h0000001"].exists)

        let sharedHost = app.buttons["morde.resources.host.open.h0000008"]
        XCTAssertTrue(sharedHost.waitForExistence(timeout: 10))
        sharedHost.tap()
        XCTAssertTrue(app.staticTexts["morde.computer.subtitle"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["morde.computer.subtitle"].label.contains("Shared read-only host"))
        XCTAssertTrue(app.descendants(matching: .any)["morde.computer.webview"].waitForExistence(timeout: 10))
        app.buttons["morde.computer.close"].tap()
        XCTAssertTrue(app.buttons["morde.resources.host.open.h0000008"].waitForExistence(timeout: 5))

    }

    func testMordeComputerIOSWorkbenchKeepsOnlyDesignTabsAndConciseStatus() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceAcceptanceFixture",
            "-morde.localWorkspaceDesignVisualFixture",
            "-morde.localHostWorkbenchFixture",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()

        let workbench = app.descendants(matching: .any)["morde.computer.webview"]
        XCTAssertTrue(workbench.waitForExistence(timeout: 10))
        let browser = workbench.buttons["浏览器"]
        let terminal = workbench.buttons["终端"]
        let files = workbench.buttons["文件"]
        XCTAssertTrue(browser.waitForExistence(timeout: 20),
                      "The local synthetic WKWebView fixture should finish loading before its tabs are checked.")
        XCTAssertTrue(terminal.exists)
        XCTAssertTrue(files.exists)
        XCTAssertTrue(workbench.staticTexts["新标签页"].exists,
                       "The fixture's rendered page content confirms the WKWebView completed navigation.")
        XCTAssertTrue(app.staticTexts["morde.computer.subtitle"].label.contains("云端电脑 PC-01"),
                      "Show the cloud-computer name without exposing the internal Workspace name.")

        XCTAssertFalse(workbench.buttons["Workspace"].exists,
                       "Workspace should not occupy a permanent tab in the iOS workbench shell.")
        XCTAssertFalse(workbench.buttons["VS Code"].exists,
                       "VS Code should not occupy a permanent tab in the iOS workbench shell.")
        XCTAssertFalse(workbench.buttons["续租"].exists,
                       "The compact iOS workbench should not show a renew button.")
        XCTAssertEqual(workbench.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "剩余")).count, 0,
                       "The compact iOS workbench should not show a remaining-time countdown.")
        XCTAssertFalse(workbench.staticTexts["你持有电脑操作权"].exists)
        XCTAssertFalse(workbench.staticTexts["桌面画面可能显示此电脑上的文件，获准查看桌面的成员也能看到。"].exists,
                       "The desktop-sharing explanation should not appear as persistent page copy.")
        attachScreen(app, named: "MDA-15 loaded compact cloud computer")
    }

    func testMordeComputerCapturePreviewOpensAfterWorkbenchLoads() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceAcceptanceFixture",
            "-morde.localHostWorkbenchFixture",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()

        let workbench = app.descendants(matching: .any)["morde.computer.webview"]
        XCTAssertTrue(workbench.waitForExistence(timeout: 10))
        XCTAssertTrue(workbench.staticTexts["新标签页"].waitForExistence(timeout: 20),
                      "The screenshot should capture rendered Workbench content.")
        app.buttons["morde.computer.capture"].tap()

        let preview = app.descendants(matching: .any)["morde.computer.screenshot.preview.sheet"]
        XCTAssertTrue(preview.waitForExistence(timeout: 15),
                      "Capturing the loaded WebView should present its image preview.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.computer.screenshot.preview.image"]
            .waitForExistence(timeout: 5),
                      "The preview sheet should contain the captured Workbench image.")
        attachScreen(app, named: "MDA-15 captured Workbench preview")
    }

    func testMordeComputerControlStatusErrorHasNoRetryButtonAndRecoversOnReentry() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceAcceptanceFixture",
            "-morde.localResourceControlErrorFixture",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["morde.resources.host.controlError.h0000001"]
            .waitForExistence(timeout: 15), "The first control-status request should fail in the local fixture.")
        host.tap()

        XCTAssertTrue(app.buttons["morde.computer.close"].waitForExistence(timeout: 10))
        XCTAssertEqual(app.staticTexts["morde.computer.title"].waitForExistence(timeout: 10), true)
        XCTAssertEqual(app.staticTexts["morde.computer.title"].label, "控制状态不可用")
        XCTAssertFalse(app.buttons["morde.computer.controlAction"].exists,
                       "The error state must not add a page-level retry button.")
        attachScreen(app, named: "MDA-15 control status error without retry")

        app.buttons["morde.computer.close"].tap()
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()
        let computerTitle = app.staticTexts["morde.computer.title"]
        XCTAssertTrue(computerTitle.waitForExistence(timeout: 10))
        let recovered = XCTNSPredicateExpectation(predicate: NSPredicate(format: "label == %@", "Codex 正在控制"),
                                                  object: computerTitle)
        XCTAssertEqual(XCTWaiter.wait(for: [recovered], timeout: 15), .completed,
                       "Leaving and reopening the computer should reload the control status.")
        XCTAssertEqual(app.buttons["morde.computer.controlAction"].label, "接管控制权")
        attachScreen(app, named: "MDA-15 control status recovered after reentry")
    }

    func testMordeComputerRouteReportsWebViewLoadFailure() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localResourceAcceptanceFixture"])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()
        XCTAssertTrue(app.buttons["morde.computer.close"].waitForExistence(timeout: 10))

        let failure = app.staticTexts["morde.computer.pageLoadFailure"]
        XCTAssertTrue(failure.waitForExistence(timeout: 30),
                      "A failed Host WebView navigation should not leave a blank page.")
        app.buttons["morde.computer.close"].tap()
        XCTAssertTrue(app.buttons["morde.resources.host.open.h0000001"].waitForExistence(timeout: 5))
    }

    func testMordeComputerRouteKeepsHostTicketDenialOnResourceRow() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localResourceAcceptanceFixture",
            "-morde.localHostTicketDeniedFixture",
        ])
        app.buttons["morde.nav.tab.resources"].tap()

        let host = app.buttons["morde.resources.host.open.h0000001"]
        XCTAssertTrue(host.waitForExistence(timeout: 10))
        host.tap()

        XCTAssertTrue(app.buttons["morde.computer.close"].waitForExistence(timeout: 10))
        let denied = app.staticTexts["morde.computer.pageLoadFailure"]
        XCTAssertTrue(denied.waitForExistence(timeout: 10),
                      "A denied host-entry ticket should show a concise failure state in the computer route.")
        XCTAssertEqual(denied.label, "连接失败")
        XCTAssertTrue(app.staticTexts["morde.computer.subtitle"].isHittable)
        XCTAssertTrue(app.staticTexts["morde.computer.subtitle"].label.contains("Running host"))
        XCTAssertTrue(denied.isHittable,
                      "The concise failure state must remain visible over the dark computer background.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.computer.webview"].exists,
                       "A denied ticket must not create a Host WebView.")
        attachScreen(app, named: "Morde Host ticket denied")

        app.buttons["morde.computer.close"].tap()
        XCTAssertTrue(host.waitForExistence(timeout: 5), "Closing the failure state should return to the resource row.")
        XCTAssertTrue(app.staticTexts["morde.resources.host.error.h0000001"].waitForExistence(timeout: 5),
                      "The detailed ticket error should remain available on the resource row after leaving the compact computer page.")
    }

    func testMordeChatUsesSelectedModelPreferenceWhenAvailable() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localSelectedModelPreferenceFixture"],
                        resetExistingAccount: true)

        let message = "Selected personal model preference fixture"
        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText(message)

        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 20), .completed)
        send.tap()

        XCTAssertTrue(app.staticTexts[message].waitForExistence(timeout: 20))
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label == %@", "已发送"))
            .firstMatch.waitForExistence(timeout: 20),
                      "The strict local Portal receipt should accept the message only when iOS sends the selected personal model ID.")
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", message)).count, 1)
    }

    func testMordeChatComposerSubmitsFromKeyboardReturn() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture",
            "-morde.localIndependentSendFixture",
        ], resetExistingAccount: true)

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText("Keyboard submit fixture\n")

        XCTAssertTrue(app.staticTexts["Keyboard submit fixture"].waitForExistence(timeout: 20),
                      "The keyboard Return action should submit through the same guarded chat path.")
    }

    func testMordeDrawerHidesProjectManagementWhileWorkItemsKeepProjectScope() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localWorkItemFixture"])

        app.buttons["morde.nav.menu"].tap()
        XCTAssertTrue(app.scrollViews["morde.nav.drawer.scroll"].waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["morde.nav.drawer.projects"].exists)
        XCTAssertFalse(app.buttons["项目"].exists)

        let workItems = app.buttons["morde.nav.drawer.workItems"]
        XCTAssertTrue(workItems.waitForExistence(timeout: 5))
        workItems.tap()
        let projectPicker = app.buttons["morde.workItems.projectPicker"]
        XCTAssertTrue(projectPicker.waitForExistence(timeout: 10))
        projectPicker.tap()
        let editableProject = app.buttons["morde.workItems.project.j0000001"]
        XCTAssertTrue(editableProject.waitForExistence(timeout: 5),
                      "Project data remains available to the work-item scope picker.")
        editableProject.tap()
        XCTAssertTrue(app.staticTexts["本地缺陷"].waitForExistence(timeout: 15),
                      "Selecting a project from the visible work-item flow should load its scoped work items.")
        XCTAssertTrue(projectPicker.label.contains("可编辑项目"),
                      "The project picker should reflect the selected scope.")
        attachScreen(app, named: "MDA-01-project-entry-removed-workitem-project-scope-retained")
    }

    func testMordeComposerOffersSendWhenTextIsEntered() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app)

        let composer = app.textFields["morde.chat.composer"]
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        let microphone = app.buttons["morde.chat.composer.mic"]
        XCTAssertTrue(microphone.waitForExistence(timeout: 10))
        XCTAssertFalse(send.exists, "A blank draft must not submit a message.")
        composer.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 10))
        composer.typeText("Test draft")
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        XCTAssertTrue(send.isEnabled)
        XCTAssertFalse(microphone.exists)
        XCTAssertFalse(app.descendants(matching: .any)["morde.chat.taskSummary"].exists)
        composer.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: "Test draft".count))
        XCTAssertTrue(microphone.waitForExistence(timeout: 5))
        XCTAssertFalse(send.exists)
        attachScreen(app, named: "MDA-02 empty composer")
    }

    func testMordeChatAttachmentLimitRejectsExpandedPDFSet() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture", "-morde.localChatAttachmentOverflowFixture",
        ])

        let failure = app.alerts.firstMatch
        XCTAssertTrue(failure.waitForExistence(timeout: 40),
                      "Expanded PDF originals, extracted text, and page images must count toward the message limit.")
        XCTAssertTrue(failure.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "16")).firstMatch.exists)
        failure.buttons["确定"].tap()

        XCTAssertFalse(app.descendants(matching: .any)
            .matching(identifier: "morde.chat.attachments.pending").firstMatch.exists,
                       "An over-limit import must not partially enter the conversation draft.")
        XCTAssertFalse(app.buttons["morde.chat.enqueueTask"].exists,
                       "An over-limit import must not expose an attachment-only queue action.")
    }

    func testMordeTemporaryAttachmentCleanupRetriesAfterFailure() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localAttachmentCleanupFailureFixture"])

        let result = app.alerts.firstMatch
        XCTAssertTrue(result.waitForExistence(timeout: 20))
        XCTAssertTrue(result.staticTexts["Synthetic attachment cleanup retry succeeded."].exists,
                      "A failed safe unlink should remain pending and be removed by the next cleanup retry.")
        result.buttons["确定"].tap()
    }

    func testMordeChatMultiTurnVisualFixtureMatchesDesignDensity() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localChatVisualFixture"])

        XCTAssertTrue(app.staticTexts.matching(
            NSPredicate(format: "label CONTAINS %@", "产物已存进文件库"))
            .firstMatch.waitForExistence(timeout: 15))
        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.exists)
        XCTAssertEqual(composer.placeholderValue, "发消息…")
        XCTAssertTrue(app.buttons["morde.nav.tab.chat"].exists)
        attachScreen(app, named: "MDA-02 multi-turn chat visual")
    }

    func testMordeChatComposerQueuesFollowUpOnActiveTask() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture", "-morde.localTaskQueueFixture",
        ], resetExistingAccount: true, localFixturePort: 49732)

        selectChatTaskTarget(app, taskID: "q1234567")
        XCTAssertEqual(app.staticTexts["morde.chat.header.status"].label, "进行中…",
                       "The chat header should show a localized running status only for an active Task.")
        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText("Queue this follow-up fixture")

        let enqueue = app.buttons["morde.chat.enqueueTask"]
        XCTAssertTrue(enqueue.waitForExistence(timeout: 15), "A matching running task should expose queue in the send position.")
        XCTAssertTrue(enqueue.isEnabled)
        enqueue.tap()

        XCTAssertTrue(app.staticTexts["Queue this follow-up fixture"].waitForExistence(timeout: 20),
                      "The accepted follow-up message should appear in the same conversation.")
        XCTAssertFalse(app.buttons["morde.chat.stopTask"].exists,
                       "A task stop control should not add a permanent button to the composer.")
        attachScreen(app, named: "MDA-02 active Task chat header")
        assertChatLongPressMenuOffersStopTask(app, taskID: "q1234567")
    }

    func testMordeChatComposerSendsSequentialPlainTextMessages() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture",
        ], resetExistingAccount: true)

        let composer = app.textFields["morde.chat.composer"]
        let send = app.buttons["morde.task.send"]
        let transcript = app.scrollViews["morde.chat.transcript"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        XCTAssertTrue(transcript.waitForExistence(timeout: 10))

        composer.tap()
        composer.typeText("Sequential plain-text message one")
        let firstReady = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [firstReady], timeout: 15), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Sequential plain-text message one"].waitForExistence(timeout: 20))
        XCTAssertTrue(app.staticTexts["已发送"].waitForExistence(timeout: 20),
                      "The first message must be accepted before its client ID can be the next message's predecessor.")

        for _ in 0..<6 where !composer.isHittable { transcript.swipeUp() }
        composer.tap()
        composer.typeText("Sequential plain-text message two")
        let secondReady = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [secondReady], timeout: 15), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Sequential plain-text message two"].waitForExistence(timeout: 20))
        let twoAcceptedMessages = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "count == 2"),
            object: app.staticTexts.matching(NSPredicate(format: "label == %@", "已发送")))
        XCTAssertEqual(XCTWaiter.wait(for: [twoAcceptedMessages], timeout: 20), .completed,
                       "The second message must be accepted with the first message as its predecessor.")
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", "Sequential plain-text message one")).count, 1)
        XCTAssertEqual(app.staticTexts.matching(NSPredicate(format: "label == %@", "Sequential plain-text message two")).count, 1)
    }

    func testMordeFailedRouteShowsLeftRetryButtonAndRetriesInPlace() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture", "-morde.localRoutingFailureFixture",
        ], resetExistingAccount: true)

        let content = "Retry this failed route fixture"
        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText(content)
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        let enabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [enabled], timeout: 15), .completed)
        send.tap()

        XCTAssertTrue(app.staticTexts[content].waitForExistence(timeout: 20))
        let retry = app.buttons["morde.chat.message.retry-processing.m0000001"]
        XCTAssertTrue(retry.waitForExistence(timeout: 30),
                      "A failed, unassigned route should show the red retry control left of its message.")
        XCTAssertFalse(app.staticTexts["morde.chat.message.status.m0000001"].exists,
                       "A routing failure should not render a status/reason label inside the user message.")
        retry.tap()

        XCTAssertTrue(app.staticTexts["Local sequential reply 1"].waitForExistence(timeout: 40),
                      "Retrying should settle the same message and display its synthetic response.")
        XCTAssertFalse(retry.exists,
                       "The retry control should disappear after the route is accepted.")
    }

    func testMordeChatShowsOneStartedAcknowledgementForMessagesInSameTask() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localTaskStartedAcknowledgementFixture"],
                        resetExistingAccount: true)

        XCTAssertTrue(app.staticTexts["First request in one task"].waitForExistence(timeout: 20))
        XCTAssertTrue(app.staticTexts["Follow-up in the same task"].waitForExistence(timeout: 20))
        let firstAcknowledgement = app.descendants(matching: .any)["morde.chat.message.task-started.m0000401"]
        let latestAcknowledgement = app.descendants(matching: .any)["morde.chat.message.task-started.m0000402"]
        XCTAssertFalse(firstAcknowledgement.exists,
                       "An earlier message in the same Task must not receive a second started badge.")
        XCTAssertTrue(latestAcknowledgement.waitForExistence(timeout: 10),
                      "The newest eligible message should show the Task-started acknowledgement.")
        XCTAssertEqual(app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH %@", "morde.chat.message.task-started.")).count, 1)
    }

    func testMordeChatComposerQueuesImageAndPDFAttachmentsOnActiveTask() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture",
            "-morde.localTaskQueueFixture", "-morde.localChatAttachmentFixture",
        ])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        XCTAssertTrue(app.staticTexts["fixture.pdf"].waitForExistence(timeout: 40))
        selectChatTaskTarget(app, taskID: "q1234567")
        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText("Queue image and PDF while the Task is running")

        let enqueue = app.buttons["morde.chat.enqueueTask"]
        XCTAssertTrue(enqueue.waitForExistence(timeout: 15), "A matching running task should expose queue in the send position.")
        let enqueueEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: enqueue)
        XCTAssertEqual(XCTWaiter.wait(for: [enqueueEnabled], timeout: 40), .completed)
        enqueue.tap()

        XCTAssertTrue(app.staticTexts["Queue image and PDF while the Task is running"].waitForExistence(timeout: 20),
                      "The follow-up message should be accepted into the active Task.")
        XCTAssertTrue(app.descendants(matching: .any).matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg")).firstMatch.waitForExistence(timeout: 40),
                      "The queued message should retain the uploaded image attachment.")
        XCTAssertTrue(app.descendants(matching: .any).matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture.pdf")).firstMatch.waitForExistence(timeout: 40),
                      "The queued message should retain the uploaded PDF attachment.")
        XCTAssertFalse(app.buttons["morde.chat.stopTask"].exists)
        attachScreen(app, named: "MDA-02 queued image and PDF chips")
        assertChatLongPressMenuOffersStopTask(app, taskID: "q1234567")
    }

    func testMordeChatComposerKeepsQueuedAttachmentsAfterLostResponseForRetry() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture",
            "-morde.localTaskQueueFixture", "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentSendRetryFixture",
        ], resetExistingAccount: true)

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        XCTAssertTrue(app.staticTexts["fixture.pdf"].waitForExistence(timeout: 40))
        selectChatTaskTarget(app, taskID: "q1234567")

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText("Retry queued image and PDF after response loss")
        let enqueue = app.buttons["morde.chat.enqueueTask"]
        XCTAssertTrue(enqueue.waitForExistence(timeout: 15))
        let enqueueEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: enqueue)
        XCTAssertEqual(XCTWaiter.wait(for: [enqueueEnabled], timeout: 40), .completed)
        enqueue.tap()

        XCTAssertTrue(app.staticTexts["Retry queued image and PDF after response loss"].waitForExistence(timeout: 10),
                      "The local outbox should keep the message visible while its receipt is uncertain.")
        XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 10),
                      "An accepted request with a lost response must be shown as unconfirmed until reconciled.")
        XCTAssertFalse(app.staticTexts["已发送"].exists,
                       "An uncertain message must not be shown as sent before its server receipt is reconciled.")
        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].exists, "The image chip should stay in the composer after an ambiguous response.")
        XCTAssertTrue(app.staticTexts["fixture.pdf"].exists, "The PDF chip should stay in the composer after an ambiguous response.")
        let retryMessage = app.buttons.matching(
            NSPredicate(format: "label == %@ OR label == %@", "重试", "Retry")).firstMatch
        XCTAssertTrue(retryMessage.waitForExistence(timeout: 10),
                      "An uncertain outbox message should expose a manual retry action.")
        retryMessage.tap()

        XCTAssertTrue(app.staticTexts["Retry queued image and PDF after response loss"].waitForExistence(timeout: 20),
                      "Retry with the same idempotency key should reconcile the accepted queue message.")
        let reconciledMessage = app.descendants(matching: .any)["morde.chat.message.m9999999"]
        XCTAssertTrue(reconciledMessage.waitForExistence(timeout: 20),
                      "The accepted server message should appear in the conversation.")
        let linkedAttachments = reconciledMessage.descendants(matching: .any).matching(
            NSPredicate(format: "identifier BEGINSWITH %@", "morde.chat.message.attachment."))
        XCTAssertGreaterThanOrEqual(Set(linkedAttachments.allElementsBoundByIndex.map(\.identifier)).count, 2,
                       "The reconciled message should retain both attachments even when they are not previewable.")
        XCTAssertFalse(app.buttons["morde.chat.stopTask"].exists)
        assertChatLongPressMenuOffersStopTask(app, taskID: "q1234567")
    }

    func testMordeExpiredClientSessionRequiresReauthentication() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        if app.state != .notRunning { app.terminate() }
        let fixturePort = UInt16.random(in: 50_000...59_999)
        app.launchArguments = [
            "-morde.server", "https://127.0.0.1:\(fixturePort)",
            "-morde.localRegistrationStub", "-morde.localRegistrationApproved",
            "-morde.localMainChatFixture", "-morde.localClientSessionExpiryOnceFixture",
            "-AppleLanguages", "(en)", "-AppleLocale", "en_US",
        ]
        app.launch()

        let username = app.textFields["morde.auth.username"]
        func signInAgain() {
            XCTAssertTrue(username.waitForExistence(timeout: 15))
            username.tap()
            if let current = username.value as? String, current != username.placeholderValue {
                username.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: current.count))
            }
            let keyboard = app.keyboards.firstMatch
            if !keyboard.waitForExistence(timeout: 2) { username.tap() }
            XCTAssertTrue(keyboard.waitForExistence(timeout: 5))
            username.typeText("morde-expired-session-test")
            let password = app.secureTextFields["morde.auth.password"]
            password.tap()
            if let current = password.value as? String, current != password.placeholderValue {
                password.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: current.count))
            }
            password.typeText("local-password")
            let submit = app.buttons["morde.auth.submit"]
            XCTAssertTrue(submit.waitForExistence(timeout: 5))
            XCTAssertTrue(submit.isEnabled, "Both synthetic credentials must be entered before sign-in.")
            submit.tap()
        }

        signInAgain()
        let authenticatedMenu = app.buttons["morde.nav.menu"]
        XCTAssertTrue(authenticatedMenu.waitForExistence(timeout: 10),
                      "The first sign-in should show the authenticated shell before the server rejects the session.")
        XCTAssertTrue(username.waitForExistence(timeout: 30),
                      "A server-rejected session should return the user to the sign-in form.")
        signInAgain()

        XCTAssertTrue(authenticatedMenu.waitForExistence(timeout: 30),
                      "A fresh sign-in should restore the authenticated Morde shell.")
        XCTAssertTrue(app.textFields["morde.chat.composer"].waitForExistence(timeout: 15))
        XCTAssertFalse(username.exists)

        XCUIDevice.shared.press(.home)
        XCTAssertTrue(app.wait(for: .runningBackground, timeout: 5), "Home should background the active Morde session.")
        app.activate()
        XCTAssertTrue(app.textFields["morde.chat.composer"].waitForExistence(timeout: 15),
                      "Returning from the background should keep the authenticated chat available.")
    }

    func testMordeChatComposerRecoversPlainTextAfterOfflineRestart() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        let fixtures = ["-morde.localMessageSendWithoutAutoRoutingFixture", "-morde.localChatOfflineRecoveryFixture"]
        let accountID = "u\(UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased().prefix(7))"
        let accountFixture = ["-morde.localFixtureAccountID", accountID]
        let messageText = "Keep plain text while offline and send after restart"
        launchLocalChat(app, additionalArguments: accountFixture + fixtures + ["-morde.localChatSendOfflineFixture"],
                        resetExistingAccount: true)

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText(messageText)
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        XCTAssertTrue(send.isEnabled,
                      "A temporary network outage must not disable ordinary text in the chat composer.")
        send.tap()

        XCTAssertTrue(app.staticTexts[messageText].waitForExistence(timeout: 15),
                      "The unsent plain-text message should remain visible in the local outbox.")
        XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 15),
                      "The offline attempt must remain unconfirmed instead of appearing sent.")
        XCTAssertFalse(app.staticTexts["已发送"].exists)

        app.terminate()
        launchLocalChat(app, additionalArguments: accountFixture + fixtures)

        let recoveredMessages = app.staticTexts.matching(NSPredicate(format: "label == %@", messageText))
        let recovered = recoveredMessages.firstMatch
        XCTAssertTrue(recovered.waitForExistence(timeout: 40),
                      "After connectivity returns, the persisted outbox message should remain visible.")
        XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 10),
                      "An unknown send must wait for an explicit retry after restart.")
        XCTAssertFalse(app.staticTexts["已发送"].exists,
                       "Restoring connectivity must not automatically resubmit an unknown message.")
        let retry = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "morde.chat.message.retry.")).firstMatch
        XCTAssertTrue(retry.waitForExistence(timeout: 10), "The saved message must expose a retry action.")
        retry.tap()
        XCTAssertTrue(app.staticTexts["已发送"].waitForExistence(timeout: 30),
                      "An explicit retry should reconcile and send the saved message.")
        XCTAssertEqual(recoveredMessages.count, 1, "Explicit retry must keep one local message with its original ID.")
        XCTAssertTrue(app.staticTexts["已发送"].waitForExistence(timeout: 20))
        XCTAssertFalse(app.staticTexts["发送结果待确认"].exists)
    }

    func testMordeChatComposerReconcilesAcceptedMessageAfterAppRestart() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        let resumeFixtures = [
            "-morde.localTaskSSEFixture", "-morde.localTaskSequentialSendFixture",
            "-morde.localTaskQueueFixture", "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentSendRetryFixture", "-morde.localChatAttachmentResumeFixture",
            "-morde.localChatAttachmentFixtureCleanup",
        ]
        let messageText = "Reconcile accepted message after app restart"
        launchLocalChat(app, additionalArguments: resumeFixtures + ["-morde.localChatAttachmentFixtureReset"],
                        resetExistingAccount: true)

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        selectChatTaskTarget(app, taskID: "q1234567")

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText(messageText)
        let enqueue = app.buttons["morde.chat.enqueueTask"]
        XCTAssertTrue(enqueue.waitForExistence(timeout: 15))
        let enqueueEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: enqueue)
        XCTAssertEqual(XCTWaiter.wait(for: [enqueueEnabled], timeout: 40), .completed)
        enqueue.tap()

        XCTAssertTrue(app.staticTexts[messageText].waitForExistence(timeout: 10),
                      "The local outbox should keep the message visible while its receipt is uncertain.")
        XCTAssertTrue(app.staticTexts["发送结果待确认"].waitForExistence(timeout: 10),
                      "The uncertain receipt must remain explicit until restart reconciliation completes.")
        XCTAssertFalse(app.staticTexts["已发送"].exists)
        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].exists)

        app.terminate()
        launchLocalChat(app, additionalArguments: resumeFixtures)

        let reconciledMessage = app.staticTexts.matching(NSPredicate(format: "label == %@", messageText))
        XCTAssertTrue(reconciledMessage.firstMatch.waitForExistence(timeout: 40),
                      "After restart, the persisted outbox ID should reconcile the already accepted server message.")
        XCTAssertEqual(reconciledMessage.count, 1, "Restart reconciliation must not duplicate the message.")
        XCTAssertTrue(app.staticTexts["已发送"].exists,
                      "Only a reconciled server receipt should change the local status to sent.")
        XCTAssertFalse(app.staticTexts["发送结果待确认"].exists)
    }

    func testMordeChatDraftAndAttachmentsStayWithTheirConversation() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localChatAttachmentFixture",
        ])

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        XCTAssertTrue(app.staticTexts["fixture.pdf"].waitForExistence(timeout: 40))
        composer.tap()
        composer.typeText("Private draft for the main conversation")

        app.buttons["morde.nav.tab.tasks"].tap()
        let task = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()
        XCTAssertTrue(app.staticTexts["morde.task.objective"].waitForExistence(timeout: 15))
        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.chat"].tap()

        XCTAssertEqual(composer.value as? String, "Private draft for the main conversation",
                       "Returning from Task details should restore the current conversation draft.")
        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].exists,
                      "Returning from Task details should preserve the image draft attachment.")
        XCTAssertTrue(app.staticTexts["fixture.pdf"].exists,
                      "Returning from Task details should preserve the PDF draft attachment.")
        attachScreen(app, named: "MDA-02 draft restored after Task detail")

        app.buttons["morde.nav.menu"].tap()
        let sideConversation = app.buttons["morde.nav.drawer.conversation-c2345678"]
        XCTAssertTrue(sideConversation.waitForExistence(timeout: 10))
        sideConversation.tap()

        XCTAssertTrue(app.staticTexts["Side conversation is sidebar-only."].waitForExistence(timeout: 15))
        XCTAssertFalse(app.staticTexts["Private draft for the main conversation"].exists,
                       "Text from the main conversation draft must not appear in the side conversation.")
        XCTAssertFalse(app.staticTexts["fixture-image.jpg"].exists,
                       "An uploaded image draft must remain scoped to its source conversation.")
        XCTAssertFalse(app.staticTexts["fixture.pdf"].exists,
                       "An uploaded PDF draft must remain scoped to its source conversation.")
    }

    func testMordeChatDraftIsClearedWhenAccountChanges() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localAccountIsolationFixture"], loginName: "account-a",
                        resetExistingAccount: true)
        XCTAssertTrue(app.staticTexts["account-a-private-message"].waitForExistence(timeout: 15))

        let composer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(composer.waitForExistence(timeout: 15))
        composer.tap()
        composer.typeText("Account A unsent private draft")

        signOutCurrentMordeAccount(app)
        signInLocalFixtureAccount(app, name: "account-b")
        app.buttons["morde.nav.tab.chat"].tap()
        XCTAssertTrue(app.staticTexts["account-b-private-message"].waitForExistence(timeout: 15))
        let accountBComposer = app.textFields["morde.chat.composer"]
        XCTAssertTrue(accountBComposer.waitForExistence(timeout: 15))
        XCTAssertFalse((accountBComposer.value as? String ?? "").contains("Account A unsent private draft"),
                       "An unsent draft from Account A must not appear in Account B's composer.")
        XCTAssertFalse(app.staticTexts["Account A unsent private draft"].exists)
        attachScreen(app, named: "MDA-02-account-B-chat-without-account-A-draft")
    }

    func testMordeFullLayoutUploadsAndSendsImageAndPDFFixture() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        let fixtureAccountID = "u_mda11_\(UUID().uuidString.replacingOccurrences(of: "-", with: ""))"
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture", "-morde.localFixtureAccountID", fixtureAccountID,
        ], loginName: "mda11-library-\(UUID().uuidString)", resetExistingAccount: true)

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        XCTAssertTrue(app.staticTexts["fixture.pdf"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        XCTAssertTrue(send.waitForExistence(timeout: 10))
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        XCTAssertTrue(send.isEnabled)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30),
                      "This personal-chat fixture has no associated Task summary.")
        attachScreen(app, named: "MDA-02 sent image and PDF chat")

        let imageAttachment = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(imageAttachment.waitForExistence(timeout: 10))
        imageAttachment.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.attachment.preview.image"]
            .waitForExistence(timeout: 15))
        XCTAssertTrue(app.buttons["morde.nav.tab.chat"].exists,
                      "The file detail should retain the design's primary navigation.")
        XCTAssertFalse(app.buttons["Share"].exists)
        XCTAssertFalse(app.buttons["Save to Files"].exists)
        attachScreen(app, named: "MDA-12 Chat image preview")
        app.buttons["morde.attachment.preview.back"].tap()

        let pdfAttachment = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture.pdf"))
            .firstMatch
        XCTAssertTrue(pdfAttachment.waitForExistence(timeout: 10))
        pdfAttachment.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.attachment.preview.pdf"]
            .waitForExistence(timeout: 15))
        XCTAssertFalse(app.buttons["Share"].exists)
        XCTAssertFalse(app.buttons["Save to Files"].exists)
        attachScreen(app, named: "MDA-12 Chat PDF preview")
        app.buttons["morde.attachment.preview.back"].tap()

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        XCTAssertTrue(app.staticTexts["文件库"].waitForExistence(timeout: 10),
                      "The library title should match the design wording.")
        let allFiles = app.buttons["morde.library.source.all"]
        let aiOutputs = app.buttons["morde.library.source.aiOutputs"]
        let myUploads = app.buttons["morde.library.source.myUploads"]
        XCTAssertTrue(allFiles.waitForExistence(timeout: 15))
        aiOutputs.tap()
        XCTAssertTrue(aiOutputs.isSelected)
        XCTAssertFalse(app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg")
        ).firstMatch.exists, "The AI outputs filter must not classify personal uploads as Task artifacts.")
        allFiles.tap()
        XCTAssertTrue(allFiles.isSelected)
        XCTAssertTrue(app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg")
        ).firstMatch.waitForExistence(timeout: 15), "All files should include the uploaded image.")
        XCTAssertTrue(app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture.pdf")
        ).firstMatch.exists, "All files should include the uploaded PDF.")
        XCTAssertTrue(myUploads.waitForExistence(timeout: 15))
        myUploads.tap()
        XCTAssertTrue(myUploads.isSelected)
        attachScreen(app, named: "MDA-11 Library my uploads")
        let libraryImage = app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg")
        ).firstMatch
        XCTAssertTrue(libraryImage.waitForExistence(timeout: 15))
        libraryImage.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.attachment.preview.image"]
            .waitForExistence(timeout: 15))
        XCTAssertTrue(app.buttons["morde.nav.tab.resources"].exists,
                      "The file detail should retain the design's primary navigation.")
        attachScreen(app, named: "MDA-12 Library image preview")
        app.buttons["morde.attachment.preview.back"].tap()
        XCTAssertTrue(myUploads.exists, "Returning from a preview should preserve the library source filter.")
        libraryImage.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.attachment.preview.image"]
            .waitForExistence(timeout: 15))
        let chatTab = app.buttons.matching(identifier: "morde.nav.tab.chat").firstMatch
        chatTab.tap()
        XCTAssertTrue(app.textFields["morde.chat.composer"].waitForExistence(timeout: 15),
                      "Selecting a primary tab from file detail should close the preview and navigate.")
        XCTAssertTrue(chatTab.isSelected,
                      "The selected primary tab should match the destination chat screen.")
    }

    func testMordeTaskFileFetchShowsOfflineWaitProgressAndCancellation() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskFileFetchFixture",
            "-AppleLanguages", "(en)", "-AppleLocale", "en_US",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let scroll = app.scrollViews["morde.task.detailScroll"]
        XCTAssertTrue(scroll.waitForExistence(timeout: 10))
        let offline = app.staticTexts["morde.task.fileFetch.status.o0000001"]
        for _ in 0..<12 where !offline.isHittable { scroll.swipeUp() }
        XCTAssertTrue(offline.waitForExistence(timeout: 15))
        XCTAssertTrue(offline.label.contains("PC") || offline.label.lowercased().contains("reconnect") ||
                      offline.label.contains("离线"), "The offline request should remain tied to its source device.")
        let offlinePath = app.staticTexts["morde.task.fileFetch.path.o0000001"]
        XCTAssertTrue(offlinePath.exists)
        XCTAssertTrue(offlinePath.label.contains("reports/offline.pdf"))
        XCTAssertFalse(offlinePath.label.contains("/Users/") || offlinePath.label.contains("/tmp/"),
                       "The task projection must not display an absolute local path.")
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.directory.o0000001"].label.contains("Not provided"),
                      "A missing authorized directory name must be explicit rather than inferred from the path.")
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.progress.o0000002"].exists,
                      "A separate transfer should display its confirmed byte count.")
        XCTAssertTrue(app.staticTexts["morde.task.fileFetch.directory.o0000003"].label.contains("Reference Materials"),
                      "A manifest-projected safe basename should be shown without inferring it from the path.")

        let cancel = app.buttons["morde.task.fileFetch.cancel.o0000001"]
        let pinnedTaskAction = app.buttons["morde.task.action.pause"]
        XCTAssertTrue(pinnedTaskAction.waitForExistence(timeout: 10))
        XCTAssertTrue(scrollTaskControlIntoView(cancel, scroll: scroll, above: pinnedTaskAction),
                      "The offline request cancel control must be visible above pinned Task actions.")
        cancel.tap()
        let confirmCancel = app.buttons.matching(identifier: "morde.task.fileFetch.confirmCancel").firstMatch
        XCTAssertTrue(confirmCancel.waitForExistence(timeout: 5))
        confirmCancel.tap()
        let acceptedOrCancelled = XCTNSPredicateExpectation(
            predicate: NSPredicate { _, _ in
                offline.label.localizedCaseInsensitiveContains("pending") ||
                    offline.label.localizedCaseInsensitiveContains("cancelled") || offline.label.contains("已取消")
            }, object: offline)
        XCTAssertEqual(XCTWaiter.wait(for: [acceptedOrCancelled], timeout: 8), .completed,
                       "Cancellation should expose an accepted or confirmed state.")
        if offline.label.localizedCaseInsensitiveContains("pending") || offline.label.contains("取消中") {
            XCTAssertFalse(cancel.isEnabled,
                           "An accepted cancellation should disable its cancel action while it is pending.")
        }
        let cancelled = XCTNSPredicateExpectation(
            predicate: NSPredicate { _, _ in
                offline.label.localizedCaseInsensitiveContains("cancelled") || offline.label.contains("已取消")
            }, object: offline)
        XCTAssertEqual(XCTWaiter.wait(for: [cancelled], timeout: 12), .completed,
                       "The subsequent status projection should confirm cancellation.")

        app.buttons["morde.task.back"].tap()
        app.buttons["morde.nav.tab.tasks"].tap()
        let otherTask = app.buttons["morde.tasks.row.q0000002"]
        XCTAssertTrue(otherTask.waitForExistence(timeout: 10),
                      "A waiting PC file request must not remove or block an independent Task.")
    }

    func testMordeTaskFileFetchOpensVerifiedRawOnlyPDF() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskFileFetchFixture",
            "-AppleLanguages", "(en)", "-AppleLocale", "en_US",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let scroll = app.scrollViews["morde.task.detailScroll"]
        XCTAssertTrue(scroll.waitForExistence(timeout: 10))
        let parseStatus = app.staticTexts["morde.task.fileFetch.parseStatus.o0000003"]
        for _ in 0..<12 where !parseStatus.isHittable { scroll.swipeUp() }
        XCTAssertTrue(parseStatus.waitForExistence(timeout: 15))
        XCTAssertTrue(parseStatus.label.localizedCaseInsensitiveContains("model") || parseStatus.label.contains("模型"),
                      "PDF stays raw-only and is not represented as text read by the model.")
        let open = app.buttons["morde.task.fileFetch.open.o0000003"]
        let pinnedTaskAction = app.buttons["morde.task.action.pause"]
        XCTAssertTrue(pinnedTaskAction.waitForExistence(timeout: 10))
        for _ in 0..<12 where !open.isHittable || open.frame.maxY >= pinnedTaskAction.frame.minY {
            scroll.swipeUp()
        }
        XCTAssertTrue(open.isHittable)
        XCTAssertTrue(open.isEnabled)
        XCTAssertLessThan(open.frame.maxY, pinnedTaskAction.frame.minY,
                          "The file action must be clear of the pinned Task controls before tapping.")
        open.tap()
        let quickLook = app.descendants(matching: .any)["morde.task.fileFetch.preview"]
        XCTAssertTrue(quickLook.waitForExistence(timeout: 15),
                      "The verified retained PDF should open in its full-screen Quick Look sheet.")
        XCTAssertGreaterThan(quickLook.frame.height, app.frame.height * 0.7,
                             "Quick Look should occupy the preview sheet rather than remain a transient tap.")
        let renderedPDFText = app.descendants(matching: .any).matching(
            NSPredicate(format: "label CONTAINS[c] %@", "Synthetic PC file")
        ).firstMatch
        XCTAssertTrue(renderedPDFText.waitForExistence(timeout: 15),
                      "Quick Look should render the synthetic PDF body after opening the verified local copy.")
        XCTAssertTrue(renderedPDFText.isHittable,
                      "The rendered PDF text should be exposed in the visible preview, not a hidden accessibility node.")
        attachScreen(app, named: "C30 verified raw-only PDF Quick Look")
    }

    func testMordeTaskFileFetchRejectsTamperedContentAndDeletesRetainedCopy() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        app.launchEnvironment["MORDE_LOCAL_CONVERSATION_TASK_ID"] = "q0000001"
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskFileFetchFixture",
            "-AppleLanguages", "(en)", "-AppleLocale", "en_US",
        ])
        let task = app.buttons["morde.taskDetail.open"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()

        let scroll = app.scrollViews["morde.task.detailScroll"]
        XCTAssertTrue(scroll.waitForExistence(timeout: 10))
        let corruptOpen = app.buttons["morde.task.fileFetch.open.o0000004"]
        let pinnedTaskAction = app.buttons["morde.task.action.pause"]
        XCTAssertTrue(pinnedTaskAction.waitForExistence(timeout: 10))
        XCTAssertTrue(scrollTaskControlIntoView(corruptOpen, scroll: scroll, above: pinnedTaskAction),
                      "The tampered file action must be visible above pinned Task actions.")
        XCTAssertTrue(corruptOpen.isHittable)
        XCTAssertLessThan(corruptOpen.frame.maxY, pinnedTaskAction.frame.minY)
        corruptOpen.tap()
        let integrityError = app.descendants(matching: .any)["morde.task.fileFetch.actionError"]
        XCTAssertTrue(integrityError.waitForExistence(timeout: 10),
                      "A same-size response with a different SHA-256 must fail closed.")
        XCTAssertTrue(integrityError.label.localizedCaseInsensitiveContains("integrity") ||
                      integrityError.label.contains("完整性"),
                      "Unexpected file fetch error: \(integrityError.label)")
        XCTAssertFalse(app.descendants(matching: .any)["QLPreviewControllerView"].exists,
                       "Tampered file content must never reach Quick Look.")

        let delete = app.buttons["morde.task.fileFetch.delete.o0000003"]
        XCTAssertTrue(scrollTaskControlIntoView(delete, scroll: scroll, above: pinnedTaskAction),
                      "The retained copy delete control must be visible above pinned Task actions.")
        XCTAssertTrue(delete.isHittable)
        XCTAssertLessThan(delete.frame.maxY, pinnedTaskAction.frame.minY)
        delete.tap()
        let confirmDelete = app.buttons.matching(identifier: "morde.task.fileFetch.confirmDelete").firstMatch
        XCTAssertTrue(confirmDelete.waitForExistence(timeout: 5))
        confirmDelete.tap()
        let copyStatus = app.staticTexts["morde.task.fileFetch.copyStatus.o0000003"]
        let deleted = XCTNSPredicateExpectation(
            predicate: NSPredicate { _, _ in copyStatus.label.localizedCaseInsensitiveContains("deleted") || copyStatus.label.contains("已删除") },
            object: copyStatus)
        XCTAssertEqual(XCTWaiter.wait(for: [deleted], timeout: 15), .completed,
                       "Deleting a cloud copy should update its lifecycle without changing Task history.")
        XCTAssertFalse(app.buttons["morde.task.fileFetch.open.o0000003"].exists,
                       "A deleted cloud copy should no longer be openable.")
    }

    func testMordeTaskArtifactQuickLookShowsSyntheticPreview() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localTaskPagesFixture",
            "-morde.localTaskArtifactPreviewFixture",
        ])
        app.buttons["morde.nav.tab.tasks"].tap()
        let task = app.buttons["morde.tasks.row.q0000001"]
        XCTAssertTrue(task.waitForExistence(timeout: 15))
        task.tap()
        XCTAssertTrue(app.staticTexts["morde.task.objective"].waitForExistence(timeout: 15),
                      "Load the verified Task detail before opening its artifact in the library.")
        app.buttons["morde.task.back"].tap()
        XCTAssertTrue(task.waitForExistence(timeout: 10), "Return to the task list before changing sections.")
        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()

        let aiOutputs = app.buttons["morde.library.source.aiOutputs"]
        XCTAssertTrue(aiOutputs.waitForExistence(timeout: 15))
        aiOutputs.tap()
        let legacyArtifact = app.staticTexts["Legacy metadata only"]
        XCTAssertTrue(legacyArtifact.waitForExistence(timeout: 15),
                      "Task artifact metadata remains visible even when its Workspace proof is incomplete.")
        XCTAssertTrue(app.descendants(matching: .any)["morde.library.task-artifact.a7654322"].exists)
        XCTAssertFalse(app.buttons["morde.library.task-artifact.preview.a7654322"].exists,
                       "An artifact without a complete Workspace proof must not be previewable.")
        let artifact = app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "Verified local output")
        ).firstMatch
        XCTAssertTrue(artifact.waitForExistence(timeout: 15),
                      "The verified synthetic Task artifact should appear in AI outputs.")
        artifact.tap()
        let quickLook = app.descendants(matching: .any)["morde.attachment.preview.quickLook"]
        XCTAssertTrue(quickLook.waitForExistence(timeout: 15),
                      "The native Quick Look controller should present for the verified local Task artifact.")
        XCTAssertGreaterThan(quickLook.frame.height, app.frame.height * 0.7,
                             "Quick Look should occupy the preview sheet instead of remaining a transient row tap.")
        let previewContentLoaded = XCTNSPredicateExpectation(
            predicate: NSPredicate { _, _ in
                app.debugDescription.contains("Local verified Task artifact preview")
            },
            object: app
        )
        XCTAssertEqual(XCTWaiter.wait(for: [previewContentLoaded], timeout: 15), .completed,
                       "Wait for Quick Look's separate preview process to render the local artifact body.")
        let visibleButtons = app.buttons.allElementsBoundByIndex
            .map { "\($0.label) [\($0.identifier)]" }.joined(separator: "\n")
        let controls = XCTAttachment(string: "Visible buttons after opening the verified Task artifact:\n\(visibleButtons)")
        controls.name = "MDA-12 Quick Look accessibility controls"
        controls.lifetime = .keepAlways
        add(controls)
        attachScreen(app, named: "MDA-12 Task artifact Quick Look controls")
    }

    func testMordeAttachmentDownloadFailureDoesNotOpenBlankPreview() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentDownloadFailureFixture",
        ])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        let imageAttachment = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(imageAttachment.waitForExistence(timeout: 10))
        imageAttachment.tap()
        let failure = app.alerts["请求失败"]
        XCTAssertTrue(failure.waitForExistence(timeout: 15))
        XCTAssertTrue(failure.buttons["确定"].exists, "A failed download should be reported to the user.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists)
        failure.buttons["确定"].tap()
    }

    func testMordeAttachmentPreviewFailsClosedWhenPermissionIsDeniedAfterLibraryProof() {
        assertAttachmentPreviewFailsClosedAfterLibraryProof(
            fixtureArgument: "-morde.localChatAttachmentDownloadForbiddenFixture")
    }

    func testMordeAttachmentPreviewFailsClosedWhenServerReturnsNotFoundAfterLibraryProof() {
        assertAttachmentPreviewFailsClosedAfterLibraryProof(
            fixtureArgument: "-morde.localChatAttachmentDownloadNotFoundFixture")
    }

    private func assertAttachmentPreviewFailsClosedAfterLibraryProof(fixtureArgument: String) {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localChatAttachmentFixture", fixtureArgument])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        let imageAttachment = app.buttons.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg")
        ).firstMatch
        XCTAssertTrue(imageAttachment.waitForExistence(timeout: 10),
                      "A clickable message attachment proves the current library record authorizes the preview attempt.")
        imageAttachment.tap()

        let failure = app.alerts["请求失败"]
        XCTAssertTrue(failure.waitForExistence(timeout: 15),
                      "The server rejection must be surfaced without opening an attachment preview.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists)
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.pdf"].exists)
        failure.buttons["确定"].tap()
    }

    func testMordeChatAttachmentWithoutLibraryProofCannotOpenPreview() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentMissingProofFixture",
        ], loginName: "morde-missing-proof-test")

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        app.buttons["morde.library.source.myUploads"].tap()
        XCTAssertTrue(app.staticTexts["这一类暂时没有"].waitForExistence(timeout: 15),
                      "My uploads must show its confirmed empty category after both records were removed.")
        app.buttons["morde.nav.tab.chat"].tap()
        let references = NSPredicate(format: "identifier MATCHES %@", "morde[.]chat[.]message[.]attachment[.]pa_[0-9a-f]{32}")
        let acceptedAttachments = app.descendants(matching: .any).matching(references)
        XCTAssertTrue(acceptedAttachments.firstMatch.waitForExistence(timeout: 10))
        XCTAssertGreaterThanOrEqual(Set(acceptedAttachments.allElementsBoundByIndex.map(\.identifier)).count, 2,
                                    "The accepted image and PDF should retain distinct opaque attachment references.")
        XCTAssertEqual(app.buttons.matching(references).count, 0,
                       "Attachments without current account library proof must not be tappable.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists)
        XCTAssertFalse(app.alerts["请求失败"].exists,
                       "Unavailable attachment metadata should not produce a preview or a false success alert.")
    }

    func testMordeLibraryMetadataOnlyRowsAreVisibleButNotPreviewable() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localLibraryMetadataOnlyFixture"])

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()

        let allFiles = app.buttons["morde.library.source.all"]
        let myUploads = app.buttons["morde.library.source.myUploads"]
        let metadataOnlyFile = app.staticTexts["metadata-only.pdf"]
        XCTAssertTrue(allFiles.waitForExistence(timeout: 15))
        XCTAssertTrue(metadataOnlyFile.waitForExistence(timeout: 15),
                      "Valid cloud metadata remains visible in All even when no attachment bytes are available.")
        XCTAssertTrue(app.staticTexts.containing(NSPredicate(format: "label CONTAINS %@", "仅元数据")).firstMatch.exists)
        XCTAssertFalse(app.buttons["morde.library.cloud.li_metadata1"].exists,
                       "A metadata-only row must not expose a preview action.")
        attachScreen(app, named: "MDA-11 metadata-only row visible in All")

        myUploads.tap()
        XCTAssertFalse(metadataOnlyFile.waitForExistence(timeout: 2),
                       "My uploads filters out records without a valid attachment ID.")
        attachScreen(app, named: "MDA-11 metadata-only row filtered from My uploads")
        allFiles.tap()
        XCTAssertTrue(metadataOnlyFile.waitForExistence(timeout: 5))
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists)
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.pdf"].exists)
    }

    func testMordeAttachmentPreviewRejectsMismatchedContentLength() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentDownloadBadLengthFixture",
        ])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        let imageAttachment = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(imageAttachment.waitForExistence(timeout: 10))
        imageAttachment.tap()
        let failure = app.alerts["请求失败"]
        XCTAssertTrue(failure.waitForExistence(timeout: 15),
                      "A content length that does not match the downloaded bytes must fail closed.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists)
        failure.buttons["确定"].tap()
    }

    func testMordeAttachmentPreviewRejectsMismatchedETag() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentDownloadBadETagFixture",
        ])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        let imageAttachment = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(imageAttachment.waitForExistence(timeout: 10))
        imageAttachment.tap()
        let failure = app.alerts["请求失败"]
        XCTAssertTrue(failure.waitForExistence(timeout: 15),
                      "An attachment response whose ETag does not match its verified bytes must fail closed.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists)
        failure.buttons["确定"].tap()
    }

    func testMordePersonalAttachmentPreviewCancelsWhenClosedWhileLoading() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentDownloadDelayFixture",
        ])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"),
                                                    object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        let myUploads = app.buttons["morde.library.source.myUploads"]
        XCTAssertTrue(myUploads.waitForExistence(timeout: 15))
        myUploads.tap()
        let image = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(image.waitForExistence(timeout: 15))
        image.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.attachment.preview.scroll"]
            .waitForExistence(timeout: 10), "The detail page should show a loading state during download.")
        app.buttons["morde.attachment.preview.back"].tap()
        XCTAssertTrue(app.staticTexts["文件库"].waitForExistence(timeout: 10))
        XCTAssertTrue(myUploads.exists, "Closing the loading page should preserve the library filter.")

        Thread.sleep(forTimeInterval: 3.5)
        XCTAssertFalse(app.alerts["请求失败"].exists,
                       "A cancelled request must not report a late download error.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists,
                       "A cancelled download must not reopen the preview.")
    }

    func testMordePersonalAttachmentPreviewCancelsWhenAccountChangesWhileLoading() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localAccountIsolationFixture",
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentDownloadDelayFixture",
            "-morde.localAttachmentPreviewAccountChangeFixture",
        ], loginName: "account-a", resetExistingAccount: true)

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        let myUploads = app.buttons["morde.library.source.myUploads"]
        XCTAssertTrue(myUploads.waitForExistence(timeout: 15))
        myUploads.tap()
        let image = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(image.waitForExistence(timeout: 15))
        image.tap()
        XCTAssertTrue(app.descendants(matching: .any)["morde.attachment.preview.scroll"]
            .waitForExistence(timeout: 10), "The attachment should be loading before the account changes.")
        let username = app.textFields["morde.auth.username"]
        XCTAssertTrue(username.waitForExistence(timeout: 10),
                      "The local account-change fixture should sign out while the download is pending.")
        username.tap()
        username.typeText("account-b")
        let password = app.secureTextFields["morde.auth.password"]
        password.tap()
        password.typeText("local-password")
        app.buttons["morde.auth.submit"].tap()
        XCTAssertTrue(app.buttons["morde.nav.menu"].waitForExistence(timeout: 20),
                      "Account B should load after the pending Account A preview is cancelled.")

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        let accountBUploads = app.buttons["morde.library.source.myUploads"]
        XCTAssertTrue(accountBUploads.waitForExistence(timeout: 15))
        accountBUploads.tap()
        XCTAssertTrue(app.staticTexts["云端还没有文件"].waitForExistence(timeout: 10),
                      "Account B must not inherit Account A's uploaded attachment proof.")

        Thread.sleep(forTimeInterval: 3.5)
        XCTAssertFalse(app.alerts["请求失败"].exists,
                       "A late download response from Account A must not show an error in Account B's scope.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists,
                       "An Account A attachment must not reopen after Account B signs in.")
        XCTAssertFalse(app.staticTexts["fixture-image.jpg"].exists,
                       "Account A's attachment must not appear in Account B's library.")
    }

    func testMordePersonalAttachmentPreviewCancelsWhenLibraryReadIsRevokedWhileLoading() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: [
            "-morde.localChatAttachmentFixture",
            "-morde.localChatAttachmentDownloadDelayFixture",
            "-morde.localAttachmentPreviewReadRevokedFixture",
        ])

        XCTAssertTrue(app.staticTexts["fixture-image.jpg"].waitForExistence(timeout: 40))
        let send = app.buttons["morde.task.send"]
        let sendEnabled = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isEnabled == true"), object: send)
        XCTAssertEqual(XCTWaiter.wait(for: [sendEnabled], timeout: 40), .completed)
        send.tap()
        XCTAssertTrue(app.staticTexts["Synthetic attachment request accepted."].waitForExistence(timeout: 30))

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        let myUploads = app.buttons["morde.library.source.myUploads"]
        XCTAssertTrue(myUploads.waitForExistence(timeout: 15))
        myUploads.tap()
        let image = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] %@", "fixture-image.jpg"))
            .firstMatch
        XCTAssertTrue(image.waitForExistence(timeout: 15))
        image.tap()
        let loadingPreview = app.descendants(matching: .any)["morde.attachment.preview.scroll"]
        XCTAssertTrue(loadingPreview.waitForExistence(timeout: 10),
                      "The attachment should be loading before the library read is denied.")

        let previewClosed = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                      object: loadingPreview)
        XCTAssertEqual(XCTWaiter.wait(for: [previewClosed], timeout: 10), .completed,
                       "Revoking library read access should dismiss the protected preview immediately.")
        XCTAssertTrue(app.staticTexts["不可用"].waitForExistence(timeout: 10),
                      "The library should report unavailable when the server denies its read.")

        Thread.sleep(forTimeInterval: 3.5)
        XCTAssertFalse(app.alerts["请求失败"].exists,
                       "A late download response after read access is revoked must not show a stale error.")
        XCTAssertFalse(app.descendants(matching: .any)["morde.attachment.preview.image"].exists,
                       "A revoked library read must not reopen the pending preview.")
    }

    func testMordeLibraryShowsUnavailableInsteadOfEmptyWhenPersonalSyncFails() {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-morde.localPersonalSyncUnavailableFixture"])

        app.buttons["morde.nav.tab.resources"].tap()
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.library"].tap()
        let myUploads = app.buttons["morde.library.source.myUploads"]
        XCTAssertTrue(myUploads.waitForExistence(timeout: 15))
        myUploads.tap()

        XCTAssertTrue(app.staticTexts["不可用"].waitForExistence(timeout: 15),
                      "A failed sync request must remain distinct from a confirmed empty library.")
        XCTAssertFalse(app.staticTexts["云端还没有文件"].exists)
    }

    private static func repairLoopbackSchemeSeparator(_ origin: String) -> String {
        let prefixes = [
            "http:/127.0.0.1:", "https:/127.0.0.1:",
            "http:/localhost:", "https:/localhost:"
        ]
        guard let prefix = prefixes.first(where: { origin.lowercased().hasPrefix($0) }) else { return origin }
        let scheme = prefix.hasPrefix("https:") ? "https" : "http"
        let host = prefix.contains("127.0.0.1") ? "127.0.0.1" : "localhost"
        return "\(scheme)://\(host):\(origin.dropFirst(prefix.count))"
    }

    private static func isLocalPortalHost(_ host: String) -> Bool {
        if ["127.0.0.1", "localhost"].contains(host) { return true }
        let octets = host.split(separator: ".").compactMap { UInt8($0) }
        guard octets.count == 4 else { return false }
        return octets[0] == 10 || (octets[0] == 172 && (16...31).contains(Int(octets[1]))) ||
            (octets[0] == 192 && octets[1] == 168)
    }

    private static func isLoopbackPortalHost(_ host: String) -> Bool {
        ["127.0.0.1", "localhost", "::1", "[::1]"].contains(host.lowercased())
    }

    private func taskActivityConfiguration(loopbackOnly: Bool) throws -> TaskActivityConfiguration {
        let environment = ProcessInfo.processInfo.environment
        guard let configuredOrigin = environment["MORDE_TASK_ACTIVITY_PORTAL_ORIGIN"],
              let username = environment["MORDE_TASK_ACTIVITY_USERNAME"], !username.isEmpty,
              let password = environment["MORDE_TASK_ACTIVITY_PASSWORD"], !password.isEmpty,
              let taskID = environment["MORDE_TASK_ACTIVITY_TASK_ID"], !taskID.isEmpty,
              let objective = environment["MORDE_TASK_ACTIVITY_OBJECTIVE"], !objective.isEmpty,
              let stepTitle = environment["MORDE_TASK_ACTIVITY_STEP_TITLE"], !stepTitle.isEmpty else {
            throw XCTSkip("Set local Portal task activity credentials, origin, task ID, objective, and step title.")
        }

        guard configuredOrigin == configuredOrigin.trimmingCharacters(in: .whitespacesAndNewlines),
              var components = URLComponents(string: Self.repairLoopbackSchemeSeparator(configuredOrigin)),
              let scheme = components.scheme?.lowercased(), ["http", "https"].contains(scheme),
              let host = components.host?.lowercased(),
              (loopbackOnly ? Self.isLoopbackPortalHost(host) : Self.isLocalPortalHost(host)),
              components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil,
              components.path.isEmpty || components.path == "/",
              components.port.map({ (1...65_535).contains($0) }) ?? true else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 1,
                          userInfo: [NSLocalizedDescriptionKey: loopbackOnly
                            ? "The live SSE acceptance origin must use localhost or 127.0.0.1."
                            : "The task activity acceptance origin must be local."])
        }
        components.scheme = scheme
        components.host = host
        components.path = ""
        guard let origin = components.url else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 2,
                          userInfo: [NSLocalizedDescriptionKey: "Could not normalize the local Portal origin."])
        }
        return TaskActivityConfiguration(origin: origin, username: username, password: password,
                                         taskID: taskID, objective: objective, stepTitle: stepTitle)
    }

    private func localRecoveryUnknownTaskActivity() async throws ->
        (TaskActivityConfiguration, TaskActivityFixtureConfiguration, URLSession) {
        let configuredOrigin = ProcessInfo.processInfo.environment["MORDE_TASK_ACTIVITY_PORTAL_ORIGIN"] ??
            "http://127.0.0.1:49379"
        guard configuredOrigin == configuredOrigin.trimmingCharacters(in: .whitespacesAndNewlines),
              let origin = URL(string: Self.repairLoopbackSchemeSeparator(configuredOrigin)),
              origin.scheme?.lowercased() == "http",
              origin.host == "127.0.0.1", let port = origin.port, (1...65_535).contains(port),
              origin.user == nil, origin.password == nil, (origin.path.isEmpty || origin.path == "/"),
              origin.query == nil, origin.fragment == nil else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 10,
                          userInfo: [NSLocalizedDescriptionKey: "The recovery fixture must use an explicit loopback HTTP origin."])
        }
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 8
        let session = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        let bootstrapURL = origin.appendingPathComponent("__morde_fixture/bootstrap/recovery-unknown")
        var bootstrapRequest = URLRequest(url: bootstrapURL)
        bootstrapRequest.httpShouldHandleCookies = false
        bootstrapRequest.cachePolicy = .reloadIgnoringLocalCacheData
        bootstrapRequest.setValue("application/json", forHTTPHeaderField: "Accept")
        let (bootstrapData, bootstrapResponse) = try await session.data(for: bootstrapRequest)
        guard let httpBootstrapResponse = bootstrapResponse as? HTTPURLResponse,
              ios03HTTPResponseMatchesOrigin(httpBootstrapResponse, origin: origin),
              httpBootstrapResponse.statusCode == 200 else {
            session.invalidateAndCancel()
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 11,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback recovery fixture bootstrap was unavailable."])
        }
        let bootstrap = try JSONDecoder().decode(TaskActivityBootstrap.self, from: bootstrapData)
        guard !bootstrap.username.isEmpty, bootstrap.password == "client-password-123",
              !bootstrap.activityToken.isEmpty,
              bootstrap.activityToken == bootstrap.activityToken.trimmingCharacters(in: .whitespacesAndNewlines) else {
            session.invalidateAndCancel()
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 12,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback recovery fixture bootstrap was invalid."])
        }

        let fixture = TaskActivityFixtureConfiguration(token: bootstrap.activityToken,
            scenario: "recovery-unknown", progressTitle: "正在整理测试信息")
        let provisional = TaskActivityConfiguration(origin: origin, username: bootstrap.username,
            password: bootstrap.password, taskID: "", objective: "", stepTitle: "核对中断的执行状态")
        let deadline = Date().addingTimeInterval(90)
        while Date() < deadline {
            let status = try await taskActivityFixtureStatus(configuration: provisional, fixture: fixture,
                                                              session: session)
            if let run = status.runs.first(where: { $0.name == "recovery-unknown" }) {
                guard run.objective == "跨端活动验收：恢复检查点无法确认" else {
                    session.invalidateAndCancel()
                    throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 13,
                                  userInfo: [NSLocalizedDescriptionKey: "The shared local recovery Task objective did not match."])
                }
                if run.stage == "waiting_user", let taskID = run.taskID, !taskID.isEmpty {
                    let configuration = TaskActivityConfiguration(origin: origin, username: bootstrap.username,
                        password: bootstrap.password, taskID: taskID, objective: run.objective,
                        stepTitle: provisional.stepTitle)
                    return (configuration, fixture, session)
                }
            }
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        session.invalidateAndCancel()
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 14,
                      userInfo: [NSLocalizedDescriptionKey: "The shared recovery Task did not reach waiting_user in the local fixture."])
    }

    private func localApprovalTaskActivity(scenario: String = "approval", expectedStage: String = "waiting_user") async throws ->
        (TaskActivityConfiguration, TaskActivityFixtureConfiguration, URLSession) {
        guard let origin = URL(string: "http://127.0.0.1:49379") else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 20,
                          userInfo: [NSLocalizedDescriptionKey: "Could not construct the loopback Portal origin."])
        }
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 8
        let session = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        let bootstrapURL = origin.appendingPathComponent("__morde_fixture/bootstrap/\(scenario)")
        var bootstrapRequest = URLRequest(url: bootstrapURL)
        bootstrapRequest.httpShouldHandleCookies = false
        bootstrapRequest.cachePolicy = .reloadIgnoringLocalCacheData
        bootstrapRequest.setValue("application/json", forHTTPHeaderField: "Accept")
        let (bootstrapData, bootstrapResponse) = try await session.data(for: bootstrapRequest)
        guard let httpBootstrapResponse = bootstrapResponse as? HTTPURLResponse,
              ios03HTTPResponseMatchesOrigin(httpBootstrapResponse, origin: origin),
              httpBootstrapResponse.statusCode == 200 else {
            session.invalidateAndCancel()
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 21,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback approval fixture bootstrap was unavailable."])
        }
        let bootstrap = try JSONDecoder().decode(TaskActivityBootstrap.self, from: bootstrapData)
        guard !bootstrap.username.isEmpty, !bootstrap.password.isEmpty,
              !bootstrap.activityToken.isEmpty,
              bootstrap.activityToken == bootstrap.activityToken.trimmingCharacters(in: .whitespacesAndNewlines),
              !bootstrap.activityToken.contains("\r"), !bootstrap.activityToken.contains("\n") else {
            session.invalidateAndCancel()
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 22,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback approval fixture bootstrap was invalid."])
        }

        let fixture = TaskActivityFixtureConfiguration(token: bootstrap.activityToken,
            scenario: scenario, progressTitle: "正在整理测试信息")
        let stepTitle = expectedStage == "completed" ? "已批准的本地合成操作" : "等待用户授权"
        let provisional = TaskActivityConfiguration(origin: origin, username: bootstrap.username,
            password: bootstrap.password, taskID: "", objective: "", stepTitle: stepTitle)
        let expectedObjective: String
        switch scenario {
        case "approval-resume": expectedObjective = "跨端活动验收：批准后继续任务"
        case "approval-revoked": expectedObjective = "跨端活动验收：审批等待期间撤销执行授权"
        case "approval-host-member-revoked": expectedObjective = "跨端活动验收：审批等待期间撤销共享 Host 授权"
        default: expectedObjective = "跨端活动验收：等待用户授权"
        }
        let deadline = Date().addingTimeInterval(90)
        while Date() < deadline {
            let status = try await taskActivityFixtureStatus(configuration: provisional, fixture: fixture,
                                                              session: session)
            if let run = status.runs.first(where: { $0.name == scenario }) {
                guard run.objective == expectedObjective else {
                    session.invalidateAndCancel()
                    throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 23,
                                  userInfo: [NSLocalizedDescriptionKey: "The shared local approval Task objective did not match."])
                }
                if run.stage == expectedStage, let taskID = run.taskID, !taskID.isEmpty {
                    let configuration = TaskActivityConfiguration(origin: origin, username: bootstrap.username,
                        password: bootstrap.password, taskID: taskID, objective: run.objective,
                        stepTitle: stepTitle)
                    return (configuration, fixture, session)
                }
            }
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        session.invalidateAndCancel()
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 24,
                          userInfo: [NSLocalizedDescriptionKey: "The shared approval Task did not reach \(expectedStage) in the local fixture."])
    }

    private func localInterruptedTaskActivity(expectedStage: String? = "interrupted") async throws ->
        (TaskActivityConfiguration, TaskActivityFixtureConfiguration, URLSession, String) {
        let configuredOrigin = ProcessInfo.processInfo.environment["MORDE_INTERRUPTED_FIXTURE_ORIGIN"] ??
            "http://127.0.0.1:49379"
        guard let origin = URL(string: configuredOrigin), origin.scheme == "http", origin.host == "127.0.0.1",
              origin.port != nil, origin.user == nil, origin.password == nil,
              (origin.path.isEmpty || origin.path == "/"), origin.query == nil, origin.fragment == nil else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 30,
                          userInfo: [NSLocalizedDescriptionKey: "The interrupted fixture must use an explicit loopback HTTP origin."])
        }
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.httpCookieStorage = nil
        sessionConfiguration.httpShouldSetCookies = false
        sessionConfiguration.timeoutIntervalForRequest = 8
        let session = URLSession(configuration: sessionConfiguration,
            delegate: IOS03NoRedirectURLSessionDelegate(), delegateQueue: nil)
        let bootstrapURL = origin.appendingPathComponent("__morde_fixture/bootstrap/interrupted")
        var bootstrapRequest = URLRequest(url: bootstrapURL)
        bootstrapRequest.httpShouldHandleCookies = false
        bootstrapRequest.cachePolicy = .reloadIgnoringLocalCacheData
        bootstrapRequest.setValue("application/json", forHTTPHeaderField: "Accept")
        let (bootstrapData, bootstrapResponse) = try await session.data(for: bootstrapRequest)
        guard let httpBootstrapResponse = bootstrapResponse as? HTTPURLResponse,
              ios03HTTPResponseMatchesOrigin(httpBootstrapResponse, origin: origin),
              httpBootstrapResponse.statusCode == 200 else {
            session.invalidateAndCancel()
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 31,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback interrupted-message fixture bootstrap was unavailable."])
        }
        let bootstrap = try JSONDecoder().decode(TaskActivityBootstrap.self, from: bootstrapData)
        guard !bootstrap.username.isEmpty, !bootstrap.password.isEmpty,
              !bootstrap.activityToken.isEmpty,
              bootstrap.activityToken == bootstrap.activityToken.trimmingCharacters(in: .whitespacesAndNewlines),
              !bootstrap.activityToken.contains("\r"), !bootstrap.activityToken.contains("\n") else {
            session.invalidateAndCancel()
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 32,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback interrupted-message fixture bootstrap was invalid."])
        }

        let fixture = TaskActivityFixtureConfiguration(token: bootstrap.activityToken,
            scenario: "interrupted", progressTitle: "正在整理测试信息")
        let provisional = TaskActivityConfiguration(origin: origin, username: bootstrap.username,
            password: bootstrap.password, taskID: "", objective: "", stepTitle: "流式回复已中断")
        let deadline = Date().addingTimeInterval(90)
        while Date() < deadline {
            let status = try await taskActivityFixtureStatus(configuration: provisional, fixture: fixture,
                                                              session: session)
            if let run = status.runs.first(where: { $0.name == "interrupted" }) {
                guard run.objective.hasPrefix("跨端活动验收"), !run.objective.isEmpty else {
                    session.invalidateAndCancel()
                    throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 33,
                                  userInfo: [NSLocalizedDescriptionKey: "The shared interrupted Task objective did not match the local activity fixture."])
                }
                let stageMatches = expectedStage.map { run.stage == $0 } ??
                    ["streaming", "interrupted"].contains(run.stage)
                if stageMatches, let taskID = run.taskID, !taskID.isEmpty {
                    let configuration = TaskActivityConfiguration(origin: origin, username: bootstrap.username,
                        password: bootstrap.password, taskID: taskID, objective: run.objective,
                        stepTitle: provisional.stepTitle)
                    return (configuration, fixture, session, run.stage)
                }
            }
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        session.invalidateAndCancel()
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 34,
                      userInfo: [NSLocalizedDescriptionKey: "The interrupted stream did not reach the expected local fixture stage \(expectedStage ?? "streaming or interrupted")."])
    }

    private func taskActivityFixtureConfiguration(stepTitle: String) throws -> TaskActivityFixtureConfiguration {
        let environment = ProcessInfo.processInfo.environment
        guard let token = environment["MORDE_TASK_ACTIVITY_FIXTURE_TOKEN"], !token.isEmpty,
              let scenario = environment["MORDE_TASK_ACTIVITY_SCENARIO"], !scenario.isEmpty,
              let progressTitle = environment["MORDE_TASK_ACTIVITY_PROGRESS_TITLE"], !progressTitle.isEmpty else {
            throw XCTSkip("Set the local fixture token, scenario, and expected progress title for live SSE acceptance.")
        }
        let allowedScenarios: Set<String> = [
            "merge-a", "merge-b", "search", "separate-a", "separate-b",
            "stream", "stream-other", "failed", "approval", "approval-revoked", "approval-host-member-revoked",
        ]
        guard allowedScenarios.contains(scenario) else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 3,
                          userInfo: [NSLocalizedDescriptionKey: "The fixture scenario is not an allowed local activity scenario."])
        }
        let expectedProgressTitle = scenario == "search" ? "正在检索固定的本地索引" : "正在整理测试信息"
        guard progressTitle == expectedProgressTitle, progressTitle != stepTitle,
              token == token.trimmingCharacters(in: .whitespacesAndNewlines),
              !token.contains("\r"), !token.contains("\n") else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 4,
                          userInfo: [NSLocalizedDescriptionKey: "The expected progress title or local fixture token is invalid."])
        }
        return TaskActivityFixtureConfiguration(token: token, scenario: scenario, progressTitle: progressTitle)
    }

    @MainActor
    private func openTaskActivityDetail(_ configuration: TaskActivityConfiguration,
                                        expectedObjectivePrefix: String? = nil) -> XCUIApplication {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        let origin = configuration.origin.absoluteString
        app.launchArguments = ["-morde.server", origin,
                              "-morde.portalMessageTransportFailureFixture",
                              "-morde.portalMessageTransportFailureOrigin", origin,
                              "-AppleLanguages", "(zh-Hans)"]
        app.launch()

        let authenticationGate = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier == %@ OR identifier == %@", "morde.auth.username", "morde.nav.menu"
        )).firstMatch
        XCTAssertTrue(authenticationGate.waitForExistence(timeout: 20))
        if app.buttons["morde.nav.menu"].exists { signOutCurrentMordeAccount(app) }
        let expiredSessionSignIn = app.buttons["morde.auth.expiredSignIn"]
        if expiredSessionSignIn.waitForExistence(timeout: 5) { expiredSessionSignIn.tap() }

        let usernameField = app.textFields["morde.auth.username"]
        guard usernameField.waitForExistence(timeout: 15) else {
            XCTFail("The local Portal sign-in form should be visible.")
            return app
        }
        usernameField.tap()
        usernameField.typeText(configuration.username)
        let passwordField = app.secureTextFields["morde.auth.password"]
        XCTAssertTrue(passwordField.waitForExistence(timeout: 10))
        passwordField.tap()
        passwordField.typeText(configuration.password)
        app.buttons["morde.auth.submit"].tap()

        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let allowLocalNetwork = springboard.alerts.buttons
            .matching(NSPredicate(format: "label IN %@", ["Allow", "允许"])).firstMatch
        if allowLocalNetwork.waitForExistence(timeout: 5) { allowLocalNetwork.tap() }

        let tasksTab = app.buttons["morde.nav.tab.tasks"]
        XCTAssertTrue(tasksTab.waitForExistence(timeout: 30), "The iOS client should open after local Portal sign-in.")
        tasksTab.tap()
        let taskRow = app.buttons["morde.tasks.row.\(configuration.taskID)"]
        XCTAssertTrue(taskRow.waitForExistence(timeout: 30), "iOS should load the configured synthetic Task.")
        taskRow.tap()

        let objective = app.staticTexts["morde.task.originalObjective"]
        XCTAssertTrue(objective.waitForExistence(timeout: 20))
        if let expectedObjectivePrefix {
            XCTAssertTrue(objective.label.hasPrefix(expectedObjectivePrefix))
        } else {
            XCTAssertEqual(objective.label, configuration.objective)
        }
        return app
    }

    private func taskActivityFixtureRequest(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession,
        path: String,
        method: String
    ) async throws -> (Data, HTTPURLResponse) {
        guard var components = URLComponents(url: configuration.origin, resolvingAgainstBaseURL: false) else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 5,
                          userInfo: [NSLocalizedDescriptionKey: "Could not construct a local fixture request."])
        }
        components.path = path
        components.query = nil
        components.fragment = nil
        guard let url = components.url else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 6,
                          userInfo: [NSLocalizedDescriptionKey: "Could not construct a local fixture URL."])
        }
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.httpShouldHandleCookies = false
        request.cachePolicy = .reloadIgnoringLocalCacheData
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.setValue(fixture.token, forHTTPHeaderField: "X-Morde-Fixture-Token")
        let (data, response) = try await session.data(for: request)
        guard let httpResponse = response as? HTTPURLResponse,
              ios03HTTPResponseMatchesOrigin(httpResponse, origin: configuration.origin) else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 7,
                          userInfo: [NSLocalizedDescriptionKey: "The fixture response did not come from the configured loopback origin."])
        }
        return (data, httpResponse)
    }

    private func taskActivityFixtureStatus(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession
    ) async throws -> TaskActivityFixtureStatus {
        let (data, response) = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: "/__morde_fixture/status", method: "GET")
        guard response.statusCode == 200 else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: response.statusCode,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback fixture status endpoint returned HTTP \(response.statusCode)."])
        }
        return try JSONDecoder().decode(TaskActivityFixtureStatus.self, from: data)
    }

    private func waitForTaskActivityWatcher(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession,
        expectedStage: String = "started"
    ) async throws {
        let deadline = Date().addingTimeInterval(30)
        var lastObservation = "fixture run not found"
        while Date() < deadline {
            let status = try await taskActivityFixtureStatus(
                configuration: configuration, fixture: fixture, session: session)
            if let run = status.runs.first(where: { $0.name == fixture.scenario }) {
                guard run.objective == configuration.objective, run.taskID == configuration.taskID else {
                    throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 8,
                                  userInfo: [NSLocalizedDescriptionKey: "The configured Task does not match the selected fixture run."])
                }
                let iosWatchers = status.activeEventStreams[configuration.taskID]?["ios"] ?? 0
                if run.stage == expectedStage && iosWatchers > 0 { return }
                lastObservation = "stage=\(run.stage), expected stage=\(expectedStage), iOS event streams=\(iosWatchers)"
            }
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 9,
                      userInfo: [NSLocalizedDescriptionKey: "The iOS SSE watcher did not attach to the fixture Task in stage \(expectedStage) within 30 seconds (\(lastObservation))."])
    }

    private func waitForTaskActivityWatchers(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession,
        expectedClients: [String],
        timeout: TimeInterval = 30
    ) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        var lastObservation = "fixture run not found"
        while Date() < deadline {
            let status = try await taskActivityFixtureStatus(
                configuration: configuration, fixture: fixture, session: session)
            if let run = status.runs.first(where: { $0.name == fixture.scenario }) {
                guard run.objective == configuration.objective, run.taskID == configuration.taskID else {
                    throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 35,
                                  userInfo: [NSLocalizedDescriptionKey: "The configured Task does not match the selected fixture run."])
                }
                let active = status.activeEventStreams[configuration.taskID] ?? [:]
                let missing = expectedClients.filter { (active[$0] ?? 0) == 0 }
                if missing.isEmpty { return }
                lastObservation = "active clients=\(active), waiting for=\(missing)"
            }
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 36,
                      userInfo: [NSLocalizedDescriptionKey: "The same Task did not have all required SSE clients connected within \(Int(timeout)) seconds (\(lastObservation))."])
    }

    private func disconnectTaskActivityFixture(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession,
        timeout: TimeInterval = 30
    ) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        var lastObservation = "disconnect control was not called"
        while Date() < deadline {
            let (data, response) = try await taskActivityFixtureRequest(
                configuration: configuration, fixture: fixture, session: session,
                path: "/__morde_fixture/disconnect/stream", method: "POST")
            if response.statusCode == 204 { return }
            let message = String(data: data, encoding: .utf8) ?? "HTTP \(response.statusCode)"
            guard response.statusCode == 409 else {
                throw NSError(domain: "MordeUITests.PortalTaskActivity", code: response.statusCode,
                              userInfo: [NSLocalizedDescriptionKey: "The local fixture could not disconnect the shared Task SSE streams: \(message)"])
            }
            if message.contains("active synthetic task is required") {
                throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 37,
                              userInfo: [NSLocalizedDescriptionKey: "The stream Task stopped before its SSE disconnect could be synchronized."])
            }
            lastObservation = message
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 38,
                      userInfo: [NSLocalizedDescriptionKey: "The fixture could not synchronize a disconnect while browser and iOS watched the same Task: \(lastObservation)"])
    }

    private func waitForTaskActivityReconnectVerification(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession,
        timeout: TimeInterval = 30
    ) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        var lastObservation = "neither client has reconnected"
        while Date() < deadline {
            let (data, response) = try await taskActivityFixtureRequest(
                configuration: configuration, fixture: fixture, session: session,
                path: "/__morde_fixture/verify/reconnect", method: "GET")
            if response.statusCode == 200 { return }
            let message = String(data: data, encoding: .utf8) ?? "HTTP \(response.statusCode)"
            if response.statusCode != 409 || !message.contains("wait for both clients to reconnect") {
                throw NSError(domain: "MordeUITests.PortalTaskActivity", code: response.statusCode,
                              userInfo: [NSLocalizedDescriptionKey: "The local fixture rejected SSE cursor recovery: \(message)"])
            }
            lastObservation = message
            try await Task.sleep(nanoseconds: 300_000_000)
        }
        throw NSError(domain: "MordeUITests.PortalTaskActivity", code: 39,
                      userInfo: [NSLocalizedDescriptionKey: "Both clients did not reconnect to the same Task SSE stream within \(Int(timeout)) seconds (\(lastObservation))."])
    }

    private func advanceTaskActivityFixture(
        configuration: TaskActivityConfiguration,
        fixture: TaskActivityFixtureConfiguration,
        session: URLSession
    ) async throws {
        let path = "/__morde_fixture/advance/\(fixture.scenario)/progress"
        let (_, response) = try await taskActivityFixtureRequest(
            configuration: configuration, fixture: fixture, session: session,
            path: path, method: "POST")
        guard response.statusCode == 204 else {
            throw NSError(domain: "MordeUITests.PortalTaskActivity", code: response.statusCode,
                          userInfo: [NSLocalizedDescriptionKey: "The loopback fixture could not advance the progress event (HTTP \(response.statusCode))."])
        }
    }

    func testTerminalTaskPrivacyChangeRemovesOldSyntheticReply() throws {
        let app = XCUIApplication(bundleIdentifier: "io.morde.app")
        launchLocalChat(app, additionalArguments: ["-AppleLanguages", "(zh-Hans)", "-AppleLocale", "zh_CN"],
                        resetExistingAccount: true, usePrivacyHTTPFixture: true)
        let oldReply = app.staticTexts["本地测试：旧的私密结果"]
        XCTAssertTrue(oldReply.waitForExistence(timeout: 20), "The initial Task snapshot must be visible before revocation.")
        let userMessage = app.staticTexts["请处理这个本地测试任务"]
        XCTAssertTrue(userMessage.exists)
        guard let fixture = localPortalFixtureServer else { return XCTFail("Missing isolated local fixture") }
        fixture.advancePrivacyTask(to: 1)
        let completed = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "已完成")).firstMatch
        XCTAssertTrue(completed.waitForExistence(timeout: 15), "The Task should first reach a terminal status.")
        fixture.advancePrivacyTask(to: 2)
        let blocked = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "隐私设置已变化")).firstMatch
        XCTAssertTrue(blocked.waitForExistence(timeout: 20), "The open conversation must show the privacy change and next step.")
        XCTAssertFalse(oldReply.exists, "A previously displayed synthetic answer must not remain after the privacy block.")
        XCTAssertTrue(userMessage.waitForExistence(timeout: 10), "The user's original request remains available.")
        XCTAssertTrue(blocked.label.contains("新建空白会话"))
    }

    private func launchLocalChat(_ app: XCUIApplication, additionalArguments: [String] = [],
                                 loginName: String = "morde-design-test",
                                 resetExistingAccount: Bool = false,
                                 useExternalWaitHTTPFixture: Bool = false,
                                 useExternalWaitTransitionFixture: Bool = false,
                                 useStepWaitFixture: Bool = false,
                                 useResultConfirmationHTTPFixture: Bool = false,
                                 usePrivacyHTTPFixture: Bool = false,
                                 localFixturePort: Int = 49713) {
        let localOrigin: String
        if useExternalWaitHTTPFixture || useExternalWaitTransitionFixture || useStepWaitFixture ||
            useResultConfirmationHTTPFixture || usePrivacyHTTPFixture {
            do {
                let fixture = try IOS03ExternalWaitPortalFixture(resultConfirmationFixture: useResultConfirmationHTTPFixture,
                                                               privacyTaskFixture: usePrivacyHTTPFixture,
                                                               externalWaitTransitionFixture: useExternalWaitTransitionFixture,
                                                               stepWaitFixture: useStepWaitFixture)
                localPortalFixtureServer = fixture
                localOrigin = fixture.origin
            } catch {
                XCTFail("Could not start the simulator-local Portal fixture: \(error.localizedDescription)")
                return
            }
        } else {
            localOrigin = "https://127.0.0.1:\(localFixturePort)"
        }
        // Keep fixture requests on loopback so synthetic test credentials never reach a real Portal.
        app.launchArguments = ["-morde.server", localOrigin, "-morde.localRegistrationStub",
                               "-morde.localRegistrationApproved", "-morde.localMainChatFixture"] + additionalArguments
        app.launch()
        if resetExistingAccount {
            let taskBack = app.buttons["morde.task.back"]
            if taskBack.waitForExistence(timeout: 2) {
                taskBack.tap()
            }
            let navigationMenu = app.buttons["morde.nav.menu"]
            if !navigationMenu.exists {
                let chatTab = app.buttons["morde.nav.tab.chat"]
                if chatTab.waitForExistence(timeout: 2) { chatTab.tap() }
            }
            if navigationMenu.waitForExistence(timeout: 5) {
                signOutCurrentMordeAccount(app)
            }
        }
        let usernameField = app.textFields["morde.auth.username"]
        if !usernameField.waitForExistence(timeout: 3) {
            let expiredSessionSignIn = app.buttons["morde.auth.expiredSignIn"]
            if expiredSessionSignIn.waitForExistence(timeout: 2) { expiredSessionSignIn.tap() }
        }
        if usernameField.waitForExistence(timeout: 5) {
            usernameField.tap()
            if let currentName = usernameField.value as? String, currentName != usernameField.placeholderValue {
                usernameField.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: currentName.count))
            }
            let keyboard = app.keyboards.firstMatch
            if !keyboard.waitForExistence(timeout: 2) {
                // The first tap can dismiss an alert surfaced by the initial local capability read.
                // Tap again after XCTest's interruption handler has closed it.
                usernameField.tap()
            }
            XCTAssertTrue(keyboard.waitForExistence(timeout: 5),
                          "The local sign-in form should focus the username field before typing.")
            usernameField.typeText(loginName)
            let password = app.secureTextFields["morde.auth.password"]
            password.tap()
            password.typeText("local-password")
            app.buttons["morde.auth.submit"].tap()
        }
        let tasksTab = app.buttons["morde.nav.tab.tasks"]
        XCTAssertTrue(tasksTab.waitForExistence(timeout: 30), "Local Morde app did not reach an authenticated route")
        if !app.buttons["morde.nav.menu"].exists {
            app.buttons["morde.nav.tab.chat"].tap()
        }
        XCTAssertTrue(app.buttons["morde.nav.menu"].waitForExistence(timeout: 10),
                      "Local Morde app did not return to the chat route")
    }

    private func selectChatTaskTarget(_ app: XCUIApplication, taskID: String) {
        let actions = app.descendants(matching: .any)["morde.chat.actions"]
        XCTAssertTrue(actions.waitForExistence(timeout: 10))
        actions.press(forDuration: 1)
        let taskOptions = app.buttons["morde.chat.action.taskOptions"]
        XCTAssertTrue(taskOptions.waitForExistence(timeout: 5))
        let taskOptionsHittable = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "isHittable == true"), object: taskOptions)
        XCTAssertEqual(XCTWaiter.wait(for: [taskOptionsHittable], timeout: 5), .completed,
                       "The chat action menu should finish presenting before Task options is tapped.")
        let done = app.buttons["morde.chat.taskOptions.done"]
        for _ in 0..<2 where !done.exists {
            taskOptions.tap()
            _ = done.waitForExistence(timeout: 3)
        }
        XCTAssertTrue(done.exists, "Task options should open from the chat long-press menu.")

        let target = app.descendants(matching: .any)["morde.chat.taskTarget"]
        XCTAssertTrue(target.waitForExistence(timeout: 10))
        target.tap()
        let activeTask = app.descendants(matching: .any)["morde.chat.taskTarget.option.\(taskID)"]
        XCTAssertTrue(activeTask.waitForExistence(timeout: 10),
                      "The active conversation task should be selectable from Task options.")
        let selected = NSPredicate(format: "value ENDSWITH %@", " · \(taskID)")
        for _ in 0..<2 {
            guard waitForHittable(activeTask) else { break }
            activeTask.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
            if XCTWaiter.wait(for: [XCTNSPredicateExpectation(predicate: selected, object: target)],
                              timeout: 4) == .completed { break }
        }
        XCTAssertTrue(selected.evaluate(with: target), "The selected conversation task must be reflected in Task options.")
        XCTAssertTrue(waitForHittable(done))
        done.tap()
        let sheetClosed = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"), object: target)
        XCTAssertEqual(XCTWaiter.wait(for: [sheetClosed], timeout: 10), .completed,
                       "Closing Task options should leave the composer free of a target button.")
    }

    @discardableResult
    private func assertChatLongPressMenuOffersStopTask(_ app: XCUIApplication, taskID: String) -> XCUIElement {
        let actions = app.descendants(matching: .any)["morde.chat.actions"]
        XCTAssertTrue(actions.waitForExistence(timeout: 10))
        actions.press(forDuration: 1)
        let stopMenu = app.buttons["morde.chat.action.stopTask"]
        XCTAssertTrue(stopMenu.waitForExistence(timeout: 5),
                      "Stopping an active Task should remain available from the existing chat menu.")
        let stopAction = app.buttons.matching(NSPredicate(
            format: "identifier == %@ OR (label ENDSWITH %@ AND (label BEGINSWITH %@ OR label BEGINSWITH %@))",
            "morde.chat.action.stopTask.\(taskID)", " · \(taskID)", "停止", "Stop ")).firstMatch
        for _ in 0..<2 where !stopAction.exists {
            guard stopMenu.exists, stopMenu.isEnabled else { break }
            // The system context-menu cell exposes its submenu as a trailing disclosure.
            stopMenu.coordinate(withNormalizedOffset: CGVector(dx: 0.85, dy: 0.5)).tap()
            _ = stopAction.waitForExistence(timeout: 4)
        }
        XCTAssertTrue(stopAction.exists, "The menu should expose the matching active Task's stop action.")
        return stopAction
    }

    private func signOutCurrentMordeAccount(_ app: XCUIApplication) {
        app.buttons["morde.nav.menu"].tap()
        app.buttons["morde.nav.drawer.settings"].tap()
        let drawerScrim = app.buttons["morde.nav.drawer.scrim"]
        let drawerClosed = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"),
                                                     object: drawerScrim)
        XCTAssertEqual(XCTWaiter.wait(for: [drawerClosed], timeout: 5), .completed)
        let accountSettings = app.buttons["morde.settings.row.account"]
        XCTAssertTrue(waitForHittable(accountSettings, timeout: 10))
        accountSettings.coordinate(withNormalizedOffset: CGVector(dx: 0.92, dy: 0.5)).tap()
        let signOut = app.buttons["morde.account.signOut"]
        XCTAssertTrue(signOut.waitForExistence(timeout: 10),
                      "The account settings page should expose its sign-out control.")
        let bottomTab = app.buttons["morde.nav.tab.approvals"]
        let accountList = app.collectionViews.firstMatch.exists ? app.collectionViews.firstMatch :
            (app.tables.firstMatch.exists ? app.tables.firstMatch : app.scrollViews.firstMatch)
        XCTAssertTrue(accountList.waitForExistence(timeout: 5))
        for _ in 0..<8 where signOut.frame.maxY >= bottomTab.frame.minY { accountList.swipeUp() }
        XCTAssertTrue(signOut.isHittable)
        XCTAssertLessThan(signOut.frame.maxY, bottomTab.frame.minY)
        signOut.tap()
        let confirmSignOut = app.descendants(matching: .any)
            .matching(identifier: "morde.account.signOut.confirm").firstMatch
        XCTAssertTrue(confirmSignOut.waitForExistence(timeout: 5))
        confirmSignOut.tap()
    }

    private func signInLocalFixtureAccount(_ app: XCUIApplication, name: String) {
        let username = app.textFields["morde.auth.username"]
        XCTAssertTrue(username.waitForExistence(timeout: 10))
        username.tap()
        if let currentName = username.value as? String, currentName != username.placeholderValue {
            username.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: currentName.count))
        }
        username.typeText(name)
        let password = app.secureTextFields["morde.auth.password"]
        password.tap()
        password.typeText("local-password")
        app.buttons["morde.auth.submit"].tap()
        let authenticatedRoute = app.buttons.matching(NSPredicate(
            format: "identifier == %@ OR identifier == %@", "morde.nav.menu", "morde.nav.tab.chat")).firstMatch
        XCTAssertTrue(authenticatedRoute.waitForExistence(timeout: 20),
                      "Sign-in should return to an authenticated Morde route.")
        let menu = app.buttons["morde.nav.menu"]
        for _ in 0..<3 where !menu.waitForExistence(timeout: 1) {
            let back = app.buttons["chevron.left"]
            guard back.waitForExistence(timeout: 3) else { break }
            back.tap()
        }
        XCTAssertTrue(menu.waitForExistence(timeout: 10), "Sign-in should return to the main Morde route.")
    }

    private func waitForHittable(_ element: XCUIElement, timeout: TimeInterval = 5) -> Bool {
        let expectation = XCTNSPredicateExpectation(predicate: NSPredicate(format: "isHittable == true"),
                                                    object: element)
        return XCTWaiter.wait(for: [expectation], timeout: timeout) == .completed
    }

    private func scrollTaskControlIntoView(_ element: XCUIElement, scroll: XCUIElement,
                                           above pinnedTaskAction: XCUIElement,
                                           maxDrags: Int = 24) -> Bool {
        guard element.waitForExistence(timeout: 5) else { return false }
        for _ in 0..<maxDrags {
            let elementFrame = element.frame
            let scrollFrame = scroll.frame
            let pinnedFrame = pinnedTaskAction.frame
            if element.isHittable && elementFrame.maxY < pinnedFrame.minY { return true }
            let visibleBottom = min(scrollFrame.maxY, pinnedFrame.minY) - 10
            let height = max(scrollFrame.height, 1)
            let distance: CGFloat
            let startY: CGFloat
            let direction: CGFloat
            if elementFrame.maxY < scrollFrame.minY {
                distance = scrollFrame.minY - elementFrame.maxY + 36
                startY = 0.28
                direction = 1
            } else if elementFrame.maxY > visibleBottom {
                distance = elementFrame.maxY - visibleBottom + 24
                startY = 0.66
                direction = -1
            } else {
                distance = 48
                startY = 0.66
                direction = -1
            }
            let dragDistance = min(max(distance, 60), 100)
            let normalizedDistance = dragDistance / height
            let endY = min(max(startY + direction * normalizedDistance, 0.20), 0.70)
            let start = scroll.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: startY))
            let end = scroll.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: endY))
            start.press(forDuration: 0.05, thenDragTo: end)
        }
        return element.isHittable && element.frame.maxY < pinnedTaskAction.frame.minY
    }

    private func attachScreen(_ app: XCUIApplication, named name: String) {
        let attachment = XCTAttachment(screenshot: app.screenshot())
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }

    private func waitForAccessibilityLabel(_ element: XCUIElement, containing value: String,
                                           timeout: TimeInterval) -> Bool {
        let expectation = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label CONTAINS %@", value), object: element)
        return XCTWaiter.wait(for: [expectation], timeout: timeout) == .completed
    }

}
