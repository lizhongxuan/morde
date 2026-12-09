import XCTest
@testable import MordeTaskPolicies

final class MordeConversationMessageTests: XCTestCase {
    func testPrivacyBlockedTaskKeepsItsFenceAndHidesOnlyLinkedAssistantContent() {
        var fence = MordeTaskPrivacyFence()
        XCTAssertFalse(fence.observe(taskID: "q1234567", reason: nil, scope: "account-a"))
        XCTAssertTrue(fence.observe(taskID: "q1234567", reason: "privacy_context_blocked", scope: "account-a"))
        XCTAssertFalse(fence.observe(taskID: "q1234567", reason: nil, scope: "account-a"))
        XCTAssertTrue(fence.contains(taskID: "q1234567", scope: "account-a"))
        XCTAssertFalse(fence.contains(taskID: "q1234567", scope: "account-b"))

        let user = MordeClientMessage(id: "m1234567", conversation_id: "c1234567", task_id: "q1234567",
                                      role: "user", content: "original user message")
        let direct = MordeClientMessage(id: "m2345678", conversation_id: "c1234567", task_id: "q1234567",
                                        role: "assistant", content: "private synthetic", status: "interrupted")
        let related = MordeClientMessage(id: "m3456789", conversation_id: "c1234567", role: "assistant",
                                         content: "private formal reply", related_task_id: "q1234567")
        let source = MordeClientMessageSource(user_message_id: "m1234567", task_id: "q1234567",
                                              task_revision: 0, event_sequence: 1, content: "private source")
        let combined = MordeClientMessage(id: "m4567890", conversation_id: "c1234567", role: "assistant",
                                          content: "combined private reply", sources: [source])
        let other = MordeClientMessage(id: "m5678901", conversation_id: "c1234567", task_id: "q7654321",
                                       role: "assistant", content: "unrelated")
        let visible = MordeTaskPrivacyFence.visibleMessages([user, direct, related, combined, other],
                                                            blockedTaskIDs: ["q1234567"])
        XCTAssertEqual(visible.map(\.id), [user.id, direct.id, related.id, combined.id, other.id])
        for item in visible[1...3] {
            XCTAssertFalse(item.content.contains("private"))
            XCTAssertNil(item.sources)
            XCTAssertNil(item.output_status)
            XCTAssertNil(item.status)
        }
        XCTAssertEqual(visible.first?.content, user.content)
        XCTAssertEqual(visible.last?.content, other.content)
        XCTAssertFalse(fence.observe(taskID: "q1234567", reason: "privacy_context_blocked", scope: "account-a"))
        XCTAssertTrue(fence.observe(taskID: "q7654321", reason: "privacy_context_blocked", scope: "account-b"))
        XCTAssertFalse(fence.contains(taskID: "q1234567", scope: "account-b"))
    }

    func testFinalDeliveryReceiptNeedsAppliedForegroundCandidateAndExactRevision() {
        let id = "m1234567", conversation = "c1234567", task = "q1234567"
        let snapshot = MordeClientMessage(id: id, conversation_id: conversation, task_id: task, role: "assistant",
            content: "final text", status: "completed", task_revision: 0, result_event_sequence: 9)
        func row(_ status: String? = "completed", revision: Int64? = 0, synthetic: String? = nil) -> MordeClientMessage {
            MordeClientMessage(id: id, conversation_id: conversation, task_id: task, role: "assistant", content: "private",
                status: synthetic, delivery_status: "applied", output_status: status, output_task_revision: revision,
                output_result_event_sequence: 9)
        }
        func receipt(_ row: MordeClientMessage, useSnapshot: Bool = true,
                     desired: Int64? = 0, terminal: Bool = true) -> MordeConversationFinalReceipt? {
            MordeConversationFinalReceipt.candidate(message: row, confirmed: useSnapshot ? snapshot : nil,
                conversationID: conversation, taskID: task, currentRevision: 0, desiredRevision: desired,
                pending: false, published: false, terminal: terminal)
        }
        let value = receipt(row())
        XCTAssertEqual(value?.revision, 0)
        XCTAssertEqual(Set((value?.payload ?? [:]).keys), ["conversation_id", "task_id", "task_revision", "message_id", "surface"])
        XCTAssertNil(receipt(row("streaming")))
        XCTAssertNil(receipt(row("interrupted")))
        XCTAssertNil(receipt(row(revision: 1)))
        XCTAssertNil(receipt(row(synthetic: "completed")))
        XCTAssertNil(receipt(row(), desired: 1))
        XCTAssertNotNil(receipt(row(nil, revision: nil), useSnapshot: false))
        XCTAssertNil(receipt(row(nil, revision: nil), useSnapshot: false, terminal: false))
    }

    func testVersionedFormalOutcomeRestrictsReceiptToItsCurrentMessage() {
        let conversation = "c1234567", task = "q1234567", messageID = "m1234567"
        let message = MordeClientMessage(id: messageID, conversation_id: conversation, task_id: task, role: "assistant",
            content: "Reviewed reply", delivery_status: "applied", output_status: "completed", output_task_revision: 2)
        let outcome = MordeTaskOutcomeProjection(version: 1, state: "published", task_revision: 2,
            kind: "final", message_id: messageID)
        let related = MordeClientMessage(id: messageID, conversation_id: conversation, role: "assistant",
            content: "Reviewed reply", delivery_status: "applied", related_task_id: task,
            output_status: "completed", output_task_revision: 2)
        func receipt(_ candidate: MordeClientMessage, _ formalOutcome: MordeTaskOutcomeProjection?) -> MordeConversationFinalReceipt? {
            MordeConversationFinalReceipt.candidate(message: candidate, confirmed: nil, conversationID: conversation,
                taskID: task, currentRevision: 2, desiredRevision: 2, pending: false, published: true,
                terminal: true, formalOutcome: formalOutcome)
        }

        XCTAssertEqual(receipt(message, outcome)?.messageID, messageID)
        XCTAssertEqual(receipt(related, outcome)?.messageID, messageID,
                       "A server-published related Task may identify a formal assistant outcome without its own task_id or sources.")
        XCTAssertNil(receipt(related, nil), "A related Task alone cannot create a final display receipt.")
        let ambiguousRelated = MordeClientMessage(id: messageID, conversation_id: conversation, role: "assistant",
            content: "Reviewed reply", delivery_status: "applied", related_task_id: "q7654321",
            output_status: "completed", output_task_revision: 2)
        XCTAssertNil(receipt(ambiguousRelated, outcome), "A related Task must match the current published outcome.")
        XCTAssertNil(receipt(message, MordeTaskOutcomeProjection(version: 1, state: "published", task_revision: 2,
            kind: "final", message_id: "m7654321")))
        XCTAssertNil(receipt(message, MordeTaskOutcomeProjection(version: 1, state: "published", task_revision: 1,
            kind: "final", message_id: messageID)))
        XCTAssertNil(receipt(message, MordeTaskOutcomeProjection(version: 1, state: "published", task_revision: 2,
            kind: "unknown", message_id: messageID)))
        XCTAssertNotNil(receipt(message, nil), "Older Task responses keep their existing exact-revision fallback")
    }

    func testTaskOutcomeConfirmationDecodesSeparatelyFromDeliveryAndRead() throws {
        let pendingJSON = #"{"version":1,"state":"published","task_revision":2,"kind":"final","message_id":"m1234567","confirmation":{"state":"pending","confirmed_at":null}}"#
        let confirmedJSON = #"{"version":1,"state":"published","task_revision":2,"kind":"final","message_id":"m1234567","confirmation":{"state":"confirmed","confirmed_at":"2026-12-08T12:00:00Z"}}"#
        let legacyJSON = #"{"version":1,"state":"published","task_revision":2,"kind":"final","message_id":"m1234567"}"#

        let pending = try JSONDecoder().decode(MordeTaskOutcomeProjection.self, from: Data(pendingJSON.utf8))
        let confirmed = try JSONDecoder().decode(MordeTaskOutcomeProjection.self, from: Data(confirmedJSON.utf8))
        let legacy = try JSONDecoder().decode(MordeTaskOutcomeProjection.self, from: Data(legacyJSON.utf8))

        XCTAssertEqual(pending.confirmation?.state, "pending")
        XCTAssertNil(pending.confirmation?.confirmed_at)
        XCTAssertEqual(confirmed.confirmation?.state, "confirmed")
        XCTAssertEqual(confirmed.confirmation?.confirmed_at, "2026-12-08T12:00:00Z")
        XCTAssertNil(legacy.confirmation, "Older servers keep their prior outcome contract")
    }

    func testColdReconnectCanReportPersistedFinalWithoutActiveTaskSnapshot() throws {
        let payload = #"{"id":"m1234567","conversation_id":"c1234567","actor_id":"u1234567","sequence":42,"task_id":"q1234567","role":"assistant","content":"Only the dates were compared","delivery_status":"applied","output_status":"completed","output_task_revision":2,"output_result_event_sequence":17}"#
        func decode(_ value: String) throws -> MordeClientMessage {
            try JSONDecoder().decode(MordeClientMessage.self, from: Data(value.utf8))
        }
        func candidates(_ message: MordeClientMessage, chat: String = "c1234567",
                        actor: String = "u1234567", known: Set<String> = []) -> [MordeConversationFinalReceipt] {
            MordeConversationFinalReceipt.reconnectCandidates(message: message, conversationID: chat,
                                                               actorID: actor, knownTaskIDs: known)
        }
        let current = try decode(payload)
        XCTAssertEqual(candidates(current), [
            MordeConversationFinalReceipt(conversationID: "c1234567", taskID: "q1234567", revision: 2, messageID: "m1234567"),
        ])
        XCTAssertTrue(candidates(current, known: ["q1234567"]).isEmpty, "do not bypass an available revision fence")
        XCTAssertTrue(candidates(current, chat: "c7654321").isEmpty)
        XCTAssertTrue(candidates(current, actor: "u7654321").isEmpty)
        XCTAssertTrue(candidates(try decode(payload.replacingOccurrences(of: #""completed""#, with: #""streaming""#))).isEmpty)
        XCTAssertTrue(candidates(try decode(payload.replacingOccurrences(of: #""applied""#, with: #""pending""#))).isEmpty)
        XCTAssertTrue(candidates(try decode(payload.replacingOccurrences(of: #""output_result_event_sequence":17"#,
                                                                          with: #""output_result_event_sequence":0"#))).isEmpty)
        XCTAssertTrue(candidates(try decode(payload.replacingOccurrences(of: #""task_id":"#,
                                                                          with: #""message_kind":"task_start_plan","task_id":"#))).isEmpty)
    }

    func testColdReconnectUsesExactGroupedSourceOnlyWhenTaskIsAbsent() throws {
        let payload = #"{"id":"m1234567","conversation_id":"c1234567","actor_id":"u1234567","sequence":42,"role":"assistant","content":"Combined result","delivery_status":"applied","sources":[{"user_message_id":"m1234566","task_id":"q1234567","task_revision":2,"event_sequence":17,"content":"First result"},{"user_message_id":"m1234565","task_id":"q1234568","task_revision":3,"event_sequence":0,"content":"Not confirmed"},{"user_message_id":"m1234564","task_id":"q1234567","task_revision":1,"event_sequence":9,"content":"Previous result"}]}"#
        let message = try JSONDecoder().decode(MordeClientMessage.self, from: Data(payload.utf8))
        XCTAssertEqual(MordeConversationFinalReceipt.reconnectCandidates(message: message,
            conversationID: "c1234567", actorID: "u1234567", knownTaskIDs: []), [
            MordeConversationFinalReceipt(conversationID: "c1234567", taskID: "q1234567", revision: 2, messageID: "m1234567"),
        ])
    }

    func testFinalDeliveryReceiptDoesNotSettleTransientFailureOrExpiredSession() {
        XCTAssertTrue(MordeConversationFinalReceipt.isRetryable(URLError(.notConnectedToInternet) as NSError))
        for code in [401, 408, 429, 503] {
            XCTAssertFalse(MordeConversationFinalReceipt.isDefinitivelyRejected(NSError(domain: "Morde", code: code)))
        }
        for code in [400, 403, 404, 409, 422] {
            XCTAssertTrue(MordeConversationFinalReceipt.isDefinitivelyRejected(NSError(domain: "Morde", code: code)))
            XCTAssertFalse(MordeConversationFinalReceipt.isRetryable(NSError(domain: "Morde", code: code)))
        }
    }

    func testSelectedModelPreferenceWinsOnlyWhenItIsAvailable() {
        let available = Set(["personal", "admin-default"])

        XCTAssertEqual(MordePreferredModelPolicy.resolve(
            selectedModelID: "personal", availableModelIDs: available,
            administratorDefaultModelID: "admin-default", singleAvailableModelID: nil), "personal")
        XCTAssertEqual(MordePreferredModelPolicy.resolve(
            selectedModelID: "unavailable", availableModelIDs: available,
            administratorDefaultModelID: "admin-default", singleAvailableModelID: nil), "admin-default")
        XCTAssertEqual(MordePreferredModelPolicy.resolve(
            selectedModelID: nil, availableModelIDs: Set(["personal"]),
            administratorDefaultModelID: nil, singleAvailableModelID: "personal"), "personal")
        XCTAssertNil(MordePreferredModelPolicy.resolve(
            selectedModelID: "unavailable", availableModelIDs: [],
            administratorDefaultModelID: nil, singleAvailableModelID: nil))
    }

    func testClientMessageDecodesWireFields() throws {
        let data = Data(#"{"id":"m1234567","conversation_id":"c1234567","sequence":2,"task_id":"q1234567","role":"user","content":"继续处理","attachment_ids":["pa_12345678901234567890123456789012"],"delivery_status":"pending","created_at":"2026-11-09T12:00:00Z","client_message_id":"client-message-1","routing_status":"pending","agent_acknowledged":true}"#.utf8)

        let message = try JSONDecoder().decode(MordeClientMessage.self, from: data)

        XCTAssertEqual(message.id, "m1234567")
        XCTAssertEqual(message.conversation_id, "c1234567")
        XCTAssertEqual(message.sequence, 2)
        XCTAssertEqual(message.task_id, "q1234567")
        XCTAssertEqual(message.role, "user")
        XCTAssertEqual(message.content, "继续处理")
        XCTAssertEqual(message.attachment_ids, ["pa_12345678901234567890123456789012"])
        XCTAssertEqual(message.delivery_status, "pending")
        XCTAssertEqual(message.client_message_id, "client-message-1")
        XCTAssertEqual(message.routing_status, "pending")
        XCTAssertEqual(message.agent_acknowledged, true)
    }

    func testTaskStartPlanDecodesAndSurvivesProjectProjection() throws {
        let personalData = Data(#"{"id":"m1234567","conversation_id":"c1234567","sequence":4,"task_id":"q1234567","role":"assistant","content":"我会先检查项目结构。","message_kind":"task_start_plan","status":"completed"}"#.utf8)
        let projectData = Data(#"{"id":"m1234568","conversation_id":"c1234567","sequence":5,"task_id":"q1234567","role":"assistant","content":"我会先检查项目结构。","message_kind":"task_start_plan","created_at":"2026-11-28T10:00:00Z","owner_id":"owner-1","actor_id":"agent-1","output_status":"completed"}"#.utf8)

        let personal = try JSONDecoder().decode(MordeClientMessage.self, from: personalData)
        let project = try JSONDecoder().decode(MordeProjectConversationMessage.self, from: projectData)
        let projected = project.clientMessage

        XCTAssertEqual(personal.message_kind, "task_start_plan")
        XCTAssertTrue(personal.isTaskStartPlan)
        XCTAssertFalse(personal.isTerminalAssistantAnswer)
        XCTAssertEqual(projected.message_kind, "task_start_plan")
        XCTAssertTrue(projected.isTaskStartPlan)
        XCTAssertFalse(projected.isTerminalAssistantAnswer)
        XCTAssertEqual(projected.content, "我会先检查项目结构。")
        XCTAssertNil(try JSONDecoder().decode(MordeClientMessage.self,
            from: Data(#"{"id":"m1234569","role":"assistant","content":"legacy"}"#.utf8)).message_kind)
    }

    func testTaskStartPlanStaysVisibleAndDoesNotCompleteOrHideTask() {
        let plan = MordeClientMessage(id: "m1234567", conversation_id: "c1234567", sequence: 4,
            task_id: "q1234567", message_kind: "task_start_plan", role: "assistant",
            content: "我会先检查项目结构。", status: "completed", task_revision: 2,
            result_event_sequence: 7)
        let matchingSource = MordeClientMessageSource(user_message_id: "m7654321", task_id: "q1234567",
            task_revision: 2, event_sequence: 7, content: plan.content)
        let publishedResult = MordeClientMessage(id: "m1234568", conversation_id: "c1234567",
            task_id: "q1234567", role: "assistant", content: "最终结果", status: "completed",
            sources: [matchingSource])
        let streamingPlan = MordeClientMessage(id: "m1234569", conversation_id: "c1234567",
            task_id: "q1234567", message_kind: "task_start_plan", role: "assistant",
            content: "仍在生成的计划", status: "streaming")

        XCTAssertFalse(MordeConversationVariantPresentation.allows(.regenerateText, for: plan))
        XCTAssertFalse(MordeTaskSnapshotMessageMerge.shouldIncludeSnapshot(
            resultMessagePending: false, resultMessagePublished: false, status: plan.displayStatus,
            messageKind: plan.message_kind))
        XCTAssertTrue(MordeTaskSnapshotMessageMerge.shouldShowTaskResult(
            resultMessagePending: false, resultMessagePublished: true, messageKind: plan.message_kind))
        XCTAssertFalse(MordeTaskSnapshotMessageMerge.sourceCoversSnapshot(
            matchingSource, snapshot: plan, taskID: "q1234567"))
        XCTAssertFalse(MordeTaskSnapshotMessageMerge.shouldDiscardPublishedSynthetic(plan,
            taskID: "q1234567", currentRevision: 2, published: true))
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.deduplicatingPublished([plan, publishedResult]).map(\.id),
                       [plan.id, publishedResult.id])
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.merge([], snapshot: plan,
            taskID: "q1234567", conversationID: "c1234567"), [])
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.merge([plan], snapshot: publishedResult,
            taskID: "q1234567", conversationID: "c1234567").map(\.id), [plan.id, publishedResult.id])
        let sameIDSnapshot = MordeClientMessage(id: plan.id, conversation_id: "c1234567",
            task_id: "q1234567", role: "assistant", content: "result snapshot", status: "completed")
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.merge([plan], snapshot: sameIDSnapshot,
            taskID: "q1234567", conversationID: "c1234567"), [plan])
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.reconcilingStreamingSnapshot(streamingPlan,
            taskStatus: "completed"), streamingPlan)
        XCTAssertEqual(MordeAgentMessageStatusPresentation.processingMessageIDs(messages: [plan,
            MordeClientMessage(id: "m7654321", sequence: 3, task_id: "q1234567", role: "user",
                content: "执行请求", routing_status: "routed")], tasks: [
                    MordeAgentMessageProcessingTaskState(taskID: "q1234567", status: "running",
                        currentRevision: 2, desiredRevision: 2, currentRevisionStarted: true)
                ]), Set(["m7654321"]))
    }

    func testTaskProgressDecodesAsInterimUpdateWithoutFinalReceipts() throws {
        let progressJSON = #"{"id":"m1234567","conversation_id":"c1234567","sequence":8,"task_id":"q1234567","actor_id":"u1234567","role":"assistant","content":"我先把几条新闻来源核对一下。","message_kind":"task_progress","delivery_status":"applied","output_status":"completed","output_task_revision":2,"output_result_event_sequence":17,"sources":[{"user_message_id":"m1234566","task_id":"q1234567","task_revision":2,"event_sequence":17,"content":"临时检索片段"}]}"#
        let projectJSON = #"{"id":"m1234568","conversation_id":"c1234567","sequence":9,"task_id":"q1234567","actor_id":"u1234567","role":"assistant","content":"我已经找到候选来源，继续核对。","message_kind":"task_progress","delivery_status":"applied","output_status":"completed","output_task_revision":2,"output_result_event_sequence":18,"sources":[{"user_message_id":"m1234566","task_id":"q1234567","task_revision":2,"event_sequence":18,"content":"临时核对片段"}],"created_at":"2026-12-07T10:00:00Z","owner_id":"u1234567"}"#
        let progress = try JSONDecoder().decode(MordeClientMessage.self, from: Data(progressJSON.utf8))
        let project = try JSONDecoder().decode(MordeProjectConversationMessage.self, from: Data(projectJSON.utf8))
        let projected = project.clientMessage
        let userMessage = MordeClientMessage(id: "m1234566", role: "user", content: "帮我看看新闻")

        for message in [progress, projected] {
            XCTAssertTrue(message.isTaskProgress)
            XCTAssertTrue(message.isTaskInterimUpdate)
            XCTAssertFalse(message.isTerminalAssistantAnswer)
            XCTAssertFalse(MordeTaskSnapshotMessageMerge.shouldIncludeSnapshot(
                resultMessagePending: false, resultMessagePublished: false,
                status: message.displayStatus, messageKind: message.message_kind))
            XCTAssertTrue(MordeTaskSnapshotMessageMerge.shouldShowTaskResult(
                resultMessagePending: false, resultMessagePublished: true, messageKind: message.message_kind))
            XCTAssertTrue(MordeConversationMessageSourcePresentation.lines(for: message,
                userMessages: [userMessage]).isEmpty, "Progress updates do not display source receipts")
            XCTAssertNil(MordeConversationFinalReceipt.candidate(
                message: message, confirmed: nil, conversationID: "c1234567", taskID: "q1234567",
                currentRevision: 2, desiredRevision: 2, pending: false, published: true, terminal: true))
            XCTAssertTrue(MordeConversationFinalReceipt.reconnectCandidates(message: message,
                conversationID: "c1234567", actorID: "u1234567", knownTaskIDs: []).isEmpty)
        }

        XCTAssertEqual(projected.message_kind, "task_progress")
        XCTAssertEqual(projected.content, "我已经找到候选来源，继续核对。")
        XCTAssertFalse(MordeTaskSnapshotMessageMerge.sourceCoversSnapshot(
            progress.sources![0], snapshot: progress, taskID: "q1234567"))
        XCTAssertFalse(MordeTaskSnapshotMessageMerge.shouldDiscardPublishedSynthetic(progress,
            taskID: "q1234567", currentRevision: 2, published: true))
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.deduplicatingPublished([progress]).map(\.id), [progress.id])
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.merge([], snapshot: progress,
            taskID: "q1234567", conversationID: "c1234567"), [])
        let final = MordeClientMessage(id: "m1234569", conversation_id: "c1234567", task_id: "q1234567",
            role: "assistant", content: "最终结果", status: "completed")
        XCTAssertEqual(MordeTaskSnapshotMessageMerge.merge([progress], snapshot: final,
            taskID: "q1234567", conversationID: "c1234567").map(\.id), [progress.id, final.id])
    }

    func testMessageReceiptMustMatchOriginalIdentityAndContent() {
        let receipt = MordeClientMessage(id: "m1234567", conversation_id: "c1234567", role: "user",
            content: "继续处理", client_message_id: "client-message-1")

        XCTAssertTrue(MordeConversationMessageReceiptPolicy.matches(receipt, clientMessageID: "client-message-1",
            conversationID: "c1234567", content: "继续处理"))
        XCTAssertFalse(MordeConversationMessageReceiptPolicy.matches(receipt, clientMessageID: "new-retry-id",
            conversationID: "c1234567", content: "继续处理"))
        XCTAssertFalse(MordeConversationMessageReceiptPolicy.matches(receipt, clientMessageID: "client-message-1",
            conversationID: "c7654321", content: "继续处理"))
        XCTAssertFalse(MordeConversationMessageReceiptPolicy.matches(receipt, clientMessageID: "client-message-1",
            conversationID: "c1234567", content: "different request"))
        XCTAssertFalse(MordeConversationMessageReceiptPolicy.matches(MordeClientMessage(
            id: "m7654321", conversation_id: "c1234567", role: "assistant", content: "继续处理",
            client_message_id: "client-message-1"), clientMessageID: "client-message-1",
            conversationID: "c1234567", content: "继续处理"))
    }

    func testClientMessageDecodesVariantProjection() throws {
        let data = Data(#"{"id":"m1234567","conversation_id":"c1234567","sequence":8,"role":"assistant","content":"second answer","variant_group_id":"m7654321","variant_version":2,"variant_action":"regenerate_text","output_status":"completed","agent_acknowledged":false}"#.utf8)

        let message = try JSONDecoder().decode(MordeClientMessage.self, from: data)

        XCTAssertEqual(message.variant_group_id, "m7654321")
        XCTAssertEqual(message.variant_version, 2)
        XCTAssertEqual(message.variant_action, "regenerate_text")
        XCTAssertEqual(message.agent_acknowledged, false)
        XCTAssertTrue(MordeConversationVariantPresentation.hasValidProjection(message))
    }

    func testVariantPresentationKeepsOldContentAndDefaultsToNewestVersion() {
        let versionOneUser = MordeClientMessage(id: "m0000001", conversation_id: "c1234567", sequence: 1,
            role: "user", content: "original prompt", variant_group_id: "m0000001", variant_version: 1,
            variant_action: "original")
        let versionOneAssistant = MordeClientMessage(id: "m0000002", conversation_id: "c1234567", sequence: 2,
            role: "assistant", content: "original answer", output_status: "completed",
            variant_group_id: "m0000001", variant_version: 1, variant_action: "original")
        let versionTwoUser = MordeClientMessage(id: "m0000003", conversation_id: "c1234567", sequence: 3,
            role: "user", content: "revised prompt", variant_group_id: "m0000001", variant_version: 2,
            variant_action: "edit_resend")
        let versionTwoAssistant = MordeClientMessage(id: "m0000004", conversation_id: "c1234567", sequence: 4,
            role: "assistant", content: "revised answer", output_status: "completed",
            variant_group_id: "m0000001", variant_version: 2, variant_action: "edit_resend")
        let otherGroup = MordeClientMessage(id: "m0000005", conversation_id: "c1234567", sequence: 5,
            role: "user", content: "another turn", variant_group_id: "m0000005", variant_version: 1)
        let messages = [versionOneUser, versionOneAssistant, versionTwoUser, versionTwoAssistant, otherGroup]

        XCTAssertEqual(MordeConversationVariantPresentation.latestVersion(in: messages, groupID: "m0000001"), 2)
        XCTAssertEqual(MordeConversationVariantPresentation.visibleMessages(messages, selectedVersions: [:]).map(\.id),
                       ["m0000003", "m0000004", "m0000005"])
        XCTAssertEqual(MordeConversationVariantPresentation.visibleMessages(messages,
            selectedVersions: ["m0000001": 1]).map(\.content), ["original prompt", "original answer", "another turn"])
        XCTAssertEqual(versionOneAssistant.content, "original answer")
    }

    func testVariantActionsRequireCorrectMessageRoleAndRecoverableOutput() {
        let user = MordeClientMessage(id: "m0000001", conversation_id: "c1234567", role: "user",
            content: "prompt", variant_group_id: "m0000001", variant_version: 1)
        let complete = MordeClientMessage(id: "m0000002", conversation_id: "c1234567", task_id: "q1234567",
            role: "assistant", content: "answer", status: "completed",
            variant_group_id: "m0000001", variant_version: 1)
        let interrupted = MordeClientMessage(id: "m0000003", conversation_id: "c1234567", task_id: "q1234567",
            role: "assistant", content: "partial", status: "interrupted",
            variant_group_id: "m0000001", variant_version: 1)
        let streaming = MordeClientMessage(id: "m0000004", conversation_id: "c1234567", task_id: "q1234567",
            role: "assistant", content: "partial", status: "streaming",
            variant_group_id: "m0000001", variant_version: 1)

        XCTAssertTrue(MordeConversationVariantPresentation.allows(.editResend, for: user))
        XCTAssertFalse(MordeConversationVariantPresentation.allows(.regenerateText, for: user))
        XCTAssertTrue(MordeConversationVariantPresentation.allows(.regenerateText, for: complete))
        XCTAssertFalse(MordeConversationVariantPresentation.allows(.continueGeneration, for: complete))
        XCTAssertTrue(MordeConversationVariantPresentation.allows(.continueGeneration, for: interrupted))
        XCTAssertFalse(MordeConversationVariantPresentation.allows(.continueGeneration, for: streaming))
    }

    func testVariantRequestAndOperationReceiptMatchContract() throws {
        let edit = MordeConversationVariantOperationRequest(action: .editResend, expectedVersion: 3,
                                                           content: "new prompt")
        XCTAssertTrue(edit.isValid)
        XCTAssertEqual(edit.fields["action"] as? String, "edit_resend")
        XCTAssertEqual(edit.fields["expected_version"] as? Int64, 3)
        XCTAssertEqual(edit.fields["content"] as? String, "new prompt")
        XCTAssertFalse(MordeConversationVariantOperationRequest(action: .editResend, expectedVersion: 1,
                                                                content: " \n ").isValid)
        XCTAssertFalse(MordeConversationVariantOperationRequest(action: .regenerateText, expectedVersion: 1,
                                                                content: "not allowed").isValid)

        let data = Data(#"{"operation_id":"variant-op-1","variant_group_id":"m1234567","variant_version":4,"action":"edit_resend","state":"accepted","task_id":"q1234567","user_message_id":"m1234568","assistant_message_id":"m1234569"}"#.utf8)
        let receipt = try JSONDecoder().decode(MordeConversationVariantOperationResponse.self, from: data)
        XCTAssertTrue(receipt.isValid)
        XCTAssertTrue(receipt.hasKnownOutcome)
        XCTAssertEqual(receipt.variant_version, 4)
        XCTAssertEqual(receipt.action, .editResend)

        let unknownData = Data(String(decoding: data, as: UTF8.self)
            .replacingOccurrences(of: #""state":"accepted""#, with: #""state":"unknown""#).utf8)
        let unknownReceipt = try JSONDecoder().decode(MordeConversationVariantOperationResponse.self, from: unknownData)
        XCTAssertTrue(unknownReceipt.isValid)
        XCTAssertFalse(unknownReceipt.hasKnownOutcome)

        let invalidData = Data(String(decoding: data, as: UTF8.self)
            .replacingOccurrences(of: #""state":"accepted""#, with: #""state":"queued""#).utf8)
        XCTAssertFalse(try JSONDecoder().decode(MordeConversationVariantOperationResponse.self, from: invalidData).isValid)
    }

    func testVariantEditContentUsesServerUnicodeScalarLimit() {
        let maximum = String(repeating: "你", count: 32_768)
        let overLimit = maximum + "你"

        XCTAssertEqual(maximum.unicodeScalars.count, MordeConversationVariantOperationRequest.maximumContentScalars)
        XCTAssertTrue(MordeConversationVariantOperationRequest(action: .editResend, expectedVersion: 1,
                                                               content: maximum).isValid)
        XCTAssertFalse(MordeConversationVariantOperationRequest(action: .editResend, expectedVersion: 1,
                                                                content: overLimit).isValid)
    }

    func testClientMessageDecodesDuplicateAssociationAndKeepsItsTask() throws {
        let data = Data(#"{"id":"m1234567","conversation_id":"c1234567","sequence":3,"role":"user","content":"相同请求","delivery_status":"pending","created_at":"2026-11-13T12:00:00Z","client_message_id":"client-message-3","routing_status":"waiting_user","duplicate_of_message_id":"m7654321","related_task_id":"q1234567"}"#.utf8)

        let message = try JSONDecoder().decode(MordeClientMessage.self, from: data)

        XCTAssertEqual(message.duplicate_of_message_id, "m7654321")
        XCTAssertEqual(message.related_task_id, "q1234567")
        XCTAssertNil(message.agent_acknowledged)
        XCTAssertEqual(MordeRoutingPresentation.duplicateMessageLocalizationKey(
            originalMessageID: message.duplicate_of_message_id!, taskID: message.related_task_id),
            "Repeated request · related task q1234567")
    }

    func testClientMessageDecodesPublishedAssistantOutcomeAssociationWithoutOwnTask() throws {
        let data = Data(#"{"id":"m1234567","conversation_id":"c1234567","sequence":4,"role":"assistant","content":"结果已发布","delivery_status":"applied","created_at":"2026-11-13T12:00:01Z","related_task_id":"q1234567"}"#.utf8)

        let message = try JSONDecoder().decode(MordeClientMessage.self, from: data)

        XCTAssertEqual(message.role, "assistant")
        XCTAssertNil(message.task_id)
        XCTAssertEqual(message.related_task_id, "q1234567")
        XCTAssertEqual(message.delivery_status, "applied")
    }

    func testRoutineRoutingStatusesStayHiddenButAdjustmentRemainsVisible() {
        XCTAssertNil(MordeRoutingPresentation.localizationKey("pending"))
        XCTAssertNil(MordeRoutingPresentation.localizationKey("processing"))
        XCTAssertNil(MordeRoutingPresentation.localizationKey("waiting_user"))
        XCTAssertNil(MordeRoutingPresentation.localizationKey("failed"))
        XCTAssertEqual(MordeRoutingPresentation.localizationKey("waiting_adjustment"),
                       "Adjustment received; waiting to update")
    }

    func testAcknowledgementProjectionRequiresAuthoritativeTrueOnUserMessage() {
        let acknowledged = MordeClientMessage(id: "m0000001", role: "user", content: "long task",
                                              agent_acknowledged: true)
        let rejected = MordeClientMessage(id: "m0000002", role: "user", content: "small task",
                                          agent_acknowledged: false)
        let missing = MordeClientMessage(id: "m0000003", role: "user", content: "legacy message")
        let assistant = MordeClientMessage(id: "m0000004", role: "assistant", content: "reply",
                                           agent_acknowledged: true)

        XCTAssertTrue(MordeAgentMessageStatusPresentation.showsAcknowledgement(for: acknowledged))
        XCTAssertFalse(MordeAgentMessageStatusPresentation.showsAcknowledgement(for: rejected))
        XCTAssertFalse(MordeAgentMessageStatusPresentation.showsAcknowledgement(for: missing))
        XCTAssertFalse(MordeAgentMessageStatusPresentation.showsAcknowledgement(for: assistant))
    }

    func testProcessingBubbleRequiresLatestRoutedMessageAndStartedRunningTask() {
        let messages = [
            MordeClientMessage(id: "m0000001", sequence: 1, task_id: "q1234567", role: "user",
                               content: "task root", routing_status: "routed"),
            MordeClientMessage(id: "m0000002", sequence: 2, task_id: "q1234567", role: "user",
                               content: "follow-up", routing_status: "routed"),
            MordeClientMessage(id: "m0000003", sequence: 3, task_id: "q2345678", role: "user",
                               content: "still pending", routing_status: "pending"),
            MordeClientMessage(id: "m0000004", sequence: 4, task_id: "q3456789", role: "user",
                               content: "waiting for user", routing_status: "routed"),
            MordeClientMessage(id: "m0000005", sequence: 5, task_id: "q4567890", role: "user",
                               content: "completed", routing_status: "routed"),
            MordeClientMessage(id: "m0000006", sequence: 6, task_id: "q5678901", role: "user",
                               content: "not started", routing_status: "routed"),
            MordeClientMessage(id: "m0000007", sequence: 7, task_id: "q6789012", role: "user",
                               content: "revision pending", routing_status: "routed"),
            MordeClientMessage(id: "m0000008", sequence: 8, task_id: "q7890123", role: "user",
                               content: "unknown state", routing_status: "routed"),
            MordeClientMessage(id: "m0000009", sequence: 9, task_id: "q8901234", role: "user",
                               content: "route failed", routing_status: "failed"),
            MordeClientMessage(id: "m0000010", sequence: 10, task_id: "q9012345", role: "user",
                               content: "task pending", routing_status: "routed"),
        ]
        let tasks = [
            MordeAgentMessageProcessingTaskState(taskID: "q1234567", status: "running",
                currentRevision: 2, desiredRevision: 2, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q2345678", status: "running",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q3456789", status: "waiting_user",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q4567890", status: "completed",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q5678901", status: "running",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: false),
            MordeAgentMessageProcessingTaskState(taskID: "q6789012", status: "running",
                currentRevision: 1, desiredRevision: 2, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q7890123", status: "unknown",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q8901234", status: "running",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: true),
            MordeAgentMessageProcessingTaskState(taskID: "q9012345", status: "pending",
                currentRevision: 1, desiredRevision: 1, currentRevisionStarted: true),
        ]

        XCTAssertEqual(MordeAgentMessageStatusPresentation.processingMessageIDs(messages: messages, tasks: tasks),
                       Set(["m0000002"]))
    }

    func testPublishedTaskResultIsShownOnceWithItsSource() {
        let snapshot = MordeClientMessage(
            id: "m0000001", conversation_id: "c1234567", task_id: "q1234567",
            role: "assistant", content: "A result", output_status: "completed",
            output_task_revision: 2, output_result_event_sequence: 7)
        let published = MordeClientMessage(
            id: "m0000002", conversation_id: "c1234567", task_id: "q1234567",
            role: "assistant", content: "The main assistant reply", status: "completed",
            sources: [MordeClientMessageSource(
                user_message_id: "m1234567", task_id: "q1234567", task_revision: 2,
                event_sequence: 7, content: "A result")])

        let merged = MordeTaskSnapshotMessageMerge.merge(
            [published], snapshot: snapshot, taskID: "q1234567", conversationID: "c1234567")

        XCTAssertEqual(merged.map(\.id), ["m0000002"])
        XCTAssertFalse(MordeTaskSnapshotMessageMerge.shouldShowTaskResult(
            resultMessagePending: false, resultMessagePublished: true))
        XCTAssertEqual(merged.first?.sources?.first?.task_revision, 2)
        XCTAssertEqual(merged.first?.sources?.first?.event_sequence, 7)
    }

    func testExpiredCredentialIsRejected() throws {
        let now = try XCTUnwrap(ISO8601DateFormatter().date(from: "2026-11-09T12:00:00Z"))

        XCTAssertEqual(MordeCredentialExpiry.status(expiresAt: "2026-11-09T11:59:59Z", now: now), .expired)
        XCTAssertNil(MordeCredentialExpiry.validCredential(
            "expired-credential", expiresAt: "2026-11-09T11:59:59Z", now: now))
        XCTAssertEqual(MordeCredentialExpiry.validCredential(
            "current-credential", expiresAt: "2026-11-10T12:00:00Z", now: now), "current-credential")
    }

    func testChangedServiceInstanceCannotReadExistingAccountOutbox() throws {
        let firstScope = try makeScope(instanceID: "11111111-1111-4111-8111-111111111111")
        let changedScope = try makeScope(instanceID: "22222222-2222-4222-8222-222222222222")
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-instance-outbox-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }

        let outbox = MordeMessageOutbox(root: root)
        let queued = try outbox.enqueue(scope: firstScope, conversationID: "c1234567", content: "仅属于旧服务实例",
            modelID: nil, attachmentIDs: [])

        XCTAssertEqual(try outbox.messages(scope: firstScope), [queued])
        XCTAssertTrue(try MordeMessageOutbox(root: root).messages(scope: changedScope).isEmpty)
        XCTAssertNotEqual(firstScope.messageOutboxKey, changedScope.messageOutboxKey)
        XCTAssertFalse(firstScope.hasSameAccount(as: changedScope))
    }

    func testChangedAccountCannotReadExistingOutbox() throws {
        let firstScope = try makeScope(accountID: "user-old")
        let changedScope = try makeScope(accountID: "user-new")
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-account-outbox-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }

        let outbox = MordeMessageOutbox(root: root)
        let queued = try outbox.enqueue(scope: firstScope, conversationID: "c1234567", content: "旧账号待发内容",
            modelID: nil, attachmentIDs: [])

        XCTAssertEqual(try outbox.messages(scope: firstScope), [queued])
        XCTAssertTrue(try MordeMessageOutbox(root: root).messages(scope: changedScope).isEmpty)
        XCTAssertNotEqual(firstScope.messageOutboxKey, changedScope.messageOutboxKey)
        XCTAssertFalse(firstScope.hasSameAccount(as: changedScope))
    }

    func testVariantOperationOutboxReusesExactRequestAcrossRestartAndVersions() throws {
        let scope = try makeScope()
        let otherAccount = try makeScope(accountID: "user-other")
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-variant-operation-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }

        let key = MordeConversationVariantPresentation.attemptStorageKey(scope: scope, projectID: "p1234567",
            conversationID: "c1234567", groupID: "m1234567", action: .editResend)
        let proposed = MordeConversationVariantOperationAttempt(idempotencyKey: "variant-attempt-0001",
            action: .editResend, expectedVersion: 2, projectID: "p1234567", conversationID: "c1234567",
            messageID: "m1234567", groupID: "m1234567", content: "edited")
        let outbox = MordeMessageOutbox(root: root)
        let attempt = try outbox.beginVariantOperation(storageKey: key, proposed: proposed, scope: scope)
        XCTAssertEqual(try MordeMessageOutbox(root: root).pendingVariantOperation(storageKey: key, scope: scope), proposed)

        let staleRetry = MordeConversationVariantOperationAttempt(idempotencyKey: "newly-generated-key",
            action: .editResend, expectedVersion: 3, projectID: "p1234567", conversationID: "c1234567",
            messageID: "m1234568", groupID: "m1234567", content: "different text")
        XCTAssertEqual(try MordeMessageOutbox(root: root).beginVariantOperation(storageKey: key,
            proposed: staleRetry, scope: scope), attempt)
        XCTAssertEqual(attempt.expectedVersion, 2)
        XCTAssertEqual(attempt.content, "edited")

        let accountScopedKey = MordeConversationVariantPresentation.attemptStorageKey(scope: otherAccount,
            projectID: "p1234567", conversationID: "c1234567", groupID: "m1234567", action: .editResend)
        let otherAccountAttempt = try outbox.beginVariantOperation(storageKey: accountScopedKey,
            proposed: MordeConversationVariantOperationAttempt(idempotencyKey: "other-attempt-0001",
                action: .editResend, expectedVersion: 2, projectID: "p1234567", conversationID: "c1234567",
                messageID: "m1234567", groupID: "m1234567", content: "edited"), scope: otherAccount)
        XCTAssertNotEqual(otherAccountAttempt.idempotencyKey, attempt.idempotencyKey)

        try outbox.finishVariantOperation(storageKey: key, attempt: attempt, scope: scope)
        XCTAssertNil(try outbox.pendingVariantOperation(storageKey: key, scope: scope))
    }

    func testVariantSelectionPersistsPerAccountAndProjectConversation() throws {
        let scope = try makeScope()
        let otherAccount = try makeScope(accountID: "user-other")
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-variant-selection-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let outbox = MordeMessageOutbox(root: root)

        try outbox.setVariantSelection(storageKey: "p1234567:c1234567:m1234567", version: 1, scope: scope)
        try outbox.setVariantSelection(storageKey: "personal:c1234567:m1234567", version: 3, scope: scope)

        let reopened = MordeMessageOutbox(root: root)
        XCTAssertEqual(try reopened.variantSelections(scope: scope)["p1234567:c1234567:m1234567"], 1)
        XCTAssertEqual(try reopened.variantSelections(scope: scope)["personal:c1234567:m1234567"], 3)
        XCTAssertTrue(try reopened.variantSelections(scope: otherAccount).isEmpty)
    }

    func testOutboxRestartPreservesClientAndPredecessorMessageIDs() throws {
        let scope = try makeScope(instanceID: "11111111-1111-4111-8111-111111111111")
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-message-restart-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }

        let originalOutbox = MordeMessageOutbox(root: root)
        var first = try originalOutbox.enqueue(scope: scope, conversationID: "c1234567", content: "第一条",
            modelID: nil, attachmentIDs: [])
        first.state = .sending
        first.submissionStarted = true
        first.submissionUncertain = true
        try originalOutbox.replace(first, scope: scope)

        var second = try originalOutbox.enqueue(scope: scope, conversationID: "c1234567", content: "第二条",
            modelID: nil, attachmentIDs: [])
        second.state = .sending
        second.submissionStarted = true
        second.submissionUncertain = true
        try originalOutbox.replace(second, scope: scope)
        XCTAssertEqual(second.previousClientMessageID, first.id)

        let reopenedOutbox = MordeMessageOutbox(root: root)
        let recovered = try reopenedOutbox.recoverInterruptedMessages(scope: scope)
        XCTAssertEqual(recovered.map(\.id), [first.id, second.id])
        XCTAssertTrue(recovered.allSatisfy { $0.state == .unknown })

        let recoveredFirst = try XCTUnwrap(recovered.first)
        let recoveredSecond = try XCTUnwrap(recovered.last)
        XCTAssertEqual(recoveredFirst.id, first.id)
        XCTAssertEqual(recoveredFirst.content, "第一条")
        XCTAssertEqual(recoveredSecond.id, second.id)
        XCTAssertEqual(recoveredSecond.content, "第二条")
        XCTAssertEqual(recoveredSecond.previousClientMessageID, recoveredFirst.id)
        if let timeZone = recoveredSecond.timeZone {
            XCTAssertTrue(TimeZone.knownTimeZoneIdentifiers.contains(timeZone))
        }

        let payload = MordeConversationMessagePayload.direct(recoveredSecond)
        XCTAssertEqual(payload["client_message_id"] as? String, recoveredSecond.id)
        XCTAssertEqual(payload["content"] as? String, "第二条")
        XCTAssertEqual(payload["previous_client_message_id"] as? String, recoveredFirst.id)
        XCTAssertEqual(payload["time_zone"] as? String, recoveredSecond.timeZone)
        let uploadPayload = MordeConversationMessagePayload.uploadInitialization(recoveredSecond,
            bytes: Data(recoveredSecond.content.utf8))
        XCTAssertEqual(uploadPayload["time_zone"] as? String, recoveredSecond.timeZone)

        var legacyFields = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(recoveredSecond)) as? [String: Any])
        legacyFields.removeValue(forKey: "timeZone")
        let legacy = try JSONDecoder().decode(MordeOutboxMessage.self,
            from: JSONSerialization.data(withJSONObject: legacyFields))
        XCTAssertNil(legacy.timeZone)
        XCTAssertNil(MordeConversationMessagePayload.direct(legacy)["time_zone"])

        let next = try reopenedOutbox.enqueue(scope: scope, conversationID: "c1234567", content: "第三条",
            modelID: nil, attachmentIDs: [])
        XCTAssertEqual(next.previousClientMessageID, recoveredSecond.id)
    }

    func testMessagePagesRejectOtherOrMissingConversations() {
        let first = MordeClientMessage(id: "m0000001", conversation_id: "c1234567", role: "user", content: "第一会话")
        let second = MordeClientMessage(id: "m0000002", conversation_id: "c7654321", role: "user", content: "第二会话")
        let missing = MordeClientMessage(id: "m0000003", role: "assistant", content: "未标识会话")

        XCTAssertTrue(MordeConversationMessagePagePolicy.matches([], conversationID: "c1234567"))
        XCTAssertTrue(MordeConversationMessagePagePolicy.matches([first], conversationID: "c1234567"))
        XCTAssertFalse(MordeConversationMessagePagePolicy.matches([first, second], conversationID: "c1234567"))
        XCTAssertFalse(MordeConversationMessagePagePolicy.matches([missing], conversationID: "c1234567"))
    }

    private func projectHistoryMessage(_ sequence: Int64, content: String = "") throws -> MordeProjectConversationMessage {
        let payload: [String: Any] = [
            "id": String(format: "m%07lld", sequence), "sequence": sequence, "conversation_id": "c1234567",
            "role": "assistant", "content": content, "created_at": "2026-11-04T00:00:00Z",
            "owner_id": "u1234567", "actor_id": "u1234567",
        ]
        return try JSONDecoder().decode(MordeProjectConversationMessage.self,
            from: JSONSerialization.data(withJSONObject: payload))
    }

    func testProjectHistoryUpdatesHeadWithoutLosingLoadedOlderRowsOrCursor() throws {
        var history = MordeProjectMessageHistory()
        let formerHead = try projectHistoryMessage(408, content: "partial")
        let oldHeadFloor = try projectHistoryMessage(400)
        var messages = history.refresh(current: [], head: [formerHead, oldHeadFloor], next: "before-400")
        XCTAssertEqual(messages.count, 2)
        XCTAssertTrue(history.acceptOlder(requestCursor: "before-400", next: "before-320"))
        messages.append(try projectHistoryMessage(320))
        let generation = history.generation

        let newest = try projectHistoryMessage(430, content: "delivered")
        let finalized = try projectHistoryMessage(408, content: "finalized")
        let refreshed = history.refresh(current: messages, head: [newest, finalized], next: "before-408")

        XCTAssertEqual(Set(refreshed.map(\.id)), Set([newest.id, finalized.id, oldHeadFloor.id, "m0000320"]))
        XCTAssertEqual(refreshed.first(where: { $0.id == finalized.id })?.content, "finalized")
        XCTAssertEqual(refreshed.filter { $0.id == finalized.id }.count, 1)
        XCTAssertEqual(history.nextCursor, "before-320")
        XCTAssertEqual(history.generation, generation)
        XCTAssertTrue(history.acceptOlder(requestCursor: "before-320", next: nil))
    }

    func testProjectHistoryRestartsContinuationAfterDisjointHeadOrScopeReset() throws {
        var history = MordeProjectMessageHistory()
        let former = try projectHistoryMessage(200)
        let current = history.refresh(current: [], head: [former], next: "before-200")
        let beforeBurst = history.generation
        let recent = try projectHistoryMessage(800)
        let refreshed = history.refresh(current: current, head: [recent], next: "before-800")
        XCTAssertEqual(refreshed.map(\.id), [recent.id])
        XCTAssertEqual(history.nextCursor, "before-800")
        XCTAssertNotEqual(history.generation, beforeBurst)
        XCTAssertFalse(history.acceptOlder(requestCursor: "before-200", next: "wrong-window"))
        XCTAssertFalse(history.acceptOlder(requestCursor: "before-800", next: "before-800"))
        XCTAssertTrue(history.acceptOlder(requestCursor: "before-800", next: "real-older-window"))

        let beforeReset = history.generation
        history.reset()
        XCTAssertNotEqual(history.generation, beforeReset)
        XCTAssertNil(history.nextCursor)
        XCTAssertFalse(history.acceptOlder(requestCursor: "real-older-window", next: nil))
    }

    func testProjectHistoryCanRetainHeadWithoutEnumerating101PotentialPages() throws {
        var history = MordeProjectMessageHistory()
        // A pending history cursor does not gate publishing the current page.
        let recent = try projectHistoryMessage(10101, content: "terminal reply on first page")
        let displayed = history.refresh(current: [], head: [recent], next: "older-1")
        XCTAssertEqual(displayed.first?.content, "terminal reply on first page")
        for page in 1...101 {
            XCTAssertTrue(history.acceptOlder(requestCursor: "older-\(page)",
                                              next: page < 101 ? "older-\(page + 1)" : nil))
        }
        XCTAssertNil(history.nextCursor)
        XCTAssertEqual(displayed.first?.content, "terminal reply on first page")
        XCTAssertFalse(MordeProjectMessageHistory.validCursor(String(repeating: "a", count: 1025)))
    }

    func testTaskNotificationChatTargetRequiresMatchingTypedSideAndSafeIDs() {
        let chat = "c1234567"
        func target(_ kind: String, _ conversation: String = "c1234567",
                    _ project: String? = nil) -> MordeTaskConversationTarget {
            MordeTaskConversationTarget(kind: kind, conversation_id: conversation, project_id: project)
        }
        XCTAssertEqual(MordeTaskConversationTarget.resolve(target("personal"), taskConversationID: chat),
                       .personal(conversationID: chat))
        XCTAssertEqual(MordeTaskConversationTarget.resolve(target("project", chat, "j1234567"), taskConversationID: chat),
                       .project(projectID: "j1234567", conversationID: chat))
        XCTAssertEqual(MordeTaskConversationTarget.resolve(nil, taskConversationID: chat), .personal(conversationID: chat))
        for bad in [target("project"), target("personal", chat, "j1234567"), target("project", chat, "../bad"),
                    target("project", "c7654321", "j1234567"), target("unknown")] {
            XCTAssertNil(MordeTaskConversationTarget.resolve(bad, taskConversationID: chat))
        }
        XCTAssertNil(MordeTaskConversationTarget.resolve(nil, taskConversationID: "../bad"))
    }

    func testConversationHistoryCursorStateRejectsCyclesAndAllowsRetryAfterInvalidPage() {
        var cursors = MordeConversationHistoryCursorState()
        XCTAssertTrue(cursors.acceptPage(requestCursor: "page-1", nextCursor: "page-2"))
        XCTAssertTrue(cursors.acceptPage(requestCursor: "page-2", nextCursor: "page-3"))
        XCTAssertFalse(cursors.acceptPage(requestCursor: "page-3", nextCursor: "page-1"),
                       "A multi-page cycle must stop before exposing a cursor already requested.")
        XCTAssertFalse(cursors.acceptPage(requestCursor: "page-3", nextCursor: "page-3"),
                       "A page cannot point back to itself.")
        XCTAssertTrue(cursors.acceptPage(requestCursor: "page-3", nextCursor: nil),
                      "A malformed response must not consume its request cursor, so the user can retry it.")
        XCTAssertFalse(cursors.acceptPage(requestCursor: "page-3", nextCursor: nil))
        XCTAssertFalse(cursors.acceptPage(requestCursor: "page-4", nextCursor: ""))
    }

    func testAuthorizationLossDoesNotClaimAnUncertainSendFailed() {
        let rejected = MordeOutboxFailurePolicy.confirmsRejection(
            submissionBegan: true, firstSubmission: true, hadUncertainSubmission: false,
            domain: "Morde", code: 401)
        XCTAssertFalse(rejected)
        XCTAssertEqual(MordeOutboxFailurePolicy.state(mayHaveBeenAccepted: true,
            confirmedRejection: rejected, domain: "Morde", code: 401), .unknown)
        XCTAssertEqual(MordeOutboxFailurePolicy.state(mayHaveBeenAccepted: false,
            confirmedRejection: false, domain: "Morde", code: 401), .pending)
    }

    func testOutboxReauthenticationKeepsTwoConversationQueuesIndependent() throws {
        let scope = try makeScope()
        let renewedScope = try XCTUnwrap(MordeClientDataScope(serviceOrigin: "https://morde.example",
            serviceInstanceID: scope.serviceInstanceID, accountID: scope.accountID, installationID: "install-2"))
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-conversation-queues-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let outbox = MordeMessageOutbox(root: root)
        var first = try outbox.enqueue(scope: scope, conversationID: "c1234567", content: "会话一首条",
            modelID: nil, attachmentIDs: [])
        let second = try outbox.enqueue(scope: scope, conversationID: "c7654321", content: "会话二首条",
            modelID: nil, attachmentIDs: [])
        let firstFollowup = try outbox.enqueue(scope: scope, conversationID: "c1234567", content: "会话一后续",
            modelID: nil, attachmentIDs: [])
        first.state = .sending
        first.submissionStarted = true
        first.submissionUncertain = true
        try outbox.replace(first, scope: scope)

        let reopened = MordeMessageOutbox(root: root)
        let recovered = try reopened.recoverInterruptedMessages(scope: renewedScope)
        XCTAssertEqual(recovered.map(\.id), [first.id, second.id, firstFollowup.id])
        XCTAssertEqual(recovered.first?.state, .unknown)
        XCTAssertNil(second.previousClientMessageID)
        XCTAssertEqual(firstFollowup.previousClientMessageID, first.id)
        XCTAssertEqual(MordeOutboxScheduling.readyIDs(recovered, scope: renewedScope, inFlight: []),
                       [second.id])
        var explicitlyRetried = try XCTUnwrap(recovered.first)
        explicitlyRetried.state = .sending
        XCTAssertEqual(MordeOutboxScheduling.readyIDs([explicitlyRetried, recovered[1], recovered[2]],
            scope: renewedScope, inFlight: []), [first.id, second.id])
        XCTAssertEqual(MordeConversationMessagePayload.direct(recovered[0])["client_message_id"] as? String, first.id)
        XCTAssertEqual(MordeConversationMessagePayload.direct(recovered[2])["previous_client_message_id"] as? String, first.id)
    }

    func testLocalConversationMappingAndMessageIdentitySurviveRestart() throws {
        let scope = try makeScope()
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("morde-local-conversation-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let localID = "local-12345678-1234-4234-8234-123456789012"
        let outbox = MordeMessageOutbox(root: root)
        let first = try outbox.enqueue(scope: scope, conversationID: localID, content: "待创建会话",
            modelID: nil, attachmentIDs: [])
        try outbox.resolveLocalConversation(localID, serverID: "c1234567", scope: scope)

        let reopened = MordeMessageOutbox(root: root)
        XCTAssertEqual(try reopened.resolvedConversationID(localID, scope: scope), "c1234567")
        try reopened.resolveLocalConversation(localID, serverID: "c1234567", scope: scope)
        XCTAssertThrowsError(try reopened.resolveLocalConversation(localID, serverID: "c7654321", scope: scope))
        let restored = try XCTUnwrap(reopened.messages(scope: scope).first)
        XCTAssertEqual(restored.id, first.id)
        XCTAssertEqual(restored.conversationID, "c1234567")
        let followup = try reopened.enqueue(scope: scope, conversationID: "c1234567", content: "后续消息",
            modelID: nil, attachmentIDs: [])
        XCTAssertEqual(followup.previousClientMessageID, first.id)
    }

    private func makeScope(instanceID: String = "11111111-1111-4111-8111-111111111111",
                           accountID: String = "user-1") throws -> MordeClientDataScope {
        try XCTUnwrap(MordeClientDataScope(serviceOrigin: "https://morde.example",
            serviceInstanceID: instanceID, accountID: accountID, installationID: "install-1"))
    }
}
