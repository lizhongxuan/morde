import SwiftUI
import UIKit

struct MordeResultReadViewportPreferenceKey: PreferenceKey {
    static var defaultValue = CGRect.zero
    static func reduce(value: inout CGRect, nextValue: () -> CGRect) { value = nextValue() }
}

struct MordeTaskResultConfirmationItem: Hashable, Identifiable {
    let receipt: MordeConversationFinalReceipt
    let title: String
    let confirmed: Bool

    var id: String { "\(receipt.taskID):\(receipt.revision):\(receipt.messageID)" }
}

struct MordeTaskResultReadReceiptProbe: View {
    let frame: CGRect
    let viewport: CGRect
    let receipts: [MordeConversationFinalReceipt]
    let onRead: (MordeConversationFinalReceipt) async -> Void
    @State private var latestFrame = CGRect.zero
    @State private var latestViewport = CGRect.zero

    private var visible: Bool {
        guard frame.width > 0, frame.height > 0, viewport.width > 0, viewport.height > 0 else { return false }
        let visibleFrame = frame.intersection(viewport).intersection(UIScreen.main.bounds)
        guard !visibleFrame.isNull else { return false }
        return visibleFrame.width >= min(frame.width, 320) * 0.55 &&
            visibleFrame.height >= min(frame.height, 240) * 0.55
    }

    private var taskKey: String {
        let receiptKeys = receipts.map { "\($0.taskID):\($0.revision):\($0.messageID)" }.joined(separator: ",")
        return "\(visible)|\(receiptKeys)"
    }

    var body: some View {
        Color.clear
            .frame(width: 1, height: 1)
            .onChange(of: frame) { latestFrame = $0 }
            .onChange(of: viewport) { latestViewport = $0 }
            .task(id: taskKey) {
                guard visible, !receipts.isEmpty else { return }
                do { try await Task.sleep(nanoseconds: 1_200_000_000) } catch { return }
                let currentFrame = latestFrame == .zero ? frame : latestFrame
                let currentViewport = latestViewport == .zero ? viewport : latestViewport
                guard Self.isReadable(currentFrame, inside: currentViewport),
                      UIApplication.shared.applicationState == .active else { return }
                for receipt in receipts { await onRead(receipt) }
            }
            .accessibilityHidden(true)
    }

    private static func isReadable(_ frame: CGRect, inside viewport: CGRect) -> Bool {
        guard frame.width > 0, frame.height > 0, viewport.width > 0, viewport.height > 0 else { return false }
        let visibleFrame = frame.intersection(viewport).intersection(UIScreen.main.bounds)
        guard !visibleFrame.isNull else { return false }
        return visibleFrame.width >= min(frame.width, 320) * 0.55 &&
            visibleFrame.height >= min(frame.height, 240) * 0.55
    }
}

struct MordeTaskResultConfirmationRow: Identifiable {
    let id: String
    let taskID: String
    let title: String
    let confirmed: Bool
    let onConfirm: () async throws -> Void
}

struct MordeTaskResultConfirmationCards: View {
    let rows: [MordeTaskResultConfirmationRow]
    @State private var confirmingRowID: String?
    @State private var confirmedRowIDs = Set<String>()
    @State private var errorMessage: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("确认只表示你已收到结果，不代表结果已通过验收。")
                .font(.caption)
                .foregroundStyle(NanoMuseTones.secondaryText)
            ForEach(rows) { row in
                HStack(spacing: 8) {
                    if rows.count > 1 {
                        Text(row.title.isEmpty ? "任务" : row.title)
                            .font(.caption)
                            .lineLimit(2)
                    }
                    if row.confirmed || confirmedRowIDs.contains(row.id) {
                        Label("已确认收到", systemImage: "checkmark.circle.fill")
                            .font(.caption.weight(.medium))
                            .foregroundStyle(NanoMuseTones.secondaryText)
                            .accessibilityIdentifier("morde.chat.task-result.confirmed.\(row.taskID)")
                    } else {
                        Button {
                            confirmingRowID = row.id
                            errorMessage = nil
                            Task {
                                do {
                                    try await row.onConfirm()
                                    confirmedRowIDs.insert(row.id)
                                } catch {
                                    errorMessage = "暂时无法记录确认，请重试。"
                                }
                                confirmingRowID = nil
                            }
                        } label: {
                            if confirmingRowID == row.id {
                                ProgressView().controlSize(.small)
                            } else {
                                Text("确认收到结果")
                            }
                        }
                        .buttonStyle(.bordered)
                        .disabled(confirmingRowID != nil)
                        .accessibilityIdentifier("morde.chat.task-result.confirm.\(row.taskID)")
                    }
                }
            }
            if let errorMessage {
                Text(errorMessage)
                    .font(.caption)
                    .foregroundStyle(NanoMuseTones.dangerInk)
                    .accessibilityIdentifier("morde.chat.task-result.confirm.error")
            }
        }
        .padding(.leading, 48)
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}
