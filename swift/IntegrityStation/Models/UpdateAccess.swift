import Foundation

struct UpdateAccess: Codable, Sendable {
    struct Record: Codable, Sendable {
        struct Command: Codable, Sendable {
            let commandID: String
            enum CodingKeys: String, CodingKey { case commandID = "command_id" }
        }
        struct Device: Codable, Sendable {
            let observer: String
            enum CodingKeys: String, CodingKey { case observer = "observer_id" }
        }
        var device: Device?
        let command: Command
        let status: BoardUpdate?
    }
    struct Choice: Codable, Sendable {
        let generation: String
        let release: String
        let advisory: String
    }
    func requireCurrent(_ id: String) throws {
        guard record.command.commandID == id,
              requestStatus == "requested" || requestStatus == "accepted" else {
            throw FeedError.server(code: nil, message: String(localized: "update.failed_release"))
        }
    }

    let requestStatus: String
    let record: Record
    let choice: Choice?
    enum CodingKeys: String, CodingKey {
        case requestStatus = "request_status"
        case record, choice
    }
}

extension UpdateAccess {
    @MainActor
    static func perform(_ action: String, observer: String, current: () -> Bool,
                        exchange: (String?, Choice?) async throws -> UpdateAccess,
                        wait: () async throws -> Void, publish: (UpdateAccess) -> Void) async throws {
        func validate() throws {
            try Task.checkCancellation()
            guard current() else { throw CancellationError() }
        }
        func read(_ step: String? = nil, _ choice: Choice? = nil) async throws -> UpdateAccess {
            try validate()
            let result = try await exchange(step, choice)
            try validate()
            guard result.record.device?.observer == observer else { throw FeedError.invalidResponse }
            return result
        }
        func matches(_ choice: Choice?, _ pin: Choice) -> Bool {
            choice?.release == pin.release && choice?.generation == pin.generation
        }
        func accepted(_ access: UpdateAccess, _ id: String) throws -> BoardUpdate? {
            try access.requireCurrent(id)
            guard let command = UInt64(id), command > 0 else { throw FeedError.invalidResponse }
            guard let status = access.record.status, let floor = status.lastCommand.flatMap(UInt64.init) else { return nil }
            if floor > command { throw FeedError.invalidResponse }
            guard floor == command, access.requestStatus == "accepted" else { return nil }
            if status.state == "failed" || status.state == "rolled-back" ||
                !(status.error.map { $0 == "OK" || $0.isEmpty } ?? true) {
                throw FeedError.server(code: nil, message: status.error ?? String(localized: "update.failed_release"))
            }
            return status
        }

        var previous: String?
        var pin: Choice?
        for step in action == "update" ? ["check", "download", "install"] : [action] {
            let before = try await read()
            if let previous {
                guard try accepted(before, previous) != nil else { throw FeedError.invalidResponse }
            }
            if step == "download" || step == "install" {
                guard let selected = pin ?? before.choice, matches(before.choice, selected) else {
                    throw FeedError.invalidResponse
                }
                pin = selected
                if step == "download", before.record.status?.runningRelease == selected.release {
                    try validate()
                    publish(before)
                    return
                }
                if step == "install", before.record.status?.stagedRelease != selected.release {
                    throw FeedError.invalidResponse
                }
            }
            let request = try await read(step, pin)
            let id = request.record.command.commandID
            try request.requireCurrent(id)
            if let pin, !matches(request.choice, pin) { throw FeedError.invalidResponse }
            try validate()
            publish(request)
            if step == "cancel" { return }
            var finished = false
            for _ in 0..<600 {
                try await wait()
                try validate()
                let result = try await read()
                let status = try accepted(result, id)
                if let pin, !matches(result.choice, pin) { throw FeedError.invalidResponse }
                try validate()
                publish(result)
                guard let status else { continue }
                switch step {
                case "download":
                    finished = status.state == "staged" && status.stagedRelease == pin?.release
                case "install":
                    finished = ["waiting-safe", "quiescing", "reboot-pending", "trial-boot", "confirmed"].contains(status.state ?? "")
                default:
                    finished = ["idle", "available", "staged", "confirmed"].contains(status.state ?? "")
                    if finished && action == "update" {
                        guard let selected = result.choice, selected.release == status.availableRelease else {
                            throw FeedError.invalidResponse
                        }
                        pin = selected
                    }
                }
                if finished { break }
            }
            guard finished else { throw URLError(.timedOut) }
            previous = id
        }
    }
}
