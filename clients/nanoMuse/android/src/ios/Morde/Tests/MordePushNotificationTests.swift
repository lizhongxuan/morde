import XCTest
@testable import MordeTaskPolicies

final class MordePushNotificationTests: XCTestCase {
    private let instance = "83a35782-f131-4f47-af82-64d6ae979249"

    private func reference(_ id: String = "n1234567", account: String = "u1234567",
                           instance: String? = nil) -> MordePushNotificationReference? {
        MordePushNotificationReference(userInfo: [
            "morde_notification_id": id,
            "morde_account_id": account,
            "morde_service_instance_id": instance ?? self.instance
        ])
    }

    func testTapRequiresExactOpaqueEventAccountAndService() throws {
        XCTAssertNil(reference("n1234567/../q1234567"))
        XCTAssertNil(reference("n1234567\n"))
        XCTAssertNil(reference(account: "q1234567"))
        XCTAssertNil(reference(instance: "https://not-an-instance.example"))
        XCTAssertNil(MordePushNotificationReference(userInfo: ["morde_notification_id": "n1234567"]))
        let message = try XCTUnwrap(reference(instance: instance.uppercased()))
        let same = try XCTUnwrap(MordeClientDataScope(serviceOrigin: "https://portal.example", serviceInstanceID: instance,
                                                      accountID: "u1234567", installationID: "morde-installation"))
        let anotherAccount = try XCTUnwrap(MordeClientDataScope(serviceOrigin: "https://portal.example", serviceInstanceID: instance,
                                                                accountID: "u1234568", installationID: "morde-installation"))
        let anotherService = try XCTUnwrap(MordeClientDataScope(serviceOrigin: "https://portal.example",
            serviceInstanceID: "30c3a6a9-7fae-4802-9bf1-ffc67224cc94", accountID: "u1234567", installationID: "morde-installation"))
        XCTAssertTrue(message.matches(same))
        XCTAssertFalse(message.matches(anotherAccount))
        XCTAssertFalse(message.matches(anotherService))
    }

    func testRevisionsRejectMissingOldOrPendingDesired() {
        XCTAssertTrue(MordePushNotificationReference.validRevision(notification: 4, current: 4, desired: 4))
        XCTAssertTrue(MordePushNotificationReference.validRevision(notification: 0, current: 0, desired: 0))
        XCTAssertFalse(MordePushNotificationReference.validRevision(notification: nil, current: 4, desired: 4))
        XCTAssertFalse(MordePushNotificationReference.validRevision(notification: 3, current: 4, desired: 4))
        XCTAssertFalse(MordePushNotificationReference.validRevision(notification: 4, current: 4, desired: 5))
        XCTAssertFalse(MordePushNotificationReference.validRevision(notification: 4, current: 4, desired: nil))
        XCTAssertFalse(MordePushNotificationReference.validRevision(notification: -1, current: -1, desired: -1))
    }

    func testForegroundDedupIsBoundedAndScopesSameIDSeparately() throws {
        var entries = MordePushRecentEvents(limit: 2)
        let first = try XCTUnwrap(reference())
        let otherAccount = try XCTUnwrap(reference(account: "u1234568"))
        let later = try XCTUnwrap(reference("n1234568"))
        XCTAssertTrue(entries.insert(first))
        XCTAssertFalse(entries.insert(first))
        XCTAssertTrue(entries.insert(otherAccount))
        XCTAssertTrue(entries.insert(later))
        XCTAssertTrue(entries.insert(first))
    }

    func testRegistrationUsesAPNsSigningEnvironmentAndOpaqueVariableLengthToken() {
        XCTAssertEqual(MordePushNotificationReference.environment(signingValue: "development"), "sandbox")
        XCTAssertEqual(MordePushNotificationReference.environment(signingValue: "production"), "production")
        XCTAssertNil(MordePushNotificationReference.environment(signingValue: nil))
        XCTAssertNil(MordePushNotificationReference.environment(signingValue: ""))
        XCTAssertNil(MordePushNotificationReference.hexToken(Data(repeating: 0xaa, count: 31)))
        XCTAssertEqual(MordePushNotificationReference.hexToken(Data(repeating: 0x0a, count: 32)),
                       String(repeating: "0a", count: 32))
        XCTAssertEqual(MordePushNotificationReference.hexToken(Data(repeating: 0xbb, count: 256))?.count, 512)
        XCTAssertNil(MordePushNotificationReference.hexToken(Data(repeating: 0xaa, count: 257)))
    }
}
