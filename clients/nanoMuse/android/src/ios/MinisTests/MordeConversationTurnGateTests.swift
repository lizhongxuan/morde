import XCTest
@testable import MordeTaskPolicies

final class MordeConversationTurnGateTests: XCTestCase {
    func testPersonalAndProjectRoutesUseExactConversationMessageIdentity() {
        XCTAssertEqual(MordeConversationTurnGatePolicy.listPath(projectID: nil,
            conversationID: "c1234567", messageID: "m1234567"),
            "/api/conversations/c1234567/messages/m1234567/turn-gates")
        XCTAssertEqual(MordeConversationTurnGatePolicy.responsePath(projectID: "j1234567",
            conversationID: "c1234567", messageID: "m1234567", gateID: "r1234567"),
            "/api/projects/j1234567/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses")
        XCTAssertNil(MordeConversationTurnGatePolicy.listPath(projectID: nil,
            conversationID: "c1234567/other", messageID: "m1234567"))
        XCTAssertNil(MordeConversationTurnGatePolicy.responsePath(projectID: nil,
            conversationID: "c1234567", messageID: "m1234567", gateID: "not-a-gate"))
    }

    func testOnlyPendingClarificationsAreAnswerableAndApprovalIsNotProjected() throws {
        let data = Data(#"{"items":[{"gate_id":"r1234567","version":2,"kind":"clarification","status":"pending","question":"Which workspace should I use?"},{"gate_id":"r2345678","version":1,"kind":"approval","status":"pending","approval":{"object":"Computer","content":"Click","impact":"Changes the page"}}]}"#.utf8)
        let page = try JSONDecoder().decode(MordeConversationTurnGatePage.self, from: data)
        let gates = try XCTUnwrap(MordeConversationTurnGatePolicy.validatedClarifications(page.items))
        XCTAssertEqual(gates.map(\.gate_id), ["r1234567"])
        XCTAssertTrue(MordeConversationTurnGatePolicy.canSubmitAnswer("workspace-a", for: gates[0]))
        XCTAssertFalse(MordeConversationTurnGatePolicy.canSubmitAnswer("  ", for: gates[0]))
        XCTAssertFalse(MordeConversationTurnGatePolicy.canSubmitAnswer("answer", for: gates[0].markedAnswered()))
        XCTAssertEqual(gates[0].question, "Which workspace should I use?")
    }

    func testInvalidOrDuplicateClarificationCannotRender() {
        let valid = MordeConversationTurnGate(gate_id: "r1234567", version: 1,
            kind: "clarification", status: "pending", question: "Need one detail")
        let emptyQuestion = MordeConversationTurnGate(gate_id: "r2345678", version: 1,
            kind: "clarification", status: "pending", question: "  ")
        XCTAssertNil(MordeConversationTurnGatePolicy.validatedClarifications([valid, emptyQuestion]))
        XCTAssertNil(MordeConversationTurnGatePolicy.validatedClarifications([valid, valid]))
        XCTAssertFalse(MordeConversationTurnGatePolicy.isPendingClarification(
            MordeConversationTurnGate(gate_id: "r3456789", version: 1,
                kind: "clarification", status: "pending", question: String(repeating: "x", count: 4097))))
    }

    func testGateIsAttachedOnlyToAcceptedWaitingUserMessageFromCurrentActor() {
        let message = MordeClientMessage(id: "m1234567", conversation_id: "c1234567",
            role: "user", content: "Please do this", routing_status: "waiting_user",
            actor_id: "u1234567")
        XCTAssertTrue(MordeConversationTurnGatePolicy.isEligibleMessage(message,
            conversationID: "c1234567", currentActorID: "u1234567"))
        XCTAssertFalse(MordeConversationTurnGatePolicy.isEligibleMessage(message,
            conversationID: "c7654321", currentActorID: "u1234567"))
        XCTAssertFalse(MordeConversationTurnGatePolicy.isEligibleMessage(message,
            conversationID: "c1234567", currentActorID: "u7654321"))
        let local = MordeClientMessage(id: "m2345678", conversation_id: "c1234567",
            role: "user", content: "Not accepted", routing_status: "waiting_user",
            local_send_status: "queued", actor_id: "u1234567")
        XCTAssertFalse(MordeConversationTurnGatePolicy.isEligibleMessage(local,
            conversationID: "c1234567", currentActorID: "u1234567"))
    }
}
