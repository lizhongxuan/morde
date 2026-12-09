import XCTest
@testable import MordeTaskPolicies

final class MordeTaskEventIsolationTests: XCTestCase {
    func testConversationWebToolActivityIsValidatedAndLimitedToUserMessages() throws {
        func message(role: String = "user", activity: Any? = nil) throws -> MordeClientMessage {
            var payload: [String: Any] = ["id": "m1234567", "role": role, "content": "Search"]
            if let activity { payload["tool_activity"] = activity }
            return try JSONDecoder().decode(MordeClientMessage.self,
                from: JSONSerialization.data(withJSONObject: payload))
        }

        for status in ["running", "succeeded", "failed", "unknown", "cancelled"] {
            let activity = try message(activity: ["tool": "web_search", "status": status]).visibleToolActivity
            XCTAssertEqual(activity, MordeMessageToolActivity(tool: "web_search", status: status))
        }
        XCTAssertEqual(try message(activity: ["tool": "web_read", "status": "running"]).visibleToolActivity?.tool, "web_read")
        XCTAssertNil(try message().visibleToolActivity)
        XCTAssertNil(try message(role: "assistant", activity: ["tool": "web_search", "status": "running"]).visibleToolActivity)
        XCTAssertNil(try message(activity: ["tool": "shell_exec", "status": "running"]).visibleToolActivity)
        XCTAssertNil(try message(activity: ["tool": "web_search", "status": "future"]).visibleToolActivity)
        XCTAssertNil(try message(activity: "malformed").visibleToolActivity)
        XCTAssertNil(try message(activity: ["tool": NSNull(), "status": 3]).visibleToolActivity)
    }

    func testEventsOlderThanConversationSnapshotAreNotPresented() {
        XCTAssertFalse(MordeTaskEventCursor.shouldPresent(sequence: 7, initialSequence: 8))
        XCTAssertTrue(MordeTaskEventCursor.shouldPresent(sequence: 8, initialSequence: 8))
        XCTAssertTrue(MordeTaskEventCursor.shouldPresent(sequence: 9, initialSequence: 8))
    }

    func testRevokedTaskStaysHiddenUntilANewerAuthorizedRead() {
        var fence = MordeTaskAccessFence()
        let stalePageToken = fence.token
        fence.deny("q1234567")
        fence.confirm(["q1234567"], requestToken: stalePageToken)
        XCTAssertEqual(fence.deniedTaskIDs, ["q1234567"])
        let currentToken = fence.token
        fence.confirm(["q2345678"], requestToken: currentToken)
        XCTAssertEqual(fence.deniedTaskIDs, ["q1234567"])
        fence.confirm(["q1234567"], requestToken: currentToken)
        XCTAssertTrue(fence.deniedTaskIDs.isEmpty)
    }

    func testSameConversationTaskCursorsResumeIndependently() async {
        let first = MordeTaskEventCursor(taskID: "q1234567", afterSequence: 3)
        let second = MordeTaskEventCursor(taskID: "q2345678", afterSequence: 11)

        async let firstAdvanced = replay(first, eventIDs: ["4", "5"])
        async let secondAdvanced = replay(second, eventIDs: ["12", "14"])
        var firstResult = await firstAdvanced
        let secondResult = await secondAdvanced

        XCTAssertEqual(firstResult.queryValue, "5")
        XCTAssertEqual(secondResult.queryValue, "14")
        XCTAssertTrue(firstResult.resume(eventID: "6", snapshotSequence: 9))
        XCTAssertEqual(firstResult.queryValue, "9")
        XCTAssertEqual(secondResult.queryValue, "14", "Recovering one task snapshot must not move the other task cursor.")
        XCTAssertFalse(firstResult.advance(eventID: "15", for: second.taskID))
        XCTAssertEqual(firstResult.queryValue, "9")
    }

    func testEventCursorIsNotCommittedUntilSnapshotRecoverySucceeds() throws {
        var cursor = MordeTaskEventCursor(taskID: "q1234567", afterSequence: 3)
        let candidate = try XCTUnwrap(cursor.advancing(eventID: "4", for: cursor.taskID))
        XCTAssertEqual(cursor.queryValue, "3", "A failed snapshot fetch must retry from the old cursor.")
        var snapshotCursor = candidate
        XCTAssertFalse(snapshotCursor.resume(eventID: "4", snapshotSequence: 3))
        XCTAssertEqual(cursor.queryValue, "3")
        XCTAssertTrue(snapshotCursor.resume(eventID: "4", snapshotSequence: 9))
        cursor = candidate
        XCTAssertEqual(cursor.queryValue, "4", "An ahead-of-stream snapshot must not skip available events on reconnect.")
        var expiredCursor = cursor
        XCTAssertTrue(expiredCursor.resume(eventID: "5", snapshotSequence: 9))
        cursor = expiredCursor
        XCTAssertEqual(cursor.queryValue, "9")
        XCTAssertNil(cursor.advancing(eventID: "10", for: "q2345678"))
    }

    func testKnownEventsRefreshSnapshotAndUnknownEventsCanAdvance() throws {
        for type in ["task.status", "task.step", "task.operation", "task.message", "task.batch_item",
                     "task.artifact", "task.waiting_user", "task.wait", "task.response", "task.result", "task.plan", "task.priority"] {
            XCTAssertTrue(MordeTaskEventSnapshotPolicy.requiresRefresh(type: type), type)
        }
        XCTAssertFalse(MordeTaskEventSnapshotPolicy.requiresRefresh(type: "task.future_safe_event"))
        let cursor = MordeTaskEventCursor(taskID: "q1234567", afterSequence: 3)
        let unknownEvent = try XCTUnwrap(cursor.advancing(eventID: "4", for: cursor.taskID))
        XCTAssertEqual(unknownEvent.queryValue, "4")
    }

    func testStoppingSelectedTaskTargetsOnlyThatTaskInSameConversation() throws {
        let taskIDs: Set<String> = ["q1234567", "q2345678"]
        let firstTarget = MordeConversationTaskStopPolicy.targetTaskID(
            taskID: "q1234567", taskConversationID: "c1234567", currentConversationID: "c1234567",
            trackedTaskIDs: taskIDs, status: "running")

        XCTAssertEqual(firstTarget, "q1234567")
        let firstTaskID = try XCTUnwrap(firstTarget)
        XCTAssertEqual(MordeTaskResponsePolicy.actionPath(taskID: firstTaskID), "/api/tasks/q1234567/actions")
        XCTAssertEqual(MordeConversationTaskStopPolicy.targetTaskID(
            taskID: "q2345678", taskConversationID: "c1234567", currentConversationID: "c1234567",
            trackedTaskIDs: taskIDs, status: "running"), "q2345678",
            "A stop request for the first task must leave its sibling independently addressable.")
        XCTAssertNil(MordeConversationTaskStopPolicy.targetTaskID(
            taskID: "q1234567", taskConversationID: "c1234567", currentConversationID: "c8765432",
            trackedTaskIDs: taskIDs, status: "running"))
    }

    func testStepDetailRouteRejectsInvalidTaskAndStepIDs() {
        XCTAssertEqual(MordeTaskResponsePolicy.stepDetailPath(taskID: "q1234567", stepID: "s1234567"),
                       "/api/tasks/q1234567/steps/s1234567")
        XCTAssertNil(MordeTaskResponsePolicy.stepDetailPath(taskID: "../q1234567", stepID: "s1234567"))
        XCTAssertNil(MordeTaskResponsePolicy.stepDetailPath(taskID: "q1234567", stepID: "../secret"))
    }

    func testStepRetryContractUsesSafePathRevisionAttemptAndReusableIdempotencyKey() throws {
        XCTAssertEqual(MordeTaskResponsePolicy.stepRetryPath(taskID: "q1234567", stepID: "s1234567"),
                       "/api/tasks/q1234567/steps/s1234567/retries")
        XCTAssertNil(MordeTaskResponsePolicy.stepRetryPath(taskID: "../q1234567", stepID: "s1234567"))
        XCTAssertNil(MordeTaskResponsePolicy.stepRetryPath(taskID: "q1234567", stepID: "../secret"))

        let body = try XCTUnwrap(MordeTaskResponsePolicy.stepRetryBody(taskRevision: 3, attempt: 2))
        XCTAssertEqual(Set(body.keys), ["expected_task_revision", "expected_attempt"])
        XCTAssertEqual(body["expected_task_revision"] as? Int64, 3)
        XCTAssertEqual(body["expected_attempt"] as? Int, 2)
        XCTAssertEqual(MordeTaskResponsePolicy.stepRetryBody(taskRevision: 0, attempt: 2)?["expected_task_revision"] as? Int64, 0)
        XCTAssertNil(MordeTaskResponsePolicy.stepRetryBody(taskRevision: -1, attempt: 2))
        XCTAssertNil(MordeTaskResponsePolicy.stepRetryBody(taskRevision: 3, attempt: 0))
        XCTAssertNil(MordeTaskResponsePolicy.stepRetryBody(taskRevision: nil, attempt: 2))
        XCTAssertTrue(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234567",
            attemptStepID: "s1234568", attempt: 2, status: "queued", replayed: false))
        XCTAssertTrue(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234567",
            attemptStepID: "s1234568", attempt: 2, status: "queued", replayed: true))
        XCTAssertFalse(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234566",
            attemptStepID: "s1234568", attempt: 2, status: "queued", replayed: false))
        XCTAssertFalse(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234567",
            attemptStepID: "../step", attempt: 2, status: "queued", replayed: false))
        XCTAssertFalse(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234567",
            attemptStepID: "s1234568", attempt: 1, status: "queued", replayed: false))
        XCTAssertFalse(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234567",
            attemptStepID: "s1234568", attempt: 2, status: "replayed", replayed: true))
        XCTAssertFalse(MordeTaskResponsePolicy.validStepRetryReceipt(
            sourceStepID: "s1234567", sourceAttempt: 1, responseSourceStepID: "s1234567",
            attemptStepID: "s1234568", attempt: 2, status: "queued", replayed: nil))

        let path = try XCTUnwrap(MordeTaskResponsePolicy.stepRetryPath(taskID: "q1234567", stepID: "s1234567"))
        let fingerprint = try XCTUnwrap(MordeActionRetryAttempt.fingerprint(taskID: "q1234567", endpoint: path, body: body))
        let first = MordeActionRetryAttempt.reusing(nil, for: fingerprint)
        let replay = MordeActionRetryAttempt.reusing(first, for: fingerprint)
        XCTAssertEqual(replay.idempotencyKey, first.idempotencyKey)
    }

    func testStepRetryErrorsAreIsolatedByTaskAndStep() {
        var errors = MordeTaskStepRetryErrorStore()
        errors.set("Retry step A failed", taskID: "q1234567", stepID: "s1234567")
        errors.set("Retry step B failed", taskID: "q1234567", stepID: "s1234568")
        errors.set("Same step ID in another task", taskID: "q1234568", stepID: "s1234567")

        XCTAssertEqual(errors.message(taskID: "q1234567", stepID: "s1234567"), "Retry step A failed")
        XCTAssertEqual(errors.message(taskID: "q1234567", stepID: "s1234568"), "Retry step B failed")
        XCTAssertEqual(errors.message(taskID: "q1234568", stepID: "s1234567"), "Same step ID in another task")

        errors.remove(taskID: "q1234567", stepID: "s1234567")
        XCTAssertNil(errors.message(taskID: "q1234567", stepID: "s1234567"))
        XCTAssertEqual(errors.message(taskID: "q1234567", stepID: "s1234568"), "Retry step B failed")
        XCTAssertEqual(errors.message(taskID: "q1234568", stepID: "s1234567"), "Same step ID in another task")

        errors.removeAll(taskID: "q1234567")
        XCTAssertNil(errors.message(taskID: "q1234567", stepID: "s1234568"))
        XCTAssertEqual(errors.message(taskID: "q1234568", stepID: "s1234567"), "Same step ID in another task")
    }

    func testStepTimeLabelParsesFractionalAndWholeSecondTimestamps() {
        XCTAssertNotNil(MordeTaskResponsePolicy.stepTimeLabel("2026-11-13T04:44:29.123Z"))
        XCTAssertNotNil(MordeTaskResponsePolicy.stepTimeLabel("2026-11-13T04:44:29Z"))
        XCTAssertNil(MordeTaskResponsePolicy.stepTimeLabel("not-a-timestamp"))
    }

    func testStepDetailValidatesIdentitySequenceAndSizeButPreservesUnknownState() throws {
        let json = #"{"task_id":"q1234567","step_id":"s1234567","event_sequence":12,"tool_name":"read_file","detail_state":"future_state","object":null,"input":"path.txt","result":null,"truncated":false}"#
        let detail = try JSONDecoder().decode(MordeTaskStepDetail.self, from: Data(json.utf8))

        XCTAssertTrue(detail.isValid(taskID: "q1234567", stepID: "s1234567", atLeast: 11))
        XCTAssertFalse(detail.isValid(taskID: "q2345678", stepID: "s1234567", atLeast: 11))
        XCTAssertFalse(detail.isValid(taskID: "q1234567", stepID: "s1234567", atLeast: 13))

        let oversized = String(repeating: "x", count: 8193)
        let oversizedJSON = #"{"task_id":"q1234567","step_id":"s1234567","event_sequence":12,"tool_name":"read_file","detail_state":"available","object":null,"input":""# + oversized + #"","result":null,"truncated":false}"#
        let oversizedDetail = try JSONDecoder().decode(MordeTaskStepDetail.self, from: Data(oversizedJSON.utf8))
        XCTAssertFalse(oversizedDetail.isValid(taskID: "q1234567", stepID: "s1234567", atLeast: 12))
    }

    func testStepExecutionPreservesAuthorizedEvidenceAndRejectsInvalidOrRestrictedDetails() throws {
        let prefix = #"{"task_id":"q1234567","step_id":"s1234567","event_sequence":12,"tool_name":"shell_exec","detail_state":"available","object":null,"input":null,"result":null,"truncated":false,"execution": "#
        let execution = #"{"location":"test host","command":"printf ok","parameters":"safe params","working_directory":"/work","duration_ms":12,"exit_code":0,"timed_out":false,"stdout":"first\nsecond","stderr":"","stdout_total_bytes":25,"stdout_omitted_bytes":4,"stdout_truncated":true}"#
        func read(_ value: String) throws -> MordeTaskStepDetail {
            try JSONDecoder().decode(MordeTaskStepDetail.self, from: Data(value.utf8))
        }
        let detail = try read(prefix + execution + "}")
        XCTAssertTrue(detail.isValid(taskID: "q1234567", stepID: "s1234567", atLeast: 12))
        XCTAssertEqual(detail.execution?.command, "printf ok")
        XCTAssertEqual(detail.execution?.parameters, "safe params")
        XCTAssertEqual(detail.execution?.stdout, "first\nsecond")
        XCTAssertEqual(detail.execution?.exit_code, 0)
        XCTAssertEqual(detail.execution?.stdout_omitted_bytes, 4)
        XCTAssertNil(detail.execution?.stderr_omitted_bytes)

        for invalid in [#"{"exit_code":256}"#, #"{"duration_ms":-1}"#,
                        #"{"stdout_omitted_bytes":-1}"#,
                        #"{"command":""# + String(repeating: "x", count: 8193) + #""}"#] {
            XCTAssertFalse(try read(prefix + invalid + "}").isValid(taskID: "q1234567", stepID: "s1234567", atLeast: 12))
        }
        let restricted = (prefix + execution + "}").replacingOccurrences(of: #""detail_state":"available""#,
                                                                           with: #""detail_state":"restricted""#)
        XCTAssertFalse(try read(restricted).isValid(taskID: "q1234567", stepID: "s1234567", atLeast: 12))
    }

    func testAgentActivityGroupsStepsBySessionAndDelegationOrder() throws {
        let json = #"[{"id":"main-session","parent_id":null,"step_id":null,"task_revision":3,"role":"main","status":"running","observed_at":null,"activity_phase":"model","activity_state":"started"},{"id":"subagent-b","parent_id":"main-session","step_id":"s0000002","task_revision":3,"role":"subagent","status":"idle","observed_at":null,"activity_phase":"tool","activity_state":"waiting"},{"id":"subagent-a","parent_id":"main-session","step_id":"s0000001","task_revision":3,"role":"subagent","status":"new_status","observed_at":null,"activity_phase":"future_phase","activity_state":"future_state"},{"id":"nested-agent","parent_id":"subagent-a","step_id":"s0000003","task_revision":3,"role":"subagent","status":"running","observed_at":null}]"#
        let agents = try JSONDecoder().decode([MordeTaskAgentExecution].self, from: Data(json.utf8))
        let steps = [
            MordeTaskAgentActivityStep(id: "s0000004", sequence: 4, agentID: "unresolved-session", kind: "tool"),
            MordeTaskAgentActivityStep(id: "s0000002", sequence: 2, agentID: "subagent-b", kind: "tool"),
            MordeTaskAgentActivityStep(id: "s0000001", sequence: 1, agentID: "main-session", kind: "agent"),
            MordeTaskAgentActivityStep(id: "s0000003", sequence: 3, agentID: "nested-agent", kind: "tool"),
        ]

        let groups = MordeTaskAgentActivityPolicy.groups(agents: agents, steps: steps)

        XCTAssertEqual(groups.map(\.title), ["MAIN", "SUBAGENT 01", "SUBAGENT 01.01", "SUBAGENT 02", "Attribution unconfirmed"])
        XCTAssertEqual(groups.map(\.stepIDs), [["s0000001"], [], ["s0000003"], ["s0000002"], ["s0000004"]])
        XCTAssertEqual(groups.map(\.taskRevision), [3, 3, 3, 3, nil])
        XCTAssertEqual(groups[2].status, "running")
        XCTAssertEqual(groups[0].activityPhase, "model")
        XCTAssertEqual(groups[0].activityState, "started")
        XCTAssertEqual(groups[3].activityPhase, "tool")
        XCTAssertEqual(groups[3].activityState, "waiting")
        XCTAssertEqual(groups[1].activityPhase, "future_phase",
                       "Unknown activity enum values remain available for the UI fallback.")
        XCTAssertNil(groups[2].activityPhase, "Legacy or absent activity remains absent.")
        XCTAssertEqual(agents[2].status, "new_status", "Unknown agent status values remain available for the UI fallback.")
    }

    func testTaskActivityWireContractBindsScopeCursorAndContentPage() throws {
        let listJSON = #"{"task_id":"q1234567","agent_id":"main-session","scope":"agent","items":[{"id":"record:1","agent_id":"main-session","display_name":"MAIN","task_version":2,"type":"reasoning_summary","title":"Thinking summary","preview":"Recorded summary","status":"recorded","content_state":"available","created_at":"2026-11-28T10:00:00Z","step_id":null,"call_id":"call-1","event_sequence":7,"event_index":1}],"watermarks":[{"source":"main-session","sequence":7}],"next_cursor":"older-7","watermark_cursor":"watermark-7","next_after_cursor":null,"has_more_after":false}"#
        let page = try JSONDecoder().decode(MordeTaskActivityPage.self, from: Data(listJSON.utf8))
        XCTAssertTrue(page.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                   requestCursor: nil, requestAfterCursor: nil))
        XCTAssertFalse(page.isValid(taskID: "q2345678", agentID: "main-session", unassigned: false,
                                    requestCursor: nil, requestAfterCursor: nil))
        XCTAssertFalse(page.isValid(taskID: "q1234567", agentID: "other-session", unassigned: false,
                                    requestCursor: nil, requestAfterCursor: nil))
        XCTAssertEqual(page.items.first?.event_sequence, 7)
        XCTAssertEqual(page.items.first?.event_index, 1)
        XCTAssertEqual(page.items.first?.type, "reasoning_summary")
        XCTAssertEqual(page.items.first?.display_name, "MAIN")

        let initialWatermark = try JSONDecoder().decode(MordeTaskActivityWatermark.self,
            from: Data(#"{"source":"main-session","sequence":-1}"#.utf8))
        let invalidWatermark = try JSONDecoder().decode(MordeTaskActivityWatermark.self,
            from: Data(#"{"source":"main-session","sequence":-2}"#.utf8))
        XCTAssertTrue(initialWatermark.isValid, "-1 denotes that no checkpoint has been committed yet.")
        XCTAssertFalse(invalidWatermark.isValid, "Watermark sequences below the initial sentinel are invalid.")

        let initialWatermarkPageJSON = listJSON.replacingOccurrences(of: #""sequence":7"#,
                                                                       with: #""sequence":-1"#)
        let initialWatermarkPage = try JSONDecoder().decode(MordeTaskActivityPage.self,
            from: Data(initialWatermarkPageJSON.utf8))
        XCTAssertTrue(initialWatermarkPage.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                                   requestCursor: nil, requestAfterCursor: nil))

        let negativeEventSequenceJSON = listJSON.replacingOccurrences(of: #""event_sequence":7"#,
                                                                       with: #""event_sequence":-1"#)
        let negativeEventSequencePage = try JSONDecoder().decode(MordeTaskActivityPage.self,
            from: Data(negativeEventSequenceJSON.utf8))
        XCTAssertFalse(negativeEventSequencePage.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                                          requestCursor: nil, requestAfterCursor: nil),
                       "Event sequence values remain nonnegative even when a source watermark is -1.")

        let maximumCursor = String(repeating: "c", count: MordeTaskActivityPolicy.maximumCursorBytes)
        let maximumCursorJSON = listJSON.replacingOccurrences(of: #""next_cursor":"older-7""#,
            with: "\"next_cursor\":\"\(maximumCursor)\"")
        let maximumCursorPage = try JSONDecoder().decode(MordeTaskActivityPage.self, from: Data(maximumCursorJSON.utf8))
        XCTAssertTrue(maximumCursorPage.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                                requestCursor: nil, requestAfterCursor: nil))
        let oversizedCursor = maximumCursor + "c"
        let oversizedCursorJSON = listJSON.replacingOccurrences(of: #""next_cursor":"older-7""#,
            with: "\"next_cursor\":\"\(oversizedCursor)\"")
        let oversizedCursorPage = try JSONDecoder().decode(MordeTaskActivityPage.self,
            from: Data(oversizedCursorJSON.utf8))
        XCTAssertFalse(oversizedCursorPage.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                                   requestCursor: nil, requestAfterCursor: nil))

        let afterJSON = listJSON.replacingOccurrences(of: #""next_after_cursor":null,"has_more_after":false"#,
            with: #""next_after_cursor":"after-8","has_more_after":true"#)
        let afterPage = try JSONDecoder().decode(MordeTaskActivityPage.self, from: Data(afterJSON.utf8))
        XCTAssertTrue(afterPage.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                        requestCursor: nil, requestAfterCursor: "after-7"))
        XCTAssertFalse(afterPage.isValid(taskID: "q1234567", agentID: "main-session", unassigned: false,
                                         requestCursor: nil, requestAfterCursor: "after-8"))

        let contentJSON = #"{"id":"record:1","source":"checkpoint","completeness":"partial","content":"saved prefix","next_cursor":"content-2"}"#
        let contentPage = try JSONDecoder().decode(MordeTaskActivityContentPage.self, from: Data(contentJSON.utf8))
        XCTAssertTrue(contentPage.isValid(recordID: "record:1", requestCursor: nil))
        XCTAssertFalse(contentPage.isValid(recordID: "record:2", requestCursor: nil))
        XCTAssertFalse(contentPage.isValid(recordID: "record:1", requestCursor: "content-2"))

        let unknownStateJSON = #"{"id":"record:2","agent_id":null,"display_name":null,"task_version":null,"type":"future_event","title":"Future event","preview":null,"status":"future_status","content_state":"future_content_state","created_at":null,"step_id":null,"call_id":null,"event_sequence":null,"event_index":null}"#
        let unknownState = try JSONDecoder().decode(MordeTaskActivityItem.self, from: Data(unknownStateJSON.utf8))
        XCTAssertTrue(unknownState.isValid)
        XCTAssertEqual(unknownState.type, "future_event")
        XCTAssertEqual(unknownState.status, "future_status")
        XCTAssertEqual(unknownState.content_state, "future_content_state")

        let oversizedContent = MordeTaskActivityContentPage(id: "record:1", source: "checkpoint",
            completeness: "partial", content: String(repeating: "x", count: 32 * 1_024 + 1), next_cursor: nil)
        XCTAssertFalse(oversizedContent.isValid(recordID: "record:1", requestCursor: nil))

        for state in ["restricted", "expired", "not_recorded", "unavailable", "future_state"] {
            let denied = MordeTaskActivityContentPage(id: "record:1", source: "checkpoint",
                completeness: state, content: "must not display", next_cursor: nil)
            XCTAssertFalse(denied.isValid(recordID: "record:1", requestCursor: nil),
                           "An unavailable or unknown content state must not expose returned bytes.")
            let withoutContent = MordeTaskActivityContentPage(id: "record:1", source: "checkpoint",
                completeness: state, content: nil, next_cursor: nil)
            XCTAssertTrue(withoutContent.isValid(recordID: "record:1", requestCursor: nil))
        }
    }

    func testTaskActivityRoutesSeparateLatestHistoryAndIncrementalReads() throws {
        let latest = try XCTUnwrap(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567",
            agentID: "main-session", unassigned: false))
        let latestComponents = try XCTUnwrap(URLComponents(string: latest))
        XCTAssertEqual(latestComponents.path, "/api/tasks/q1234567/activity")
        XCTAssertEqual(latestComponents.queryItems, [URLQueryItem(name: "agent_id", value: "main-session")])

        let history = try XCTUnwrap(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567",
            agentID: nil, unassigned: true, cursor: "history-1"))
        let historyComponents = try XCTUnwrap(URLComponents(string: history))
        XCTAssertEqual(historyComponents.queryItems, [URLQueryItem(name: "scope", value: "unassigned"),
                                                       URLQueryItem(name: "cursor", value: "history-1")])
        let after = try XCTUnwrap(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567",
            agentID: "main-session", unassigned: false, afterCursor: "watermark-1"))
        XCTAssertTrue(after.contains("after_cursor=watermark-1"))

        XCTAssertNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567", agentID: nil, unassigned: false))
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567", agentID: "main-session", unassigned: true))
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "../task", agentID: nil, unassigned: true))
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567", agentID: "../session", unassigned: false))
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567", agentID: nil, unassigned: true,
                                                              cursor: "history-1", afterCursor: "watermark-1"))
        let maximumCursor = String(repeating: "c", count: MordeTaskActivityPolicy.maximumCursorBytes)
        XCTAssertNotNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567", agentID: nil, unassigned: true,
                                                                 cursor: maximumCursor))
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityPath(taskID: "q1234567", agentID: nil, unassigned: true,
                                                              cursor: maximumCursor + "c"))
        XCTAssertEqual(MordeTaskResponsePolicy.taskActivityDetailPath(taskID: "q1234567", recordID: "record:1"),
                       "/api/tasks/q1234567/activity/record:1")
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityDetailPath(taskID: "q1234567", recordID: "../secret"))
        XCTAssertNil(MordeTaskResponsePolicy.taskActivityDetailPath(taskID: "q1234567", recordID: ".."))
    }

    func testTaskActivityMergeDeduplicatesAndSortsOnlyWithinKnownAgentSequence() {
        let later = activity(id: "later", agentID: "main-session", sequence: 4, index: 0)
        let first = activity(id: "first", agentID: "main-session", sequence: 3, index: 1)
        let second = activity(id: "second", agentID: "main-session", sequence: 3, index: 0)
        let merged = MordeTaskActivityPolicy.merge(current: [later, second], incoming: [first, later], olderPage: true)
        XCTAssertEqual(merged.map(\.id), ["second", "first", "later"])

        let unknownA = activity(id: "unknown-a", agentID: nil, sequence: 1, index: 0)
        let knownB = activity(id: "known-b", agentID: "other-session", sequence: 0, index: 0)
        XCTAssertEqual(MordeTaskActivityPolicy.ordered([unknownA, knownB]).map(\.id), ["unknown-a", "known-b"],
                       "Unassigned or mixed-session events keep source order; their sequence numbers cannot be compared.")
    }

    func testAgentActivityGroupsPreferStableNamesDeduplicateToolsAndKeepUnknownsUnassigned() throws {
        let agentJSON = #"[{"id":"main-session","parent_id":null,"step_id":null,"display_name":"MAIN","task_revision":2,"role":"main","status":"running","observed_at":null,"activity_progressed_at":"2026-12-07T03:04:05Z"},{"id":"sub-session","parent_id":"main-session","step_id":"s1234567","display_name":"SUBAGENT 03","task_revision":2,"role":"subagent","status":"idle","observed_at":null}]"#
        let agents = try JSONDecoder().decode([MordeTaskAgentExecution].self, from: Data(agentJSON.utf8))
        XCTAssertEqual(agents[0].activity_progressed_at, "2026-12-07T03:04:05Z")
        XCTAssertNil(agents[1].activity_progressed_at, "Older servers may omit the optional field.")
        let steps = [MordeTaskAgentActivityStep(id: "s1234567", sequence: 1, agentID: "sub-session", kind: "tool")]
        let activities = [
            activity(id: "tool-record", agentID: "sub-session", sequence: 3, index: 0,
                     type: "tool_call", stepID: "s1234567"),
            activity(id: "thought", agentID: "sub-session", sequence: 4, index: 0),
            activity(id: "old-unknown", agentID: "missing-session", sequence: 99, index: 0),
        ]

        let groups = MordeTaskAgentActivityPolicy.groups(agents: agents, steps: steps, activities: activities)
        XCTAssertEqual(groups.map(\.title), ["MAIN", "SUBAGENT 03", "Attribution unconfirmed"])
        XCTAssertEqual(groups[0].activityIDs, [])
        XCTAssertEqual(groups[1].stepIDs, ["s1234567"])
        XCTAssertEqual(groups[1].activityIDs, ["thought"], "A tool event linked by stable step ID must not duplicate the existing work item.")
        XCTAssertEqual(groups[2].activityIDs, ["old-unknown"])
    }

    func testUnorderedLegacySubagentNameRemainsUnconfirmed() throws {
        let json = #"[{"id":"main-session","parent_id":null,"step_id":null,"task_revision":1,"role":"main","status":"running","observed_at":null},{"id":"sub-session","parent_id":"main-session","step_id":null,"task_revision":1,"role":"subagent","status":"idle","observed_at":null}]"#
        let agents = try JSONDecoder().decode([MordeTaskAgentExecution].self, from: Data(json.utf8))
        let groups = MordeTaskAgentActivityPolicy.groups(agents: agents, steps: [])
        XCTAssertEqual(groups.map(\.title), ["MAIN", "Attribution unconfirmed"])
    }

    func testTaskActivityRefreshStopsOutsideActiveExecutionStatuses() {
        XCTAssertTrue(MordeTaskActivityPolicy.shouldPoll(status: "queued"))
        XCTAssertTrue(MordeTaskActivityPolicy.shouldPoll(status: "running"))
        XCTAssertTrue(MordeTaskActivityPolicy.shouldPoll(status: "cancelling"))
        for status in ["paused", "waiting_user", "completed", "failed", "cancelled", "unknown"] {
            XCTAssertFalse(MordeTaskActivityPolicy.shouldPoll(status: status))
        }
    }

    private func activity(id: String, agentID: String?, sequence: Int64?, index: Int64?,
                          type: String = "reasoning", stepID: String? = nil) -> MordeTaskActivityItem {
        MordeTaskActivityItem(id: id, agent_id: agentID, display_name: nil, task_version: 2,
            type: type, title: "Activity", preview: nil, status: "recorded", content_state: "available",
            created_at: nil, step_id: stepID, call_id: nil, event_sequence: sequence, event_index: index)
    }

    func testInvalidAgentCycleLeavesStepsUnassigned() throws {
        let json = #"[{"id":"main-session","parent_id":null,"step_id":null,"task_revision":0,"role":"main","status":"running","observed_at":null},{"id":"cycle-a","parent_id":"cycle-b","step_id":null,"task_revision":0,"role":"subagent","status":"idle","observed_at":null},{"id":"cycle-b","parent_id":"cycle-a","step_id":null,"task_revision":0,"role":"subagent","status":"idle","observed_at":null}]"#
        let agents = try JSONDecoder().decode([MordeTaskAgentExecution].self, from: Data(json.utf8))
        let steps = [MordeTaskAgentActivityStep(id: "s1234567", sequence: 1, agentID: "main-session", kind: "tool")]

        XCTAssertEqual(MordeTaskAgentActivityPolicy.groups(agents: agents, steps: steps), [
            MordeTaskAgentActivityGroup(id: "unassigned", title: "Attribution unconfirmed", status: nil,
                                        activityPhase: nil, activityState: nil,
                                        taskRevision: nil, depth: 0, stepIDs: ["s1234567"], activityIDs: []),
        ])
    }

    private func replay(_ initial: MordeTaskEventCursor, eventIDs: [String]) async -> MordeTaskEventCursor {
        var cursor = initial
        for eventID in eventIDs {
            await Task.yield()
            XCTAssertTrue(cursor.advance(eventID: eventID, for: initial.taskID))
        }
        return cursor
    }
}
