import SwiftUI

struct UpdateControlsView: View {
    @Environment(AppController.self) private var controller
    let observerID: String
    private struct Target: Hashable {
        let session: ReadSession?
        let observer: String
    }
    @State private var loadedTarget: Target?
    private var target: Target { Target(session: controller.store.activeSession, observer: observerID) }
    @State private var access: UpdateAccess?
    @State private var unavailable: String?
    @State private var busy = false
    @State private var message: String?
    @State private var operation: Task<Void, Never>?
    @State private var operationID = UUID()

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if let access {
                if let advisory = access.choice?.advisory, !advisory.isEmpty { Text(advisory).font(.caption) }
                HStack {
                    Group {
                        Button("update.check_now") { run("check") }
                        Button("update.download") { run("download") }.disabled(access.choice == nil)
                        Button("update.install") { run("install") }
                            .disabled(access.choice == nil || access.record.status?.stagedRelease != access.choice?.release)
                        Button("update.update_now") { run("update") }
                    }.disabled(busy)
                    Button("update.cancel") { run("cancel") }
                }
                if busy { ProgressView() }
                if let message { Text(message).font(.caption).foregroundStyle(.secondary) }
            } else if let unavailable {
                Label(unavailable, systemImage: "exclamationmark.circle")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
        .task(id: target) {
            let selected = target
            operation?.cancel()
            let identifier = UUID()
            operationID = identifier
            loadedTarget = selected
            busy = false
            message = nil
            access = nil
            unavailable = nil
            guard let session = selected.session, session.audience.isPrivate else { return }
            do {
                let result = try await controller.feedClient.updateAccess(session: session, observer: selected.observer)
                guard !Task.isCancelled, operationID == identifier, loadedTarget == selected,
                      target == selected, result.record.device?.observer == selected.observer else { return }
                access = result
            } catch is CancellationError {
            } catch let error as URLError where error.code == .cancelled {
            } catch {
                guard !Task.isCancelled, operationID == identifier, loadedTarget == selected, target == selected else { return }
                unavailable = Self.loadFailureMessage(error)
            }
        }
        .onDisappear { operationID = UUID(); operation?.cancel(); loadedTarget = nil }
    }

    /// What stands in for the controls when the access query did not return a
    /// record. A denied update grant reads as such with the collector's own
    /// reason; anything else ("update controls are not configured", a
    /// transport failure) reads as unavailable with its reason, so the three
    /// cases are never confused with each other or with silence.
    nonisolated static func loadFailureMessage(_ error: Error) -> String {
        if case FeedError.updateDenied = error {
            return String(format: String(localized: "update.denied"), error.localizedDescription)
        }
        return String(format: String(localized: "update.unavailable"), error.localizedDescription)
    }

    private func run(_ action: String) {
        let selected = target
        guard loadedTarget == selected, (!busy || action == "cancel"), let session = selected.session else { return }
        operation?.cancel()
        let identifier = UUID()
        operationID = identifier
        busy = true
        message = nil
        operation = Task { @MainActor in
            let valid: @MainActor @Sendable () -> Bool = {
                operationID == identifier && loadedTarget == selected && target == selected && !Task.isCancelled
            }
            defer { if valid() { busy = false } }
            let client = controller.feedClient
            do {
                try await UpdateAccess.perform(action, observer: selected.observer, current: valid, exchange: { step, pin in
                    try await client.updateAccess(session: session, observer: selected.observer, action: step,
                                                  choice: pin, current: valid)
                }, wait: {
                    try await Task.sleep(for: .seconds(2))
                }, publish: { result in
                    access = result
                    message = String(localized: "update.requested")
                })
                if valid() { message = String(localized: "update.watch_status") }
            } catch is CancellationError {
            } catch {
                if valid() { message = error.localizedDescription }
            }
        }
    }
}
