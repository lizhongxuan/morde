import Combine
import SwiftUI
import UIKit
import UserNotifications

extension Bundle {
    var languageBundle: Bundle? { nil }
}

@MainActor final class MordePushBridge: ObservableObject {
    static let shared = MordePushBridge()
    @Published private(set) var registration: Data?
    @Published private(set) var registrationFailed = false
    @Published private(set) var tap: MordePushNotificationReference?
    @Published private(set) var foreground: MordePushNotificationReference?
    private var presented = MordePushRecentEvents()

    func registered(_ token: Data) {
        registrationFailed = false
        registration = token
    }

    func failed() { registrationFailed = true }

    func received(_ reference: MordePushNotificationReference, tapped: Bool) {
        if tapped {
            tap = reference
        } else if presented.insert(reference) {
            foreground = reference
        }
    }

    func consumeTap(_ reference: MordePushNotificationReference) {
        if tap == reference { tap = nil }
    }
}

final class MordePushAppDelegate: NSObject, UIApplicationDelegate, UNUserNotificationCenterDelegate {
    func application(_ application: UIApplication,
                     didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil) -> Bool {
        UNUserNotificationCenter.current().delegate = self
        return true
    }

    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken token: Data) {
        Task { @MainActor in MordePushBridge.shared.registered(token) }
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        Task { @MainActor in MordePushBridge.shared.failed() }
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification,
                                            withCompletionHandler complete: @escaping (UNNotificationPresentationOptions) -> Void) {
        // The active app already has its own notification/chat surface. Malformed payloads stay silent too.
        if let reference = MordePushNotificationReference(userInfo: notification.request.content.userInfo) {
            Task { @MainActor in MordePushBridge.shared.received(reference, tapped: false) }
        }
        complete([])
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                            withCompletionHandler complete: @escaping () -> Void) {
        if response.actionIdentifier == UNNotificationDefaultActionIdentifier,
           let reference = MordePushNotificationReference(userInfo: response.notification.request.content.userInfo) {
            Task { @MainActor in MordePushBridge.shared.received(reference, tapped: true) }
        }
        complete()
    }
}

@main struct MordeApp: App {
    @UIApplicationDelegateAdaptor(MordePushAppDelegate.self) private var pushDelegate
    var body: some Scene {
        WindowGroup { MordeEmbeddedView() }
    }
}
