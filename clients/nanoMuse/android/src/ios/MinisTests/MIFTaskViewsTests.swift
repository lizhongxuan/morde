import XCTest
@testable import Minis

final class MIFTaskViewsTests: XCTestCase {
    func testSharedTaskTitleIsOptionalAndDoesNotChangeTaskIdentityOrObjective() throws {
        func decode(_ title: Any? = nil) throws -> MordeTask {
            var payload: [String: Any] = [
                "id": "q1234567", "conversation_id": "c1234567", "status": "running",
                "objective": "请帮我修复支付回调超时，并保留现有重试策略。",
                "step_count": 0, "completed_step_count": 0, "updated_at": "2026-11-04T00:00:00Z",
                "current_revision": 2,
            ]
            if let title { payload["display_title"] = title }
            return try JSONDecoder().decode(MordeTask.self, from: JSONSerialization.data(withJSONObject: payload))
        }

        let named = try decode("修复回调：支付超时")
        let legacy = try decode()
        XCTAssertEqual(named.displayTitle, "修复回调：支付超时")
        XCTAssertEqual(MIFTaskDynamicsPresentation.title(named), named.displayTitle)
        XCTAssertEqual(named.id, legacy.id)
        XCTAssertEqual(named.current_revision, legacy.current_revision)
        XCTAssertEqual(named.objective, legacy.objective)
        XCTAssertNil(legacy.authoredTitle)
        XCTAssertEqual(legacy.displayTitle, legacy.objective)
        XCTAssertEqual(MIFTaskDynamicsPresentation.title(legacy), MIFTaskDynamicsPresentation.title(legacy.objective))
        XCTAssertEqual(try decode(NSNull()).displayTitle, legacy.objective)
        XCTAssertEqual(try decode("  ").displayTitle, legacy.objective)
        XCTAssertEqual(try decode("token=synthetic-fixture").displayTitle, "token=[REDACTED]")
    }

    func testPersonalChatStructuredClarificationBindsActorConversationAndVersion() throws {
        let request = try decodeChatClarificationTask().actionablePersonalClarification(
            actorID: "u1234567", conversationID: "c1234567")
        let valid = try XCTUnwrap(request)
        XCTAssertEqual(valid.validQuestionGroup?.version, 2)
        XCTAssertNil(try decodeChatClarificationTask().actionablePersonalClarification(
            actorID: "u7654321", conversationID: "c1234567"))
        XCTAssertNil(try decodeChatClarificationTask().actionablePersonalClarification(
            actorID: "u1234567", conversationID: "c7654321"))
        XCTAssertNil(try decodeChatClarificationTask(status: "completed").actionablePersonalClarification(
            actorID: "u1234567", conversationID: "c1234567"))
        XCTAssertNil(try decodeChatClarificationTask(groupVersion: 3).clarification_request?.validQuestionGroup)
        XCTAssertNil(try decodeChatClarificationTask(groupID: "r7654321").clarification_request?.validQuestionGroup)
        XCTAssertNil(try decodeChatClarificationTask(structured: false).clarification_request?.question_group)
        XCTAssertEqual(MordeTaskResponsePolicy.structuredInputPath(taskID: "q1234567", clarificationID: valid.id),
                       "/api/v2/tasks/q1234567/clarifications/r1234567/responses")
        XCTAssertNil(MordeTaskResponsePolicy.structuredInputPath(taskID: "q1234567", clarificationID: "../response"))
    }

    func testParkedStepClarificationRequiresTheExactCurrentGate() throws {
        let parked = try decodeParkedStepClarificationTask()
        XCTAssertNotNil(parked.actionablePersonalClarification(actorID: "u1234567", conversationID: "c1234567"))
        let wrongStep = try decodeParkedStepClarificationTask(currentStep: "s7654321")
        XCTAssertNil(wrongStep.actionablePersonalClarification(actorID: "u1234567", conversationID: "c1234567"))
    }

    func testPersonalChatStructuredClarificationUsesExactlyOfferedChoicesAndExplicitSkip() throws {
        let request = try XCTUnwrap(try decodeChatClarificationTask().clarification_request)
        var draft: [String: MordeTask.Clarification.AnswerDraft] = [
            "format": .init(optionIDs: ["pdf"]),
            "details": .init(optionIDs: ["sources", "summary"]),
            "note": .init(skipped: true),
        ]
        let answers = try XCTUnwrap(request.structuredAnswers(draft))
        XCTAssertEqual(answers.map(\.questionID), ["format", "details", "note"])
        XCTAssertEqual(answers[1].optionIDs, ["summary", "sources"])
        XCTAssertTrue(answers[2].skipped)
        draft["note"] = .init(text: "  Keep citations. ")
        XCTAssertEqual(request.structuredAnswers(draft)?.last?.text, "Keep citations.")
        draft["note"] = nil
        XCTAssertNil(request.structuredAnswers(draft))
        draft["note"] = .init(skipped: true)
        draft["format"] = .init(optionIDs: ["not_offered"])
        XCTAssertNil(request.structuredAnswers(draft))
        draft["format"] = .init(skipped: true)
        XCTAssertNil(request.structuredAnswers(draft))
        draft["format"] = .init(optionIDs: ["pdf", "markdown"])
        XCTAssertNil(request.structuredAnswers(draft))
    }

    private func decodeChatClarificationTask(status: String = "waiting_user", groupVersion: Int = 2,
                                             groupID: String = "r1234567", structured: Bool = true) throws -> MordeTask {
        var request: [String: Any] = ["id": "r1234567", "version": 2, "question": "Which report?",
                                      "call_id": "call-fixture"]
        if structured {
            request["question_group"] = ["id": groupID, "version": groupVersion, "questions": [
                ["id": "format", "prompt": "Choose format", "type": "single_choice", "required": true,
                 "allow_skip": false, "options": [["id": "pdf", "label": "PDF"], ["id": "markdown", "label": "Markdown"]]],
                ["id": "details", "prompt": "Choose details", "type": "multi_choice", "required": true,
                 "allow_skip": false, "options": [["id": "summary", "label": "Summary"], ["id": "sources", "label": "Sources"]]],
                ["id": "note", "prompt": "Add note", "type": "free_text", "required": false,
                 "allow_skip": true, "options": []],
            ]] as [String: Any]
        }
        let payload: [String: Any] = [
            "id": "q1234567", "conversation_id": "c1234567", "status": status,
            "initiator_id": "u1234567", "objective": "Write a report", "step_count": 0,
            "completed_step_count": 0, "updated_at": "2026-11-04T00:00:00Z",
            "waiting_reason": "clarification_required", "clarification_request": request,
        ]
        return try JSONDecoder().decode(MordeTask.self, from: JSONSerialization.data(withJSONObject: payload))
    }

    private func decodeParkedStepClarificationTask(currentStep: String = "s2345678") throws -> MordeTask {
        let payload: [String: Any] = [
            "id": "q1234567", "conversation_id": "c1234567", "status": "waiting_user", "initiator_id": "u1234567",
            "objective": "Write a report", "step_count": 2, "completed_step_count": 1, "updated_at": "2026-11-04T00:00:00Z",
            "event_sequence": 9, "current_revision": 2, "desired_revision": 2, "current_step": currentStep,
            "waiting_reason": "clarification_required",
            "attention": ["kind": "needs_user_action", "reason": "clarification_required", "action": "clarify", "event_sequence": 9],
            "clarification_request": ["id": "r1234567", "version": 2, "question": "Which report?", "call_id": "ask_user",
                                     "wait_scope": "step", "blocked_step_id": "s2345678", "task_revision": 2],
            "steps": [
                ["id": "s1234567", "sequence": 1, "kind": "model", "status": "succeeded", "title": "Plan", "summary": "Asked",
                 "created_at": "2026-11-04T00:00:00Z", "task_revision": 2],
                ["id": "s2345678", "sequence": 2, "kind": "clarification", "status": "waiting_user", "title": "Question",
                 "summary": "Need user input", "created_at": "2026-11-04T00:00:01Z", "task_revision": 2],
            ],
        ]
        return try JSONDecoder().decode(MordeTask.self, from: JSONSerialization.data(withJSONObject: payload))
    }

    func testRecordedOutputDisclosureBoundsAndRedactsBeforePreviewing() {
        let raw = "token=synthetic-secret " + String(repeating: "界", count: 3_000)
        let disclosure = MIFTaskExecutionOutputDisclosure.make(raw)

        XCTAssertLessThanOrEqual(disclosure.fullText.utf8.count, MIFTaskExecutionOutputDisclosure.maximumBytes)
        XCTAssertTrue(disclosure.fullText.contains("token=[REDACTED]"))
        XCTAssertFalse(disclosure.fullText.contains("synthetic-secret"))
        XCTAssertTrue(disclosure.preview.hasSuffix("…"))
        XCTAssertGreaterThan(disclosure.fullText.count, disclosure.preview.count)
        XCTAssertFalse(disclosure.truncated, "A collapsed preview is not a loss of recorded output.")

        let overByteLimit = MIFTaskExecutionOutputDisclosure.make(String(repeating: "界", count: 22_000))
        XCTAssertLessThanOrEqual(overByteLimit.fullText.utf8.count, MIFTaskExecutionOutputDisclosure.maximumBytes)
        XCTAssertTrue(overByteLimit.truncated)
    }

    func testRecordedOutputRequiresAvailableDetailAndConfirmedTerminalStep() {
        XCTAssertTrue(MIFTaskExecutionOutputDisclosure.isAvailable(detailState: "available", stepStatus: "succeeded", output: "ok"))
        XCTAssertTrue(MIFTaskExecutionOutputDisclosure.isAvailable(detailState: "available", stepStatus: "failed", output: "partial"))
        for status in ["queued", "running", "waiting_user", "unknown", "cancelled"] {
            XCTAssertFalse(MIFTaskExecutionOutputDisclosure.isAvailable(detailState: "available", stepStatus: status, output: "private"))
        }
        XCTAssertFalse(MIFTaskExecutionOutputDisclosure.isAvailable(detailState: "restricted", stepStatus: "succeeded", output: "private"))
        XCTAssertFalse(MIFTaskExecutionOutputDisclosure.isAvailable(detailState: "available", stepStatus: "succeeded", output: nil))
    }

    func testConversationToolActivityLabelsReflectToolAndState() {
        let examples: [(String, String, String.LocalizationValue, String.LocalizationValue)] = [
            ("web_search", "running", "Web search", "Running"),
            ("web_read", "succeeded", "Web read", "Completed"),
            ("web_search", "failed", "Web search", "Failed"),
            ("web_read", "unknown", "Web read", "Status unknown"),
            ("web_search", "cancelled", "Web search", "Cancelled"),
        ]
        for (tool, status, action, state) in examples {
            let activity = MordeMessageToolActivity(tool: tool, status: status)
            XCTAssertEqual(MIFConversationToolActivityPresentation.label(activity),
                           "\(AppLocalized(action)) · \(AppLocalized(state))")
        }
    }

    func testTaskDecodesAggregationFlagsWithRequiredStepCounts() throws {
        let legacy = #"{"id":"q1234567","conversation_id":"c1234567","objective":"demo","status":"completed","step_count":0,"completed_step_count":0,"updated_at":"2026-11-04T00:00:00Z"}"#
        let pending = #"{"id":"q1234567","conversation_id":"c1234567","objective":"demo","status":"completed","step_count":0,"completed_step_count":0,"updated_at":"2026-11-04T00:00:00Z","result_message_pending":true,"result_message_published":false}"#
        let oldTask = try JSONDecoder().decode(MordeTask.self, from: Data(legacy.utf8))
        let newTask = try JSONDecoder().decode(MordeTask.self, from: Data(pending.utf8))
        XCTAssertNil(oldTask.validation)
        XCTAssertNil(oldTask.result_message_pending)
        XCTAssertNil(oldTask.result_message_published)
        XCTAssertEqual(newTask.result_message_pending, true)
        XCTAssertEqual(newTask.result_message_published, false)
        let missingCounts = #"{"id":"q1234567","conversation_id":"c1234567","objective":"demo","status":"completed","updated_at":"2026-11-04T00:00:00Z"}"#
        XCTAssertThrowsError(try JSONDecoder().decode(MordeTask.self, from: Data(missingCounts.utf8)))
    }

    func testTaskValidationDefaultsPendingAndMapsUnknownWithoutUsingResultReview() throws {
        func decodeTask(validationState: String? = nil, includeValidation: Bool = true,
                        resultReviewState: String? = nil) throws -> MordeTask {
            var payload: [String: Any] = [
                "id": "q1234567", "conversation_id": "c1234567", "objective": "demo",
                "status": "completed", "step_count": 0, "completed_step_count": 0,
                "updated_at": "2026-11-04T00:00:00Z",
            ]
            if includeValidation {
                payload["validation"] = validationState.map { ["state": $0] } ?? [:]
            }
            if let resultReviewState {
                payload["result_review"] = [
                    "state": resultReviewState, "source_task_id": "q2345678",
                    "source_task_revision": 1, "source_event_sequence": 2,
                    "reply_message_id": NSNull(),
                ]
            }
            return try JSONDecoder().decode(MordeTask.self,
                from: JSONSerialization.data(withJSONObject: payload))
        }

        let missing = try decodeTask(includeValidation: false)
        XCTAssertEqual(MIFTaskValidationPresentation.state(for: missing.validation), .pending)
        XCTAssertEqual(MIFTaskValidationPresentation.label(for: missing.validation),
                       AppLocalized("Pending verification"))
        XCTAssertEqual(MIFTaskValidationPresentation.explanation(for: missing.validation),
                       AppLocalized("Validation is pending independent review."))

        let emptyValidation = try decodeTask()
        XCTAssertEqual(MIFTaskValidationPresentation.state(for: emptyValidation.validation), .pending)

        let publishedResultReview = try decodeTask(includeValidation: false, resultReviewState: "published")
        XCTAssertEqual(MIFTaskValidationPresentation.state(for: publishedResultReview.validation), .pending,
                       "Result review state is not the independent validation verdict.")

        let knownStates: [(String, MIFTaskValidationState, String.LocalizationValue)] = [
            ("PASS", .pass, "PASS"),
            ("PASS+NOTES", .passWithNotes, "PASS+NOTES"),
            ("FAIL", .fail, "FAIL"),
        ]
        for (serverState, expectedState, labelKey) in knownStates {
            let task = try decodeTask(validationState: serverState)
            XCTAssertEqual(MIFTaskValidationPresentation.state(for: task.validation), expectedState)
            XCTAssertEqual(MIFTaskValidationPresentation.label(for: task.validation), AppLocalized(labelKey))
            XCTAssertFalse(MIFTaskValidationPresentation.explanation(for: task.validation).isEmpty)
        }

        let unknown = try decodeTask(validationState: "future-state")
        XCTAssertEqual(MIFTaskValidationPresentation.state(for: unknown.validation), .unknown)
        XCTAssertEqual(MIFTaskValidationPresentation.label(for: unknown.validation), AppLocalized("Status unknown"))
    }

    func testCurrentTaskPlanIsRevisionFenced() throws {
        let currentJSON = #"{"id":"q1234567","conversation_id":"c1234567","objective":"demo","status":"running","current_revision":2,"step_count":0,"completed_step_count":0,"updated_at":"2026-11-04T00:00:00Z","plan":{"task_revision":2,"revision":3,"goal":"Prepare report","cost_estimate_state":"unknown","steps":[{"id":"collect","title":"Collect sources","description":"","depends_on":[],"outputs":["notes"],"completion_criteria":["sources cited"],"status":"in_progress"}]}}"#
        let staleJSON = currentJSON.replacingOccurrences(of: "\"task_revision\":2", with: "\"task_revision\":1")
        let current = try JSONDecoder().decode(MordeTask.self, from: Data(currentJSON.utf8))
        let stale = try JSONDecoder().decode(MordeTask.self, from: Data(staleJSON.utf8))
        XCTAssertEqual(MIFTaskPresentation.currentPlan(current)?.revision, 3)
        XCTAssertNil(MIFTaskPresentation.currentPlan(stale))
    }

    func testRequirementRebaseReviewDecodesAndConfirmationCarriesExactFenceAndHeaders() throws {
        let task = try decodeRequirementRebaseTask()
        let review = try XCTUnwrap(task.requirement_rebase_review)
        XCTAssertEqual(review.version, 1)
        XCTAssertEqual(review.prior_task_revision, 3)
        XCTAssertEqual(review.current_task_revision, 4)
        XCTAssertEqual(review.current_plan_revision, 6)
        XCTAssertEqual(review.plan_event_sequence, 18)
        XCTAssertEqual(review.dispositions.count, 3)
        XCTAssertEqual(review.dispositions[0].prior_statement, "Payment retries remain bounded.")
        XCTAssertEqual(review.dispositions[0].action, "redo")
        XCTAssertEqual(review.dispositions[0].current_requirements.first?.statement,
                       "Verify the new bounded retry behavior.")
        XCTAssertFalse(review.dispositions[0].confirmed)

        let priorPaymentID = rebaseRequirementID("1")
        let priorLegacyID = rebaseRequirementID("2")
        XCTAssertEqual(MIFTaskRequirementRebasePresentation.pendingDispositions(for: task).map(\.id),
                       [priorPaymentID, priorLegacyID])
        let request = try XCTUnwrap(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: task, priorRequirementID: priorPaymentID))
        XCTAssertEqual(request.path, "/api/tasks/q1234567/requirement-rebase/confirm")
        XCTAssertEqual(request.headers["If-Match"], "\"\(String(repeating: "a", count: 64))\"")
        XCTAssertEqual(request.body["expected_task_revision"] as? Int64, 4)
        XCTAssertEqual(request.body["expected_plan_revision"] as? Int64, 6)
        XCTAssertEqual(request.body["expected_plan_event_sequence"] as? Int64, 18)
        XCTAssertEqual(request.body["prior_requirement_id"] as? String, priorPaymentID)
        XCTAssertEqual(Set(request.body.keys), Set([
            "expected_task_revision", "expected_plan_revision", "expected_plan_event_sequence", "prior_requirement_id",
        ]), "The API body must not contain the action, target IDs, or If-Match digest.")
        XCTAssertEqual(request.retryFingerprintBody["_if_match_fence"] as? String,
                       request.headers["If-Match"])

        let removal = try XCTUnwrap(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: task, priorRequirementID: priorLegacyID))
        XCTAssertEqual(removal.body["prior_requirement_id"] as? String, priorLegacyID)
        XCTAssertEqual(review.dispositions[1].current_requirements, [])
        XCTAssertEqual(review.dispositions[1].action, "remove")
    }

    func testRequirementRebaseConfirmationRejectsStaleOrAlreadySettledItems() throws {
        let fixture = try decodeRequirementRebaseTask()
        let priorPaymentID = rebaseRequirementID("1")
        XCTAssertTrue(MIFTaskRequirementRebasePresentation.isCurrent(
            try XCTUnwrap(fixture.requirement_rebase_review), for: fixture))
        XCTAssertNotNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: fixture, priorRequirementID: priorPaymentID))

        var missingDesiredRevisionPayload = requirementRebasePayload()
        missingDesiredRevisionPayload.removeValue(forKey: "desired_revision")
        let missingDesiredRevision = try decodeTaskPayload(missingDesiredRevisionPayload)
        XCTAssertFalse(MIFTaskRequirementRebasePresentation.isCurrent(
            try XCTUnwrap(missingDesiredRevision.requirement_rebase_review), for: missingDesiredRevision))
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: missingDesiredRevision, priorRequirementID: priorPaymentID))

        let stalePayload = try JSONSerialization.jsonObject(with: JSONSerialization.data(withJSONObject: requirementRebasePayload())) as! [String: Any]
        var stale = stalePayload
        stale["plan_event_sequence"] = 19
        let staleTask = try decodeTaskPayload(stale)
        XCTAssertTrue(MIFTaskRequirementRebasePresentation.pendingDispositions(for: staleTask).isEmpty)
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: staleTask, priorRequirementID: priorPaymentID))

        let settled = try decodeRequirementRebaseTask(confirmed: true)
        XCTAssertEqual(MIFTaskRequirementRebasePresentation.pendingDispositions(for: settled).map(\.id),
                       [rebaseRequirementID("2")])
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: settled, priorRequirementID: priorPaymentID))
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: fixture, priorRequirementID: rebaseRequirementID("3")))
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: try decodeRequirementRebaseTask(digest: "not-a-sha256-etag"),
            priorRequirementID: priorPaymentID))
        let displayedETag = try XCTUnwrap(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: fixture, priorRequirementID: priorPaymentID)?.headers["If-Match"])
        XCTAssertNotNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: fixture, priorRequirementID: priorPaymentID, expectedIfMatch: displayedETag))
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: try decodeRequirementRebaseTask(digest: String(repeating: "e", count: 64)),
            priorRequirementID: priorPaymentID, expectedIfMatch: displayedETag))

        var malformedIDPayload = requirementRebasePayload()
        var malformedReview = try XCTUnwrap(malformedIDPayload["requirement_rebase_review"] as? [String: Any])
        var malformedDispositions = try XCTUnwrap(malformedReview["dispositions"] as? [[String: Any]])
        malformedDispositions[0]["prior_requirement_id"] = "prior-payment"
        malformedReview["dispositions"] = malformedDispositions
        malformedIDPayload["requirement_rebase_review"] = malformedReview
        let malformedIDTask = try decodeTaskPayload(malformedIDPayload)
        XCTAssertNil(MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: malformedIDTask, priorRequirementID: "prior-payment"))
    }

    private func decodeRequirementRebaseTask(confirmed: Bool = false,
                                             digest: String = String(repeating: "a", count: 64)) throws -> MordeTask {
        try decodeTaskPayload(requirementRebasePayload(confirmed: confirmed, digest: digest))
    }

    private func decodeTaskPayload(_ payload: [String: Any]) throws -> MordeTask {
        try JSONDecoder().decode(MordeTask.self,
            from: JSONSerialization.data(withJSONObject: payload))
    }

    private func requirementRebasePayload(confirmed: Bool = false,
                                          digest: String = String(repeating: "a", count: 64)) -> [String: Any] {
        [
            "id": "q1234567", "conversation_id": "c1234567", "objective": "Update payment verification",
            "status": "running", "current_revision": 4, "desired_revision": 4,
            "plan_event_sequence": 18, "step_count": 1, "completed_step_count": 0,
            "updated_at": "2026-11-04T00:00:00Z",
            "plan": [
                "task_revision": 4, "revision": 6, "goal": "Verify the updated payment flow",
                "cost_estimate_state": "unknown", "steps": [],
            ],
            "requirement_rebase_review": [
                "version": 1, "current_task_revision": 4, "current_plan_revision": 6,
                "plan_event_sequence": 18, "prior_task_revision": 3, "prior_plan_revision": 5,
                "prior_manifest_digest": String(repeating: "b", count: 64),
                "current_manifest_digest": String(repeating: "c", count: 64),
                "dispositions": [
                    [
                        "prior_requirement_id": rebaseRequirementID("1"),
                        "prior_statement": "Payment retries remain bounded.", "action": "redo",
                        "current_requirements": [["id": rebaseRequirementID("4"), "statement": "Verify the new bounded retry behavior."]],
                        "requires_confirmation": true, "confirmed": confirmed,
                        "disposition_digest": digest,
                    ],
                    [
                        "prior_requirement_id": rebaseRequirementID("2"),
                        "prior_statement": "Support the retired legacy endpoint.", "action": "remove",
                        "current_requirements": [], "requires_confirmation": true, "confirmed": false,
                        "disposition_digest": String(repeating: "d", count: 64),
                    ],
                    [
                        "prior_requirement_id": rebaseRequirementID("3"),
                        "prior_statement": "Preserve the existing login behavior.", "action": "preserve",
                        "current_requirements": [], "requires_confirmation": false, "confirmed": false,
                        "disposition_digest": NSNull(),
                    ],
                ],
            ],
        ]
    }

    private func rebaseRequirementID(_ hexDigit: String) -> String {
        "rq_" + String(repeating: hexDigit, count: 64)
    }

    func testTaskBillingSeparatesSettledEstimateUnknownAndBYOK() throws {
        let json = #"{"id":"q1234567","conversation_id":"c1234567","objective":"demo","status":"completed","step_count":0,"completed_step_count":0,"updated_at":"2026-11-04T00:00:00Z","budget":{"active_seconds":600,"tool_calls":10,"model_tokens":1000},"usage":{"active_seconds":30,"tool_calls":2,"model_tokens":120},"billing":{"model_calls":4,"costs":[{"state":"settled","currency":"USD","calls":1,"rate_versions":[2],"reserved_micros":1000000,"actual_micros":750000},{"state":"estimated","currency":"USD","calls":1,"rate_versions":[3],"reserved_micros":250000,"actual_micros":null},{"state":"unknown","calls":1,"rate_versions":[],"reserved_micros":0,"actual_micros":null},{"state":"byok","calls":1,"rate_versions":[],"reserved_micros":0,"actual_micros":null}]}}"#
        let task = try JSONDecoder().decode(MordeTask.self, from: Data(json.utf8))
        let billing = try XCTUnwrap(MIFTaskPresentation.currentBilling(task))
        XCTAssertEqual(billing.model_calls, 4)
        XCTAssertEqual(billing.costs.map(\.state), ["settled", "estimated", "unknown", "byok"])

        let mismatch = try JSONDecoder().decode(MordeTask.self, from: Data(json.replacingOccurrences(of: "\"model_calls\":4", with: "\"model_calls\":5").utf8))
        XCTAssertNil(MIFTaskPresentation.currentBilling(mismatch))
    }

    func testTaskFileFetchPresentationSeparatesOfflineWaitFromContentAndCancellation() throws {
        let offline = try makeFileFetch([
            "status": "waiting_device", "waiting_reason": "device_offline",
        ])
        XCTAssertTrue(offline.isValid(for: "q1234567"))
        XCTAssertEqual(offline.sourceDirectoryLabel, AppLocalized("Not provided"))
        XCTAssertTrue(offline.canCancel)
        XCTAssertFalse(offline.canOpen)
        XCTAssertFalse(offline.canDeleteCopy)

        let retained = try makeFileFetch([
            "source_directory_name": "Project Docs",
            "status": "completed", "waiting_reason": NSNull(),
            "source_version": String(repeating: "a", count: 64),
            "source_sha256": String(repeating: "b", count: 64),
            "media_type": "application/pdf", "size_bytes": 31, "confirmed_bytes": 31,
            "content_id": "o2345678", "expires_at": "2026-11-18T00:00:00Z",
            "content_state": "retained", "parse_status": "raw_only",
        ])
        XCTAssertTrue(retained.isValid(for: "q1234567"))
        XCTAssertEqual(retained.sourceDirectoryLabel, "Project Docs")
        XCTAssertFalse(retained.canCancel)
        XCTAssertTrue(retained.canOpen)
        XCTAssertTrue(retained.canDeleteCopy)

        let completedRace = try makeFileFetch([
            "status": "completed", "waiting_reason": NSNull(),
            "source_sha256": String(repeating: "c", count: 64), "media_type": "text/plain",
            "size_bytes": 4, "confirmed_bytes": 4, "content_id": "o3456789",
            "content_state": "retained", "parse_status": "raw_only",
        ])
        XCTAssertTrue(completedRace.isValid(for: "q1234567"))
        XCTAssertFalse(completedRace.canCancel)

        let failedRace = try makeFileFetch([
            "status": "failed", "waiting_reason": NSNull(),
            "parse_status": "pending", "failure_reason": "source_changed",
        ])
        XCTAssertTrue(failedRace.isValid(for: "q1234567"))
        XCTAssertFalse(failedRace.canCancel)
        XCTAssertEqual(failedRace.failure_reason, "source_changed")
        XCTAssertFalse(try makeFileFetch(["failure_reason": "raw /Users/private/secret.txt"]).isValid(for: "q1234567"))
        XCTAssertFalse(try makeFileFetch(["status": "transferring", "failure_reason": "source_changed"]).isValid(for: "q1234567"))

        let deleted = try makeFileFetch([
            "status": "completed", "waiting_reason": NSNull(),
            "source_sha256": String(repeating: "b", count: 64), "media_type": "text/plain",
            "size_bytes": 4, "confirmed_bytes": 4, "content_id": "o2345678",
            "content_state": "deleted", "deleted_at": "2026-11-11T00:00:00Z",
            "parse_status": "extracted",
        ])
        XCTAssertTrue(deleted.isValid(for: "q1234567"))
        XCTAssertFalse(deleted.canOpen)
        XCTAssertFalse(deleted.canDeleteCopy)
    }

    func testTaskFileFetchRejectsUnsafeDirectoryPathAndInvalidProgress() throws {
        let valid = try makeFileFetch()
        XCTAssertTrue(valid.isValid(for: "q1234567"))
        XCTAssertFalse(valid.isValid(for: "q7654321"))

        let absolutePath = try makeFileFetch(["relative_path": "/Users/private/secret.txt"])
        XCTAssertFalse(absolutePath.isValid(for: "q1234567"))
        let traversalPath = try makeFileFetch(["relative_path": "../secret.txt"])
        XCTAssertFalse(traversalPath.isValid(for: "q1234567"))
        let directoryPath = try makeFileFetch(["source_directory_name": "Project/Private"])
        XCTAssertFalse(directoryPath.isValid(for: "q1234567"))
        let overLimit = try makeFileFetch(["size_bytes": 16 * 1024 * 1024 + 1])
        XCTAssertFalse(overLimit.isValid(for: "q1234567"))
        let overConfirmed = try makeFileFetch(["confirmed_bytes": 5])
        XCTAssertFalse(overConfirmed.isValid(for: "q1234567"))
        let badWaitReason = try makeFileFetch(["waiting_reason": "device_offline"])
        XCTAssertFalse(badWaitReason.isValid(for: "q1234567"))
    }

    private func makeFileFetch(_ overrides: [String: Any] = [:]) throws -> MordeTaskFileFetch {
        var payload: [String: Any] = [
            "fetch_id": "o1234567", "task_id": "q1234567",
            "source_installation_id": "i1234567", "source_device_name": "Work Mac",
            "source_directory_name": NSNull(), "relative_path": "docs/report.pdf",
            "task_revision": 1, "source_version": NSNull(), "source_sha256": NSNull(),
            "media_type": NSNull(), "size_bytes": NSNull(), "confirmed_bytes": 0,
            "status": "queued", "waiting_reason": NSNull(), "failure_reason": NSNull(), "content_id": NSNull(),
            "expires_at": NSNull(), "content_state": "none", "parse_status": "pending",
            "parse_error": NSNull(), "deleted_at": NSNull(),
        ]
        payload.merge(overrides) { _, replacement in replacement }
        return try JSONDecoder().decode(MordeTaskFileFetch.self,
            from: JSONSerialization.data(withJSONObject: payload))
    }

    func testNewRevisionWaitsForItsOwnPersistedStart() throws {
        func task(started: Bool?, current: Int64, desired: Int64, status: String = "running") throws -> MordeTask {
            var payload: [String: Any] = ["id": "q1234567", "conversation_id": "c1234567", "objective": "demo",
                "status": status, "step_count": 0, "completed_step_count": 0,
                "updated_at": "2026-11-04T00:00:00Z", "current_revision": current,
                "desired_revision": desired, "current_step": "开始处理"]
            if let started { payload["current_revision_started"] = started }
            return try JSONDecoder().decode(MordeTask.self, from: JSONSerialization.data(withJSONObject: payload))
        }
        let pending = try task(started: false, current: 1, desired: 1)
        XCTAssertTrue(pending.isWaitingForRevisionStart)
        XCTAssertEqual(pending.displayedCurrentStep, AppLocalized("Waiting to start"))
        XCTAssertEqual(pending.statusLabel, AppLocalized("Waiting to start"))
        XCTAssertTrue(try task(started: true, current: 1, desired: 2).isWaitingForRevisionStart)
        XCTAssertFalse(try task(started: true, current: 2, desired: 2).isWaitingForRevisionStart)
        XCTAssertFalse(try task(started: nil, current: 1, desired: 2).isWaitingForRevisionStart)
        XCTAssertFalse(try task(started: false, current: 1, desired: 1, status: "failed").isWaitingForRevisionStart)
        let oldStep = makeStep(id: "s1234567", sequence: 1, kind: "progress", status: "succeeded",
            title: "开始处理", summary: "正在处理你的请求。", createdAt: "2026-11-04T00:00:01Z")
        XCTAssertTrue(MIFTaskPresentation.visibleSteps([oldStep], waitingForRevisionStart: true).isEmpty)
        XCTAssertEqual(MIFTaskPresentation.visibleSteps([oldStep], waitingForRevisionStart: false).count, 1)
    }

    func testPageMergePreservesOrderAndDropsDuplicateTaskIDs() {
        let first = makeTask(id: "q1234567", status: "running")
        let second = makeTask(id: "q2345678", status: "queued")
        let duplicate = makeTask(id: "q1234567", status: "completed")

        let merged = MIFTaskPageRules.merge(current: [first], incoming: [duplicate, second])

        XCTAssertEqual(merged.map(\.id), ["q1234567", "q2345678"])
        XCTAssertEqual(merged.first?.status, "completed")
    }

    func testTaskDynamicsPinsRunningAndPreservesWaitingAndTerminalStatusReasons() {
        let tasks = [makeTask(id: "q1111111", status: "waiting_user"),
                     makeTask(id: "q2222222", status: "running"),
                     makeTask(id: "q3333333", status: "paused"),
                     makeTask(id: "q4444444", status: "cancelling")]

        XCTAssertEqual(MIFTaskDynamicsPresentation.orderedTasks(tasks).map(\.id),
                       ["q2222222", "q4444444", "q1111111", "q3333333"])
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("running"), AppLocalized("Task executing"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("cancelling", stopRequestStatus: "pending"),
                       AppLocalized("Stopping; awaiting server confirmation"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("cancelling", stopRequestStatus: "completed"),
                       AppLocalized("Stop request processed; task update pending"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("cancelling"),
                       AppLocalized("Stop status needs confirmation"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("queued"), AppLocalized("Queued"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("waiting_user", waitingReason: "approval_required"),
                       AppLocalized("Waiting for approval"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("waiting_user", waitingReason: "clarification_required"),
                       AppLocalized("Waiting for your input"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("waiting_user", waitingReason: "mcp_result_unknown"),
                       AppLocalized("Operation result needs review"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("waiting_user", waitingReason: "dsh_recovery_unresolved"),
                       AppLocalized("Operation result needs review"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("waiting_user", waitingReason: "legacy_requirements_unresolved"),
                       AppLocalized("Paused"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("waiting_user"), AppLocalized("Waiting for you"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("paused"), AppLocalized("Paused"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("completed"), AppLocalized("Completed"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("failed"), AppLocalized("Task failed"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("cancelled"), AppLocalized("Cancelled"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.statusLabel("future_status"), AppLocalized("Status unknown"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.latestWorkSummary(
            makeTask(id: "q5555555", status: "running", currentStep: "Run cloud dsh tool: morde_web_search")),
            AppLocalized("Search the web"))
    }

    func testTaskDynamicsSummariesCompactLongObjectivesAndHideModelErrors() {
        XCTAssertEqual(MIFTaskDynamicsPresentation.title(
            "合成并行任务 H05-CHAT-ASSOC-2711：请协调两个子 Agent 分析三个模拟案例，完整上下文不应进入列表。"),
            "协调两个子 Agent 分析三个模拟案例")
        let modelError = makeStep(id: "s1234567", sequence: 1, kind: "model", status: "failed",
            title: "The model request could not be verified", summary: "The model request could not be verified (category: provider_error).",
            createdAt: "2026-11-04T00:00:01Z")
        let task = makeTask(id: "q5555555", status: "failed", currentStep: "The model request could not be verified",
                            steps: [modelError])
        XCTAssertEqual(MIFTaskDynamicsPresentation.latestWorkSummary(task), AppLocalized("No recorded steps"))
        XCTAssertEqual(MIFTaskDynamicsPresentation.workItemTitle("The model request could not be verified (category: upstream_error)"),
                       AppLocalized("Task failed"))
        XCTAssertNil(MIFTaskDynamicsPresentation.workItemSummary(
            "The model request could not be verified (category: upstream_error).", title: "Review cloud task recovery"))
    }

    func testUnresolvedRecoverySummaryShowsOnlyLastConfirmedWork() {
        let confirmed = makeStep(id: "s1234567", sequence: 2, kind: "tool", status: "succeeded",
            title: "Read project notes", summary: "Found the current release requirements.",
            createdAt: "2026-11-04T00:00:01Z")
        let modelFailure = makeStep(id: "s2345678", sequence: 3, kind: "model", status: "failed",
            title: "The model request could not be verified", summary: "provider failure details",
            createdAt: "2026-11-04T00:00:02Z")
        let task = makeTask(id: "q5555555", status: "waiting_user", currentStep: "Review cloud task recovery",
                            waitingReason: "dsh_recovery_unresolved", steps: [confirmed, modelFailure])

        XCTAssertTrue(MIFTaskDynamicsPresentation.isUnresolvedRecovery(task))
        XCTAssertEqual(MIFTaskDynamicsPresentation.lastConfirmedWorkSummary(task), "Found the current release requirements.")
        XCTAssertFalse(MIFTaskDynamicsPresentation.isUnresolvedRecovery(
            makeTask(id: "q5555555", status: "failed", waitingReason: "dsh_recovery_unresolved")))
        XCTAssertFalse(MIFTaskDynamicsPresentation.isUnresolvedRecovery(
            makeTask(id: "q5555555", status: "waiting_user", waitingReason: "approval_required")))

        let secret = makeStep(id: "s3456789", sequence: 4, kind: "tool", status: "succeeded",
            title: "Read project notes", summary: "Loaded token=secret-value from the environment.",
            createdAt: "2026-11-04T00:00:03Z")
        XCTAssertEqual(MIFTaskDynamicsPresentation.lastConfirmedWorkSummary(
            makeTask(id: "q5555555", status: "waiting_user", waitingReason: "dsh_recovery_unresolved",
                     steps: [confirmed, secret])), "Loaded token=[REDACTED] from the environment.")
    }

    func testPaginationRequiresAnAdvancingNonemptyCursorAndSingleRequest() {
        XCTAssertTrue(MIFTaskPageRules.canLoadMore(cursor: "next", isLoading: false))
        XCTAssertFalse(MIFTaskPageRules.canLoadMore(cursor: nil, isLoading: false))
        XCTAssertFalse(MIFTaskPageRules.canLoadMore(cursor: "", isLoading: false))
        XCTAssertFalse(MIFTaskPageRules.canLoadMore(cursor: "next", isLoading: true))
        XCTAssertTrue(MIFTaskPageRules.hasValidNextCursor(requested: "cursor-1", returned: "cursor-2"))
        XCTAssertTrue(MIFTaskPageRules.hasValidNextCursor(requested: "cursor-1", returned: nil))
        XCTAssertFalse(MIFTaskPageRules.hasValidNextCursor(requested: "cursor-1", returned: "cursor-1"))
        XCTAssertFalse(MIFTaskPageRules.hasValidNextCursor(requested: nil, returned: ""))
    }

    func testEmptyPageWithNextCursorIsNotFinalEmptyState() {
        XCTAssertFalse(MIFTaskPageRules.isFinalEmptyPage(itemCount: 0, didLoadInitial: true,
                                                         nextCursor: "next"))
        XCTAssertTrue(MIFTaskPageRules.isFinalEmptyPage(itemCount: 0, didLoadInitial: true,
                                                        nextCursor: nil))
        XCTAssertFalse(MIFTaskPageRules.isFinalEmptyPage(itemCount: 0, didLoadInitial: false,
                                                         nextCursor: nil))
    }

    func testTaskActionsFollowOnlyKnownCurrentStates() {
        XCTAssertEqual(MIFTaskActionRules.options(for: makeTask(id: "q1234567", status: "running")).map(\.id),
                       ["pause", "cancel"])
        XCTAssertEqual(MIFTaskActionRules.options(for: makeTask(id: "q1234567", status: "paused")).map(\.id),
                       ["resume", "cancel"])
        XCTAssertEqual(MIFTaskActionRules.options(for: makeTask(id: "q1234567", status: "waiting_user")).map(\.id),
                       ["cancel"])
        XCTAssertTrue(MIFTaskActionRules.options(for: makeTask(id: "q1234567", status: "future_status")).isEmpty)
    }

    func testConversationHeaderMoodReflectsTheCurrentTaskState() {
        XCTAssertEqual(MIFTaskPresentation.headerMood(for: makeTask(id: "q1234567", status: "running")), .working)
        XCTAssertEqual(MIFTaskPresentation.headerMood(for: makeTask(id: "q1234567", status: "waiting_user")), .waiting)
        XCTAssertEqual(MIFTaskPresentation.headerMood(for: makeTask(id: "q1234567", status: "completed")), .happy)
        XCTAssertEqual(MIFTaskPresentation.headerMood(for: makeTask(id: "q1234567", status: "failed")), .error)
        XCTAssertEqual(MIFTaskPresentation.headerMood(for: nil), .idle)
    }

    func testTaskArtifactListContainsOnlyCompleteVerifiedWorkspaceProofs() {
        let confirmed = makeArtifact(id: "a1234567")
        let unverified = makeArtifact(id: "a2345678", verified: false)
        let incomplete = makeArtifact(id: "a3456789", sha256: nil)
        let invalidWorkspace = makeArtifact(id: "a4567890", workspaceID: "workspace")

        XCTAssertEqual(MIFTaskPresentation.confirmedArtifacts(
            [confirmed, unverified, incomplete, invalidWorkspace]).map(\.id), ["a1234567"])
        XCTAssertTrue(MIFTaskPresentation.confirmedArtifacts(nil).isEmpty)
    }

    func testFailedTaskCanRetryOnlyFailedBatchItems() {
        let task = makeTask(id: "q1234567", status: "failed", batchItems: [
            MordeBatchItem(id: "b1234567", key: "first", status: "failed"),
            MordeBatchItem(id: "b2345678", key: "second", status: "completed"),
        ])

        let options = MIFTaskActionRules.options(for: task)

        XCTAssertEqual(options.map(\.id), ["retry:b1234567"])
        XCTAssertEqual(options.first?.kind, .retryBatchItem)
    }

    func testSnapshotStepsAreSortedAndBudgetStepsAreHidden() {
        let later = makeStep(id: "s2345678", sequence: 2, kind: "agent", status: "succeeded",
                             title: "Second", summary: "Finished", createdAt: "2026-11-04T00:00:02Z")
        let budget = makeStep(id: "s3456789", sequence: 3, kind: "budget", status: "succeeded",
                              title: "Budget", summary: "Sensitive usage detail", createdAt: "2026-11-04T00:00:03Z")
        let first = makeStep(id: "s1234567", sequence: 1, kind: "agent", status: "running",
                             title: "First", summary: "Working", createdAt: "2026-11-04T00:00:01Z")

        let visible = MIFTaskPresentation.visibleSteps([later, budget, first])

        XCTAssertEqual(visible.map(\.id), ["s1234567", "s2345678"])
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("future_status"), AppLocalized("Status unknown"))
    }

    func testOnlyExplicitlyRetryableFailedStepsWithExpectedVersionShowRetry() throws {
        func step(_ retryable: Bool?, attempt: Any = 1, revision: Any = 3, status: String = "failed") throws -> MordeTask.Step {
            let value: [String: Any] = [
                "id": "s1234567", "sequence": 1, "kind": "tool", "status": status,
                "title": "Local tool step", "summary": "Failed safely", "created_at": "2026-11-04T00:00:01Z",
                "attempt": attempt, "task_revision": revision,
            ].merging(retryable.map { ["retryable": $0] } ?? [:]) { _, new in new }
            return try JSONDecoder().decode(MordeTask.Step.self,
                from: JSONSerialization.data(withJSONObject: value))
        }

        XCTAssertTrue(MIFTaskPresentation.canRetryStep(try step(true)))
        XCTAssertFalse(MIFTaskPresentation.canRetryStep(try step(false)))
        XCTAssertFalse(MIFTaskPresentation.canRetryStep(try step(nil)))
        XCTAssertFalse(MIFTaskPresentation.canRetryStep(try step(true, attempt: 0)))
        XCTAssertTrue(MIFTaskPresentation.canRetryStep(try step(true, revision: 0)))
        XCTAssertFalse(MIFTaskPresentation.canRetryStep(try step(true, revision: -1)))
        XCTAssertFalse(MIFTaskPresentation.canRetryStep(try step(true, status: "running")))
    }

    func testNonRetryableStepFailureReasonsExplainKnownStatesAndHideUnknownValues() throws {
        let knownReasons: [(String, String)] = [
            ("not_dispatched", AppLocalized("Step was not dispatched. Refresh the task and confirm its state.")),
            ("tool_failed_after_dispatch", AppLocalized("Step failed after dispatch. Check for partial results before retrying.")),
            ("side_effect_unknown", AppLocalized("This step may already have changed something. Check its result before retrying.")),
            ("authorization_changed", AppLocalized("Authorization changed. Refresh the task and check authorization before retrying.")),
            ("resource_changed", AppLocalized("The target resource changed. Refresh the task and check its state before retrying.")),
            ("connector_rate_limited", AppLocalized("Connector rate limit is active. Refresh the task before retrying.")),
        ]
        for (reason, explanation) in knownReasons {
            let payload: [String: Any] = [
                "id": "s1234567", "sequence": 1, "kind": "tool", "status": "failed",
                "title": "Local tool step", "summary": "Failed safely", "created_at": "2026-11-04T00:00:01Z",
                "retryable": false, "attempt": 1, "task_revision": 3, "failure_reason": reason,
            ]
            let step = try JSONDecoder().decode(MordeTask.Step.self,
                from: JSONSerialization.data(withJSONObject: payload))
            XCTAssertEqual(MIFTaskPresentation.stepFailureExplanation(step), explanation, reason)
            XCTAssertFalse(MIFTaskPresentation.canRetryStep(step), reason)
        }

        let unknownPayload: [String: Any] = [
            "id": "s1234567", "sequence": 1, "kind": "tool", "status": "failed",
            "title": "Local tool step", "summary": "Failed safely", "created_at": "2026-11-04T00:00:01Z",
            "retryable": false, "attempt": 1, "task_revision": 3, "failure_reason": "future_private_code",
        ]
        let unknown = try JSONDecoder().decode(MordeTask.Step.self,
            from: JSONSerialization.data(withJSONObject: unknownPayload))
        XCTAssertNil(MIFTaskPresentation.stepFailureExplanation(unknown))

        var retryablePayload = unknownPayload
        retryablePayload["failure_reason"] = "side_effect_unknown"
        retryablePayload["retryable"] = true
        let retryable = try JSONDecoder().decode(MordeTask.Step.self,
            from: JSONSerialization.data(withJSONObject: retryablePayload))
        XCTAssertNil(MIFTaskPresentation.stepFailureExplanation(retryable))

        let delayedPayload: [String: Any] = [
            "id": "s1234568", "sequence": 2, "kind": "tool", "status": "failed",
            "title": "Connector call", "summary": "Rate limited", "created_at": "2026-11-04T00:00:01Z",
            "retryable": false, "attempt": 1, "task_revision": 3, "failure_reason": "connector_rate_limited",
            "retry_after_at": "2026-11-24T12:00:00Z",
        ]
        let delayedStep = try JSONDecoder().decode(MordeTask.Step.self,
            from: JSONSerialization.data(withJSONObject: delayedPayload))
        XCTAssertTrue(MIFTaskPresentation.stepFailureExplanation(delayedStep)?.contains("2026") == true)
    }

    func testChildJobLabelsKeepRunningFailureAndUnknownDistinct() {
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("queued"), AppLocalized("Queued"))
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("running"), AppLocalized("Running"))
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("failed"), AppLocalized("Failed"))
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("unknown"), AppLocalized("Status unknown"))
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("succeeded"), AppLocalized("Completed"))
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel("cancelled"), AppLocalized("Cancelled"))
        let cancelledStep = makeStep(id: "s1234567", sequence: 1, kind: "tool", status: "cancelled",
                                     title: "Run command", summary: "", createdAt: "2026-11-04T00:00:01Z")
        XCTAssertEqual(MIFTaskPresentation.stepMarker(cancelledStep), .cancelled)
        XCTAssertEqual(MIFTaskPresentation.agentStatusLabel("idle"), AppLocalized("Idle"))
        XCTAssertEqual(MIFTaskPresentation.agentStatusLabel("future_status"), AppLocalized("Status unknown"))
    }

    func testToolStepsUseReadableNamesAndKeepTheirRealStatuses() throws {
        let tool = makeStep(id: "s1234567", sequence: 1, kind: "tool", status: "failed",
            title: "Run cloud dsh tool: morde_web_search",
            summary: "Checking current authorization, budget, and Host control.", createdAt: "2026-11-04T00:00:01Z")
        XCTAssertEqual(MIFTaskPresentation.stepDescription(tool), "\(AppLocalized("Search the web")) · \(AppLocalized("Failed"))")
        XCTAssertEqual(tool.status, "failed")
        let event = try makeEvent(sequence: 1, type: "task.step",
            payload: #"{"kind":"tool","title":"Run cloud dsh tool: morde_web_search","status":"failed","summary":"Checking current authorization, budget, and Host control."}"#)
        XCTAssertEqual(event.display?.title, AppLocalized("Search the web"))
        XCTAssertEqual(event.display?.summary, AppLocalized("Failed"))
        XCTAssertEqual(event.status, "failed")
    }

    func testAgentActivitySeparatesToolWaitFromApprovalAndPreservesUnknownEnums() throws {
        XCTAssertEqual(MIFTaskPresentation.agentActivityLabel(phase: "tool", state: "waiting"),
                       "\(AppLocalized("Tool")) · \(AppLocalized("Waiting for response"))")
        XCTAssertEqual(MIFTaskPresentation.agentActivityLabel(phase: "future_phase", state: "waiting"),
                       "\(AppLocalized("Status unknown")) · \(AppLocalized("Waiting for response"))")
        XCTAssertEqual(MIFTaskPresentation.agentActivityLabel(phase: "model", state: "future_state"),
                       "\(AppLocalized("Model")) · \(AppLocalized("Status unknown"))")
        XCTAssertNil(MIFTaskPresentation.agentActivityLabel(phase: nil, state: nil))

        let activity = try makeEvent(sequence: 1, type: "task.step",
            payload: #"{"kind":"agent_activity","phase":"tool","status":"waiting","activity_id":"internal-activity-123"}"#)
        XCTAssertEqual(activity.display?.title, AppLocalized("Activity"))
        XCTAssertEqual(activity.display?.summary,
                       "\(AppLocalized("Tool")) · \(AppLocalized("Waiting for response"))")
        XCTAssertFalse(activity.display?.summary?.contains("internal-activity-123") == true)

        let approval = try makeEvent(sequence: 2, type: "task.waiting_user",
            payload: #"{"status":"waiting_user"}"#)
        XCTAssertEqual(approval.display?.title, AppLocalized("Waiting for your action"))
        XCTAssertNotEqual(activity.display?.summary, approval.display?.title)
    }

    func testStartedProgressIsVisibleWithoutClaimingTheTaskFinished() throws {
        let step = makeStep(id: "s1234567", sequence: 1, kind: "progress", status: "succeeded",
            title: "开始处理", summary: "正在处理你的请求。", createdAt: "2026-11-04T00:00:01Z")
        XCTAssertEqual(MIFTaskPresentation.visibleSteps([step]).map(\.id), [step.id])
        XCTAssertEqual(MIFTaskPresentation.stepStatusLabel(step.status, kind: step.kind, title: step.title),
                       AppLocalized("Task started"))
        XCTAssertEqual(step.status, "succeeded")
        let event = try makeEvent(sequence: 1, type: "task.step",
            payload: #"{"kind":"progress","title":"开始处理","status":"succeeded","summary":"正在处理你的请求。"}"#)
        XCTAssertEqual(event.display?.title, AppLocalized("Starting the task"))
        XCTAssertEqual(event.display?.summary, "\(AppLocalized("Task started")) · \(AppLocalized("Processing your request."))")
        XCTAssertEqual(event.status, "succeeded")
    }

    func testProjectRecoveryWaitExplainsTheFailureInTaskAndEvent() throws {
        let json = #"{"id":"q1234567","conversation_id":"c1234567","objective":"demo","status":"waiting_user","waiting_reason":"project_recovery_unavailable","step_count":0,"completed_step_count":0,"updated_at":"2026-11-04T00:00:00Z"}"#
        let task = try JSONDecoder().decode(MordeTask.self, from: Data(json.utf8))
        let explanation = "原项目权限/上下文变化，未安全恢复，请重新发送。"
        XCTAssertEqual(task.statusLabel, explanation)
        XCTAssertEqual(MIFTaskPresentation.headerMood(for: task), .waiting)

        let event = try makeEvent(sequence: 1, type: "task.waiting_user",
            payload: #"{"status":"waiting_user","reason":"project_recovery_unavailable"}"#)
        XCTAssertEqual(event.display?.summary, explanation)
        XCTAssertEqual(event.status, "waiting_user")
        XCTAssertEqual(MIFTaskPresentation.eventChainMarker(eventStatus: event.status, taskStatus: task.status,
                                                             index: 0, rowCount: 1), .current)

        let statusEvent = try makeEvent(sequence: 2, type: "task.status",
            payload: #"{"status":"waiting_user","reason":"project_recovery_unavailable"}"#)
        XCTAssertEqual(statusEvent.display?.summary, explanation)
    }

    func testTaskListDetailUsesServerStepCountsAndKeepsCurrentDetail() {
        let running = makeStep(id: "s2345678", sequence: 2, kind: "agent", status: "running",
                               title: "Second", summary: "Deploying", createdAt: "2026-11-04T00:00:02Z")
        let budget = makeStep(id: "s3456789", sequence: 3, kind: "budget", status: "succeeded",
                              title: "Private budget", summary: "Private usage detail",
                              createdAt: "2026-11-04T00:00:03Z")
        let completed = makeStep(id: "s1234567", sequence: 1, kind: "agent", status: "succeeded",
                                 title: "First", summary: "Finished", createdAt: "2026-11-04T00:00:01Z")
        let task = makeTask(id: "q1234567", status: "running", currentStep: "Deploying", stepCount: 2,
                            completedStepCount: 1,
                            steps: [running, budget, completed])

        let detail = MIFTaskPresentation.taskListDetail(task)

        XCTAssertEqual(detail, String(format: AppLocalized("%1$d steps · %2$d done"), 2, 1) + " · Deploying")
        XCTAssertFalse(detail?.localizedCaseInsensitiveContains("budget") == true)
    }

    func testTaskListDetailDoesNotInferCountsFromSteps() {
        let currentStep = makeTask(id: "q1234567", status: "running", currentStep: "Checking")
        let result = makeTask(id: "q2345678", status: "completed", result: "Delivered")
        let completedWithStaleStep = makeTask(id: "q4567890", status: "completed",
                                              currentStep: "Old step", result: "Delivered")
        let budget = makeStep(id: "s3456789", sequence: 1, kind: "budget", status: "succeeded",
                              title: "Private budget", summary: "Private usage detail",
                              createdAt: "2026-11-04T00:00:01Z")
        let hiddenBudget = makeTask(id: "q3456789", status: "completed", stepCount: 0,
                                    completedStepCount: 0, steps: [budget])
        let serverReported = makeTask(id: "q5678901", status: "running", stepCount: 7,
                                      completedStepCount: 3, steps: [])

        XCTAssertEqual(MIFTaskPresentation.taskListDetail(currentStep), "Checking")
        XCTAssertEqual(MIFTaskPresentation.taskListDetail(result), "Delivered")
        XCTAssertEqual(MIFTaskPresentation.taskListDetail(completedWithStaleStep), "Delivered")
        XCTAssertNil(MIFTaskPresentation.taskListDetail(hiddenBudget))
        XCTAssertEqual(MIFTaskPresentation.taskListDetail(serverReported),
                       String(format: AppLocalized("%1$d steps · %2$d done"), 7, 3))
    }

    func testTimelineRowsSortDeduplicateAndSkipUndisplayableEvents() throws {
        let later = try makeEvent(sequence: 2, type: "task.status", payload: #"{"status":"running"}"#)
        let first = try makeEvent(sequence: 1, type: "task.status", payload: #"{"status":"queued"}"#)
        let duplicate = try makeEvent(sequence: 1, type: "task.status", payload: #"{"status":"completed"}"#)
        let budget = try makeEvent(sequence: 3, type: "task.step",
                                   payload: #"{"kind":"budget","title":"Private usage","summary":"Hidden"}"#)

        let rows = MIFTaskPresentation.timelineRows([later, duplicate, budget, first])

        XCTAssertEqual(rows.map(\.sequence), [1, 2])
        XCTAssertEqual(rows.map(\.id), ["event:1", "event:2"])
    }

    func testEmptyTimelineDistinguishesLoadingKnownEmptyAndUnconfirmed() {
        XCTAssertEqual(MIFTaskPresentation.timelineEmptyState(isLoading: true, noHistory: false), .loading)
        XCTAssertEqual(MIFTaskPresentation.timelineEmptyState(isLoading: false, noHistory: true), .noHistory)
        XCTAssertEqual(MIFTaskPresentation.timelineEmptyState(isLoading: false, noHistory: false), .unconfirmed)
    }

    func testTimelineMarkersReflectOnlyTheActualLatestTaskState() {
        XCTAssertEqual(MIFTaskPresentation.timelineMarker(taskStatus: "running", index: 0, rowCount: 2), .completed)
        XCTAssertEqual(MIFTaskPresentation.timelineMarker(taskStatus: "running", index: 1, rowCount: 2), .current)
        XCTAssertEqual(MIFTaskPresentation.timelineMarker(taskStatus: "failed", index: 0, rowCount: 1), .failed)
        XCTAssertEqual(MIFTaskPresentation.timelineMarker(taskStatus: "completed", index: 0, rowCount: 1), .completed)
        XCTAssertEqual(MIFTaskPresentation.timelineMarker(taskStatus: "future_status", index: 0, rowCount: 1), .unconfirmed)
    }

    func testEventMarkersDoNotClaimUnknownStatusesCompleted() {
        XCTAssertEqual(MIFTaskPresentation.eventChainMarker(eventStatus: "future_status", taskStatus: "completed",
                                                             index: 0, rowCount: 2), .unconfirmed)
        XCTAssertEqual(MIFTaskPresentation.eventChainMarker(eventStatus: "cancelled", taskStatus: "completed",
                                                             index: 0, rowCount: 2), .cancelled)
        XCTAssertEqual(MIFTaskPresentation.timelineMarker(taskStatus: "cancelled", index: 0, rowCount: 1), .cancelled)
        XCTAssertEqual(MIFTaskPresentation.timelineMarkerLabel(.cancelled), AppLocalized("Cancelled"))
        XCTAssertEqual(MIFTaskPresentation.eventChainMarker(eventStatus: "failed", taskStatus: "running",
                                                             index: 0, rowCount: 2), .failed)
        XCTAssertEqual(MIFTaskPresentation.eventChainMarker(eventStatus: "waiting_user", taskStatus: "running",
                                                             index: 1, rowCount: 2), .current)
    }

    private func makeStep(id: String, sequence: Int, kind: String, status: String,
                          title: String, summary: String, createdAt: String) -> MordeTask.Step {
        MordeTask.Step(id: id, sequence: sequence, kind: kind, status: status,
                       title: title, summary: summary, created_at: createdAt,
                       agent_id: nil, task_revision: nil, tool_name: nil, phase: nil,
                       detail_state: nil, truncated: nil, retryable: nil, retry_after_at: nil, attempt: nil,
                       failure_reason: nil, retry_of_step_id: nil)
    }

    private func makeTask(id: String, status: String, objective: String = "Synthetic task", batchItems: [MordeBatchItem]? = nil,
                          currentStep: String? = nil, result: String? = nil,
                          stepCount: Int64 = 0, completedStepCount: Int64 = 0,
                          waitingReason: String? = nil, steps: [MordeTask.Step]? = nil) -> MordeTask {
        // nanoMuse: model_id has no memberwise default, so fixture tasks provide nil explicitly.
        MordeTask(owner_id: nil, initiator_id: nil, id: id, conversation_id: "c1234567", host_id: nil,
                  execution_location: "server", model_id: nil, queue_priority: nil, attention: nil,
                  workspace_id: nil, input_revision: nil,
                  objective: objective, display_title: nil, status: status, conversation_target: nil, event_sequence: 1,
                  plan_event_sequence: nil,
                  current_revision: nil, desired_revision: nil, current_revision_started: nil,
                  result: result, result_message_pending: nil,
                  result_message_published: nil,
                  outcome: nil,
                  current_step: currentStep, waiting_reason: waitingReason, stop_request: nil, external_wait: nil,
                  step_count: stepCount, completed_step_count: completedStepCount,
                  budget: nil, usage: nil, billing: nil, pending_request: nil,
                  clarification_request: nil, batch_items: batchItems, dependencies: nil,
                  child_jobs: nil, result_review: nil, validation: nil, plan: nil,
                  requirement_rebase_review: nil,
                  steps: steps, agents: nil, artifacts: nil,
                  updated_at: "2026-11-04T00:00:00Z", assistant_message: nil)
    }

    private func makeArtifact(id: String, verified: Bool = true, workspaceID: String? = "wabc1234",
                              workspaceRevision: Int64? = 3, path: String? = "reports/output.docx",
                              sizeBytes: Int64? = 23, sha256: String? = String(repeating: "a", count: 64)) -> MordeTask.Artifact {
        MordeTask.Artifact(id: id, label: "Output.docx", media_type: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
                           verified: verified, workspace_id: workspaceID, workspace_revision: workspaceRevision,
                           path: path, size_bytes: sizeBytes, sha256: sha256,
                           created_at: "2026-11-04T00:00:00Z")
    }

    private func makeEvent(sequence: Int64, type: String, payload: String) throws -> MordeTaskTimelineEvent {
        let json = """
        {"task_id":"q1234567","sequence":\(sequence),"type":"\(type)","created_at":"2026-11-04T00:00:00Z","payload":\(payload)}
        """
        return try JSONDecoder().decode(MordeTaskTimelineEvent.self, from: Data(json.utf8))
    }
}
