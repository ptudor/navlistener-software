import Foundation
import SwiftUI
import Testing
@testable import IntegrityStation

enum BoardFixture {
    static let json = #"""
    {"schema":"2.0","audience":"organization:example","observers":[{
      "id":"observer-s3","board":{
        "stale":false,"timing_stale":false,
        "latest":{"received_at":"2026-09-14T12:00:00Z","sample_time":null,
          "session":"boot-a","sequence":18446744073709551615,"details":{
            "version":1,"reason":4,"uptime_ms":120000,"event_count":2,
            "boot":{"reset_code":6,"reset_reason":"task_watchdog","journal_boot":"72623859790382856","fault_streak":3},
            "environment":{"ready_mask":7,"mcp9808_c":0,"hdc2080_c":null,
              "bmp388_bmp384_c":23.5,"humidity_percent":null,"pressure_pa":100123},
            "humidity_sensor":"hdc2080","pressure_sensor":"bmp581",
            "humidity_heater":{"state":"recovering","trusted_utc":true,"last_run_readable":true,
              "runs_since_boot":2,"humidity_at_least_95_s":60,"humidity_at_least_98_s":12,
              "condensing_streak_s":0},
            "barometer":{"state":"ready","temperature_c":24.25,"pressure_pa":100125,"extended_range":false},
            "sht3x":{"state":"ready","temperature_c":24.1,"humidity_percent":48.5},
            "hih8121":{"state":"answering","status":"fresh","temperature_c":24.3,"humidity_percent":49.1},
            "regulator":{"state":"ready","spreader_c":61.5,"peak_c":67.25,"throttle_level":2,
              "wifi_tx_cap_dbm":15,"throttle_changes":3,"throttled_s":90,"throttle_c":65,"full_c":80,"release_c":60},
            "rtc_temperature":{"state":"answering","temperature_c":25.25},
            "rtc":{"flags":31,"unix_seconds":1789387200,"sampled_uptime_ms":119000},
            "rtc_backup":{"state":"proven","power_down_unix_seconds":1795303020,"power_up_unix_seconds":1795303320},
            "atecc":{"checked_uptime_ms":123,"revision":"00006002","config_lock":"locked",
              "data_lock":"unlocked","rng_screening":"repeating_output"},
            "eeprom":{"action":"use_manifest","board_uid_kind":"serial128","board_uid":"00112233445566778899aabbccddeeff",
              "capabilities_valid":true,"revision":2,"component_count":6},
            "resources":{"spool_psram":true,"spool_used_bytes":1024,"spool_capacity_bytes":4194304,
              "spool_records":100,"spool_dropped_records":18446744073709551615,
              "internal_free_bytes":32000,"psram_free_bytes":1000000},
            "firmware":"0.1.0+1.abcdef12"}},
        "timing":{"received_at":"2026-09-14T12:00:00Z","sample_time":"2026-09-14T11:59:59Z",
          "session":"boot-a","sequence":42,"details":{"version":1,"uptime_ms":121000,
            "timing":{"clock":"esp_apb","resolution_hz":80000000,"elapsed_ms":120000,
              "rtc_square_wave_state":"enabled_1hz","capture_queue_dropped":0,
              "rtc_minus_gnss_phase_ns":-125,"next_timepulse_flags":null,
              "gnss":{"flags":63,"hardware_pulses":9007199254740993,"captured_rising_edges":120,
                "period_ns":1000000025,"width_ns":100000000,"period_error_ppm":0.025,
                "missing_pulse_estimate":0,"discontinuities":0,"counter_discontinuities":0},
              "rtc":{"flags":3,"hardware_pulses":0,"period_ns":null,"width_ns":null,
                "period_error_ppm":null}}}},
        "last_interference":{"snapshot":{"session":"boot-a","details":{"event_count":2}}}
      }}]}
    """#

    static func payload() throws -> ObserversPayload {
        try JSONDecoder().decode(ObserversPayload.self, from: Data(json.utf8))
    }
}

@Test func boardFeedPreservesUnitsNullsAndFullWidthCounters() throws {
    let payload = try BoardFixture.payload()
    try payload.validate()
    let board = try #require(payload.observers?.first?.board)
    #expect(board.latest?.sequence == UInt64.max)
    #expect(board.latest?.session == "boot-a")
    #expect(board.latest?.details?.boot?.journalBoot == "72623859790382856")
    #expect(board.latest?.details?.boot?.reasonDescription == "Task Watchdog (6)")
    #expect(board.latest?.details?.boot?.faultStreak == 3)
    #expect(board.latest?.details?.environment?.mcp9808C == 0)
    #expect(board.latest?.details?.environment?.hdc2080C == nil)
    #expect(board.latest?.details?.environment?.humidityPercent == nil)
    #expect(board.latest?.details?.environment?.pressurePa == 100123)
    #expect(board.latest?.details?.humiditySensor == "hdc2080")
    #expect(board.latest?.details?.pressureSensor == "bmp581")
    #expect(board.latest?.details?.humidityHeater?.state == "recovering")
    #expect(board.latest?.details?.barometer?.pressurePa == 100125)
    #expect(board.latest?.details?.sht3x?.humidityPercent == 48.5)
    #expect(board.latest?.details?.hih8121?.status == "fresh")
    #expect(board.latest?.details?.regulator?.spreaderC == 61.5)
    #expect(board.latest?.details?.rtcTemperature?.temperatureC == 25.25)
    #expect(board.latest?.details?.rtcBackup?.state == "proven")
    #expect(board.latest?.details?.rtcBackup?.provingLoss?.lowerBound == Date(timeIntervalSince1970: 1_795_303_020))
    #expect(board.latest?.details?.rtcBackup?.provingLoss?.upperBound == Date(timeIntervalSince1970: 1_795_303_320))
    #expect(board.latest?.details?.resources?.spoolDroppedRecords == UInt64.max)
    #expect(board.timing?.details?.timing?.rtcMinusGNSSPhaseNS == -125)
    #expect(board.timing?.details?.timing?.gnss?.validHardwarePulses == 9007199254740993)
    #expect(board.timing?.details?.timing?.rtc?.validHardwarePulses == 0)
    #expect(board.timing?.details?.timing?.rtc?.validPeriodNS == nil)
    #expect(board.lastInterference?.before == nil)
    let roundTrip = try JSONDecoder().decode(ObserversPayload.self, from: JSONEncoder().encode(payload))
    #expect(roundTrip.observers?.first?.board?.latest?.sequence == UInt64.max)
}

/// The RTC's verdict on its backup is the board's own word about one loss of
/// main power. The app words the three states it knows, shows a state it does
/// not know as sent, and names a proving loss only when the board gave one.
@Test func rtcBackupVerdictIsWordedAndNamesOnlyALossTheBoardGave() throws {
    func backup(_ json: String) throws -> BoardRTCBackup {
        try JSONDecoder().decode(BoardRTCBackup.self, from: Data(json.utf8))
    }
    let lost = try backup(#"{"state":"lost","power_down_unix_seconds":null,"power_up_unix_seconds":null}"#)
    #expect(lost.isLost && lost.provingLoss == nil)
    let unproven = try backup(#"{"state":"unproven","power_down_unix_seconds":null,"power_up_unix_seconds":null}"#)
    #expect(!unproven.isLost && unproven.provingLoss == nil)
    let proven = try backup(#"{"state":"proven","power_down_unix_seconds":1795303020,"power_up_unix_seconds":1795303320}"#)
    #expect(!proven.isLost && proven.provingLoss != nil)
    // Times without a proof, a proof without both times, and times out of order name no loss.
    #expect(try backup(#"{"state":"lost","power_down_unix_seconds":1795303020,"power_up_unix_seconds":1795303320}"#).provingLoss == nil)
    #expect(try backup(#"{"state":"proven","power_down_unix_seconds":1795303020}"#).provingLoss == nil)
    #expect(try backup(#"{"state":"proven","power_down_unix_seconds":1795303320,"power_up_unix_seconds":1795303020}"#).provingLoss == nil)
    #expect(try backup(#"{"state":"proven","power_down_unix_seconds":1795303020,"power_up_unix_seconds":18446744073709551615}"#).provingLoss == nil)
    #expect(try backup("{}").state == nil)

    #expect(BoardFormat.rtcBackup("unproven") == "Not yet tested")
    #expect(BoardFormat.rtcBackup("proven") == "Proven")
    #expect(BoardFormat.rtcBackup("lost") == "Did not hold")
    #expect(BoardFormat.rtcBackup("measured") == "measured")
    #expect(BoardFormat.rtcBackup(nil) == StationFormat.unknown)

    let utc = try #require(TimeZone(identifier: "UTC"))
    let words = BoardFormat.provedBy(try #require(proven.provingLoss), locale: Locale(identifier: "en_GB"), timeZone: utc)
    #expect(words.hasPrefix("Proven by the power loss of ") && words.hasSuffix("."), "\(words)")
    #expect(words.contains("2026") && words.contains("23:17") && words.contains("23:22"), "\(words)")

    // Firmware that does not report the verdict leaves the member absent.
    let older = try JSONDecoder().decode(BoardDetails.self, from: Data(#"{"rtc":{"flags":23}}"#.utf8))
    #expect(older.rtc != nil && older.rtcBackup == nil)
}

@Test func boardFreshnessAgesBothClocksWithoutTrustingUnstampedReplay() throws {
    let board = try #require(BoardFixture.payload().observers?.first?.board)
    let now = try #require(WireDate.parse("2026-09-14T12:00:00Z"))
    let sample = try #require(board.timing)
    #expect(sample.freshness(serverTime: now, elapsed: 0, stale: false, cached: false, threshold: 5) == .current)
    #expect(sample.freshness(serverTime: now, elapsed: 4, stale: false, cached: false, threshold: 5) == .current)
    #expect(sample.freshness(serverTime: now, elapsed: 4.1, stale: false, cached: false, threshold: 5) == .stale)
    #expect(sample.freshness(serverTime: now, elapsed: 0, stale: true, cached: false, threshold: 5) == .stale)
    #expect(sample.freshness(serverTime: now, elapsed: 0, stale: false, cached: true, threshold: 5) == .stale)
    #expect(sample.freshness(serverTime: nil, elapsed: 0, stale: false, cached: false, threshold: 5) == .unknown)
    #expect(sample.freshness(serverTime: now, elapsed: .nan, stale: false, cached: false, threshold: 5) == .unknown)
    #expect(sample.freshness(serverTime: now.addingTimeInterval(-10), elapsed: 0, stale: false, cached: false, threshold: 5) == .unknown)
    #expect(board.latest?.freshness(serverTime: now, elapsed: 0, stale: false, cached: false, threshold: 660) == .receiptOnly)
    #expect(board.latest?.freshness(serverTime: now, elapsed: 661, stale: false, cached: false, threshold: 660) == .stale)
}

@Test func staleTimingFlagsDoNotPromoteHistoricalNumbersToMeasurements() throws {
    let channel = try JSONDecoder().decode(BoardTimingChannel.self, from: Data(#"{"flags":1,"hardware_pulses":42,"period_ns":1000000000,"width_ns":100000000,"period_error_ppm":2}"#.utf8))
    #expect(channel.validHardwarePulses == nil)
    #expect(channel.validPeriodNS == nil)
    #expect(channel.validWidthNS == nil)
    #expect(channel.validPeriodErrorPPM == nil)
}

/// A board on a public row is a redacted subset a newer collector may serve,
/// never a reason to drop the station list: it is stripped before
/// presentation or caching, while private rows keep theirs.
@MainActor @Test func publicBoardPayloadIsRedactedBeforePresentationOrCaching() throws {
    let payload = try JSONDecoder().decode(ObserversPayload.self, from: Data(BoardFixture.json.replacingOccurrences(of: "organization:example", with: "public").utf8))
    try payload.validate()
    #expect(payload.observers?.first?.board != nil)
    #expect(payload.redacted().observers?.first?.board == nil)
    #expect(payload.redacted().observers?.map(\.id) == payload.observers?.map(\.id))
    let scope = AudienceCacheKey(server: "https://collector.invalid", principal: AudienceCacheKey.anonymousPrincipal,
                                audience: .publicAudience, authorizationRevision: "public")
    let store = StationStore()
    try store.apply(ObserversSnapshot(receivedAt: Date(), scope: scope, serverTime: nil, payload: payload), cached: false)
    #expect(store.observers.map(\.id) == payload.observers?.map(\.id))
    #expect(store.observers.allSatisfy { $0.board == nil })
    #expect(try BoardFixture.payload().redacted().observers?.first?.board != nil)
    let oldCollector = try JSONDecoder().decode(ObserversPayload.self, from: Data(#"{"audience":"public","observers":[{"id":"old"}]}"#.utf8))
    try oldCollector.validate()
    #expect(oldCollector.observers?.first?.board == nil)
}

@MainActor @Test func boardPanelsRenderAndCacheCannotAppearLive() throws {
    let payload = try BoardFixture.payload()
    let scope = AudienceCacheKey(server: "https://collector.invalid", principal: "viewer",
                                audience: ReadAudience("organization:example")!, authorizationRevision: "v1")
    let store = StationStore()
    let snapshot = ObserversSnapshot(receivedAt: Date(), scope: scope,
                                     serverTime: "2026-09-14T12:00:00Z", payload: payload)
    try store.apply(snapshot, cached: true)
    let board = try #require(store.observers.first?.board)
    #expect(store.boardFreshness(board.timing, stale: false, timing: true) == .stale)
    #expect(store.currentLastSeenAge(for: "observer-s3") == nil)
    #expect(store.health(for: "observer-s3") == .unknown)
    let suite = "BoardRender.\(UUID())"
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite) }
    let controller = AppController(store: store, settings: AppSettings(defaults: defaults))
    let renderer = ImageRenderer(content: BoardTelemetryView(board: board).environment(controller).frame(width: 900))
    #expect(renderer.cgImage != nil)
}

@MainActor @Test func fractionalBoardReceiptIsCompatibleWithWholeSecondEnvelopeTime() throws {
    let payload = try JSONDecoder().decode(ObserversPayload.self, from: Data(BoardFixture.json
        .replacingOccurrences(of: "2026-09-14T12:00:00Z", with: "2026-09-14T12:00:00.750Z").utf8))
    let scope = AudienceCacheKey(server: "https://collector.invalid", principal: "reader",
                                audience: ReadAudience("organization:example")!, authorizationRevision: "v1")
    let store = StationStore()
    try store.apply(ObserversSnapshot(receivedAt: Date(), scope: scope,
                                     serverTime: "2026-09-14T12:00:00Z", payload: payload), cached: false)
    let board = try #require(store.observers.first?.board)
    #expect(store.boardFreshness(board.timing, stale: false, timing: true) == .current)
    #expect(store.boardFreshness(board.latest, stale: false) == .receiptOnly)
}

@Test func reportedReleaseTrackSeparatesOpenDevicesFromUnlockedDevelopment() throws {
    func update(_ fields: String) throws -> BoardUpdate {
        try JSONDecoder().decode(BoardUpdate.self, from: Data("{\(fields)}".utf8))
    }
    let trusted = try update(#""security_flags":31,"trust_profile":"trusted""#)
    #expect(trusted.reportedProfileDescription == "Trusted" && !trusted.reportsOpenProfile && !trusted.isDevelopmentDevice)
    // An unlocked board reporting the Open hardware profile has no security drift.
    let open = try update(#""security_flags":16,"trust_profile":"open""#)
    #expect(open.reportedProfileDescription == "Open" && open.reportsOpenProfile && !open.isDevelopmentDevice)
    let unlocked = try update(#""security_flags":16,"trust_profile":"trusted""#)
    #expect(!unlocked.reportsOpenProfile && unlocked.isDevelopmentDevice)
    let bench = try update(#""security_flags":16,"trust_profile":"test""#)
    #expect(bench.reportedProfileDescription == "Test" && bench.isDevelopmentDevice)
    // Firmware and collectors that predate the report keep the original behavior.
    for legacy in [#""security_flags":16"#, #""security_flags":16,"trust_profile":"unreported""#] {
        let value = try update(legacy)
        #expect(value.reportedProfileDescription == nil && !value.reportsOpenProfile && value.isDevelopmentDevice)
    }
}
