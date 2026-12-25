import Foundation

struct ObserverFeed: Decodable {
    struct Payload: Decodable {
        struct Station: Decodable {
            let id: String
            let disabled: Bool?
            let last_seen: Double?
            let last_seen_s: Double?
        }
        let observers: [Station]
    }
    let ok: Bool
    let time: String
    let data: Payload

    func timestamps(now: Double) -> [String: Double]? {
        let iso = ISO8601DateFormatter()
        iso.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        guard ok, let stamp = (iso.date(from: time) ?? ISO8601DateFormatter().date(from: time))?.timeIntervalSince1970,
              stamp <= now + 10, stamp >= now - 90 else { return nil }
        var result: [String: Double] = [:]
        for row in data.observers where row.disabled != true {
            let seen = row.last_seen ?? row.last_seen_s.map { stamp - $0 }
            if let seen, seen > 0, seen <= stamp + 2 {
                result[row.id] = max(result[row.id] ?? 0, min(stamp, seen))
            }
        }
        return result
    }
}

struct Watch {
    let names: [String: String]
    let started: Double
    var lastFeed: Double?
    var latest: [String: Double] = [:]
    private(set) var alarms: Set<String> = []
    static let timeout = 120.0

    mutating func update(_ sample: [String: Double]?, now: Double) -> Bool {
        if let sample {
            lastFeed = now
            for id in names.keys {
                if let t = sample[id] { latest[id] = max(latest[id] ?? 0, t) }
            }
        }
        let previous = alarms
        if now - (lastFeed ?? started) >= Self.timeout {
            alarms = ["Feed unavailable"]
        } else if sample != nil {
            alarms = Set(names.compactMap { id, name in
                now - (latest[id] ?? started) >= Self.timeout ? name : nil
            })
        }
        return !alarms.isSubset(of: previous)
    }

    func lines(at now: Double) -> [String] {
        names.map { id, name in
            let age = latest[id].map { "\(max(0, Int(now - $0))) s ago" } ?? "No report"
            return "\(name)   ·   \(age)"
        }.sorted()
    }
}
