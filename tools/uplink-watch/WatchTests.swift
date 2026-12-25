import Foundation
@main enum WatchTests {
    static func main() throws {
        let json = #"{"ok":true,"time":"2026-01-01T00:00:00Z","data":{"observers":[{"id":"a","last_seen_s":1},{"id":"b","last_seen":1767225600}]}}"#
        let t = 1767225600.0
        let feed = try JSONDecoder().decode(ObserverFeed.self, from: Data(json.utf8))
        let sample = feed.timestamps(now: t)
        precondition(sample == ["a": t - 1, "b": t])
        precondition(feed.timestamps(now: t + 100) == nil)
        var watch = Watch(names: ["a": "A", "b": "B"], started: t)
        precondition(!watch.update(sample, now: t))
        precondition(!watch.update(["b": t+118], now: t+118))
        precondition(watch.update(["b": t+119], now: t+119) && watch.alarms == ["A"])
        precondition(!watch.update(["a": t-2, "b": t+122], now: t+122))
        precondition(watch.update(nil, now: t+242) && watch.alarms == ["Feed unavailable"])
        precondition(!watch.update(["a": t+243, "b": t+243], now: t+243) && watch.alarms.isEmpty)
        precondition(watch.update([:], now: t+363) && watch.alarms == ["A","B"])
        print("Fresh, stale, missing, duplicate, unavailable and recovered feeds passed")
    }
}
