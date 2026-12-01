import SwiftUI
import UIKit

enum MIFConversationToolActivityPresentation {
    static func label(_ activity: MordeMessageToolActivity) -> String {
        let action = activity.tool == "web_search" ? AppLocalized("Web search") : AppLocalized("Web read")
        return "\(action) · \(MIFTaskPresentation.stepStatusLabel(activity.status))"
    }
}

struct MIFConversationToolActivityView: View {
    let activity: MordeMessageToolActivity

    var body: some View {
        if activity.isSupported {
            Text(verbatim: MIFConversationToolActivityPresentation.label(activity))
                .font(.caption)
                .foregroundStyle(NanoMuseTones.secondaryText)
                .accessibilityIdentifier("morde.chat.message.tool-activity")
        }
    }
}

private struct MIFTaskFileFetchPreview: Identifiable {
    let id = UUID()
    let url: URL
}

enum MIFTaskPageRules {
    static func merge(current: [MordeTask], incoming: [MordeTask]) -> [MordeTask] {
        var merged: [MordeTask] = []
        var indexByID: [String: Int] = [:]
        for task in current + incoming {
            if let index = indexByID[task.id] {
                merged[index] = task
            } else {
                indexByID[task.id] = merged.count
                merged.append(task)
            }
        }
        return merged
    }

    static func canLoadMore(cursor: String?, isLoading: Bool) -> Bool {
        !isLoading && cursor.map { !$0.isEmpty } == true
    }

    static func hasValidNextCursor(requested: String?, returned: String?) -> Bool {
        guard let returned else { return true }
        return !returned.isEmpty && returned != requested
    }

    static func isFinalEmptyPage(itemCount: Int, didLoadInitial: Bool, nextCursor: String?) -> Bool {
        itemCount == 0 && didLoadInitial && nextCursor == nil
    }
}

enum MIFTaskDynamicsPresentation {
    static let pageSize = 5

    static func isExecuting(_ status: String) -> Bool { status == "running" || status == "cancelling" }

    static func isUnresolvedRecovery(_ task: MordeTask) -> Bool {
        task.status == "waiting_user" && task.waiting_reason == "dsh_recovery_unresolved"
    }

    static func statusLabel(_ status: String, waitingReason: String? = nil,
                            stopRequestStatus: String? = nil) -> String {
        let key = status == "running"
            ? "Task executing"
            : MordeTaskStatusPresentation.localizationKey(status: status, waitingReason: waitingReason,
                                                          stopRequestStatus: stopRequestStatus)
        return NSLocalizedString(key, bundle: AppBundle.current, comment: "Task status")
    }

    static func orderedTasks(_ tasks: [MordeTask]) -> [MordeTask] {
        tasks.enumerated().sorted { left, right in
            let leftIsExecuting = isExecuting(left.element.status)
            let rightIsExecuting = isExecuting(right.element.status)
            if leftIsExecuting != rightIsExecuting { return leftIsExecuting }
            return left.offset < right.offset
        }.map(\.element)
    }

    static func title(_ objective: String) -> String {
        var compact = objective.split(whereSeparator: { $0.isWhitespace }).joined(separator: " ")
        compact = compact.replacingOccurrences(of: #"^合成并行任务\s+[A-Z0-9-]+[：:]\s*"#, with: "", options: .regularExpression)
        let phrase = compact.split(whereSeparator: { "。！？!?；;，,：:\n".contains($0) }).first.map(String.init) ?? compact
        let title = phrase.replacingOccurrences(of: #"^(请你|请|帮我|帮忙|麻烦|这是)\s*"#, with: "", options: .regularExpression).trimmingCharacters(in: .whitespacesAndNewlines)
        return MIFTaskDynamicsSafeText.make(title.isEmpty ? AppLocalized("Task") : title, maximumCharacters: 42).value
    }

    static func title(_ task: MordeTask) -> String {
        task.authoredTitle ?? title(task.objective)
    }

    static func latestWorkSummary(_ task: MordeTask) -> String {
        let step = MIFTaskPresentation.visibleSteps(task.steps,
            waitingForRevisionStart: task.isWaitingForRevisionStart)
            .filter { !["model", "plan", "budget"].contains($0.kind) && $0.title != "开始处理" }.last
        let summary = step.flatMap { MordeTaskStepPresentation.summary($0.summary, title: $0.title) }
        let isDiagnostic = summary.map { $0.range(of: #"^(the model request could not be verified|the cloud dsh session completed|the task (failed|was interrupted)|(?:internal|runtime) error\b|traceback\b)"#, options: [.regularExpression, .caseInsensitive]) != nil } ?? false
        let summaryPhrase = summary?.split(whereSeparator: { "。！？!?；;，,：:\n".contains($0) }).first.map(String.init)
        let readableSummary = isDiagnostic ? nil : summaryPhrase.flatMap { $0.isEmpty ? nil : $0 }
        let stepTitle = step.map { MordeTaskStepPresentation.title($0.title) }
        let readableTitle = stepTitle.flatMap { title in
            title.range(of: #"^(the model request|the cloud dsh session|review cloud task recovery)"#,
                        options: [.regularExpression, .caseInsensitive]) == nil ? title : nil
        }
        let currentStepTitle = task.current_step.map(MordeTaskStepPresentation.title)
        let readableCurrentStepTitle = currentStepTitle.flatMap { title in
            title.range(of: #"^(the model request|the cloud dsh session|review cloud task recovery)"#,
                        options: [.regularExpression, .caseInsensitive]) == nil ? title : nil
        }
        let value = readableSummary ?? readableTitle ?? readableCurrentStepTitle
            ?? (task.status == "running" ? AppLocalized("Processing your request.") : AppLocalized("No recorded steps"))
        return MIFTaskDynamicsSafeText.make(value, maximumCharacters: 56).value
    }

    static func lastConfirmedWorkSummary(_ task: MordeTask) -> String? {
        guard let step = task.steps?.filter({
            $0.status == "succeeded" && !["model", "plan", "budget"].contains($0.kind)
        }).max(by: { $0.sequence < $1.sequence }) else { return nil }
        let summary = MIFTaskDynamicsSafeText.make(step.summary.trimmingCharacters(in: .whitespacesAndNewlines),
                                                   maximumCharacters: 56).value
        let diagnostic = #"^(the model request could not be verified|the cloud dsh session completed|the task (failed|was interrupted)|(?:internal|runtime) error\b|traceback\b)"#
        if !summary.isEmpty,
           summary.range(of: diagnostic, options: [.regularExpression, .caseInsensitive]) == nil,
           !summary.lowercased().hasPrefix("the cloud dsh tool completed") {
            return summary
        }
        let title = MIFTaskDynamicsSafeText.make(MordeTaskStepPresentation.title(step.title),
                                                 maximumCharacters: 56).value
        guard title.range(of: diagnostic, options: [.regularExpression, .caseInsensitive]) == nil,
              title.range(of: #"^(?:run cloud dsh (?:tool|mcp tool):|review cloud task recovery)"#,
                          options: [.regularExpression, .caseInsensitive]) == nil else { return nil }
        return title.isEmpty ? nil : title
    }

    static func workItemTitle(_ title: String) -> String {
        let value = MordeTaskStepPresentation.title(title)
        let internalFailure = #"^(the model request could not be verified|the cloud dsh session completed|the task (failed|was interrupted)|(?:internal|runtime) error\b|traceback\b)"#
        return value.range(of: internalFailure, options: [.regularExpression, .caseInsensitive]) == nil
            ? value : AppLocalized("Task failed")
    }

    static func workItemSummary(_ summary: String, title: String) -> String? {
        guard let value = MordeTaskStepPresentation.summary(summary, title: title) else { return nil }
        let internalFailure = #"^(the model request could not be verified|the cloud dsh session completed|the task (failed|was interrupted)|(?:internal|runtime) error\b|traceback\b)"#
        return value.range(of: internalFailure, options: [.regularExpression, .caseInsensitive]) == nil ? value : nil
    }
}

struct MIFTaskDynamicsSafeText: Equatable {
    let value: String
    let truncated: Bool

    static func make(_ source: String, maximumCharacters: Int = 2_000) -> Self {
        var safe = source
        let fieldPattern = #"(?i)([\"']?(?:password|passwd|pwd|secret|token|api[\s_-]?key|authorization|auth[\s_-]?token|credential|credentials|client[\s_-]?secret|private[\s_-]?key|access[\s_-]?key|refresh[\s_-]?token)[\"']?\s*[:=]\s*)(?:\"[^\"]*\"|'[^']*'|[^\s,}\]]+)"#
        if let expression = try? NSRegularExpression(pattern: fieldPattern) {
            let range = NSRange(safe.startIndex..<safe.endIndex, in: safe)
            safe = expression.stringByReplacingMatches(in: safe, range: range, withTemplate: "$1[REDACTED]")
        }
        if let expression = try? NSRegularExpression(pattern: #"(?i)\bBearer\s+[^\s,}\]]+"#) {
            let range = NSRange(safe.startIndex..<safe.endIndex, in: safe)
            safe = expression.stringByReplacingMatches(in: safe, range: range, withTemplate: "Bearer [REDACTED]")
        }

        let limit = max(0, maximumCharacters)
        guard safe.count > limit else { return Self(value: safe, truncated: false) }
        guard limit > 0 else { return Self(value: "…", truncated: true) }
        return Self(value: String(safe.prefix(limit - 1)) + "…", truncated: true)
    }
}

struct MIFTaskExecutionOutputDisclosure: Equatable {
    let fullText: String
    let preview: String
    let truncated: Bool

    static let maximumBytes = 64 * 1024
    static let previewCharacters = 2_000

    static func make(_ source: String) -> Self {
        let safe = MIFTaskDynamicsSafeText.make(source, maximumCharacters: maximumBytes)
        var result = String.UnicodeScalarView()
        var byteCount = 0
        var byteTruncated = false
        for scalar in safe.value.unicodeScalars {
            let scalarBytes = scalar.utf8.count
            guard byteCount + scalarBytes <= maximumBytes else {
                byteTruncated = true
                break
            }
            result.append(scalar)
            byteCount += scalarBytes
        }
        let full = String(result)
        let preview = MIFTaskDynamicsSafeText.make(full, maximumCharacters: previewCharacters)
        return Self(fullText: full, preview: preview.value, truncated: safe.truncated || byteTruncated)
    }

    static func isAvailable(detailState: String, stepStatus: String, output: String?) -> Bool {
        detailState == "available" && ["succeeded", "failed"].contains(stepStatus) && output != nil
    }
}

enum MIFTaskActionKind: String {
    case pause
    case resume
    case cancel
    case retryBatchItem
}

struct MIFTaskActionOption: Identifiable {
    let id: String
    let kind: MIFTaskActionKind
    let title: String
    let action: MordeTaskPageAction
}

enum MIFTaskActionRules {
    static func options(for task: MordeTask) -> [MIFTaskActionOption] {
        switch task.status {
        case "queued", "running":
            return [
                MIFTaskActionOption(id: "pause", kind: .pause, title: AppLocalized("Pause"),
                                    action: .pause(expectedStatus: task.status)),
                MIFTaskActionOption(id: "cancel", kind: .cancel, title: AppLocalized("Cancel task"),
                                    action: .cancel(expectedStatus: task.status)),
            ]
        case "paused":
            return [
                MIFTaskActionOption(id: "resume", kind: .resume, title: AppLocalized("Resume"),
                                    action: .resume),
                MIFTaskActionOption(id: "cancel", kind: .cancel, title: AppLocalized("Cancel task"),
                                    action: .cancel(expectedStatus: task.status)),
            ]
        case "waiting_user":
            return [
                MIFTaskActionOption(id: "cancel", kind: .cancel, title: AppLocalized("Cancel task"),
                                    action: .cancel(expectedStatus: task.status)),
            ]
        // nanoMuse: Resolve dynamic labels through catalog format keys, not runtime-built lookup keys.
        case "failed":
            return (task.batch_items ?? []).filter {
                canRetryMordeBatchItem(taskStatus: task.status, itemStatus: $0.status)
            }.map {
                MIFTaskActionOption(id: "retry:\($0.id)", kind: .retryBatchItem,
                                    title: String(format: AppLocalized("Retry batch item: %@"), $0.key),
                                    action: .retryBatchItem(id: $0.id))
            }
        default:
            return []
        }
    }
}

enum MIFTaskValidationState: Equatable {
    case pending
    case pass
    case passWithNotes
    case fail
    case unknown

    init(serverValue: String?) {
        switch serverValue {
        case nil, .some("pending"): self = .pending
        case .some("PASS"): self = .pass
        case .some("PASS+NOTES"): self = .passWithNotes
        case .some("FAIL"): self = .fail
        default: self = .unknown
        }
    }
}

enum MIFTaskValidationPresentation {
    static func state(for validation: MordeTask.Validation?) -> MIFTaskValidationState {
        MIFTaskValidationState(serverValue: validation?.state)
    }

    static func label(for validation: MordeTask.Validation?) -> String {
        switch state(for: validation) {
        case .pending: AppLocalized("Pending verification")
        case .pass: AppLocalized("PASS")
        case .passWithNotes: AppLocalized("PASS+NOTES")
        case .fail: AppLocalized("FAIL")
        case .unknown: AppLocalized("Status unknown")
        }
    }

    static func explanation(for validation: MordeTask.Validation?) -> String {
        switch state(for: validation) {
        case .pending: AppLocalized("Validation is pending independent review.")
        case .pass: AppLocalized("Required checks passed with supporting evidence.")
        case .passWithNotes: AppLocalized("Required checks passed with non-blocking notes.")
        case .fail: AppLocalized("Validation did not pass. Review the blocking checks.")
        case .unknown: AppLocalized("Validation status is unknown and cannot be treated as passed.")
        }
    }

    static func foregroundColor(for state: MIFTaskValidationState) -> Color {
        switch state {
        case .pending: NanoMuseTones.warning
        case .pass: NanoMuseTones.successInk
        case .passWithNotes: NanoMuseTones.actionText
        case .fail: NanoMuseTones.dangerInk
        case .unknown: NanoMuseTones.secondaryText
        }
    }

    static func backgroundColor(for state: MIFTaskValidationState) -> Color {
        switch state {
        case .pending: NanoMuseTones.warningFill
        case .pass: NanoMuseTones.successFill
        case .passWithNotes: NanoMuseTones.brandSoft
        case .fail: NanoMuseTones.dangerFill
        case .unknown: NanoMuseTones.side
        }
    }
}

enum MIFTaskPresentation {
    static func headerMood(for task: MordeTask?) -> NanoMuseMood {
        switch task?.status {
        case "queued", "running", "pausing", "cancelling": .working
        case "waiting_user", "paused": .waiting
        case "completed": .happy
        case "failed": .error
        default: .idle
        }
    }

    static func visibleSteps(_ steps: [MordeTask.Step]?, waitingForRevisionStart: Bool = false) -> [MordeTask.Step] {
        (steps ?? []).filter {
            $0.kind != "budget" && !(waitingForRevisionStart && $0.kind == "progress" && $0.title == "开始处理")
        }.sorted { $0.sequence < $1.sequence }
    }

    static func currentPlan(_ task: MordeTask) -> MordeTask.Plan? {
        guard let plan = task.plan, plan.task_revision == task.current_revision else { return nil }
        return plan
    }

    static func currentBilling(_ task: MordeTask) -> MordeTask.Billing? {
        guard let billing = task.billing, billing.model_calls >= 0 else { return nil }
        var calls: Int64 = 0
        for cost in billing.costs {
            guard cost.calls > 0, cost.reserved_micros >= 0,
                  cost.rate_versions.allSatisfy({ $0 > 0 }),
                  cost.rate_versions == cost.rate_versions.sorted(),
                  Set(cost.rate_versions).count == cost.rate_versions.count else { return nil }
            let (nextCalls, overflow) = calls.addingReportingOverflow(cost.calls)
            guard !overflow else { return nil }
            calls = nextCalls
            let validCurrency = cost.currency?.range(of: "^[A-Z]{3}$", options: .regularExpression) != nil
            switch cost.state {
            case "settled":
                guard validCurrency, !cost.rate_versions.isEmpty, let actual = cost.actual_micros, actual >= 0 else { return nil }
            case "estimated":
                guard validCurrency, !cost.rate_versions.isEmpty, cost.reserved_micros > 0, cost.actual_micros == nil else { return nil }
            case "unknown":
                guard cost.actual_micros == nil,
                      cost.currency == nil ? cost.rate_versions.isEmpty && cost.reserved_micros == 0 : validCurrency && !cost.rate_versions.isEmpty && cost.reserved_micros > 0 else { return nil }
            case "byok":
                guard cost.currency == nil, cost.rate_versions.isEmpty, cost.reserved_micros == 0, cost.actual_micros == nil else { return nil }
            default:
                return nil
            }
        }
        return calls == billing.model_calls ? billing : nil
    }

    static func confirmedArtifacts(_ artifacts: [MordeTask.Artifact]?) -> [MordeTask.Artifact] {
        (artifacts ?? []).filter { artifact in
            artifact.verified &&
                artifact.workspace_id?.range(of: "^w[a-z0-9]{7}$", options: .regularExpression) != nil &&
                artifact.workspace_revision.map { $0 >= 0 } == true && artifact.size_bytes.map { $0 >= 0 } == true &&
                artifact.sha256?.range(of: "^[0-9a-f]{64}$", options: .regularExpression) != nil &&
                artifact.path?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false &&
                !artifact.media_type.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    static func agentGroups(_ task: MordeTask, steps: [MordeTask.Step],
                            activities: [MordeTaskActivityItem] = []) -> [MordeTaskAgentActivityGroup] {
        MordeTaskAgentActivityPolicy.groups(agents: task.agents ?? [], steps: steps.map {
            MordeTaskAgentActivityStep(id: $0.id, sequence: Int64($0.sequence),
                                       agentID: $0.agent_id, kind: $0.kind)
        }, activities: activities)
    }

    static func activityTypeLabel(_ type: String) -> String {
        switch type {
        case "plan", "plan_update": AppLocalized("Plan")
        case "reasoning", "thinking", "reasoning_summary": AppLocalized("Thinking")
        case "assistant_message", "agent_message", "delegation", "delegate", "result", "return": AppLocalized("Conversation")
        case "tool", "tool_call", "tool_result", "tool_output": AppLocalized("Tool")
        default: AppLocalized("Task activity")
        }
    }

    static func activityStatusLabel(_ status: String) -> String {
        switch status {
        case "recorded", "succeeded", "complete", "completed": AppLocalized("Recorded")
        case "delegated": AppLocalized("Delegated")
        case "running", "processing", "started": AppLocalized("Processing your request.")
        case "waiting", "pending", "waiting_user": AppLocalized("Waiting for response")
        case "failed": AppLocalized("Failed")
        case "cancelled": AppLocalized("Cancelled")
        default: AppLocalized("Status unknown")
        }
    }

    static func activityContentStateMessage(_ state: String) -> String? {
        switch state {
        case "available", "complete": nil
        case "not_recorded", "unrecorded": AppLocalized("Details were not recorded")
        case "expired": AppLocalized("Details have expired")
        case "restricted": AppLocalized("This detail is restricted")
        case "truncated", "partial": AppLocalized("Details are truncated")
        case "unavailable", "read_failed": AppLocalized("Content unavailable")
        default: AppLocalized("Status unknown")
        }
    }

    static func agentStatusLabel(_ status: String?) -> String {
        switch status {
        case "running": return AppLocalized("Running")
        case "idle": return AppLocalized("Idle")
        default: return AppLocalized("Status unknown")
        }
    }

    static func agentActivityLabel(phase: String?, state: String?) -> String? {
        guard phase != nil || state != nil else { return nil }
        let phaseLabel: String
        switch phase {
        case "model": phaseLabel = AppLocalized("Model")
        case "tool": phaseLabel = AppLocalized("Tool")
        case "subagent": phaseLabel = AppLocalized("Subagent activity")
        case "checkpoint": phaseLabel = AppLocalized("Checkpoint")
        default: phaseLabel = AppLocalized("Status unknown")
        }
        let stateLabel: String
        switch state {
        case "started": stateLabel = AppLocalized("Activity started")
        case "waiting": stateLabel = AppLocalized("Waiting for response")
        case "completed": stateLabel = AppLocalized("Completed")
        case "failed": stateLabel = AppLocalized("Failed")
        case "cancelled": stateLabel = AppLocalized("Cancelled")
        default: stateLabel = AppLocalized("Status unknown")
        }
        return phaseLabel + " · " + stateLabel
    }

    static func stepDetailStateMessage(_ state: String?) -> String {
        switch state {
        case "not_recorded": return AppLocalized("Details were not recorded")
        case "expired": return AppLocalized("Details have expired")
        case "restricted": return AppLocalized("This detail is restricted")
        default: return AppLocalized("Status unknown")
        }
    }

    static func stepMarker(_ step: MordeTask.Step) -> MIFTaskTimelineMarker {
        switch step.status {
        case "succeeded": .completed
        case "cancelled": .cancelled
        case "running", "waiting_user": .current
        case "failed": .failed
        case "queued": .upcoming
        default: .unconfirmed
        }
    }

    static func taskListDetail(_ task: MordeTask) -> String? {
        let stepSummary = task.step_count == 0 ? nil :
            String(format: AppLocalized("%1$d steps · %2$d done"),
                   task.step_count, task.completed_step_count)
        let currentStep = task.displayedCurrentStep
        let candidates = task.status == "completed"
            ? [task.result, currentStep]
            : [currentStep, task.result]
        let currentDetail = candidates.compactMap { $0 }.first { !$0.isEmpty }
        let visibleDetails = [stepSummary, currentDetail].compactMap { $0 }
        return visibleDetails.isEmpty ? nil : visibleDetails.joined(separator: " · ")
    }

    static func stepStatusLabel(_ status: String, kind: String? = nil, title: String = "") -> String {
        if MordeTaskStepPresentation.isStartedProgress(kind: kind, title: title, status: status) {
            return AppLocalized("Task started")
        }
        switch status {
        case "queued": return AppLocalized("Queued")
        case "running": return AppLocalized("Running")
        case "waiting_user": return AppLocalized("Waiting for you")
        case "succeeded", "completed": return AppLocalized("Completed")
        case "cancelled": return AppLocalized("Cancelled")
        case "failed": return AppLocalized("Failed")
        case "unknown": return AppLocalized("Status unknown")
        default: return AppLocalized("Status unknown")
        }
    }

    static func canRetryStep(_ step: MordeTask.Step) -> Bool {
        step.retryable == true && step.status == "failed" &&
            MordeTaskResponsePolicy.hasValidStepID(step.id) &&
            MordeTaskResponsePolicy.stepRetryBody(taskRevision: step.task_revision, attempt: step.attempt) != nil
    }

    static func stepFailureExplanation(_ step: MordeTask.Step) -> String? {
        guard step.status == "failed", step.retryable != true else { return nil }
        switch step.failure_reason {
        case "not_dispatched":
            return AppLocalized("Step was not dispatched. Refresh the task and confirm its state.")
        case "tool_failed_after_dispatch":
            return AppLocalized("Step failed after dispatch. Check for partial results before retrying.")
        case "side_effect_unknown":
            return AppLocalized("This step may already have changed something. Check its result before retrying.")
        case "authorization_changed":
            return AppLocalized("Authorization changed. Refresh the task and check authorization before retrying.")
        case "resource_changed":
            return AppLocalized("The target resource changed. Refresh the task and check its state before retrying.")
        case "connector_rate_limited":
            if let retryAfter = step.retry_after_at,
               let date = ISO8601DateFormatter().date(from: retryAfter) {
                let formatter = DateFormatter()
                formatter.locale = Locale(identifier: "zh_CN")
                formatter.timeZone = TimeZone(identifier: "Asia/Shanghai")
                formatter.dateStyle = .medium
                formatter.timeStyle = .short
                return String(format: AppLocalized("Connector retry is available after %@."), formatter.string(from: date))
            }
            return AppLocalized("Connector rate limit is active. Refresh the task before retrying.")
        default:
            return nil
        }
    }

    static func stepSummary(_ step: MordeTask.Step) -> String {
        let status = stepStatusLabel(step.status, kind: step.kind, title: step.title)
        return [status, MordeTaskStepPresentation.summary(step.summary, title: step.title)]
            .compactMap { $0 }.joined(separator: " · ")
    }

    static func stepDescription(_ step: MordeTask.Step) -> String {
        "\(MordeTaskStepPresentation.title(step.title)) · \(stepSummary(step))"
    }

    static func timelineEmptyState(isLoading: Bool, noHistory: Bool) -> MIFTaskTimelineEmptyState {
        if isLoading { return .loading }
        return noHistory ? .noHistory : .unconfirmed
    }

    static func timelineRows(_ events: [MordeTaskTimelineEvent]) -> [MIFTaskTimelineRow] {
        var seen = Set<Int64>()
        return events.sorted { $0.sequence < $1.sequence }.compactMap { event in
            guard seen.insert(event.sequence).inserted, let display = event.display else { return nil }
            return MIFTaskTimelineRow(id: "event:\(event.sequence)", sequence: event.sequence,
                                      title: display.title, summary: display.summary, status: event.status)
        }
    }

    static func eventChainMarker(eventStatus: String?, taskStatus: String,
                                 index: Int, rowCount: Int) -> MIFTaskTimelineMarker {
        switch eventStatus {
        case "succeeded", "completed": return .completed
        case "failed": return .failed
        case "cancelled": return .cancelled
        case "running", "waiting_user", "pausing", "cancelling": return .current
        case "queued", "pending": return .upcoming
        case .some(_): return .unconfirmed
        case .none: return timelineMarker(taskStatus: taskStatus, index: index, rowCount: rowCount)
        }
    }

    static func timelineMarker(taskStatus: String, index: Int, rowCount: Int) -> MIFTaskTimelineMarker {
        guard rowCount > 0, index == rowCount - 1 else { return .completed }
        return switch taskStatus {
        case "queued", "running", "waiting_user", "pausing", "cancelling": .current
        case "failed": .failed
        case "completed": .completed
        case "cancelled": .cancelled
        default: .unconfirmed
        }
    }

    static func timelineMarkerLabel(_ marker: MIFTaskTimelineMarker) -> String {
        switch marker {
        case .completed: return AppLocalized("Completed")
        case .current: return AppLocalized("Current")
        case .failed: return AppLocalized("Failed")
        case .cancelled: return AppLocalized("Cancelled")
        case .upcoming: return AppLocalized("Queued")
        case .unconfirmed: return AppLocalized("Status unknown")
        }
    }
}

enum MIFTaskTimelineEmptyState: Equatable {
    case loading
    case noHistory
    case unconfirmed
}

enum MIFTaskTimelineMarker: Equatable {
    case completed
    case current
    case failed
    case cancelled
    case upcoming
    case unconfirmed
}

struct MIFTaskTimelineRow: Identifiable {
    let id: String
    let sequence: Int64
    let title: String
    let summary: String?
    let status: String?
}

private struct MIFTaskTimelineMarkerView: View {
    let marker: MIFTaskTimelineMarker

    var body: some View {
        switch marker {
        case .completed:
            Circle()
                .stroke(NanoMuseTones.success, lineWidth: 2)
                .overlay {
                    Image(systemName: "checkmark")
                        .font(.system(size: 11, weight: .bold))
                        .foregroundStyle(NanoMuseTones.successInk)
                }
                .frame(width: 24, height: 24)
        case .current:
            Circle()
                .fill(NanoMuseTones.action)
                .frame(width: 24, height: 24)
                .overlay {
                    Circle()
                        .fill(NanoMuseTones.canvas)
                        .frame(width: 4, height: 4)
                }
        case .failed:
            Circle()
                .stroke(NanoMuseTones.danger, lineWidth: 2)
                .overlay {
                    Image(systemName: "xmark")
                        .font(.system(size: 10, weight: .bold))
                        .foregroundStyle(NanoMuseTones.dangerInk)
                }
                .frame(width: 24, height: 24)
        case .cancelled:
            Circle()
                .stroke(NanoMuseTones.secondaryText, lineWidth: 1.5)
                .overlay {
                    Image(systemName: "minus")
                        .font(.system(size: 10, weight: .bold))
                        .foregroundStyle(NanoMuseTones.secondaryText)
                }
                .frame(width: 24, height: 24)
        case .upcoming:
            Circle()
                .strokeBorder(NanoMuseTones.hairline, lineWidth: 1.5)
                .background(Circle().fill(NanoMuseTones.canvas))
                .frame(width: 24, height: 24)
        case .unconfirmed:
            Circle()
                .strokeBorder(NanoMuseTones.secondaryText.opacity(0.55), lineWidth: 1.5)
                .background(Circle().fill(NanoMuseTones.canvas))
                .frame(width: 24, height: 24)
        }
    }
}

@MainActor
struct MIFTaskEventChainRoom: View {
    var chrome: NanoMuseRoomChrome? = nil
    var onMenu: (() -> Void)? = nil
    var taskID: String? = nil
    @StateObject private var store = MIFTaskPageStore.shared
    @Environment(\.dismiss) private var dismiss
    @State private var loadError: String?
    @State private var isLoadingTask = false
    @State private var loadedScopeKey: String?
    @State private var loadedTaskID: String?
    @State private var loadGeneration = UUID()

    private var selectedTaskID: String? { taskID ?? store.currentTask?.id }

    private var task: MordeTask? {
        guard let id = selectedTaskID, loadedScopeKey == store.scopeKey,
              loadedTaskID == id else { return nil }
        return store.details[id] ?? (store.currentTask?.id == id ? store.currentTask : nil)
    }

    var body: some View {
        VStack(spacing: 0) {
            if let onMenu {
                MordeDesignPageHeader(title: AppLocalized("Event chain"), onMenu: onMenu) { EmptyView() }
            } else if let chrome {
                NanoMuseMenuHeader(title: AppLocalized("Event chain"), onMenu: chrome.onMenu)
            } else {
                NanoMuseTopBar(title: AppLocalized("Event chain"), onBack: { dismiss() })
            }
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    if let task {
                        Text(task.displayTitle)
                            .font(.system(size: 14.5))
                            .foregroundStyle(NanoMuseTones.secondaryText)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .accessibilityIdentifier("morde.eventChain.taskTitle")
                        timeline(taskID: task.id, taskStatus: task.status)
                    } else if !store.isSignedIn {
                        MIFTaskNotice(text: AppLocalized("Sign in to view Morde tasks"), symbol: "person.crop.circle")
                    } else if store.scopeKey == nil {
                        MIFTaskNotice(text: AppLocalized("Confirming the current account scope…"),
                                      symbol: "person.crop.circle")
                    } else if isLoadingTask ||
                                (selectedTaskID != nil && loadedTaskID != selectedTaskID && loadError == nil) {
                        ProgressView(AppLocalized("Loading task details…"))
                            .frame(maxWidth: .infinity, minHeight: 150)
                    } else if let loadError {
                        MIFTaskErrorState(message: loadError)
                    } else if let taskError = selectedTaskID.flatMap({ store.timelineErrors[$0] }) {
                        MIFTaskErrorState(message: taskError)
                    } else {
                        MIFTaskNotice(text: AppLocalized("No current task is available"), symbol: "clock.arrow.circlepath")
                            .accessibilityIdentifier("morde.eventChain.empty")
                    }
                }
                .padding(.horizontal, 22)
                .padding(.top, 2)
                .padding(.bottom, onMenu == nil && chrome != nil ? NanoMuseBottomBar.height : 0)
                .mordeVerticalScrollBounceProbe()
            }
            .background(NanoMuseTones.canvas)
            .refreshable { await reloadCurrentTask() }
            .mordeAlwaysBounceVertically()
        }
        .background(NanoMuseTones.canvas.ignoresSafeArea())
        .toolbar(.hidden, for: .navigationBar)
        .task(id: "\(store.scopeKey ?? "")-\(taskID ?? store.currentTask?.id ?? "")") {
            await reloadCurrentTask()
        }
    }

    @ViewBuilder
    private func timeline(taskID: String, taskStatus: String) -> some View {
        let rows = MIFTaskPresentation.timelineRows(store.timelineEvents[taskID] ?? [])
        if let loadError {
            MIFTaskInlineError(message: loadError)
        }
        if let timelineError = store.timelineErrors[taskID] {
            MIFTaskInlineError(message: timelineError)
                .accessibilityIdentifier("morde.eventChain.timelineError")
        }
        if store.expiredTimelines.contains(taskID) {
            Text(AppLocalized("Older events expired; showing the current snapshot and available events"))
                .font(.footnote)
                .foregroundStyle(NanoMuseTones.secondaryText)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(12)
        }
        if rows.isEmpty {
            if loadError == nil && store.timelineErrors[taskID] == nil {
                switch MIFTaskPresentation.timelineEmptyState(
                    isLoading: store.loadingTimelines.contains(taskID),
                    noHistory: store.emptyTimelines.contains(taskID)) {
                case .loading:
                    ProgressView(AppLocalized("Connecting to task events…"))
                        .frame(maxWidth: .infinity, minHeight: 72)
                        .accessibilityIdentifier("morde.eventChain.timelineLoading")
                case .noHistory:
                    Text(AppLocalized("No event history available"))
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .accessibilityIdentifier("morde.eventChain.noHistory")
                case .unconfirmed:
                    MIFTaskInlineError(message: AppLocalized("Task event history has not been confirmed"))
                }
            }
        } else {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(Array(rows.enumerated()), id: \.element.id) { index, event in
                    HStack(alignment: .top, spacing: 16) {
                        let marker = MIFTaskPresentation.eventChainMarker(
                            eventStatus: event.status, taskStatus: taskStatus,
                            index: index, rowCount: rows.count)
                        MIFTaskTimelineMarkerView(marker: marker)
                            .accessibilityElement(children: .ignore)
                            .accessibilityLabel(MIFTaskPresentation.timelineMarkerLabel(marker))
                        VStack(alignment: .leading, spacing: 2) {
                            Text(event.title)
                                .font(.system(size: 15.5, weight: .semibold))
                                .lineSpacing(2.5)
                                .fixedSize(horizontal: false, vertical: true)
                            if let summary = event.summary, !summary.isEmpty {
                                Text(summary)
                                    .font(.system(size: 14))
                                    .lineSpacing(4)
                                    .foregroundStyle(NanoMuseTones.secondaryText)
                                    .fixedSize(horizontal: false, vertical: true)
                            }
                        }
                        .padding(.top, 1)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.bottom, index == rows.count - 1 ? 4 : 20)
                    .background(alignment: .topLeading) {
                        if index < rows.count - 1 {
                            GeometryReader { geometry in
                                Path { path in
                                    path.move(to: CGPoint(x: 11.5, y: 26))
                                    path.addLine(to: CGPoint(x: 11.5, y: geometry.size.height))
                                }
                                .stroke(NanoMuseTones.hairline,
                                        style: StrokeStyle(lineWidth: 1.5, dash: [2, 4]))
                            }
                            .frame(width: 24)
                            .allowsHitTesting(false)
                        }
                    }
                    .accessibilityIdentifier("morde.eventChain.event.\(event.sequence)")
                }
            }
        }
    }

    private func reloadCurrentTask() async {
        let generation = UUID()
        loadGeneration = generation
        let requestedTaskID = selectedTaskID
        let requestedScope = store.scopeKey
        if loadedScopeKey != requestedScope || loadedTaskID != requestedTaskID {
            loadedScopeKey = nil
            loadedTaskID = nil
        }
        loadError = nil
        guard store.isSignedIn, let scope = requestedScope, let taskID = requestedTaskID else {
            isLoadingTask = false
            return
        }
        isLoadingTask = true
        defer {
            if generation == loadGeneration { isLoadingTask = false }
        }
        do {
            _ = try await store.task(id: taskID)
            guard !Task.isCancelled, generation == loadGeneration, scope == store.scopeKey,
                  taskID == selectedTaskID else { return }
            loadedScopeKey = scope
            loadedTaskID = taskID
            isLoadingTask = false
            if !store.loadingTimelines.contains(taskID) {
                await store.watchTimeline(taskID: taskID)
            }
            guard !Task.isCancelled, generation == loadGeneration, scope == store.scopeKey,
                  taskID == selectedTaskID else { return }
        } catch {
            guard !Task.isCancelled, generation == loadGeneration, scope == store.scopeKey,
                  taskID == selectedTaskID else { return }
            loadError = error.localizedDescription
        }
    }
}

@MainActor
struct MIFTaskListRoom: View {
    // nanoMuse shell uses its room header; standalone Morde injects the design header.
    var chrome: NanoMuseRoomChrome? = nil
    var onMenu: (() -> Void)? = nil
    var onNewConversation: (() -> Void)? = nil
    @StateObject private var store = MIFTaskPageStore.shared
    @Environment(\.dismiss) private var dismiss
    @State private var tasks: [MordeTask] = []
    @State private var nextCursor: String?
    @State private var pageError: String?
    @State private var isLoadingInitial = false
    @State private var isLoadingMore = false
    @State private var didLoadInitial = false
    @State private var requestGeneration = UUID()
    @State private var isRefreshing = false
    @State private var displayedTaskCount = MIFTaskDynamicsPresentation.pageSize
    private var visibleTasks: [MordeTask] {
        tasks.filter { !store.inaccessibleTaskIDs.contains($0.id) }
    }
    private var orderedTasks: [MordeTask] { MIFTaskDynamicsPresentation.orderedTasks(visibleTasks) }
    private var displayedTasks: [MordeTask] { Array(orderedTasks.prefix(displayedTaskCount)) }

    var body: some View {
        VStack(spacing: 0) {
            if let onMenu {
                MordeDesignPageHeader(title: AppLocalized("Tasks"), onMenu: onMenu) {
                    Button(action: { onNewConversation?() }) {
                        Text("＋")
                            .font(.system(size: 19, weight: .regular))
                            .foregroundStyle(NanoMuseTones.ink)
                            .frame(width: 38, height: 38)
                            .background(NanoMuseTones.surface, in: Circle())
                            .overlay(Circle().strokeBorder(NanoMuseTones.hairline))
                            .contentShape(Circle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(AppLocalized("New task"))
                    .accessibilityIdentifier("morde.tasks.newTask")
                    .disabled(onNewConversation == nil)
                }
            } else if let chrome {
                NanoMuseMenuHeader(title: AppLocalized("Tasks"), onMenu: chrome.onMenu) {
                    Button {
                        chrome.open("newTask")
                    } label: {
                        Image(systemName: "plus")
                            .font(.system(size: 16, weight: .medium))
                            .foregroundStyle(NanoMuseTones.ink)
                            .frame(width: 38, height: 38)
                            .background(NanoMuseTones.surface, in: Circle())
                            .overlay(Circle().strokeBorder(NanoMuseTones.hairline))
                            .contentShape(Circle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(AppLocalized("New task"))
                    .accessibilityIdentifier("morde.tasks.newTask")
                }
            } else {
                NanoMuseTopBar(title: AppLocalized("Tasks"), onBack: { dismiss() })
            }

            ScrollView {
                LazyVStack(spacing: 0) {
                    listContent
                    if displayedTaskCount < orderedTasks.count || nextCursor != nil {
                        moreTasksFooter
                    }
                }
                .padding(.horizontal, 22)
                .padding(.top, 2)
                .padding(.bottom, onMenu != nil ? 108 : (chrome != nil ? NanoMuseBottomBar.height : 0))
                .mordeVerticalScrollBounceProbe()
            }
            .background(NanoMuseTones.canvas)
            .refreshable { await refreshCurrentScope() }
            .simultaneousGesture(
                // Short error lists have no scrollable content to reliably trigger .refreshable.
                DragGesture(minimumDistance: 20).onEnded { value in
                    guard visibleTasks.isEmpty, pageError != nil,
                          value.startLocation.y < 80, value.translation.height > 100 else { return }
                    Task { await refreshCurrentScope() }
                })
            .mordeAlwaysBounceVertically()
            .accessibilityIdentifier("morde.tasks.list")
        }
        .background(NanoMuseTones.canvas.ignoresSafeArea())
        .toolbar(.hidden, for: .navigationBar)
        .task(id: store.scopeKey) {
            await beginScope(scope: store.scopeKey)
        }
        .tint(NanoMuseTones.action)
    }

    @ViewBuilder
    private var listContent: some View {
        if !store.isSignedIn {
            MIFTaskNotice(text: AppLocalized("Sign in to view Morde tasks"), symbol: "person.crop.circle")
        } else if store.scopeKey == nil {
            MIFTaskNotice(text: AppLocalized("Confirming account scope…"), symbol: "arrow.triangle.2.circlepath")
        } else if visibleTasks.isEmpty && isLoadingInitial {
            ProgressView(AppLocalized("Loading tasks…"))
                .frame(maxWidth: .infinity, minHeight: 150)
        } else if visibleTasks.isEmpty, let pageError, !isLoadingMore {
            MIFTaskInlineError(message: pageError)
                .accessibilityIdentifier("morde.tasks.loadError")
        } else if visibleTasks.isEmpty && !tasks.isEmpty {
            MIFTaskNotice(text: AppLocalized("Current account can no longer read this task"), symbol: "lock")
        } else if MIFTaskPageRules.isFinalEmptyPage(
            itemCount: visibleTasks.count, didLoadInitial: didLoadInitial, nextCursor: nextCursor) {
            MIFTaskNotice(text: AppLocalized("No tasks yet"), symbol: "checklist")
                .accessibilityIdentifier("morde.tasks.empty")
        } else if visibleTasks.isEmpty && nextCursor != nil {
            EmptyView()
        } else if visibleTasks.isEmpty {
            MIFTaskNotice(text: AppLocalized("Task list has not loaded"), symbol: "checklist")
        } else {
            if let pageError {
                MIFTaskInlineError(message: pageError)
                    .accessibilityIdentifier("morde.tasks.loadError")
            }
            ForEach(displayedTasks) { task in
                NavigationLink {
                    MIFTaskDetailView(taskID: task.id, taskDynamicsMode: true)
                } label: {
                    MIFTaskListRow(task: store.details[task.id] ?? task)
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("morde.tasks.row.\(task.id)")
            }
        }
    }

    private var moreTasksFooter: some View {
        Button {
            if displayedTaskCount < orderedTasks.count {
                displayedTaskCount = min(displayedTaskCount + MIFTaskDynamicsPresentation.pageSize, orderedTasks.count)
            } else {
                let previousCount = orderedTasks.count
                Task {
                    await loadMoreTasks()
                    guard pageError == nil, orderedTasks.count > previousCount else { return }
                    displayedTaskCount += MIFTaskDynamicsPresentation.pageSize
                }
            }
        } label: {
            HStack(spacing: 8) {
                if isLoadingMore { ProgressView().controlSize(.small) }
                Text(AppLocalized("More tasks"))
                if !isLoadingMore { Image(systemName: "arrow.down") }
            }
            .font(.system(size: 15, weight: .semibold))
            .foregroundStyle(NanoMuseTones.actionText)
            .frame(maxWidth: .infinity, minHeight: 48)
            .background(NanoMuseTones.surface, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
            .overlay(RoundedRectangle(cornerRadius: 16, style: .continuous)
                .strokeBorder(NanoMuseTones.hairline))
        }
        .buttonStyle(.plain)
        .disabled(isLoadingMore || isLoadingInitial)
        .padding(.top, 10)
        .accessibilityIdentifier("morde.tasks.more")
    }

    private func beginScope(scope: String?) async {
        let generation = UUID()
        requestGeneration = generation
        tasks = []
        displayedTaskCount = MIFTaskDynamicsPresentation.pageSize
        nextCursor = nil
        pageError = nil
        didLoadInitial = false
        isLoadingInitial = false
        isLoadingMore = false
        guard store.isSignedIn, let scope else { return }
        await fetchPage(scope: scope, generation: generation, cursor: nil, appending: false)
    }

    private func refreshCurrentScope() async {
        guard !isRefreshing, store.isSignedIn, let scope = store.scopeKey else { return }
        isRefreshing = true
        defer { isRefreshing = false }
        let generation = UUID()
        requestGeneration = generation
        displayedTaskCount = MIFTaskDynamicsPresentation.pageSize
        await fetchPage(scope: scope, generation: generation, cursor: nil, appending: false)
    }

    private func loadMoreTasks() async {
        guard MIFTaskPageRules.canLoadMore(cursor: nextCursor, isLoading: isLoadingMore || isLoadingInitial),
              let scope = store.scopeKey else { return }
        await fetchPage(scope: scope, generation: requestGeneration, cursor: nextCursor, appending: true)
    }

    private func fetchPage(scope: String, generation: UUID, cursor: String?, appending: Bool) async {
        if appending { isLoadingMore = true } else { isLoadingInitial = true }
        defer {
            if generation == requestGeneration {
                isLoadingInitial = false
                isLoadingMore = false
            }
        }
        do {
            let page = try await store.taskPage(cursor: cursor)
            guard !Task.isCancelled, generation == requestGeneration, scope == store.scopeKey else { return }
            guard MIFTaskPageRules.hasValidNextCursor(requested: cursor, returned: page.next_cursor) else {
                throw URLError(.cannotParseResponse)
            }
            if generation == requestGeneration {
                isLoadingInitial = false
                isLoadingMore = false
            }
            tasks = MIFTaskPageRules.merge(current: appending ? tasks : [], incoming: page.items)
            nextCursor = page.next_cursor
            pageError = nil
            didLoadInitial = true
        } catch {
            guard !Task.isCancelled, generation == requestGeneration, scope == store.scopeKey else { return }
            let requestError = error as NSError
            if requestError.domain == "Morde" && requestError.code == 403 {
                tasks = []
                nextCursor = nil
                didLoadInitial = false
            }
            pageError = error.localizedDescription
        }
    }
}

typealias MIFTaskRoom = MIFTaskListRoom

extension View {
    private var mordeForcesLegacyScrollBounceFixture: Bool {
#if DEBUG
        ProcessInfo.processInfo.arguments.contains("-morde.forceLegacyScrollBounceFixture")
#else
        false
#endif
    }

    @ViewBuilder
    func mordeAlwaysBounceVertically() -> some View {
        if #available(iOS 16.4, *), !mordeForcesLegacyScrollBounceFixture {
            scrollBounceBehavior(.always, axes: .vertical)
        } else {
            self
        }
    }

    @ViewBuilder
    func mordeVerticalScrollBounceProbe() -> some View {
        if #available(iOS 16.4, *), !mordeForcesLegacyScrollBounceFixture {
            self
        } else {
            background(MordeVerticalScrollBounceProbe())
        }
    }
}

private struct MordeVerticalScrollBounceProbe: UIViewRepresentable {
    func makeUIView(context: Context) -> MordeVerticalScrollBounceView { MordeVerticalScrollBounceView() }

    func updateUIView(_ view: MordeVerticalScrollBounceView, context: Context) {
        view.enableVerticalBounce()
    }
}

private final class MordeVerticalScrollBounceView: UIView {
    override func didMoveToSuperview() {
        super.didMoveToSuperview()
        enableVerticalBounce()
    }

    override func didMoveToWindow() {
        super.didMoveToWindow()
        DispatchQueue.main.async { [weak self] in self?.enableVerticalBounce() }
    }

    override func layoutSubviews() {
        super.layoutSubviews()
        enableVerticalBounce()
    }

    func enableVerticalBounce() {
        var ancestor = superview
        while let view = ancestor {
            if let scrollView = view as? UIScrollView {
                scrollView.alwaysBounceVertical = true
                return
            }
            ancestor = view.superview
        }
    }
}

private struct MIFTaskExecutionEvidenceFields: View {
    let detail: MordeTaskStepDetail
    let stepStatus: String
    @State private var expandedStdout = false
    @State private var expandedStderr = false

    private var isShell: Bool { detail.tool_name == "shell_exec" }

    @ViewBuilder
    var body: some View {
        if detail.detail_state == "available" {
            if let execution = detail.execution {
                if let value = value(execution.location) { field(AppLocalized("Execution location"), value: value) }
                if let value = value(execution.command) { field(AppLocalized("Command"), value: value) }
                if let value = execution.parameters, !value.isEmpty { field(AppLocalized("Parameters"), value: value) }
                if let value = value(execution.working_directory) { field(AppLocalized("Working directory"), value: value) }
                if let value = number(execution.duration_ms) { field(AppLocalized("Duration (ms)"), value: value) }
                if let value = number(execution.exit_code.map { Int64($0) }) { field(AppLocalized("Exit code"), value: value) }
                if let timedOut = execution.timed_out {
                    field(AppLocalized("Timed out"), value: timedOut ? AppLocalized("Yes") : AppLocalized("No"))
                } else if isShell {
                    field(AppLocalized("Timed out"), value: AppLocalized("Not recorded"))
                }
                if MIFTaskExecutionOutputDisclosure.isAvailable(detailState: detail.detail_state,
                    stepStatus: stepStatus, output: execution.stdout), let stdout = execution.stdout {
                    outputField(AppLocalized("Standard output"), value: stdout,
                        serverTruncated: execution.stdout_truncated == true, omitted: execution.stdout_omitted_bytes,
                        truncationLabel: AppLocalized("Standard output is truncated"), expanded: expandedStdout) { expandedStdout.toggle() }
                } else if isShell {
                    field(AppLocalized("Standard output"), value: AppLocalized("Not recorded"))
                }
                if let bytes = execution.stdout_total_bytes {
                    field(AppLocalized("Standard output size (bytes)"), value: String(bytes))
                }
                if execution.stdout_truncated == true {
                    truncation(AppLocalized("Standard output is truncated"), omitted: execution.stdout_omitted_bytes)
                }
                if MIFTaskExecutionOutputDisclosure.isAvailable(detailState: detail.detail_state,
                    stepStatus: stepStatus, output: execution.stderr), let stderr = execution.stderr {
                    outputField(AppLocalized("Standard error"), value: stderr,
                        serverTruncated: execution.stderr_truncated == true, omitted: execution.stderr_omitted_bytes,
                        truncationLabel: AppLocalized("Standard error is truncated"), expanded: expandedStderr) { expandedStderr.toggle() }
                } else if isShell {
                    field(AppLocalized("Standard error"), value: AppLocalized("Not recorded"))
                }
                if let bytes = execution.stderr_total_bytes {
                    field(AppLocalized("Standard error size (bytes)"), value: String(bytes))
                }
                if execution.stderr_truncated == true {
                    truncation(AppLocalized("Standard error is truncated"), omitted: execution.stderr_omitted_bytes)
                }
            } else if isShell {
                Text(AppLocalized("Execution details not recorded or unavailable"))
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
            }
        }
    }

    private func value(_ raw: String?) -> String? {
        guard let raw, !raw.isEmpty else { return isShell ? AppLocalized("Not recorded") : nil }
        return raw
    }

    private func number(_ raw: Int64?) -> String? {
        guard let raw else { return isShell ? AppLocalized("Not recorded") : nil }
        return String(raw)
    }

    private func outputField(_ label: String, value: String, serverTruncated: Bool, omitted: Int64?, truncationLabel: String,
                             expanded: Bool, toggle: @escaping () -> Void) -> some View {
        let disclosure = MIFTaskExecutionOutputDisclosure.make(value)
        return VStack(alignment: .leading, spacing: 5) {
            Text(verbatim: label)
                .font(.caption.weight(.semibold))
                .foregroundStyle(NanoMuseTones.secondaryText)
            Text(verbatim: disclosure.fullText.isEmpty ? AppLocalized("No output") :
                (expanded ? disclosure.fullText : disclosure.preview))
                .font(.footnote.monospaced())
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
            if disclosure.truncated {
                Text(AppLocalized("Recorded output exceeds the 64 KiB client display limit"))
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
            }
            if serverTruncated {
                truncation(truncationLabel, omitted: omitted)
            }
            if disclosure.fullText.count > MIFTaskExecutionOutputDisclosure.previewCharacters {
                Button(AppLocalized(expanded ? "Collapse output" : "Show full recorded output"), action: toggle)
                    .font(.footnote)
                    .accessibilityIdentifier(expanded ? "morde.task.output.collapse" : "morde.task.output.expand")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func field(_ label: String, value: String) -> some View {
        let safe = MIFTaskDynamicsSafeText.make(value, maximumCharacters: 8_192)
        return VStack(alignment: .leading, spacing: 3) {
            Text(verbatim: label)
                .font(.caption.weight(.semibold))
                .foregroundStyle(NanoMuseTones.secondaryText)
            Text(verbatim: safe.value)
                .font(.footnote.monospaced())
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
            if safe.truncated {
                Text(AppLocalized("Details are truncated"))
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func truncation(_ label: String, omitted: Int64?) -> some View {
        HStack(spacing: 4) {
            Text(verbatim: label)
            if let omitted {
                Text(verbatim: "\(omitted) \(AppLocalized("Bytes omitted"))")
            }
        }
        .font(.footnote)
        .foregroundStyle(NanoMuseTones.secondaryText)
    }
}

@MainActor
private struct MIFTaskStepActivityRow: View {
    let taskID: String
    let eventSequence: Int64
    let step: MordeTask.Step
    let marker: MIFTaskTimelineMarker
    let showsConnector: Bool
    let groupIndent: CGFloat

    @StateObject private var store = MIFTaskPageStore.shared
    @State private var isExpanded = false
    @State private var detail: MordeTaskStepDetail?
    @State private var loadedDetailRequestKey: String?
    @State private var attemptedRequestKey: String?
    @State private var loadError: String?
    @State private var isLoading = false
    @State private var isRetrying = false

    private var visibleDetail: MordeTaskStepDetail? {
        loadedDetailRequestKey == detailRequestKey ? detail : nil
    }

    private var visibleError: String? {
        loadedDetailRequestKey == detailRequestKey ? loadError : nil
    }

    private var requestKey: String {
        "\(store.scopeKey ?? ""):\(taskID):\(step.id):\(eventSequence):\(isExpanded)"
    }

    private var detailRequestKey: String {
        "\(store.scopeKey ?? ""):\(taskID):\(step.id):\(eventSequence)"
    }

    private var canLoadDetail: Bool {
        step.kind == "tool" || step.tool_name != nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .top, spacing: 16) {
                MIFTaskTimelineMarkerView(marker: marker)
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel(MIFTaskPresentation.timelineMarkerLabel(marker))
                VStack(alignment: .leading, spacing: 2) {
                    Text(MordeTaskStepPresentation.title(step.title))
                        .font(.system(size: 15.5, weight: .semibold))
                        .lineSpacing(2.5)
                        .fixedSize(horizontal: false, vertical: true)
                    Text(MIFTaskPresentation.stepSummary(step))
                        .font(.system(size: 14))
                        .lineSpacing(4)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                    if let time = MordeTaskResponsePolicy.stepTimeLabel(step.created_at) {
                        Text(verbatim: "\(AppLocalized("Time")) · \(time)")
                            .font(.caption)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                    }
                }
                .padding(.top, 1)
            }

            if canLoadDetail {
                DisclosureGroup(isExpanded: $isExpanded) {
                    detailContent
                        .padding(.leading, 26)
                        .padding(.top, 6)
                } label: {
                    Label(AppLocalized("Details"), systemImage: "doc.text.magnifyingglass")
                        .font(.footnote.weight(.medium))
                        .foregroundStyle(NanoMuseTones.secondaryText)
                }
                .accessibilityIdentifier("morde.task.step.details.\(step.id)")
            }

            if let explanation = MIFTaskPresentation.stepFailureExplanation(step) {
                Text(verbatim: explanation)
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("morde.task.step.failureReason.\(step.id)")
            }

            if MIFTaskPresentation.canRetryStep(step) {
                Button {
                    guard !isRetrying, !store.actionInFlight else { return }
                    isRetrying = true
                    Task {
                        _ = await store.retryTaskStep(taskID: taskID, stepID: step.id)
                        isRetrying = false
                    }
                } label: {
                    HStack(spacing: 8) {
                        if isRetrying { ProgressView().controlSize(.small) }
                        Text(AppLocalized("Retry step"))
                    }
                }
                .disabled(isRetrying || store.actionInFlight)
                .accessibilityIdentifier("morde.task.step.retry.\(step.id)")
                if let error = store.stepRetryError(taskID: taskID, stepID: step.id) {
                    MIFTaskInlineError(message: error)
                        .accessibilityIdentifier("morde.task.step.retry.error.\(step.id)")
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.leading, 22 + groupIndent)
        .padding(.bottom, 16)
        .background(alignment: .topLeading) {
            if showsConnector {
                GeometryReader { geometry in
                    Path { path in
                        path.move(to: CGPoint(x: 11.5, y: 26))
                        path.addLine(to: CGPoint(x: 11.5, y: geometry.size.height))
                    }
                    .stroke(NanoMuseTones.secondaryText.opacity(0.3),
                            style: StrokeStyle(lineWidth: 2, dash: [2, 4]))
                }
                .frame(width: 24)
                .padding(.leading, 22 + groupIndent)
                .allowsHitTesting(false)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("morde.task.step.\(step.id)")
        .task(id: requestKey) {
            guard isExpanded, let scopeKey = store.scopeKey,
                  attemptedRequestKey != detailRequestKey, visibleDetail == nil else { return }
            if ["not_recorded", "expired", "restricted"].contains(step.detail_state ?? "") { return }
            await loadDetail(scopeKey: scopeKey)
        }
    }

    @ViewBuilder
    private var detailContent: some View {
        if let visibleDetail {
            if visibleDetail.detail_state == "available" {
                VStack(alignment: .leading, spacing: 10) {
                    detailField("Tool", value: MordeTaskStepPresentation.detailToolName(title: step.title,
                        storedToolName: step.tool_name, detailToolName: visibleDetail.tool_name))
                    if let object = MordeTaskStepPresentation.detailObject(title: step.title, object: visibleDetail.object), !object.isEmpty {
                        detailField("Object", value: object)
                    }
                    if let input = visibleDetail.input, !input.isEmpty { detailField("Input", value: input) }
                    if let result = visibleDetail.result, !result.isEmpty { detailField("Result", value: result) }
                    MIFTaskExecutionEvidenceFields(detail: visibleDetail, stepStatus: step.status)
                    if visibleDetail.truncated || step.truncated == true {
                        Text(AppLocalized("Details are truncated"))
                            .font(.footnote)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            } else {
                Text(MIFTaskPresentation.stepDetailStateMessage(visibleDetail.detail_state))
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        } else if let visibleError {
            VStack(alignment: .leading, spacing: 8) {
                Text(visibleError)
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                Button(AppLocalized("Retry")) {
                    guard let scopeKey = store.scopeKey else { return }
                    attemptedRequestKey = nil
                    Task { await loadDetail(scopeKey: scopeKey) }
                }
                .font(.footnote.weight(.semibold))
            }
        } else if isLoading {
            ProgressView {
                Text(verbatim: AppLocalized("Loading details…"))
            }
                .font(.footnote)
        } else if let state = step.detail_state, state != "available" {
            Text(MIFTaskPresentation.stepDetailStateMessage(state))
                .font(.footnote)
                .foregroundStyle(NanoMuseTones.secondaryText)
        }
    }

    private func detailField(_ label: String, value: String) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(verbatim: localizedDetailLabel(label))
                .font(.caption.weight(.semibold))
                .foregroundStyle(NanoMuseTones.secondaryText)
            Text(verbatim: value)
                .font(.footnote.monospaced())
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func localizedDetailLabel(_ label: String) -> String {
        switch label {
        case "Tool": return AppLocalized("Tool")
        case "Object": return AppLocalized("Object")
        case "Input": return AppLocalized("Input")
        case "Result": return AppLocalized("Result")
        default: return label
        }
    }

    private func loadDetail(scopeKey: String) async {
        guard store.scopeKey == scopeKey else { return }
        let requestContext = detailRequestKey
        isLoading = true
        defer { if store.scopeKey == scopeKey && detailRequestKey == requestContext { isLoading = false } }
        do {
            let response = try await store.taskStepDetail(taskID: taskID, stepID: step.id,
                minimumEventSequence: eventSequence, expectedScopeKey: scopeKey)
            guard !Task.isCancelled, store.scopeKey == scopeKey, detailRequestKey == requestContext else { return }
            detail = response
            loadError = nil
            loadedDetailRequestKey = requestContext
            attemptedRequestKey = requestContext
        } catch is CancellationError {
            return
        } catch {
            guard !Task.isCancelled, store.scopeKey == scopeKey, detailRequestKey == requestContext else { return }
            loadError = AppLocalized("Task details are unavailable")
            loadedDetailRequestKey = requestContext
            attemptedRequestKey = requestContext
        }
    }
}

private struct MIFTaskAgentGroupHeader: View {
    let group: MordeTaskAgentActivityGroup

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            titleView
            Spacer(minLength: 4)
            statusView
        }
        .padding(.leading, CGFloat(group.depth) * 18 + 22)
        .padding(.top, 12)
        .padding(.bottom, 12)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("morde.task.agent.\(group.id)")
    }

    private var title: String {
        group.id == "unassigned" ? AppLocalized("Attribution unconfirmed") : group.title
    }

    private var titleView: some View {
        Text(verbatim: title)
            .font(.system(size: 13, weight: .bold, design: .monospaced))
            .foregroundColor(NanoMuseTones.ink)
    }

    @ViewBuilder
    private var statusView: some View {
        VStack(alignment: .trailing, spacing: 2) {
            if let status = group.status {
                Text(verbatim: MIFTaskPresentation.agentStatusLabel(status))
                    .font(.caption.weight(.medium))
                    .foregroundColor(NanoMuseTones.secondaryText)
            }
            if let activity = MIFTaskPresentation.agentActivityLabel(
                phase: group.activityPhase, state: group.activityState) {
                Text(verbatim: activity)
                    .font(.caption2)
                    .foregroundColor(NanoMuseTones.secondaryText)
                    .multilineTextAlignment(.trailing)
            }
        }
    }
}

private struct MIFTaskDynamicsAgentHeader: View {
    let group: MordeTaskAgentActivityGroup

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Text(verbatim: MIFTaskDynamicsSafeText.make(
                group.id == "unassigned" ? AppLocalized("Attribution unconfirmed") : group.title,
                maximumCharacters: 60).value)
                .font(.system(size: 13, weight: .bold, design: .monospaced))
                .foregroundStyle(NanoMuseTones.ink)
            Rectangle().fill(NanoMuseTones.hairline).frame(height: 1)
            VStack(alignment: .trailing, spacing: 2) {
                if let status = group.status {
                    Text(verbatim: MIFTaskPresentation.agentStatusLabel(status))
                        .font(.caption.weight(.medium))
                        .foregroundStyle(NanoMuseTones.secondaryText)
                }
                if let activity = MIFTaskPresentation.agentActivityLabel(
                    phase: group.activityPhase, state: group.activityState) {
                    Text(verbatim: activity)
                        .font(.caption2)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .multilineTextAlignment(.trailing)
                }
            }
        }
        .padding(.top, 12)
        .padding(.bottom, 10)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("morde.taskDynamics.agent.\(group.id)")
    }
}

private struct MIFTaskDynamicsWorkItemRow: View {
    let taskID: String
    let eventSequence: Int64
    let step: MordeTask.Step
    let marker: MIFTaskTimelineMarker
    let showsConnector: Bool

    var body: some View {
        NavigationLink {
            MIFTaskDynamicsStepDetailView(taskID: taskID, eventSequence: eventSequence, step: step)
        } label: {
            HStack(alignment: .top, spacing: 12) {
                MIFTaskTimelineMarkerView(marker: marker)
                    .accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 3) {
                    Text(MIFTaskDynamicsSafeText.make(MIFTaskDynamicsPresentation.workItemTitle(step.title),
                        maximumCharacters: 120).value)
                        .font(.system(size: 15.5, weight: .semibold))
                        .lineSpacing(2.5)
                        .fixedSize(horizontal: false, vertical: true)
                    if let summary = MIFTaskDynamicsPresentation.workItemSummary(step.summary, title: step.title) {
                        Text(MIFTaskDynamicsSafeText.make(summary, maximumCharacters: 240).value)
                            .font(.system(size: 14))
                            .lineSpacing(3)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    if let time = MordeTaskResponsePolicy.stepTimeLabel(step.created_at) {
                        Text(verbatim: time)
                            .font(.caption)
                            .foregroundStyle(NanoMuseTones.muted)
                    }
                }
                Spacer(minLength: 4)
                Image(systemName: "chevron.right")
                    .font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(NanoMuseTones.muted)
                    .padding(.top, 5)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .padding(.leading, 22)
        .padding(.bottom, 16)
        .background(alignment: .topLeading) {
            if showsConnector {
                GeometryReader { geometry in
                    Path { path in
                        path.move(to: CGPoint(x: 11.5, y: 26))
                        path.addLine(to: CGPoint(x: 11.5, y: geometry.size.height))
                    }
                    .stroke(NanoMuseTones.hairline,
                            style: StrokeStyle(lineWidth: 1.5, dash: [2, 4]))
                }
                .frame(width: 24)
                .padding(.leading, 22)
                .allowsHitTesting(false)
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("morde.taskDynamics.workItem.\(step.id)")
    }
}

@MainActor
private struct MIFTaskDynamicsStepDetailView: View {
    let taskID: String
    let eventSequence: Int64
    let step: MordeTask.Step

    @StateObject private var store = MIFTaskPageStore.shared
    @Environment(\.dismiss) private var dismiss
    @State private var detail: MordeTaskStepDetail?
    @State private var loadedKey: String?
    @State private var loadError: String?
    @State private var isLoading = false
    @State private var isRetrying = false

    private var detailRequestKey: String {
        "\(store.scopeKey ?? ""):\(taskID):\(step.id):\(eventSequence)"
    }

    private var visibleDetail: MordeTaskStepDetail? {
        loadedKey == detailRequestKey ? detail : nil
    }

    private var visibleError: String? {
        loadedKey == detailRequestKey ? loadError : nil
    }

    private var canLoadToolDetail: Bool {
        step.kind == "tool" || step.tool_name != nil
    }

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 10) {
                NanoMuseRoundButton(symbol: "chevron.left", label: AppLocalized("Back"), size: 38) {
                    dismiss()
                }
                .accessibilityIdentifier("morde.taskDynamics.workItem.back")
                Text(MIFTaskDynamicsSafeText.make(MIFTaskDynamicsPresentation.workItemTitle(step.title),
                    maximumCharacters: 120).value)
                    .font(.headline.weight(.semibold))
                    .lineLimit(1)
                    .accessibilityIdentifier("morde.taskDynamics.workItem.title")
                Spacer(minLength: 0)
            }
            .padding(.horizontal, 22)
            .frame(minHeight: 52)
            .background(NanoMuseTones.canvas)

            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    let status = MIFTaskPresentation.stepStatusLabel(step.status, kind: step.kind, title: step.title)
                    let summary = MIFTaskDynamicsPresentation.workItemSummary(step.summary, title: step.title)
                    Text(MIFTaskDynamicsSafeText.make(([status] + (summary.map { [$0] } ?? [])).joined(separator: " · "),
                        maximumCharacters: 500).value)
                        .font(.subheadline)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)

                    if let explanation = MIFTaskPresentation.stepFailureExplanation(step) {
                        Text(verbatim: explanation)
                            .font(.footnote)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                            .accessibilityIdentifier("morde.task.step.failureReason.\(step.id)")
                    }

                    if canLoadToolDetail {
                        toolDetailContent
                    } else {
                        Text(AppLocalized("No tool was called"))
                            .font(.subheadline.weight(.medium))
                            .foregroundStyle(NanoMuseTones.secondaryText)
                    }

                    if MIFTaskPresentation.canRetryStep(step) {
                        Button {
                            guard !isRetrying, !store.actionInFlight else { return }
                            isRetrying = true
                            Task {
                                let accepted = await store.retryTaskStep(taskID: taskID, stepID: step.id)
                                isRetrying = false
                                if accepted { dismiss() }
                            }
                        } label: {
                            HStack(spacing: 8) {
                                if isRetrying { ProgressView().controlSize(.small) }
                                Text(AppLocalized("Retry step"))
                            }
                        }
                        .disabled(isRetrying || store.actionInFlight)
                        .accessibilityIdentifier("morde.task.step.retry.\(step.id)")
                    }
                    if let error = store.stepRetryError(taskID: taskID, stepID: step.id) {
                        MIFTaskInlineError(message: error)
                            .accessibilityIdentifier("morde.task.step.retry.error.\(step.id)")
                    }
                }
                .padding(22)
                .frame(maxWidth: .infinity, alignment: .leading)
                .mordeVerticalScrollBounceProbe()
            }
            .background(NanoMuseTones.canvas)
            .mordeAlwaysBounceVertically()
            .accessibilityIdentifier("morde.taskDynamics.workItem.detailScroll")
        }
        .background(NanoMuseTones.canvas.ignoresSafeArea())
        .toolbar(.hidden, for: .navigationBar)
        .task(id: detailRequestKey) {
            guard canLoadToolDetail,
                  !["not_recorded", "expired", "restricted"].contains(step.detail_state ?? "") else { return }
            await loadToolDetail()
        }
    }

    @ViewBuilder
    private var toolDetailContent: some View {
        if let visibleDetail {
            if visibleDetail.detail_state == "available" {
                VStack(alignment: .leading, spacing: 14) {
                    detailField(AppLocalized("Tool"), value: MordeTaskStepPresentation.detailToolName(
                        title: step.title, storedToolName: step.tool_name, detailToolName: visibleDetail.tool_name), maximumCharacters: 160)
                    if let object = MordeTaskStepPresentation.detailObject(title: step.title, object: visibleDetail.object), !object.isEmpty {
                        detailField(AppLocalized("Object"), value: object, maximumCharacters: 500)
                    }
                    if let input = visibleDetail.input, !input.isEmpty {
                        detailField(AppLocalized("Input"), value: input)
                    }
                    if let result = visibleDetail.result, !result.isEmpty {
                        detailField(AppLocalized("Result"), value: result)
                    }
                    MIFTaskExecutionEvidenceFields(detail: visibleDetail, stepStatus: step.status)
                    if visibleDetail.truncated || step.truncated == true {
                        Text(AppLocalized("Details are truncated"))
                            .font(.footnote)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                    }
                }
                .accessibilityIdentifier("morde.taskDynamics.workItem.toolDetail")
            } else {
                Text(MIFTaskPresentation.stepDetailStateMessage(visibleDetail.detail_state))
                    .font(.subheadline)
                    .foregroundStyle(NanoMuseTones.secondaryText)
            }
        } else if let state = step.detail_state, state != "available" {
            Text(MIFTaskPresentation.stepDetailStateMessage(state))
                .font(.subheadline)
                .foregroundStyle(NanoMuseTones.secondaryText)
        } else if let visibleError {
            VStack(alignment: .leading, spacing: 10) {
                Text(visibleError)
                    .font(.subheadline)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                Button(AppLocalized("Retry")) {
                    loadedKey = nil
                    Task { await loadToolDetail() }
                }
                .font(.footnote.weight(.semibold))
            }
        } else if isLoading {
            ProgressView(AppLocalized("Loading details…"))
                .font(.footnote)
        } else {
            Text(AppLocalized("Task details are unavailable"))
                .font(.subheadline)
                .foregroundStyle(NanoMuseTones.secondaryText)
        }
    }

    private func detailField(_ label: String, value: String, maximumCharacters: Int = 2_000) -> some View {
        let safe = MIFTaskDynamicsSafeText.make(value, maximumCharacters: maximumCharacters)
        return VStack(alignment: .leading, spacing: 6) {
            HStack(alignment: .firstTextBaseline) {
                Text(verbatim: label)
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(NanoMuseTones.secondaryText)
                Spacer(minLength: 6)
                if safe.truncated {
                    Text(AppLocalized("Details are truncated"))
                        .font(.caption2)
                        .foregroundStyle(NanoMuseTones.muted)
                }
            }
            Text(verbatim: safe.value)
                .font(.footnote.monospaced())
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(12)
                .background(NanoMuseTones.fill, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
        }
    }

    private func loadToolDetail() async {
        guard let scopeKey = store.scopeKey else {
            loadedKey = detailRequestKey
            loadError = AppLocalized("Task details are unavailable")
            return
        }
        let requestKey = detailRequestKey
        isLoading = true
        defer {
            if store.scopeKey == scopeKey && detailRequestKey == requestKey { isLoading = false }
        }
        do {
            let value = try await store.taskStepDetail(taskID: taskID, stepID: step.id,
                minimumEventSequence: eventSequence, expectedScopeKey: scopeKey)
            guard !Task.isCancelled, store.scopeKey == scopeKey, detailRequestKey == requestKey else { return }
            detail = value
            loadError = nil
            loadedKey = requestKey
        } catch is CancellationError {
            return
        } catch {
            guard !Task.isCancelled, store.scopeKey == scopeKey, detailRequestKey == requestKey else { return }
            loadError = AppLocalized("Task details are unavailable")
            loadedKey = requestKey
        }
    }
}

private struct MIFTaskActivityFeedState {
    var items: [MordeTaskActivityItem] = []
    var watermarks: [MordeTaskActivityWatermark] = []
    var olderCursor: String?
    var watermarkCursor: String?
    var pendingAfterCursor: String?
    var isLoading = false
    var isLoadingMore = false
    var didLoad = false
    var error: String?
}

private struct MIFTaskActivityScope: Identifiable {
    let id: String
    let agentID: String?
    let unassigned: Bool

    static func agent(_ id: String) -> MIFTaskActivityScope {
        MIFTaskActivityScope(id: "agent:\(id)", agentID: id, unassigned: false)
    }

    static let unassigned = MIFTaskActivityScope(id: "unassigned", agentID: nil, unassigned: true)
}

private struct MIFTaskActivityWorkItemRow: View {
    let taskID: String
    let scopeKey: String
    let eventSequence: Int64
    let item: MordeTaskActivityItem

    var body: some View {
        NavigationLink {
            MIFTaskActivityDetailView(taskID: taskID, scopeKey: scopeKey, item: item,
                                      minimumEventSequence: eventSequence)
        } label: {
            VStack(alignment: .leading, spacing: 5) {
                HStack(spacing: 7) {
                    Text(verbatim: MIFTaskPresentation.activityTypeLabel(item.type))
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(NanoMuseTones.actionText)
                    Text(verbatim: MIFTaskPresentation.activityStatusLabel(item.status))
                        .font(.caption)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                    Spacer(minLength: 4)
                    Image(systemName: "chevron.right")
                        .font(.system(size: 11, weight: .semibold))
                        .foregroundStyle(NanoMuseTones.muted)
                }
                Text(MIFTaskDynamicsSafeText.make(item.title, maximumCharacters: 160).value)
                    .font(.system(size: 15, weight: .semibold))
                    .lineSpacing(2)
                    .fixedSize(horizontal: false, vertical: true)
                if let preview = item.preview, !preview.isEmpty {
                    Text(MIFTaskDynamicsSafeText.make(preview, maximumCharacters: 240).value)
                        .font(.system(size: 14))
                        .lineSpacing(3)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
                if item.content_state != "available" && item.content_state != "complete" {
                    Text(MIFTaskPresentation.activityContentStateMessage(item.content_state) ??
                         AppLocalized("Status unknown"))
                        .font(.footnote)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                }
                if let time = MordeTaskResponsePolicy.stepTimeLabel(item.created_at ?? "") {
                    Text(verbatim: time)
                        .font(.caption)
                        .foregroundStyle(NanoMuseTones.muted)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .padding(.leading, 22)
        .padding(.bottom, 16)
        .accessibilityIdentifier("morde.task.activityItem.\(item.id)")
    }
}

private struct MIFTaskActivityDetailView: View {
    @StateObject private var store = MIFTaskPageStore.shared
    @Environment(\.dismiss) private var dismiss
    let taskID: String
    let scopeKey: String
    let item: MordeTaskActivityItem
    let minimumEventSequence: Int64
    @State private var loadedScopeKey: String?
    @State private var accumulatedContent = ""
    @State private var currentSource: String?
    @State private var completeness: String?
    @State private var nextCursor: String?
    @State private var isLoading = false
    @State private var isLoadingMore = false
    @State private var accessRevoked = false
    @State private var loadError: String?

    var body: some View {
        Group {
            if store.scopeKey == scopeKey {
                VStack(spacing: 0) {
                    HStack(spacing: 10) {
                        NanoMuseRoundButton(symbol: "chevron.left", label: AppLocalized("Back"), size: 38) {
                            dismiss()
                        }
                        .accessibilityIdentifier("morde.task.activityDetail.back")
                        Text(AppLocalized("Details"))
                            .font(.headline.weight(.semibold))
                            .accessibilityIdentifier("morde.task.activityDetail.title")
                        Spacer(minLength: 0)
                    }
                    .padding(.horizontal, 22)
                    .frame(minHeight: 52)
                    .background(NanoMuseTones.canvas)
                    ScrollView {
                        VStack(alignment: .leading, spacing: 14) {
                            if accessRevoked || store.inaccessibleTaskIDs.contains(taskID) {
                                Text(AppLocalized("This detail is restricted"))
                                    .font(.subheadline)
                                    .foregroundStyle(NanoMuseTones.secondaryText)
                                    .accessibilityIdentifier("morde.task.activityDetail.revoked")
                            } else {
                                Text(MIFTaskDynamicsSafeText.make(item.title, maximumCharacters: 240).value)
                                    .font(.title3.weight(.semibold))
                                    .fixedSize(horizontal: false, vertical: true)
                                HStack(spacing: 8) {
                                    Text(verbatim: MIFTaskPresentation.activityTypeLabel(item.type))
                                    Text("·")
                                    Text(verbatim: MIFTaskPresentation.activityStatusLabel(item.status))
                                }
                                .font(.caption.weight(.medium))
                                .foregroundStyle(NanoMuseTones.secondaryText)
                                if let displayName = item.display_name {
                                    Text(MIFTaskDynamicsSafeText.make(displayName, maximumCharacters: 160).value)
                                        .font(.caption)
                                        .foregroundStyle(NanoMuseTones.secondaryText)
                                }
                                if let version = item.task_version {
                                    Text(String(format: AppLocalized("Task version %lld"), version))
                                        .font(.caption)
                                        .foregroundStyle(NanoMuseTones.muted)
                                }
                                if item.content_state != "available" && item.content_state != "complete" {
                                    Text(MIFTaskPresentation.activityContentStateMessage(item.content_state) ??
                                         AppLocalized("Status unknown"))
                                        .font(.subheadline)
                                        .foregroundStyle(NanoMuseTones.secondaryText)
                                        .accessibilityIdentifier("morde.task.activityDetail.contentState")
                                }
                                if let completeness,
                                   let message = MIFTaskPresentation.activityContentStateMessage(completeness) {
                                    Text(message)
                                        .font(.subheadline)
                                        .foregroundStyle(NanoMuseTones.secondaryText)
                                        .accessibilityIdentifier("morde.task.activityDetail.completeness")
                                }
                                if let source = currentSource {
                                    Text(String(format: AppLocalized("Source: %@"),
                                        MIFTaskDynamicsSafeText.make(source, maximumCharacters: 80).value))
                                        .font(.caption)
                                        .foregroundStyle(NanoMuseTones.muted)
                                }
                                if !accumulatedContent.isEmpty {
                                    Text(MIFTaskDynamicsSafeText.make(accumulatedContent, maximumCharacters: 1_000_000).value)
                                        .font(.footnote.monospaced())
                                        .textSelection(.enabled)
                                        .fixedSize(horizontal: false, vertical: true)
                                        .frame(maxWidth: .infinity, alignment: .leading)
                                        .padding(12)
                                        .background(NanoMuseTones.fill, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                                        .accessibilityIdentifier("morde.task.activityDetail.content")
                                } else if item.content_state == "available" || item.content_state == "complete" {
                                    Text(AppLocalized("Content unavailable"))
                                        .font(.footnote)
                                        .foregroundStyle(NanoMuseTones.secondaryText)
                                }
                                if let loadError {
                                    VStack(alignment: .leading, spacing: 8) {
                                        Text(loadError)
                                            .font(.footnote)
                                            .foregroundStyle(NanoMuseTones.secondaryText)
                                        Button(AppLocalized("Retry")) { Task { await loadContent(cursor: nil, reset: true) } }
                                    }
                                }
                                if isLoading || isLoadingMore {
                                    ProgressView(AppLocalized("Loading details…"))
                                        .font(.footnote)
                                }
                                if nextCursor != nil {
                                    Button(AppLocalized("More")) { Task { await loadContent(cursor: nextCursor, reset: false) } }
                                        .disabled(isLoading || isLoadingMore)
                                        .accessibilityIdentifier("morde.task.activityDetail.more")
                                }
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(22)
                    }
                    .background(NanoMuseTones.canvas)
                }
            }
        }
        .background(NanoMuseTones.canvas)
        .toolbar(.hidden, for: .navigationBar)
        .onChange(of: store.scopeKey) { nextScope in
            loadedScopeKey = nil
            accumulatedContent = ""
            currentSource = nil
            completeness = nil
            nextCursor = nil
            loadError = nil
            accessRevoked = nextScope != scopeKey || store.inaccessibleTaskIDs.contains(taskID)
            if !accessRevoked { Task { await loadContent(cursor: nil, reset: true, scopeKey: scopeKey) } }
        }
        .onChange(of: store.inaccessibleTaskIDs) { inaccessible in
            if inaccessible.contains(taskID) { revokeAccess() }
        }
        .task(id: "\(store.scopeKey ?? "")-\(taskID)-\(item.id)-\(minimumEventSequence)") {
            guard store.scopeKey == scopeKey else { return }
            await loadContent(cursor: nil, reset: true)
        }
    }

    @MainActor
    private func loadContent(cursor: String?, reset: Bool, scopeKey requestedScope: String? = nil) async {
        guard !accessRevoked, !store.inaccessibleTaskIDs.contains(taskID),
              let activeScope = requestedScope ?? store.scopeKey,
              activeScope == store.scopeKey else { return }
        if reset {
            accumulatedContent = ""
            currentSource = nil
            completeness = nil
            nextCursor = nil
            loadError = nil
        }
        if cursor == nil { isLoading = true } else { isLoadingMore = true }
        defer {
            if loadedScopeKey == activeScope || store.scopeKey == activeScope {
                isLoading = false
                isLoadingMore = false
            }
        }
        do {
            let page = try await store.taskActivityContent(taskID: taskID, recordID: item.id,
                cursor: cursor, expectedScopeKey: activeScope)
            guard !Task.isCancelled, !accessRevoked, !store.inaccessibleTaskIDs.contains(taskID),
                  activeScope == store.scopeKey else { return }
            if page.completeness == "restricted" {
                revokeAccess()
                return
            }
            if page.content != nil {
                let combined = reset ? page.content ?? "" : accumulatedContent + (page.content ?? "")
                guard combined.utf8.count <= MordeTaskActivityPolicy.maximumRecordBytes else {
                    loadError = AppLocalized("This record exceeds the 1 MiB display limit")
                    return
                }
                accumulatedContent = combined
            }
            currentSource = page.source
            completeness = page.completeness
            nextCursor = page.next_cursor
            loadError = nil
            loadedScopeKey = activeScope
        } catch {
            guard !Task.isCancelled, !accessRevoked, !store.inaccessibleTaskIDs.contains(taskID),
                  activeScope == store.scopeKey else { return }
            let failure = error as NSError
            if failure.domain == "Morde", [401, 403, 404].contains(failure.code) {
                revokeAccess()
            } else {
                loadError = AppLocalized("Task details are unavailable")
            }
        }
    }

    private func revokeAccess() {
        loadedScopeKey = nil
        accumulatedContent = ""
        currentSource = nil
        completeness = nil
        nextCursor = nil
        loadError = nil
        accessRevoked = true
    }
}

@MainActor
struct MIFTaskDetailView: View {
    let taskID: String
    var scrollToActivity = false
    var taskDynamicsMode = false
    @StateObject private var store = MIFTaskPageStore.shared
    @Environment(\.dismiss) private var dismiss
    @Environment(\.scenePhase) private var scenePhase
    @State private var loadedScopeKey: String?
    @State private var requestedScopeKey: String?
    @State private var requestedTaskID: String?
    @State private var detailError: String?
    @State private var isLoadingDetail = false
    @State private var isPerformingAction = false
    @State private var confirmsCancel = false
    @State private var detailGeneration = UUID()
    @State private var actionGeneration = UUID()
    @State private var clarificationAnswer = ""
    @State private var clarificationFileDeliveryIntents: [String: String] = [:]
    @State private var fileFetchPreview: MIFTaskFileFetchPreview?
    @State private var fileFetchToCancel: MordeTaskFileFetch?
    @State private var fileFetchToDelete: MordeTaskFileFetch?
    @State private var fileFetchActionError: String?
    @State private var isPerformingFileFetchAction = false
    @State private var approvalActionID: String?
    @State private var approvalActionMessage: String?
    @State private var activityFeeds: [String: MIFTaskActivityFeedState] = [:]
    @FocusState private var isClarificationFocused: Bool

    private var taskSecondaryText: Color {
        NanoMuseTones.secondaryText
    }

    private var taskStepConnector: Color {
        NanoMuseTones.hairline
    }

    private var task: MordeTask? {
        guard loadedScopeKey == store.scopeKey else { return nil }
        return store.details[taskID]
    }

    private var taskActivityItems: [MordeTaskActivityItem] {
        guard loadedScopeKey == store.scopeKey else { return [] }
        return activityFeeds.values.flatMap(\.items)
    }

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 10) {
                NanoMuseRoundButton(symbol: "chevron.left", label: AppLocalized("Back"), size: 38) {
                    dismiss()
                }
                .accessibilityIdentifier("morde.task.back")
                Text(task.map { taskDynamicsMode ? MIFTaskDynamicsPresentation.title($0) : $0.displayTitle }
                     ?? AppLocalized("Task"))
                    .font(.headline.weight(.semibold))
                    .tracking(-0.17)
                    .lineLimit(1)
                    .accessibilityIdentifier("morde.task.objective")
                Spacer(minLength: 0)
            }
            .padding(.horizontal, 22)
            .frame(minHeight: 52)
            .background(NanoMuseTones.canvas)
            ScrollViewReader { proxy in
                ScrollView {
                    VStack(spacing: 14) {
                        detailContent
                    }
                    .padding(.top, 2)
                    .padding(.bottom, 14)
                    .nmOnChange(of: task?.id) { _ in
                        guard scrollToActivity, task != nil else { return }
                        DispatchQueue.main.async {
                            withAnimation(.easeInOut(duration: 0.2)) {
                                proxy.scrollTo("morde.task.activity.\(taskID)", anchor: .top)
                            }
                        }
                    }
                }
                .background(NanoMuseTones.canvas)
                .accessibilityIdentifier("morde.task.detailScroll")
            }
        }
        .safeAreaInset(edge: .bottom, spacing: 0) {
            if !taskDynamicsMode, hasActionFooter, let task {
                taskActions(task)
                    .padding(.bottom, isClarificationFocused ? 0 : 104)
            }
        }
        .background(NanoMuseTones.canvas.ignoresSafeArea())
        .toolbar(.hidden, for: .navigationBar)
        .toolbar {
            ToolbarItemGroup(placement: .keyboard) {
                Spacer()
                Button(AppLocalized("Done")) { isClarificationFocused = false }
                    .accessibilityIdentifier("morde.task.clarification.keyboardDone")
            }
        }
        .confirmationDialog(AppLocalized("Cancel this task?"), isPresented: $confirmsCancel,
                            titleVisibility: .visible) {
            Button(AppLocalized("Cancel task"), role: .destructive) {
                guard let option = actionOptions.first(where: { $0.kind == .cancel }) else { return }
                Task { await perform(option, taskID: taskID) }
            }
            .disabled(isLoadingDetail || detailError != nil || store.actionInFlight)
            Button(AppLocalized("Back"), role: .cancel) {}
        }
        .confirmationDialog(AppLocalized("Cancel this file request?"), isPresented: Binding(
            get: { fileFetchToCancel != nil }, set: { if !$0 { fileFetchToCancel = nil } }),
            titleVisibility: .visible) {
            Button(AppLocalized("Cancel file request"), role: .destructive) {
                guard let fetch = fileFetchToCancel else { return }
                fileFetchToCancel = nil
                Task { await cancelFileFetch(fetch) }
            }
            .accessibilityIdentifier("morde.task.fileFetch.confirmCancel")
            Button(AppLocalized("Back"), role: .cancel) { fileFetchToCancel = nil }
        } message: {
            Text(fileFetchToCancel.map { String(format: AppLocalized("Cancel fetch for %@?"), $0.relative_path) } ?? "")
        }
        .confirmationDialog(AppLocalized("Delete retained file copy?"), isPresented: Binding(
            get: { fileFetchToDelete != nil }, set: { if !$0 { fileFetchToDelete = nil } }),
            titleVisibility: .visible) {
            Button(AppLocalized("Delete cloud copy"), role: .destructive) {
                guard let fetch = fileFetchToDelete else { return }
                fileFetchToDelete = nil
                Task { await deleteFileFetchCopy(fetch) }
            }
            .accessibilityIdentifier("morde.task.fileFetch.confirmDelete")
            Button(AppLocalized("Back"), role: .cancel) { fileFetchToDelete = nil }
        } message: {
            Text(AppLocalized("The PC source file and Task history are unaffected."))
        }
        .sheet(item: $fileFetchPreview) { preview in
            MordeWorkspaceQuickLook(url: preview.url)
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("morde.task.fileFetch.preview")
                .onDisappear { removeFileFetchPreview(preview) }
        }
        .onChange(of: store.scopeKey) { _ in
            closeFileFetchPreview()
            fileFetchToCancel = nil
            fileFetchToDelete = nil
            fileFetchActionError = nil
            approvalActionID = nil
            approvalActionMessage = nil
            activityFeeds = [:]
        }
        .onChange(of: store.inaccessibleTaskIDs) { inaccessible in
            if inaccessible.contains(taskID) { activityFeeds = [:] }
        }
        .task(id: "\(store.scopeKey ?? "")-\(taskID)") {
            await loadDetail(scope: store.scopeKey, taskID: taskID)
        }
        .task(id: "\(store.scopeKey ?? "")-\(taskID)-activity-\(scenePhase)-\(store.details[taskID]?.status ?? "")") {
            guard scenePhase == .active, store.isSignedIn, let scopeKey = store.scopeKey else { return }
            for _ in 0..<50 where store.details[taskID] == nil {
                if Task.isCancelled || store.scopeKey != scopeKey { return }
                try? await Task.sleep(nanoseconds: 100_000_000)
            }
            guard !Task.isCancelled, scopeKey == store.scopeKey,
                  let initialTask = store.details[taskID] else { return }
            let hasLoadedActivity = activityFeeds.values.contains(where: \.didLoad)
            await refreshTaskActivities(task: initialTask, scopeKey: scopeKey, incremental: hasLoadedActivity)
            while !Task.isCancelled, scenePhase == .active, scopeKey == store.scopeKey {
                guard let current = store.details[taskID], MordeTaskActivityPolicy.shouldPoll(status: current.status) else {
                    break
                }
                try? await Task.sleep(nanoseconds: 3_000_000_000)
                guard !Task.isCancelled, scenePhase == .active, scopeKey == store.scopeKey,
                      let refreshed = store.details[taskID] else { return }
                await refreshTaskActivities(task: refreshed, scopeKey: scopeKey, incremental: true)
            }
        }
        .task(id: "\(store.scopeKey ?? "")-\(taskID)-file-fetches") {
            guard !taskDynamicsMode, store.isSignedIn, let scope = store.scopeKey else { return }
            while !Task.isCancelled, scope == store.scopeKey {
                do { try await store.refreshFileFetches(taskID: taskID) }
                catch { if Task.isCancelled { return } }
                let taskFinished = ["completed", "failed", "cancelled"].contains(store.details[taskID]?.status ?? "")
                let fetchInFlight = (store.fileFetches[taskID] ?? []).contains {
                    !["completed", "cancelled", "failed"].contains($0.status)
                }
                if taskFinished && !fetchInFlight && store.fileFetchErrors[taskID] == nil { return }
                try? await Task.sleep(nanoseconds: 3_000_000_000)
            }
        }
        .onDisappear { closeFileFetchPreview() }
    }

    @ViewBuilder
    private var detailContent: some View {
        if !store.isSignedIn {
            MIFTaskNotice(text: AppLocalized("Sign in to view Morde tasks"), symbol: "person.crop.circle")
        } else if let task {
            if isLoadingDetail {
                ProgressView(AppLocalized("Refreshing task details…"))
                    .frame(maxWidth: .infinity, minHeight: 40)
            }
            if let detailError {
                MIFTaskInlineError(message: detailError)
            }
            if approvalActionID != nil, let approvalActionMessage {
                Text(approvalActionMessage)
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("morde.task.approval.result")
            }
            if let title = task.authoredTitle, title != task.objective, !task.objective.isEmpty {
                Text(MIFTaskDynamicsSafeText.make(task.objective, maximumCharacters: 1_000).value)
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .accessibilityIdentifier("morde.task.originalObjective")
            }
            if taskDynamicsMode {
                taskDynamicsContent(task)
            } else {
                taskSummary(task)
                taskValidation(task)
                MIFTaskQueuePrioritySection(task: task, busy: isPerformingAction || store.actionInFlight || isLoadingDetail || detailError != nil) { priority in
                    Task { await changeQueuePriority(priority, taskID: task.id) }
                }
                MIFTaskBillingSection(task: task)
                MIFTaskPlanSection(task: task)
                MIFTaskRequirementRebaseReviewSection(task: task,
                    busy: isLoadingDetail || detailError != nil)
                taskSteps(task)
                taskRelationships(task)
                taskPendingRequest(task)
                taskClarification(task)
                taskActivity(task)
                taskArtifacts(task)
                taskFileFetches(task)
            }
        } else if isLoadingDetail {
            ProgressView(AppLocalized("Loading tasks…"))
                .frame(maxWidth: .infinity, minHeight: 150)
        } else if let message = detailError ?? store.timelineErrors[taskID] {
            MIFTaskErrorState(message: message)
        } else {
            MIFTaskNotice(text: AppLocalized("Task details unavailable"), symbol: "exclamationmark.circle")
        }
    }

    @ViewBuilder
    private func taskDynamicsContent(_ task: MordeTask) -> some View {
        let steps = MIFTaskPresentation.visibleSteps(task.steps,
            waitingForRevisionStart: task.isWaitingForRevisionStart)
        let activities = taskActivityItems
        let groups = MIFTaskPresentation.agentGroups(task, steps: steps, activities: activities)
        let stepsByID = Dictionary(grouping: steps, by: \.id)
        let activitiesByID = Dictionary(grouping: activities, by: \.id)
        VStack(alignment: .leading, spacing: 0) {
            HStack(spacing: 8) {
                Text(MIFTaskDynamicsPresentation.statusLabel(task.status, waitingReason: task.waiting_reason,
                                                            stopRequestStatus: task.stop_request?.status))
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(MIFTaskDynamicsPresentation.isExecuting(task.status)
                        ? NanoMuseTones.actionText : NanoMuseTones.secondaryText)
                    .padding(.horizontal, 10)
                    .padding(.vertical, 6)
                    .background(MIFTaskDynamicsPresentation.isExecuting(task.status)
                        ? NanoMuseTones.brandSoft : NanoMuseTones.fill, in: Capsule())
                    .accessibilityIdentifier("morde.taskDynamics.status")
                Text(verbatim: MordeTaskResponsePolicy.stepTimeLabel(task.updated_at) ?? "")
                    .font(.caption)
                    .foregroundStyle(NanoMuseTones.muted)
            }
            .padding(.bottom, 12)

            if steps.isEmpty && groups.isEmpty && activities.isEmpty {
                taskActivityEmptyState(task: task,
                    fallback: task.steps == nil ? AppLocalized("Step details unavailable") : AppLocalized("No recorded steps"))
            } else {
                ForEach(groups) { group in
                    VStack(alignment: .leading, spacing: 0) {
                        MIFTaskDynamicsAgentHeader(group: group)
                        if group.stepIDs.isEmpty && group.activityIDs.isEmpty {
                            Text(AppLocalized("No recorded steps"))
                                .font(.footnote)
                                .foregroundStyle(NanoMuseTones.secondaryText)
                                .padding(.leading, 34)
                                .padding(.bottom, 12)
                        } else {
                            ForEach(Array(group.stepIDs.enumerated()), id: \.offset) { index, stepID in
                                if let step = stepsByID[stepID]?.first {
                                    MIFTaskDynamicsWorkItemRow(taskID: task.id,
                                        eventSequence: task.event_sequence ?? 0,
                                        step: step,
                                        marker: MIFTaskPresentation.stepMarker(step),
                                        showsConnector: index < group.stepIDs.count - 1)
                                }
                            }
                        }
                        if !group.stepIDs.isEmpty && !group.activityIDs.isEmpty {
                            Text(AppLocalized("Order across sources is unconfirmed"))
                                .font(.caption2)
                                .foregroundStyle(NanoMuseTones.muted)
                                .padding(.leading, 34)
                                .padding(.bottom, 6)
                        }
                        ForEach(group.activityIDs, id: \.self) { activityID in
                            if let item = activitiesByID[activityID]?.first, let scopeKey = store.scopeKey {
                                MIFTaskActivityWorkItemRow(taskID: task.id, scopeKey: scopeKey,
                                    eventSequence: task.event_sequence ?? 0, item: item)
                            }
                        }
                        taskActivityFeedFooter(group)
                    }
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("morde.taskDynamics.agentGroup.\(group.id)")
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 22)
        .padding(.top, 8)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("morde.taskDynamics.process")

        MIFTaskRequirementRebaseReviewSection(task: task,
            busy: isLoadingDetail || detailError != nil)
        taskPendingRequest(task)
        taskClarification(task)
    }

    private var actionOptions: [MIFTaskActionOption] {
        guard let task else { return [] }
        return MIFTaskActionRules.options(for: task)
    }

    private var hasActionFooter: Bool {
        guard let task else { return false }
        return !actionOptions.isEmpty || store.actionErrors[task.id] != nil
    }

    private func taskSummary(_ task: MordeTask) -> some View {
        let step = task.displayedCurrentStep == task.statusLabel ? nil : task.displayedCurrentStep
        let details = [task.statusLabel, step, task.result]
            .compactMap { $0 }
            .filter { !$0.isEmpty }
        return Text(details.joined(separator: " · "))
            .font(.system(size: 14.5))
            .foregroundStyle(taskSecondaryText)
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, 22)
            .padding(.top, 2)
            .accessibilityIdentifier("morde.task.status")
    }

    private func taskValidation(_ task: MordeTask) -> some View {
        let state = MIFTaskValidationPresentation.state(for: task.validation)
        return MIFTaskSection(title: AppLocalized("Task validation")) {
            VStack(alignment: .leading, spacing: 8) {
                Text(MIFTaskValidationPresentation.label(for: task.validation))
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(MIFTaskValidationPresentation.foregroundColor(for: state))
                    .padding(.horizontal, 9)
                    .padding(.vertical, 5)
                    .background(MIFTaskValidationPresentation.backgroundColor(for: state), in: Capsule())
                    .accessibilityIdentifier("morde.task.validation.state")
                Text(MIFTaskValidationPresentation.explanation(for: task.validation))
                    .font(.footnote)
                    .foregroundStyle(taskSecondaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("morde.task.validation.explanation")
            }
            .padding(14)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(NanoMuseTones.surface, in: RoundedRectangle(cornerRadius: 20, style: .continuous))
            .overlay(RoundedRectangle(cornerRadius: 20, style: .continuous)
                .strokeBorder(NanoMuseTones.hairline))
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("morde.task.validation")
        }
    }

    @ViewBuilder
    private func taskRelationships(_ task: MordeTask) -> some View {
        let dependencies = task.dependencies ?? []
        let childJobs = task.child_jobs ?? []
        if !dependencies.isEmpty || !childJobs.isEmpty || task.result_review != nil {
            MIFTaskSection(title: AppLocalized("Task relationships")) {
                VStack(alignment: .leading, spacing: 14) {
                    if !dependencies.isEmpty {
                        VStack(alignment: .leading, spacing: 8) {
                            Text(AppLocalized("Dependencies"))
                                .font(.subheadline.weight(.semibold))
                            ForEach(dependencies, id: \.task_id) { dependency in
                                HStack(alignment: .top, spacing: 10) {
                                    Image(systemName: dependency.satisfied ? "checkmark.circle.fill" : "clock")
                                        .foregroundStyle(dependency.satisfied ? NanoMuseTones.success : NanoMuseTones.warning)
                                        .accessibilityHidden(true)
                                    VStack(alignment: .leading, spacing: 3) {
                                        Text(String(format: AppLocalized("%@ · required revision %lld"),
                                                    dependency.task_id, dependency.required_revision))
                                            .font(.subheadline.weight(.medium))
                                        Text(NSLocalizedString(MordeTaskStatusPresentation.localizationKey(
                                            status: dependency.task_status), comment: "Task dependency status"))
                                            .font(.caption)
                                            .foregroundStyle(taskSecondaryText)
                                    }
                                    Spacer(minLength: 4)
                                    Text(AppLocalized(dependency.satisfied ? "Dependency satisfied" : "Waiting for dependency"))
                                        .font(.caption.weight(.medium))
                                        .foregroundStyle(dependency.satisfied ? NanoMuseTones.success : NanoMuseTones.warning)
                                        .multilineTextAlignment(.trailing)
                                }
                                .accessibilityElement(children: .combine)
                                .accessibilityIdentifier("morde.task.dependency.\(dependency.task_id).\(dependency.required_revision)")
                            }
                        }
                        .accessibilityIdentifier("morde.task.dependencies")
                    }

                    if !childJobs.isEmpty {
                        VStack(alignment: .leading, spacing: 8) {
                            Text(AppLocalized("Child jobs"))
                                .font(.subheadline.weight(.semibold))
                                .accessibilityIdentifier("morde.task.childJobs")
                            ForEach(childJobs, id: \.job_id) { job in
                                HStack(alignment: .top, spacing: 10) {
                                    VStack(alignment: .leading, spacing: 3) {
                                        Text(job.title)
                                            .font(.subheadline.weight(.medium))
                                            .fixedSize(horizontal: false, vertical: true)
                                        Text(String(format: AppLocalized("Revision %lld"), job.task_revision))
                                            .font(.caption)
                                            .foregroundStyle(taskSecondaryText)
                                    }
                                    Spacer(minLength: 4)
                                    Text(MIFTaskPresentation.stepStatusLabel(job.status))
                                        .font(.caption.weight(.medium))
                                        .foregroundStyle(taskSecondaryText)
                                        .multilineTextAlignment(.trailing)
                                }
                                .accessibilityElement(children: .combine)
                                .accessibilityIdentifier("morde.task.childJob.\(job.id)")
                            }
                        }
                    }

                    if let review = task.result_review {
                        VStack(alignment: .leading, spacing: 6) {
                            Text(AppLocalized("Task result review"))
                                .font(.subheadline.weight(.semibold))
                            Text(resultReviewLabel(review.state))
                                .font(.subheadline)
                            Text(String(format: AppLocalized("Source %@ · revision %lld · event %lld"),
                                        review.source_task_id, review.source_task_revision,
                                        review.source_event_sequence))
                                .font(.caption)
                                .foregroundStyle(taskSecondaryText)
                                .fixedSize(horizontal: false, vertical: true)
                        }
                        .accessibilityElement(children: .combine)
                        .accessibilityIdentifier("morde.task.resultReview")
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(16)
            }
        }
    }

    private func resultReviewLabel(_ state: String) -> String {
        switch state {
        case "pending": return AppLocalized("Result review pending")
        case "processing": return AppLocalized("Result review processing")
        case "published": return AppLocalized("Result published")
        case "failed": return AppLocalized("Result review failed")
        default: return AppLocalized("Result review status unknown")
        }
    }

    @ViewBuilder
    private func taskPendingRequest(_ task: MordeTask) -> some View {
        if let pending = task.pending_request {
            MIFTaskSection(title: AppLocalized("Approvals")) {
                VStack(alignment: .leading, spacing: 10) {
                    Text(pending.title)
                        .font(.body.weight(.semibold))
                        .fixedSize(horizontal: false, vertical: true)
                    if let object = pending.object, !object.isEmpty {
                        Text(object)
                            .font(.footnote)
                            .fixedSize(horizontal: false, vertical: true)
                            .accessibilityIdentifier("morde.task.approval.object")
                    }
                    Text(pending.content)
                        .font(.subheadline)
                        .fixedSize(horizontal: false, vertical: true)
                    Text(pending.impact)
                        .font(.footnote)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                    Text(MIFApprovalDecisionPresentation.scopeNotice)
                        .font(.footnote)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityIdentifier("morde.task.approval.scope-notice")
                    ForEach(Array(MordeTaskApprovalDisclosurePresentation.lines(pending.disclosures).enumerated()), id: \.offset) { index, line in
                        Text(line)
                            .font(.footnote)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                            .accessibilityIdentifier("morde.task.approval.disclosure.\(index)")
                    }

                    if let expiresAt = pending.expirationDate {
                        Text(String(format: AppLocalized("Expires: %@"), expiresAt.formatted(date: .abbreviated, time: .shortened)))
                            .font(.footnote)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                    }

                    TimelineView(.periodic(from: .now, by: 1)) { timeline in
                        if pending.isExpired {
                            Text(AppLocalized("Approval expired; the requested action was not run."))
                                .font(.footnote.weight(.semibold))
                                .foregroundStyle(NanoMuseTones.secondaryText)
                                .accessibilityIdentifier("morde.task.approval.expired")
                        } else if pending.deadlineHasPassed(at: timeline.date) {
                            Text(AppLocalized("Approval deadline passed; refresh to confirm its status."))
                                .font(.footnote)
                                .foregroundStyle(NanoMuseTones.secondaryText)
                                .accessibilityIdentifier("morde.task.approval.deadline.\(pending.id)")
                        } else if !pending.canRespond(task: task, at: timeline.date) {
                            Text(AppLocalized("Approval status is unknown; refresh task details before acting."))
                                .font(.footnote)
                                .foregroundStyle(NanoMuseTones.secondaryText)
                                .accessibilityIdentifier("morde.task.approval.unknown.\(pending.id)")
                        } else if pending.kind == nil || pending.kind == "approval" {
                            if pending.media_preview_operation_id != nil {
                                store.mediaApprovalControls(task: task, pending: pending)
                                    .disabled(isLoadingDetail || detailError != nil)
                            } else {
                                HStack {
                                    Button(AppLocalized("Reject"), role: .destructive) {
                                        Task { await respondToApproval(pending, taskID: task.id, decision: "reject") }
                                    }
                                    .accessibilityIdentifier("morde.task.approval.reject.\(pending.id)")
                                    Spacer()
                                    Button(AppLocalized("Approve")) {
                                        Task { await respondToApproval(pending, taskID: task.id, decision: "approve") }
                                    }
                                    .buttonStyle(.borderedProminent)
                                    .tint(NanoMuseTones.action)
                                    .accessibilityIdentifier("morde.task.approval.approve.\(pending.id)")
                                }
                                .disabled(store.actionInFlight || isLoadingDetail || detailError != nil ||
                                          !MIFApprovalInboxPolicy.canRespond(pending: pending, task: task, at: timeline.date))
                            }
                        }
                    }

                    if let error = store.actionErrors[task.id] {
                        MIFTaskInlineError(message: error)
                    }
                }
                .padding(16)
            }
        }
    }

    @ViewBuilder
    private func taskClarification(_ task: MordeTask) -> some View {
        if let clarification = task.clarification_request {
            let isFileDeliveryClarification = clarification.isFileDeliveryIntent
            let hasBoundWorkspace = task.workspace_id.map { !$0.isEmpty } == true
            let clarificationKey = "\(task.id):\(clarification.id):\(clarification.version)"
            let selectedFileDeliveryIntent = clarificationFileDeliveryIntents[clarificationKey] ?? ""
            MIFTaskSection(title: AppLocalized("Waiting for your input")) {
                VStack(alignment: .leading, spacing: 10) {
                    Text(clarification.question)
                        .font(.body)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityIdentifier("morde.task.clarification.question")
                    TextField(AppLocalized("回复"), text: $clarificationAnswer, axis: .vertical)
                        .lineLimit(3...6)
                        .textFieldStyle(.plain)
                        .padding(12)
                        .background(NanoMuseTones.surface, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
                        .overlay(RoundedRectangle(cornerRadius: 16, style: .continuous)
                            .strokeBorder(NanoMuseTones.brandTint, lineWidth: 1.5))
                        .focused($isClarificationFocused)
                        .disabled(store.actionInFlight || isLoadingDetail || detailError != nil)
                        .accessibilityIdentifier("morde.task.clarification.answer")
                    if isFileDeliveryClarification {
                        Picker(AppLocalized("File delivery"), selection: Binding(
                            get: { selectedFileDeliveryIntent == "required" && !hasBoundWorkspace
                                ? "" : selectedFileDeliveryIntent },
                            set: { clarificationFileDeliveryIntents[clarificationKey] = $0.isEmpty ? nil : $0 }
                        )) {
                            Text(AppLocalized("Choose one")).tag("")
                            Text(AppLocalized("Chat answer only")).tag("none")
                                .accessibilityIdentifier("morde.task.clarification.fileDeliveryIntent.none")
                            if hasBoundWorkspace {
                                Text(AppLocalized("Deliver a file")).tag("required")
                                    .accessibilityIdentifier("morde.task.clarification.fileDeliveryIntent.required")
                            }
                        }
                        .disabled(store.actionInFlight || isLoadingDetail || detailError != nil)
                        .accessibilityIdentifier("morde.task.clarification.fileDeliveryIntent")
                        if !hasBoundWorkspace {
                            Text("需要交付文件时，请先绑定 Workspace，再重新提交此澄清。")
                                .font(.footnote).foregroundStyle(NanoMuseTones.secondaryText)
                                .accessibilityIdentifier("morde.task.clarification.workspaceGuidance")
                        }
                    }
                    Button {
                        guard let requestScope = loadedScopeKey,
                              requestScope == store.scopeKey,
                              task.id == self.taskID,
                              !store.actionInFlight, !isLoadingDetail, detailError == nil else { return }
                        let requestGeneration = detailGeneration
                        let requestTaskID = task.id
                        let requestAnswer = clarificationAnswer
                        let requestFileDeliveryIntent = isFileDeliveryClarification ? selectedFileDeliveryIntent : nil
                        isClarificationFocused = false
                        Task {
                            let accepted = await store.answerClarification(
                                taskID: requestTaskID, clarificationID: clarification.id,
                                version: clarification.version, answer: requestAnswer,
                                fileDeliveryIntent: requestFileDeliveryIntent)
                            guard !Task.isCancelled, requestGeneration == detailGeneration,
                                  requestScope == store.scopeKey, requestTaskID == self.taskID else { return }
                            if accepted, store.details[requestTaskID]?.clarification_request?.id != clarification.id {
                                clarificationAnswer = ""
                                clarificationFileDeliveryIntents[clarificationKey] = nil
                            }
                        }
                    } label: {
                        Label(AppLocalized("Send"), systemImage: "arrow.up")
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(NanoMuseTones.action)
                    .disabled(store.actionInFlight || isLoadingDetail || detailError != nil ||
                              !MordeTaskResponsePolicy.hasValidAnswer(clarificationAnswer) ||
                              (isFileDeliveryClarification && (![
                                "none", "required",
                              ].contains(selectedFileDeliveryIntent) ||
                                (selectedFileDeliveryIntent == "required" && !hasBoundWorkspace))))
                    .accessibilityIdentifier("morde.task.clarification.submit")

                    if let error = store.actionErrors[task.id] {
                        MIFTaskInlineError(message: error)
                    }
                }
                .padding(16)
            }
        }
    }

    private func respondToApproval(_ pending: MordeTask.Pending, taskID: String, decision: String) async {
        guard let scope = loadedScopeKey, scope == store.scopeKey, taskID == self.taskID,
              !store.actionInFlight, !isLoadingDetail, detailError == nil,
              let task = store.details[taskID],
              MIFApprovalInboxPolicy.canRespond(pending: pending, task: task),
              let decisionValue = MIFApprovalDecision(rawValue: decision) else { return }
        approvalActionID = pending.id
        approvalActionMessage = nil
        let accepted = await store.respondToApproval(taskID: taskID, approvalID: pending.id,
                                                     version: pending.version, decision: decision)
        guard scope == store.scopeKey, taskID == self.taskID else { return }
        if accepted {
            approvalActionMessage = MIFApprovalDecisionPresentation.acceptedMessage(
                decision: decisionValue, currentStatus: store.details[taskID]?.statusLabel)
        }
    }

    @ViewBuilder
    private func taskActions(_ task: MordeTask) -> some View {
        let options = MIFTaskActionRules.options(for: task)
        if !options.isEmpty || store.actionErrors[task.id] != nil {
            VStack(spacing: 8) {
                if let actionError = store.actionErrors[task.id] {
                    MIFTaskInlineError(message: actionError)
                }
                if options.contains(where: { $0.kind == .retryBatchItem }) {
                    VStack(spacing: 8) {
                        ForEach(options) { option in
                            taskActionButton(option, taskID: task.id)
                        }
                    }
                } else if !options.isEmpty {
                    HStack(spacing: 10) {
                        ForEach(options) { option in
                            taskActionButton(option, taskID: task.id)
                        }
                    }
                }
            }
            .padding(.horizontal, 22)
            .padding(.top, 10)
            .padding(.bottom, 10)
            .background(NanoMuseTones.canvas)
        }
    }

    private func taskActionButton(_ option: MIFTaskActionOption, taskID: String) -> some View {
        let actionColor = option.kind == .cancel
            ? NanoMuseTones.danger
            : NanoMuseTones.action
        let isDisabled = isPerformingAction || store.actionInFlight || isLoadingDetail || detailError != nil
        return Button {
            if option.kind == .cancel {
                confirmsCancel = true
            } else {
                Task { await perform(option, taskID: taskID) }
            }
        } label: {
            HStack(spacing: 8) {
                if isPerformingAction {
                    ProgressView().controlSize(.small).tint(.white)
                }
                Text(option.title)
                    .lineLimit(1)
                    .minimumScaleFactor(0.85)
            }
            .frame(maxWidth: .infinity)
            .frame(height: 44)
            .font(.system(size: 15.5, weight: .semibold))
            .foregroundStyle(.white)
            .background(actionColor, in: Capsule())
            .contentShape(Capsule())
        }
        .buttonStyle(.plain)
        .disabled(isDisabled)
        .opacity(isDisabled ? 0.55 : 1)
        .accessibilityIdentifier("morde.task.action.\(option.id)")
    }

    @ViewBuilder
    private func taskSteps(_ task: MordeTask) -> some View {
        let steps = MIFTaskPresentation.visibleSteps(task.steps, waitingForRevisionStart: task.isWaitingForRevisionStart)
        let activities = taskActivityItems
        let groups = MIFTaskPresentation.agentGroups(task, steps: steps, activities: activities)
        let stepsByID = Dictionary(grouping: steps, by: \.id)
        let activitiesByID = Dictionary(grouping: activities, by: \.id)
        if steps.isEmpty && groups.isEmpty && activities.isEmpty {
            taskActivityEmptyState(task: task,
                fallback: task.steps == nil ? AppLocalized("Step details unavailable") : AppLocalized("No recorded steps"))
        } else {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(groups) { group in
                    taskAgentGroup(group, task: task, stepsByID: stepsByID, activitiesByID: activitiesByID)
                }
            }
        }
    }

    @ViewBuilder
    private func taskAgentGroup(_ group: MordeTaskAgentActivityGroup, task: MordeTask,
                                stepsByID: [String: [MordeTask.Step]],
                                activitiesByID: [String: [MordeTaskActivityItem]]) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            MIFTaskAgentGroupHeader(group: group)
            if group.stepIDs.isEmpty && group.activityIDs.isEmpty {
                Text(AppLocalized("No recorded steps"))
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .padding(.leading, CGFloat(group.depth) * 18 + 22)
                    .padding(.bottom, 12)
            } else {
                ForEach(Array(group.stepIDs.enumerated()), id: \.offset) { index, stepID in
                    if let step = stepsByID[stepID]?.first {
                        MIFTaskStepActivityRow(taskID: task.id,
                            eventSequence: task.event_sequence ?? 0,
                            step: step,
                            marker: MIFTaskPresentation.stepMarker(step),
                            showsConnector: index < group.stepIDs.count - 1,
                            groupIndent: CGFloat(group.depth) * 18)
                    }
                }
            }
            if !group.stepIDs.isEmpty && !group.activityIDs.isEmpty {
                Text(AppLocalized("Order across sources is unconfirmed"))
                    .font(.caption2)
                    .foregroundStyle(NanoMuseTones.muted)
                    .padding(.leading, CGFloat(group.depth) * 18 + 22)
                    .padding(.bottom, 6)
            }
            ForEach(group.activityIDs, id: \.self) { activityID in
                if let item = activitiesByID[activityID]?.first, let scopeKey = store.scopeKey {
                    MIFTaskActivityWorkItemRow(taskID: task.id, scopeKey: scopeKey,
                        eventSequence: task.event_sequence ?? 0, item: item)
                }
            }
            taskActivityFeedFooter(group)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("morde.task.agentGroup.\(group.id)")
    }

    private func activityScopes(for task: MordeTask) -> [MIFTaskActivityScope] {
        var seen = Set<String>()
        let agentScopes = (task.agents ?? []).compactMap { agent -> MIFTaskActivityScope? in
            guard MordeTaskActivityPolicy.hasValidAgentID(agent.id), seen.insert(agent.id).inserted else { return nil }
            return .agent(agent.id)
        }
        return agentScopes + [.unassigned]
    }

    @MainActor
    private func refreshTaskActivities(task: MordeTask, scopeKey: String, incremental: Bool) async {
        for scope in activityScopes(for: task) {
            guard !Task.isCancelled, scenePhase == .active, scopeKey == store.scopeKey else { return }
            await refreshTaskActivity(scope, taskID: taskID, scopeKey: scopeKey, incremental: incremental)
        }
    }

    @MainActor
    private func refreshTaskActivity(_ scope: MIFTaskActivityScope, taskID: String,
                                     scopeKey: String, incremental: Bool) async {
        guard scopeKey == store.scopeKey, store.details[taskID]?.id == taskID else { return }
        var state = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
        state.error = nil
        state.isLoading = true
        activityFeeds[scope.id] = state
        do {
            if incremental && state.didLoad, let initialCursor = state.pendingAfterCursor ?? state.watermarkCursor {
                var afterCursor: String? = initialCursor
                for _ in 0..<4 {
                    guard let requestCursor = afterCursor else { break }
                    let page = try await store.taskActivityPage(taskID: taskID, agentID: scope.agentID,
                        unassigned: scope.unassigned, afterCursor: requestCursor, expectedScopeKey: scopeKey)
                    guard !Task.isCancelled, scopeKey == store.scopeKey else { return }
                    var latest = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
                    latest.items = MordeTaskActivityPolicy.merge(current: latest.items, incoming: page.items, olderPage: false)
                    latest.watermarks = page.watermarks
                    latest.error = nil
                    latest.didLoad = true
                    if page.has_more_after, let next = page.next_after_cursor {
                        latest.pendingAfterCursor = next
                        afterCursor = next
                    } else {
                        latest.pendingAfterCursor = nil
                        latest.watermarkCursor = page.watermark_cursor ?? requestCursor
                        afterCursor = nil
                    }
                    activityFeeds[scope.id] = latest
                    if afterCursor == nil { break }
                }
                var latest = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
                latest.isLoading = false
                activityFeeds[scope.id] = latest
                return
            }

            let page = try await store.taskActivityPage(taskID: taskID, agentID: scope.agentID,
                unassigned: scope.unassigned, expectedScopeKey: scopeKey)
            guard !Task.isCancelled, scopeKey == store.scopeKey else { return }
            var latest = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
            latest.items = MordeTaskActivityPolicy.merge(current: latest.items, incoming: page.items, olderPage: false)
            latest.watermarks = page.watermarks
            latest.olderCursor = page.next_cursor
            latest.watermarkCursor = page.watermark_cursor
            latest.pendingAfterCursor = nil
            latest.isLoading = false
            latest.didLoad = true
            latest.error = nil
            activityFeeds[scope.id] = latest
        } catch {
            guard !Task.isCancelled, scopeKey == store.scopeKey else { return }
            if store.inaccessibleTaskIDs.contains(taskID) {
                activityFeeds[scope.id] = nil
                return
            }
            var latest = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
            latest.isLoading = false
            latest.error = AppLocalized("Task details are unavailable")
            activityFeeds[scope.id] = latest
        }
    }

    @MainActor
    private func loadOlderActivity(_ scope: MIFTaskActivityScope, taskID: String, scopeKey: String) async {
        guard scopeKey == store.scopeKey, var state = activityFeeds[scope.id],
              let cursor = state.olderCursor, !state.isLoadingMore else { return }
        state.isLoadingMore = true
        state.error = nil
        activityFeeds[scope.id] = state
        do {
            let page = try await store.taskActivityPage(taskID: taskID, agentID: scope.agentID,
                unassigned: scope.unassigned, cursor: cursor, expectedScopeKey: scopeKey)
            guard !Task.isCancelled, scopeKey == store.scopeKey else { return }
            var latest = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
            latest.items = MordeTaskActivityPolicy.merge(current: latest.items, incoming: page.items, olderPage: true)
            latest.watermarks = page.watermarks
            latest.olderCursor = page.next_cursor
            latest.isLoadingMore = false
            latest.didLoad = true
            latest.error = nil
            activityFeeds[scope.id] = latest
        } catch {
            guard !Task.isCancelled, scopeKey == store.scopeKey else { return }
            if store.inaccessibleTaskIDs.contains(taskID) {
                activityFeeds[scope.id] = nil
                return
            }
            var latest = activityFeeds[scope.id] ?? MIFTaskActivityFeedState()
            latest.isLoadingMore = false
            latest.error = AppLocalized("Task details are unavailable")
            activityFeeds[scope.id] = latest
        }
    }

    @ViewBuilder
    private func taskActivityFeedFooter(_ group: MordeTaskAgentActivityGroup) -> some View {
        let scope = group.id == "unassigned" ? MIFTaskActivityScope.unassigned : .agent(group.id)
        if let feed = activityFeeds[scope.id] {
            if feed.isLoading && !feed.didLoad {
                ProgressView(AppLocalized("Loading details…"))
                    .font(.footnote)
                    .padding(.leading, CGFloat(group.depth) * 18 + 22)
                    .padding(.bottom, 10)
            }
            if let error = feed.error {
                HStack(spacing: 10) {
                    Text(error).font(.footnote).foregroundStyle(NanoMuseTones.secondaryText)
                        .accessibilityIdentifier("morde.task.activity.feedError.\(group.id)")
                    Button(AppLocalized("Retry")) {
                        guard store.details[taskID] != nil, let scopeKey = store.scopeKey else { return }
                        Task { await refreshTaskActivity(scope, taskID: taskID, scopeKey: scopeKey, incremental: false) }
                    }
                    .font(.footnote.weight(.semibold))
                }
                .padding(.leading, CGFloat(group.depth) * 18 + 22)
                .padding(.bottom, 10)
            }
            if feed.olderCursor != nil {
                Button(AppLocalized("More")) {
                    guard let scopeKey = store.scopeKey else { return }
                    Task { await loadOlderActivity(scope, taskID: taskID, scopeKey: scopeKey) }
                }
                .font(.footnote.weight(.semibold))
                .disabled(feed.isLoadingMore)
                .padding(.leading, CGFloat(group.depth) * 18 + 22)
                .padding(.bottom, 12)
                .accessibilityIdentifier("morde.task.activity.more.\(group.id)")
            }
            if feed.isLoadingMore {
                ProgressView(AppLocalized("Loading details…"))
                    .font(.footnote)
                    .padding(.leading, CGFloat(group.depth) * 18 + 22)
                    .padding(.bottom, 10)
            }
        }
    }

    @ViewBuilder
    private func taskActivityEmptyState(task: MordeTask, fallback: String) -> some View {
        let feed = activityFeeds[MIFTaskActivityScope.unassigned.id]
        if feed?.isLoading == true && feed?.didLoad == false {
            ProgressView(AppLocalized("Loading details…"))
                .font(.footnote)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.vertical, 12)
        } else if let error = feed?.error {
            HStack(spacing: 10) {
                Text(error).font(.footnote).foregroundStyle(NanoMuseTones.secondaryText)
                Button(AppLocalized("Retry")) {
                    guard let scopeKey = store.scopeKey else { return }
                    Task { await refreshTaskActivities(task: task, scopeKey: scopeKey, incremental: false) }
                }
                .font(.footnote.weight(.semibold))
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, 12)
        } else {
            Text(fallback)
                .font(.subheadline)
                .foregroundStyle(NanoMuseTones.secondaryText)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.vertical, 12)
        }
    }

    @ViewBuilder
    private func taskActivity(_ task: MordeTask) -> some View {
        let events = MIFTaskPresentation.timelineRows(store.timelineEvents[task.id] ?? [])
        VStack(alignment: .leading, spacing: 0) {
                if store.expiredTimelines.contains(task.id) {
                    Text(AppLocalized("Older events expired; showing the current snapshot and available events"))
                        .font(.footnote)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.horizontal, 22)
                        .padding(.vertical, 8)
                        .accessibilityIdentifier("morde.task.activity.expired")
                }
                if let error = store.timelineErrors[task.id] {
                    MIFTaskInlineError(
                        message: String(format: AppLocalized("Task event stream unavailable: %@"), error))
                        .accessibilityIdentifier("morde.task.activity.timelineError")
                }
                if events.isEmpty {
                    if store.timelineErrors[task.id] == nil {
                        switch MIFTaskPresentation.timelineEmptyState(
                            isLoading: store.loadingTimelines.contains(task.id),
                            noHistory: store.emptyTimelines.contains(task.id)) {
                        case .noHistory:
                            Text(AppLocalized("No event history available"))
                                .font(.subheadline)
                                .foregroundStyle(NanoMuseTones.secondaryText)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .padding(.horizontal, 22)
                                .padding(.vertical, 8)
                                .accessibilityIdentifier("morde.task.activity.emptyHistory")
                        case .loading:
                            HStack(spacing: 10) {
                                ProgressView()
                                Text(AppLocalized("Connecting to task events…"))
                                    .font(.subheadline)
                                    .foregroundStyle(NanoMuseTones.secondaryText)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(16)
                        case .unconfirmed:
                            MIFTaskInlineError(message: AppLocalized("Task event history has not been confirmed"))
                                .accessibilityIdentifier("morde.task.activity.unconfirmedHistory")
                        }
                    }
                } else {
                    ForEach(Array(events.enumerated()), id: \.element.id) { index, event in
                        let marker = MIFTaskPresentation.eventChainMarker(
                            eventStatus: event.status, taskStatus: task.status,
                            index: index, rowCount: events.count)
                        HStack(alignment: .top, spacing: 16) {
                            MIFTaskTimelineMarkerView(marker: marker)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(event.title)
                                    .font(.system(size: 15.5, weight: .semibold))
                                    .lineSpacing(2.5)
                                    .fixedSize(horizontal: false, vertical: true)
                                if let summary = event.summary, !summary.isEmpty {
                                    Text(summary)
                                        .font(.system(size: 14))
                                        .lineSpacing(4)
                                        .foregroundStyle(taskSecondaryText)
                                        .fixedSize(horizontal: false, vertical: true)
                                }
                            }
                            .padding(.top, 1)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.leading, 22)
                        .padding(.bottom, index == events.count - 1 ? 4 : 20)
                        .background(alignment: .topLeading) {
                            if index < events.count - 1 {
                                GeometryReader { geometry in
                                    Path { path in
                                        path.move(to: CGPoint(x: 11.5, y: 26))
                                        path.addLine(to: CGPoint(x: 11.5, y: geometry.size.height))
                                    }
                                    .stroke(NanoMuseTones.hairline,
                                            style: StrokeStyle(lineWidth: 1.5, dash: [2, 4]))
                                }
                                .frame(width: 24)
                                .padding(.leading, 22)
                                .allowsHitTesting(false)
                            }
                        }
                        .accessibilityElement(children: .combine)
                        .accessibilityLabel("\(event.sequence). \(event.title)")
                        .accessibilityValue(MIFTaskPresentation.timelineMarkerLabel(marker))
                        .accessibilityIdentifier("morde.task.event.\(event.sequence)")
                    }
                }
        }
        .id("morde.task.activity.\(task.id)")
    }

    @ViewBuilder
    private func taskArtifacts(_ task: MordeTask) -> some View {
        MIFTaskSection(title: AppLocalized("Artifacts")) {
            if let artifacts = task.artifacts {
                let confirmed = MIFTaskPresentation.confirmedArtifacts(artifacts)
                if confirmed.isEmpty {
                    Text(AppLocalized("No delivered artifacts"))
                        .font(.subheadline)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(16)
                } else {
                    VStack(alignment: .leading, spacing: 0) {
                        ForEach(Array(confirmed.enumerated()), id: \.element.id) { index, artifact in
                            if index > 0 { NanoMuseRowDivider() }
                            let size = ByteCountFormatter.string(fromByteCount: artifact.size_bytes ?? 0, countStyle: .file)
                            VStack(alignment: .leading, spacing: 4) {
                                Text(artifact.label)
                                    .font(.body.weight(.medium))
                                    .fixedSize(horizontal: false, vertical: true)
                                Text([artifact.path ?? "", artifact.media_type, size,
                                      "v\(artifact.workspace_revision ?? 0)"].filter { !$0.isEmpty }.joined(separator: " · "))
                                    .font(.caption)
                                    .foregroundStyle(NanoMuseTones.secondaryText)
                                    .fixedSize(horizontal: false, vertical: true)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.horizontal, 16)
                            .padding(.vertical, 13)
                            .accessibilityIdentifier("morde.task.artifact.\(artifact.id)")
                        }
                    }
                }
            } else {
                Text(AppLocalized("Artifact details unavailable"))
                    .font(.subheadline)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(16)
            }
        }
    }

    @ViewBuilder
    private func taskFileFetches(_ task: MordeTask) -> some View {
        if let fetches = store.fileFetches[task.id] {
            MIFTaskSection(title: AppLocalized("PC file requests")) {
                if store.fileFetchErrors[task.id] != nil {
                    MIFTaskInlineError(message: AppLocalized("Unable to load PC file requests."))
                }
                if let fileFetchActionError {
                    MIFTaskInlineError(message: fileFetchActionError)
                        .accessibilityIdentifier("morde.task.fileFetch.actionError")
                        .accessibilityElement(children: .combine)
                }
                if fetches.isEmpty {
                    Text(AppLocalized("No PC file requests"))
                        .font(.subheadline)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(16)
                } else {
                    VStack(alignment: .leading, spacing: 0) {
                        ForEach(Array(fetches.enumerated()), id: \.element.fetch_id) { index, fetch in
                            if index > 0 { NanoMuseRowDivider() }
                            VStack(alignment: .leading, spacing: 7) {
                                Text(String(format: AppLocalized("Source device · %@"), fetch.source_device_name))
                                    .font(.body.weight(.medium))
                                    .fixedSize(horizontal: false, vertical: true)
                                Text(sourceDeviceStatus(fetch))
                                    .font(.subheadline)
                                    .foregroundStyle(taskSecondaryText)
                                Text(String(format: AppLocalized("Authorized directory · %@"), fetch.sourceDirectoryLabel))
                                    .font(.subheadline)
                                    .foregroundStyle(taskSecondaryText)
                                    .accessibilityIdentifier("morde.task.fileFetch.directory.\(fetch.fetch_id)")
                                Text(String(format: AppLocalized("Relative path · %@"), fetch.relative_path))
                                    .font(.subheadline)
                                    .foregroundStyle(taskSecondaryText)
                                    .textSelection(.enabled)
                                    .fixedSize(horizontal: false, vertical: true)
                                    .accessibilityIdentifier("morde.task.fileFetch.path.\(fetch.fetch_id)")
                                if let version = fetch.source_version {
                                    Text(String(format: AppLocalized("Source snapshot %@"), String(version.prefix(12))))
                                        .font(.caption.monospaced())
                                        .foregroundStyle(taskSecondaryText)
                                } else {
                                    Text(AppLocalized("Source version pending"))
                                        .font(.caption)
                                        .foregroundStyle(taskSecondaryText)
                                }
                                Text(taskFileFetchStatus(fetch))
                                    .font(.subheadline.weight(.medium))
                                    .foregroundStyle(fetch.status == "failed" ? NanoMuseTones.danger : taskSecondaryText)
                                    .fixedSize(horizontal: false, vertical: true)
                                    .accessibilityIdentifier("morde.task.fileFetch.status.\(fetch.fetch_id)")
                                if fetch.status == "failed" {
                                    Text(taskFileFetchFailureReason(fetch))
                                        .font(.caption)
                                        .foregroundStyle(NanoMuseTones.dangerInk)
                                        .fixedSize(horizontal: false, vertical: true)
                                        .accessibilityIdentifier("morde.task.fileFetch.failureReason.\(fetch.fetch_id)")
                                }
                                if let size = fetch.size_bytes {
                                    Text(String(format: AppLocalized("File size · %@"), Self.fileSize(size)))
                                        .font(.caption)
                                        .foregroundStyle(taskSecondaryText)
                                        .accessibilityIdentifier("morde.task.fileFetch.size.\(fetch.fetch_id)")
                                    Text(String(format: AppLocalized("Transfer progress %@ of %@"),
                                                Self.fileSize(fetch.confirmed_bytes), Self.fileSize(size)))
                                        .font(.caption)
                                        .foregroundStyle(taskSecondaryText)
                                        .accessibilityIdentifier("morde.task.fileFetch.progress.\(fetch.fetch_id)")
                                    ProgressView(value: Double(fetch.confirmed_bytes), total: Double(max(size, 1)))
                                        .accessibilityLabel(AppLocalized("PC file transfer progress"))
                                        .accessibilityIdentifier("morde.task.fileFetch.progressView.\(fetch.fetch_id)")
                                } else {
                                    Text(String(format: AppLocalized("Received so far · %@"), Self.fileSize(fetch.confirmed_bytes)))
                                        .font(.caption)
                                        .foregroundStyle(taskSecondaryText)
                                }
                                if let digest = fetch.source_sha256 {
                                    Text(String(format: AppLocalized("SHA-256 · %@"), digest))
                                        .font(.caption.monospaced())
                                        .foregroundStyle(taskSecondaryText)
                                        .textSelection(.enabled)
                                        .fixedSize(horizontal: false, vertical: true)
                                        .accessibilityIdentifier("morde.task.fileFetch.sha256.\(fetch.fetch_id)")
                                } else {
                                    Text(AppLocalized("File hash pending"))
                                        .font(.caption)
                                        .foregroundStyle(taskSecondaryText)
                                }
                                Text(taskFileFetchParseStatus(fetch))
                                    .font(.caption)
                                    .foregroundStyle(taskSecondaryText)
                                    .fixedSize(horizontal: false, vertical: true)
                                    .accessibilityIdentifier("morde.task.fileFetch.parseStatus.\(fetch.fetch_id)")
                                Text(taskFileFetchCopyStatus(fetch))
                                    .font(.caption)
                                    .foregroundStyle(taskSecondaryText)
                                    .fixedSize(horizontal: false, vertical: true)
                                    .accessibilityIdentifier("morde.task.fileFetch.copyStatus.\(fetch.fetch_id)")
                                HStack(spacing: 10) {
                                    if fetch.canOpen {
                                        Button(AppLocalized("Open file")) { Task { await previewFileFetch(fetch, taskID: task.id) } }
                                            .accessibilityIdentifier("morde.task.fileFetch.open.\(fetch.fetch_id)")
                                    }
                                    if fetch.canCancel {
                                        Button(fetch.status == "cancelling" ? AppLocalized("Cancellation pending") : AppLocalized("Cancel file request")) {
                                            fileFetchToCancel = fetch
                                        }
                                        .disabled(fetch.status == "cancelling" || isPerformingFileFetchAction || store.actionInFlight)
                                        .accessibilityIdentifier("morde.task.fileFetch.cancel.\(fetch.fetch_id)")
                                    }
                                    if fetch.canDeleteCopy {
                                        Button(AppLocalized("Delete cloud copy"), role: .destructive) { fileFetchToDelete = fetch }
                                            .disabled(isPerformingFileFetchAction || store.actionInFlight)
                                            .accessibilityIdentifier("morde.task.fileFetch.delete.\(fetch.fetch_id)")
                                    }
                                }
                                .buttonStyle(.bordered)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.horizontal, 16)
                            .padding(.vertical, 13)
                        }
                    }
                }
            }
        } else if store.fileFetchErrors[task.id] != nil {
            MIFTaskSection(title: AppLocalized("PC file requests")) {
                MIFTaskInlineError(message: AppLocalized("Unable to load PC file requests."))
                    .accessibilityIdentifier("morde.task.fileFetch.error")
            }
        }
    }

    private func taskFileFetchStatus(_ fetch: MordeTaskFileFetch) -> String {
        switch fetch.status {
        case "queued": return AppLocalized("Waiting to request file")
        case "waiting_device": return AppLocalized("Waiting for PC to reconnect")
        case "transferring": return AppLocalized("Receiving file from PC")
        case "verifying": return AppLocalized("Verifying received file")
        case "completed": return AppLocalized("File received")
        case "cancelling": return AppLocalized("Cancellation pending")
        case "cancelled": return AppLocalized("File request cancelled")
        case "failed": return AppLocalized("File request failed")
        default: return AppLocalized("File request status unknown")
        }
    }

    private func taskFileFetchFailureReason(_ fetch: MordeTaskFileFetch) -> String {
        switch fetch.failure_reason {
        case "access_denied": AppLocalized("File access denied or revoked")
        case "source_changed": AppLocalized("The source file changed during transfer")
        case "file_unavailable": AppLocalized("The source file is unavailable")
        case "limit_exceeded": AppLocalized("File size or storage limit exceeded")
        case "unsupported": AppLocalized("This file type is not supported")
        case "source_unavailable": AppLocalized("The source device or service is unavailable")
        case "transfer_failed": AppLocalized("File transfer did not complete")
        default: AppLocalized("A safe failure reason is unavailable")
        }
    }

    private func sourceDeviceStatus(_ fetch: MordeTaskFileFetch) -> String {
        if fetch.status == "waiting_device" || store.sourceDeviceOnline(installationID: fetch.source_installation_id) == false {
            return AppLocalized("Source device offline")
        }
        return store.sourceDeviceOnline(installationID: fetch.source_installation_id) == true
            ? AppLocalized("Source device online")
            : AppLocalized("Device status unavailable")
    }

    private func taskFileFetchParseStatus(_ fetch: MordeTaskFileFetch) -> String {
        switch fetch.parse_status {
        case "extracted": return AppLocalized("Safe text was extracted for the task as untrusted data.")
        case "raw_only": return AppLocalized("The file is stored, but its content was not read by the model.")
        case "failed":
            let reason = fetch.parse_error.map(taskFileFetchParseError) ?? AppLocalized("Content unavailable")
            return String(format: AppLocalized("File transfer completed; content extraction failed: %@"), reason)
        case "unavailable": return AppLocalized("File content is unavailable to the task.")
        default: return AppLocalized("File content is being prepared.")
        }
    }

    private func taskFileFetchParseError(_ error: String) -> String {
        switch error {
        case "invalid_encoding": return AppLocalized("Text encoding is invalid")
        case "invalid_document": return AppLocalized("Document could not be parsed")
        case "result_too_large": return AppLocalized("Extracted content is too large")
        case "content_unavailable": return AppLocalized("Content unavailable")
        case "integrity_failed": return AppLocalized("File integrity check failed")
        default: return AppLocalized("Content unavailable")
        }
    }

    private func taskFileFetchCopyStatus(_ fetch: MordeTaskFileFetch) -> String {
        switch fetch.content_state {
        case "retained":
            guard let expiresAt = fetch.expires_at else { return AppLocalized("Cloud copy retained") }
            return String(format: AppLocalized("Cloud copy retained until %@"), expiresAt)
        case "deleted": return AppLocalized("Cloud copy deleted")
        case "expired": return AppLocalized("Cloud copy expired")
        default: return AppLocalized("No cloud copy available")
        }
    }

    private static func fileSize(_ bytes: Int64) -> String {
        ByteCountFormatter.string(fromByteCount: bytes, countStyle: .file)
    }

    private func previewFileFetch(_ fetch: MordeTaskFileFetch, taskID: String) async {
        let requestedScope = store.scopeKey
        guard fetch.canOpen, let fileExtension = fetch.previewExtension,
              fetch.isValid(for: taskID), let requestedScope,
              requestedScope == loadedScopeKey, !isPerformingFileFetchAction, !store.actionInFlight else { return }
        isPerformingFileFetchAction = true
        defer { isPerformingFileFetchAction = false }
        fileFetchActionError = nil
        do {
            let data = try await store.fileFetchContent(taskID: taskID, fetchID: fetch.fetch_id)
            guard requestedScope == store.scopeKey, requestedScope == loadedScopeKey else { return }
            let url = FileManager.default.temporaryDirectory.appendingPathComponent(
                "morde-task-fetch-\(fetch.fetch_id)-\(UUID().uuidString).\(fileExtension)")
            try data.write(to: url, options: .atomic)
            guard requestedScope == store.scopeKey, requestedScope == loadedScopeKey else {
                try? FileManager.default.removeItem(at: url)
                return
            }
            fileFetchPreview = MIFTaskFileFetchPreview(url: url)
        } catch {
            guard requestedScope == store.scopeKey else { return }
            let failure = error as NSError
            fileFetchActionError = failure.domain == "MordeTaskFileFetchIntegrity"
                ? AppLocalized("The downloaded file failed integrity verification.")
                : AppLocalized("Could not open the file.")
            try? await store.refreshFileFetches(taskID: taskID)
        }
    }

    private func cancelFileFetch(_ fetch: MordeTaskFileFetch) async {
        guard fetch.canCancel, !isPerformingFileFetchAction, !store.actionInFlight else { return }
        isPerformingFileFetchAction = true
        defer { isPerformingFileFetchAction = false }
        fileFetchActionError = nil
        do { try await store.cancelFileFetch(taskID: taskID, fetchID: fetch.fetch_id) }
        catch {
            fileFetchActionError = AppLocalized("Could not cancel the file request.")
            try? await store.refreshFileFetches(taskID: taskID)
        }
    }

    private func deleteFileFetchCopy(_ fetch: MordeTaskFileFetch) async {
        guard fetch.canDeleteCopy, !isPerformingFileFetchAction, !store.actionInFlight else { return }
        isPerformingFileFetchAction = true
        defer { isPerformingFileFetchAction = false }
        fileFetchActionError = nil
        do { try await store.deleteFileFetchCopy(taskID: taskID, fetchID: fetch.fetch_id) }
        catch {
            fileFetchActionError = AppLocalized("Could not delete the cloud copy.")
            try? await store.refreshFileFetches(taskID: taskID)
        }
    }

    private func removeFileFetchPreview(_ preview: MIFTaskFileFetchPreview) {
        try? FileManager.default.removeItem(at: preview.url)
    }

    private func closeFileFetchPreview() {
        guard let preview = fileFetchPreview else { return }
        fileFetchPreview = nil
        removeFileFetchPreview(preview)
    }

    private func loadDetail(scope: String?, taskID: String) async {
        let requestedTaskID = taskID
        let contextChanged = requestedScopeKey != scope || self.requestedTaskID != requestedTaskID
        requestedScopeKey = scope
        self.requestedTaskID = requestedTaskID
        if contextChanged {
            actionGeneration = UUID()
            isPerformingAction = false
            confirmsCancel = false
            clarificationAnswer = ""
            isClarificationFocused = false
        }
        let generation = UUID()
        detailGeneration = generation
        if contextChanged { loadedScopeKey = nil }
        detailError = nil
        isLoadingDetail = false
        guard store.isSignedIn, let scope else { return }
        isLoadingDetail = true
        defer {
            if generation == detailGeneration { isLoadingDetail = false }
        }
        do {
            _ = try await store.task(id: requestedTaskID)
            guard !Task.isCancelled, generation == detailGeneration,
                  scope == store.scopeKey, requestedTaskID == self.taskID else { return }
            loadedScopeKey = scope
            isLoadingDetail = false
            if !store.loadingTimelines.contains(requestedTaskID) {
                await store.watchTimeline(taskID: requestedTaskID)
                guard !Task.isCancelled, generation == detailGeneration,
                      scope == store.scopeKey, requestedTaskID == self.taskID else { return }
                if store.details[requestedTaskID] == nil,
                   let timelineError = store.timelineErrors[requestedTaskID] {
                    detailError = timelineError
                }
            }
        } catch {
            guard !Task.isCancelled, generation == detailGeneration,
                  scope == store.scopeKey, requestedTaskID == self.taskID else { return }
            detailError = error.localizedDescription
        }
    }

    private func perform(_ option: MIFTaskActionOption, taskID: String) async {
        guard let scope = loadedScopeKey, scope == store.scopeKey,
              taskID == self.taskID, !store.actionInFlight,
              !isLoadingDetail, detailError == nil else { return }
        let generation = UUID()
        actionGeneration = generation
        isPerformingAction = true
        defer {
            if generation == actionGeneration { isPerformingAction = false }
        }
        _ = await store.actOnTask(taskID: taskID, action: option.action)
    }

    private func changeQueuePriority(_ priority: String, taskID: String) async {
        guard let scope = loadedScopeKey, scope == store.scopeKey, taskID == self.taskID,
              let task = store.details[taskID], task.status == "queued", task.queue_priority != priority,
              !isLoadingDetail, detailError == nil, !store.actionInFlight else { return }
        let generation = UUID()
        actionGeneration = generation
        isPerformingAction = true
        defer { if generation == actionGeneration { isPerformingAction = false } }
        _ = await store.actOnTask(taskID: taskID, action: .setPriority(priority))
    }

}

private struct MIFTaskListRow: View {
    let task: MordeTask

    private enum IconPalette {
        static let activeStart = NanoMuseTones.brandSoft
        static let activeEnd = NanoMuseTones.brand
        static let plainBackground = NanoMuseTones.fill
        static let stop = NanoMuseTones.secondaryText
    }

    var body: some View {
        HStack(alignment: .top, spacing: 13) {
            statusIcon
            VStack(alignment: .leading, spacing: 0) {
                Text(MIFTaskDynamicsPresentation.title(task))
                    .font(.system(size: 16, weight: .semibold))
                    .tracking(-0.16)
                    .lineSpacing(1.5)
                    .multilineTextAlignment(.leading)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.bottom, 3)
                Text(MIFTaskDynamicsPresentation.latestWorkSummary(task))
                    .font(.system(size: 14))
                    .lineSpacing(3)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .lineLimit(2)
                    .fixedSize(horizontal: false, vertical: true)
                    .padding(.bottom, 4)
                    .accessibilityIdentifier("morde.tasks.row.detail.\(task.id)")
                HStack(spacing: 8) {
                    Text(MIFTaskDynamicsPresentation.statusLabel(task.status, waitingReason: task.waiting_reason,
                                                                stopRequestStatus: task.stop_request?.status))
                        .foregroundStyle(MIFTaskDynamicsPresentation.isExecuting(task.status)
                            ? NanoMuseTones.actionText : NanoMuseTones.muted)
                        .accessibilityIdentifier("morde.tasks.row.status.\(task.id)")
                    if let time = MordeTaskResponsePolicy.stepTimeLabel(task.updated_at) {
                        Text(verbatim: time)
                            .foregroundStyle(NanoMuseTones.muted)
                    }
                }
                .font(.system(size: 12.5))
            }
            .padding(.top, 1)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.vertical, 13)
        .frame(minHeight: 91.6, alignment: .topLeading)
        .contentShape(Rectangle())
    }

    @ViewBuilder
    private var statusIcon: some View {
        if MIFTaskDynamicsPresentation.isExecuting(task.status) {
            ZStack {
                Circle()
                    .fill(LinearGradient(colors: [IconPalette.activeStart, IconPalette.activeEnd],
                                         startPoint: .topLeading, endPoint: .bottomTrailing))
                Circle().strokeBorder(.white.opacity(0.45), lineWidth: 1.5).padding(4)
                ProgressView().controlSize(.small).tint(.white)
            }
            .frame(width: 44, height: 44)
            .accessibilityLabel(MIFTaskDynamicsPresentation.statusLabel(task.status, waitingReason: task.waiting_reason,
                                                                       stopRequestStatus: task.stop_request?.status))
        } else {
            Circle()
                .fill(IconPalette.plainBackground)
                .frame(width: 44, height: 44)
                .overlay(RoundedRectangle(cornerRadius: 2).fill(IconPalette.stop).frame(width: 8, height: 8))
                .accessibilityLabel(MIFTaskDynamicsPresentation.statusLabel(task.status, waitingReason: task.waiting_reason,
                                                                           stopRequestStatus: task.stop_request?.status))
        }
    }
}

private struct MIFTaskSection<Content: View>: View {
    let title: String
    @ViewBuilder let content: () -> Content

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if !title.isEmpty {
                Text(title)
                    .font(.headline)
                    .padding(.horizontal, 16)
            }
            content()
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 6)
    }
}

struct MIFTaskNotice: View {
    let text: String
    let symbol: String

    var body: some View {
        VStack(spacing: 10) {
            Image(systemName: symbol)
                .font(.system(size: 24, weight: .regular))
                .foregroundStyle(NanoMuseTones.secondaryText)
                .accessibilityHidden(true)
            Text(text)
                .font(.subheadline)
                .foregroundStyle(NanoMuseTones.secondaryText)
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, minHeight: 150)
        .padding(.horizontal, 24)
        .accessibilityElement(children: .combine)
    }
}

struct MIFTaskErrorState: View {
    let message: String

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Label(AppLocalized("Unable to load task"), systemImage: "exclamationmark.triangle")
                .font(.headline)
            Text(message)
                .font(.subheadline)
                .foregroundStyle(NanoMuseTones.secondaryText)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(16)
        .background(NanoMuseTones.surface, in: RoundedRectangle(cornerRadius: 24, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 24, style: .continuous).strokeBorder(NanoMuseTones.hairline))
        .shadow(color: NanoMuseTones.action.opacity(0.18), radius: 15, y: 7)
        .padding(.horizontal, 16)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("morde.task.loadError")
    }
}

struct MIFTaskBillingSection: View {
    let task: MordeTask

    var body: some View {
        if let billing = MIFTaskPresentation.currentBilling(task) {
            VStack(alignment: .leading, spacing: 6) {
                Text(AppLocalized("Usage and cost")).font(.caption.weight(.semibold))
                Text("\(AppLocalized("Model calls")): \(billing.model_calls)").font(.caption)
                if let usage = task.usage, let budget = task.budget {
                    Text("\(AppLocalized("Tokens")): \(usage.model_tokens.map { String($0) } ?? AppLocalized("Unknown")) / \(budget.model_tokens)")
                        .font(.caption)
                    Text("\(AppLocalized("Tool calls")): \(usage.tool_calls) / \(budget.tool_calls) · \(AppLocalized("Active time")): \(usage.active_seconds) / \(budget.active_seconds) s")
                        .font(.caption)
                }
                ForEach(billing.costs) { cost in
                    VStack(alignment: .leading, spacing: 2) {
                        HStack {
                            Text(costLabel(cost)).font(.caption.weight(.medium))
                            Spacer()
                            Text("\(cost.calls) \(AppLocalized("calls"))").font(.caption2).foregroundStyle(NanoMuseTones.secondaryText)
                        }
                        if !cost.rate_versions.isEmpty {
                            Text("\(AppLocalized("Rate snapshots")): \(cost.rate_versions.map { "v\($0)" }.joined(separator: ", "))")
                                .font(.caption2).foregroundStyle(NanoMuseTones.secondaryText)
                        }
                    }
                    .fixedSize(horizontal: false, vertical: true)
                }
                if billing.costs.isEmpty { Text(AppLocalized("No model calls yet")).font(.caption).foregroundStyle(NanoMuseTones.secondaryText) }
            }
            .padding(10)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(NanoMuseTones.fill, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("morde.task.billing")
        }
    }

    private func costLabel(_ cost: MordeTask.Billing.Cost) -> String {
        switch cost.state {
        case "settled":
            guard let currency = cost.currency, let amount = cost.actual_micros else { return AppLocalized("Unknown") }
            return "\(AppLocalized("Settled")): \(money(amount, currency: currency))"
        case "estimated":
            guard let currency = cost.currency else { return AppLocalized("Unknown") }
            return "\(AppLocalized("Estimated reservation (not actual cost)")): \(money(cost.reserved_micros, currency: currency))"
        case "unknown":
            if let currency = cost.currency {
                return "\(AppLocalized("Cost unknown")) · \(AppLocalized("Reserved amount")): \(money(cost.reserved_micros, currency: currency))"
            }
            return AppLocalized("Cost unknown")
        case "byok": return AppLocalized("BYOK · no Morde charge")
        default: return AppLocalized("Unknown")
        }
    }

    private func money(_ micros: Int64, currency: String) -> String {
        let whole = micros / 1_000_000
        let rawFraction = String(micros % 1_000_000)
        var fraction = String(repeating: "0", count: 6 - rawFraction.count) + rawFraction
        while fraction.last == "0" { fraction.removeLast() }
        return "\(currency) \(whole)\(fraction.isEmpty ? "" : ".\(fraction)")"
    }
}

struct MIFTaskQueuePrioritySection: View {
    let task: MordeTask
    let busy: Bool
    let onSelect: (String) -> Void

    private var selectedPriority: String? {
        guard let priority = task.queue_priority,
              ["pinned", "normal", "background"].contains(priority) else { return nil }
        return priority
    }

    var body: some View {
        if task.status == "queued", selectedPriority != nil {
            MIFTaskSection(title: AppLocalized("Queue priority")) {
                VStack(alignment: .leading, spacing: 8) {
                    Text("\(AppLocalized("Current")): \(label(selectedPriority))")
                        .font(.caption).foregroundStyle(NanoMuseTones.secondaryText)
                    HStack(spacing: 8) {
                        ForEach(["pinned", "normal", "background"], id: \.self) { priority in
                            Button {
                                onSelect(priority)
                            } label: {
                                Text(label(priority))
                                    .font(.caption.weight(.semibold))
                                    .frame(maxWidth: .infinity)
                                    .frame(minHeight: 38)
                                    .foregroundStyle(priority == selectedPriority ? Color.white : NanoMuseTones.action)
                                    .background(priority == selectedPriority ? NanoMuseTones.action : NanoMuseTones.fill,
                                                in: Capsule())
                            }
                            .buttonStyle(.plain)
                            .disabled(busy || priority == selectedPriority)
                            .accessibilityIdentifier("morde.task.priority.\(priority)")
                            .accessibilityAddTraits(priority == selectedPriority ? .isSelected : [])
                        }
                    }
                }
                .padding(.horizontal, 12)
            }
            .accessibilityIdentifier("morde.task.queuePriority")
        }
    }

    private func label(_ priority: String?) -> String {
        switch priority {
        case "pinned": AppLocalized("Pinned")
        case "normal": AppLocalized("Default")
        case "background": AppLocalized("Background")
        default: AppLocalized("Unknown")
        }
    }
}

struct MIFTaskRequirementRebaseConfirmationRequest {
    let path: String
    let body: [String: Any]
    let headers: [String: String]
    let retryFingerprintBody: [String: Any]
}

enum MIFTaskRequirementRebasePresentation {
    static func isCurrent(_ review: MordeTask.RequirementRebaseReview, for task: MordeTask) -> Bool {
        guard review.version == 1,
              let taskRevision = task.current_revision,
              review.current_task_revision == taskRevision,
              let desiredRevision = task.desired_revision,
              desiredRevision == taskRevision,
              let planEventSequence = task.plan_event_sequence,
              review.plan_event_sequence == planEventSequence,
              let plan = MIFTaskPresentation.currentPlan(task),
              plan.task_revision == taskRevision,
              plan.revision == review.current_plan_revision else { return false }
        return true
    }

    static func confirmationRequest(task: MordeTask,
                                    priorRequirementID: String) -> MIFTaskRequirementRebaseConfirmationRequest? {
        guard MordeTaskResponsePolicy.hasValidTaskID(task.id),
              let review = task.requirement_rebase_review,
              isCurrent(review, for: task),
              let disposition = review.dispositions.first(where: { $0.prior_requirement_id == priorRequirementID }),
              disposition.requires_confirmation, !disposition.confirmed,
              disposition.action == "redo" || disposition.action == "remove",
              validRequirementID(disposition.prior_requirement_id),
              let digest = disposition.disposition_digest,
              let ifMatch = strongIfMatchETag(digest),
              let path = requirementRebaseConfirmationPath(taskID: task.id) else { return nil }

        let body: [String: Any] = [
            "expected_task_revision": review.current_task_revision,
            "expected_plan_revision": review.current_plan_revision,
            "expected_plan_event_sequence": review.plan_event_sequence,
            "prior_requirement_id": disposition.prior_requirement_id,
        ]
        var retryFingerprintBody = body
        // The request header participates in exact retry identity, but is not part of the API JSON body.
        retryFingerprintBody["_if_match_fence"] = ifMatch
        return MIFTaskRequirementRebaseConfirmationRequest(
            path: path,
            body: body,
            headers: ["If-Match": ifMatch],
            retryFingerprintBody: retryFingerprintBody)
    }

    static func actionLabel(_ action: String) -> String {
        switch action {
        case "redo": AppLocalized("Re-run requirement")
        case "remove": AppLocalized("Remove requirement")
        case "preserve": AppLocalized("Keep requirement")
        case "reverify": AppLocalized("Verify requirement again")
        default: AppLocalized("Action unknown")
        }
    }

    static func confirmationLabel(for disposition: MordeTask.RequirementRebaseDisposition) -> String {
        guard disposition.requires_confirmation else { return AppLocalized("No confirmation required") }
        return disposition.confirmed ? AppLocalized("Confirmed") : AppLocalized("Waiting for confirmation")
    }

    private static func requirementRebaseConfirmationPath(taskID: String) -> String? {
        guard MordeTaskResponsePolicy.hasValidTaskID(taskID) else { return nil }
        return "/api/tasks/\(taskID)/requirement-rebase/confirm"
    }

    private static func validRequirementID(_ value: String) -> Bool {
        value.range(of: #"^rq_[0-9a-f]{64}$"#, options: .regularExpression) != nil
    }

    private static func strongIfMatchETag(_ value: String) -> String? {
        let digest: String
        if value.hasPrefix("\""), value.hasSuffix("\""), value.count == 66 {
            digest = String(value.dropFirst().dropLast())
        } else {
            digest = value
        }
        guard digest.range(of: #"^[0-9a-f]{64}$"#, options: .regularExpression) != nil else { return nil }
        return "\"\(digest)\""
    }
}

struct MIFTaskRequirementRebaseReviewSection: View {
    let task: MordeTask
    let busy: Bool
    @ObservedObject private var store = MIFTaskPageStore.shared

    var body: some View {
        if let review = task.requirement_rebase_review {
            MIFTaskSection(title: AppLocalized("Review requirement changes")) {
                VStack(alignment: .leading, spacing: 12) {
                    Text(String(format: AppLocalized("Prior Task revision %lld · Plan revision %lld"),
                                review.prior_task_revision, review.prior_plan_revision))
                        .font(.caption)
                        .foregroundStyle(NanoMuseTones.secondaryText)
                    if !MIFTaskRequirementRebasePresentation.isCurrent(review, for: task) {
                        Text(AppLocalized("This review no longer matches the current Task and plan. Refresh before confirming."))
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(NanoMuseTones.warning)
                            .accessibilityIdentifier("morde.task.requirementRebase.stale")
                    }
                    if review.dispositions.isEmpty {
                        Text(AppLocalized("No requirement changes need review."))
                            .font(.footnote)
                            .foregroundStyle(NanoMuseTones.secondaryText)
                    }
                    ForEach(review.dispositions) { disposition in
                        dispositionView(disposition, review: review)
                    }
                    if let error = store.actionErrors[task.id] {
                        MIFTaskInlineError(message: error)
                    }
                }
                .padding(14)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(NanoMuseTones.fill, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("morde.task.requirementRebaseReview")
            }
        }
    }

    @ViewBuilder
    private func dispositionView(_ disposition: MordeTask.RequirementRebaseDisposition,
                                 review: MordeTask.RequirementRebaseReview) -> some View {
        let canConfirm = MIFTaskRequirementRebasePresentation.confirmationRequest(
            task: task, priorRequirementID: disposition.prior_requirement_id) != nil
        VStack(alignment: .leading, spacing: 7) {
            HStack(alignment: .firstTextBaseline) {
                Text(MIFTaskRequirementRebasePresentation.actionLabel(disposition.action))
                    .font(.subheadline.weight(.semibold))
                Spacer()
                Text(MIFTaskRequirementRebasePresentation.confirmationLabel(for: disposition))
                    .font(.caption.weight(.medium))
                    .foregroundStyle(disposition.confirmed ? NanoMuseTones.actionText : NanoMuseTones.secondaryText)
                    .accessibilityIdentifier("morde.task.requirementRebase.status.\(disposition.prior_requirement_id)")
            }
            Text(AppLocalized("Previous requirement"))
                .font(.caption.weight(.semibold))
                .foregroundStyle(NanoMuseTones.secondaryText)
            Text(MIFTaskDynamicsSafeText.make(disposition.prior_statement).value)
                .font(.footnote)
                .fixedSize(horizontal: false, vertical: true)
            if disposition.current_requirements.isEmpty {
                Text(disposition.action == "remove"
                     ? AppLocalized("Withdrawal target: the previous requirement above; it is absent from the current manifest.")
                     : AppLocalized("No current requirement mapping is recorded."))
                    .font(.footnote)
                    .foregroundStyle(NanoMuseTones.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
            } else {
                Text(disposition.action == "remove"
                     ? AppLocalized("Current requirements to withdraw")
                     : AppLocalized("Current requirement mapping"))
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(NanoMuseTones.secondaryText)
                ForEach(disposition.current_requirements) { requirement in
                    VStack(alignment: .leading, spacing: 3) {
                        Text(requirement.id)
                            .font(.caption.weight(.medium))
                            .foregroundStyle(NanoMuseTones.actionText)
                        Text(MIFTaskDynamicsSafeText.make(requirement.statement).value)
                            .font(.footnote)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
            }
            if disposition.requires_confirmation && !disposition.confirmed {
                if canConfirm && MIFTaskRequirementRebasePresentation.isCurrent(review, for: task) {
                    Button {
                        Task {
                            await store.confirmRequirementRebaseDisposition(
                                taskID: task.id, priorRequirementID: disposition.prior_requirement_id)
                        }
                    } label: {
                        Label(AppLocalized("Confirm this item"), systemImage: "checkmark.circle")
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(NanoMuseTones.action)
                    .disabled(busy || store.actionInFlight)
                    .accessibilityIdentifier("morde.task.requirementRebase.confirm.\(disposition.prior_requirement_id)")
                } else {
                    Text(AppLocalized("This item cannot be confirmed from the current snapshot. Refresh the Task."))
                        .font(.footnote)
                        .foregroundStyle(NanoMuseTones.warning)
                }
            }
        }
        .padding(.top, 8)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("morde.task.requirementRebase.disposition.\(disposition.prior_requirement_id)")
    }
}

struct MIFTaskPlanSection: View {
    let task: MordeTask

    var body: some View {
        if let plan = MIFTaskPresentation.currentPlan(task) {
            VStack(alignment: .leading, spacing: 6) {
                Text("\(AppLocalized("Execution plan")) · \(AppLocalized("Revision")) \(plan.revision)")
                    .font(.caption.weight(.semibold))
                Text(plan.goal).font(.caption).fixedSize(horizontal: false, vertical: true)
                Text("\(AppLocalized("Cost estimate")): \(AppLocalized("Unknown"))")
                    .font(.caption2).foregroundStyle(NanoMuseTones.secondaryText)
                ForEach(plan.steps) { step in
                    VStack(alignment: .leading, spacing: 2) {
                        HStack {
                            Text(step.title).font(.caption.weight(.medium))
                            Spacer()
                            Text(planStepStatus(step.status)).font(.caption2).foregroundStyle(NanoMuseTones.secondaryText)
                        }
                        if !step.description.isEmpty { Text(step.description).font(.caption2).foregroundStyle(NanoMuseTones.secondaryText) }
                        if !step.depends_on.isEmpty { Text("\(AppLocalized("Depends on")): \(step.depends_on.joined(separator: ", "))").font(.caption2) }
                        if !step.outputs.isEmpty { Text("\(AppLocalized("Outputs")): \(step.outputs.joined(separator: ", "))").font(.caption2) }
                        if !step.completion_criteria.isEmpty { Text("\(AppLocalized("Completion criteria")): \(step.completion_criteria.joined(separator: "; "))").font(.caption2) }
                    }
                    .fixedSize(horizontal: false, vertical: true)
                }
            }
            .padding(10)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(NanoMuseTones.fill, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("morde.task.plan")
        }
    }

    private func planStepStatus(_ status: String) -> String {
        switch status {
        case "in_progress": AppLocalized("Running")
        case "completed": AppLocalized("Completed")
        case "blocked": AppLocalized("Blocked")
        default: AppLocalized("Queued")
        }
    }
}

private struct MIFTaskInlineError: View {
    let message: String

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Text(message)
                .font(.footnote)
                .foregroundStyle(NanoMuseTones.dangerInk)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 18)
        .accessibilityElement(children: .contain)
    }
}
