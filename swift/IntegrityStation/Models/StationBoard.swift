import Foundation

/// Private observer context (docs/OBSERVER-TELEMETRY.md). Components and values
/// stay optional so old collectors, unsupported hardware and failed reads remain
/// distinguishable from measured zero. Each sample replaces its components.
struct StationBoard: Codable, Sendable {
    let latest: BoardSample?
    let stale: Bool?
    let timing: BoardSample?
    let timingStale: Bool?
    var update: BoardSample? = nil
    var updateStale: Bool? = nil
    var reception: BoardSample? = nil
    var receptionStale: Bool? = nil
    var receptionEvents: [BoardSample]? = nil
    var network: BoardSample? = nil
    var networkStale: Bool? = nil
    let lastInterference: BoardInterference?

    enum CodingKeys: String, CodingKey {
        case latest, stale, timing, update, reception, network
        case networkStale = "network_stale"
        case receptionStale = "reception_stale"
        case receptionEvents = "reception_events"
        case updateStale = "update_stale"
        case timingStale = "timing_stale"
        case lastInterference = "last_interference"
    }

    // Stale coverage holds a reported alarm until fresh evidence clears it.
    var hasReceptionAlarm: Bool {
        reception?.details?.reception?.hasAlarm == true || reception?.collectorReception?.hasAlarm == true
    }
}

struct BoardSample: Codable, Sendable {
    let receivedAt: String?
    let sampleTime: String?
    let session: String?
    let sequence: UInt64?
    let details: BoardDetails?
    var collectorReception: ReceptionAssessment? = nil
    var hardwareTrust: String? = nil

    enum CodingKeys: String, CodingKey {
        case session, sequence, details
        case receivedAt = "received_at"
        case sampleTime = "sample_time"
        case collectorReception = "collector_reception"
        case hardwareTrust = "hardware_trust"
    }

    func freshness(serverTime: Date?, elapsed: TimeInterval, stale: Bool?,
                   cached: Bool, threshold: TimeInterval) -> BoardFreshness {
        if cached || stale == true { return .stale }
        guard stale == false, let serverTime,
              let received = WireDate.parse(receivedAt), elapsed.isFinite, elapsed >= 0
        else { return .unknown }
        let receiptAge = serverTime.timeIntervalSince(received)
        guard receiptAge.isFinite, receiptAge >= 0 else { return .unknown }
        if receiptAge + elapsed > threshold { return .stale }
        guard let sample = WireDate.parse(sampleTime) else { return .receiptOnly }
        let sampleAge = serverTime.timeIntervalSince(sample)
        guard sampleAge.isFinite, sampleAge >= 0 else { return .unknown }
        return sampleAge + elapsed > threshold ? .stale : .current
    }
}

enum BoardFreshness: String, Sendable {
    case current, stale, unknown
    case receiptOnly = "receipt_only"
}

struct BoardInterference: Codable, Sendable {
    let before: BoardSample?
    let snapshot: BoardSample?
}

// Keep this immutable snapshot indirect. BoardDetails is embedded in every
// BoardSample and StationBoard contains several samples; inlining the complete
// telemetry schema can exhaust a decoder worker thread's stack.
final class BoardDetails: Codable, Sendable {
    let version: UInt8?
    let reason: UInt8?
    let uptimeMS: UInt64?
    let eventCount: UInt32?
    let eventUptimeMS: UInt64?
    let eventFlags: UInt8?
    let eventStates: UInt8?
    let environment: BoardEnvironment?
    let humidityHeater: BoardHumidityHeater?
    let barometer: BoardBarometer?
    let humiditySensor: String?
    let pressureSensor: String?
    let regulator: BoardRegulator?
    let sht3x: BoardExtraHumidity?
    let hih8121: BoardExtraHumidity?
    let rtcTemperature: BoardRTCTemperature?
    let rtc: BoardRTC?
    let rtcBackup: BoardRTCBackup?
    let boot: BoardBoot?
    let atecc: BoardATECC?
    let eeprom: BoardEEPROM?
    let resources: BoardResources?
    let receiver: BoardReceiver?
    let firmware: String?
    let uploadWithheld: UInt8?
    let timing: BoardTiming?
    let update: BoardUpdate?
    let reception: ReceptionAssessment?
    let receptionEvent: ReceptionAssessment?
    let network: BoardNetwork?

    enum CodingKeys: String, CodingKey {
        case version, reason, environment, barometer, regulator, sht3x, hih8121, rtc, atecc, eeprom, resources, receiver, firmware, timing, update, reception, network
        case uploadWithheld = "upload_withheld"
        case humidityHeater = "humidity_heater"
        case humiditySensor = "humidity_sensor"
        case pressureSensor = "pressure_sensor"
        case rtcTemperature = "rtc_temperature"
        case rtcBackup = "rtc_backup"
        case boot
        case receptionEvent = "reception_event"
        case uptimeMS = "uptime_ms"
        case eventCount = "event_count"
        case eventUptimeMS = "event_uptime_ms"
        case eventFlags = "event_flags"
        case eventStates = "event_states"
    }

    var hasEnvironmentalTelemetry: Bool {
        environment != nil || humidityHeater != nil || barometer != nil || regulator != nil ||
            sht3x != nil || hih8121 != nil || rtcTemperature != nil
    }
}

struct BoardBoot: Codable, Sendable {
    let resetCode: UInt8?
    let resetReason: String?
    let journalBoot: String?
    let faultStreak: UInt8?

    enum CodingKeys: String, CodingKey {
        case resetCode = "reset_code"
        case resetReason = "reset_reason"
        case journalBoot = "journal_boot"
        case faultStreak = "fault_streak"
    }

    var reasonDescription: String {
        let name = resetReason?.replacingOccurrences(of: "_", with: " ").capitalized ?? StationFormat.unknown
        return resetCode.map { "\(name) (\($0))" } ?? name
    }
}

struct ReceptionAssessment: Codable, Sendable {
    let expectationID: String?
    let sampleUnix: Int64?
    let validMask: UInt8?
    let alarmMask: UInt8?
    let disagreementMask: UInt8?
    let expected: [UInt8]?
    let observed: [UInt8]?
    let perSignal: Bool?

    enum CodingKeys: String, CodingKey {
        case expected, observed
        case expectationID = "expectation_id"
        case sampleUnix = "sample_unix"
        case validMask = "valid_mask"
        case alarmMask = "alarm_mask"
        case disagreementMask = "disagreement_mask"
        case perSignal = "per_signal"
    }

    var hasAlarm: Bool { (alarmMask ?? 0) & 0xef != 0 }

    func counts(_ gnss: Int) -> String? {
        guard (0..<8).contains(gnss), let expected, expected.count == 8,
              let observed, observed.count == 8 else { return nil }
        return "\(observed[gnss]) / \(expected[gnss])"
    }

    func stateKey(_ gnss: Int, current: Bool) -> String {
        guard (0..<8).contains(gnss), gnss != 4 else { return "board.freshness.unknown" }
        let bit = UInt8(1 << gnss)
        let valid = current && (validMask ?? 0) & bit != 0
        if (alarmMask ?? 0) & bit != 0 { return valid ? "reception.alarm" : "reception.held" }
        return valid ? "reception.no_alarm" : "board.freshness.unknown"
    }
}

struct BoardEnvironment: Codable, Sendable {
    let readyMask: UInt8?
    let mcp9808C: Double?
    let hdc2080C: Double?
    let bmp388BMP384C: Double?
    let humidityPercent: Double?
    let pressurePa: UInt32?

    enum CodingKeys: String, CodingKey {
        case readyMask = "ready_mask"
        case mcp9808C = "mcp9808_c"
        case hdc2080C = "hdc2080_c"
        case bmp388BMP384C = "bmp388_bmp384_c"
        case humidityPercent = "humidity_percent"
        case pressurePa = "pressure_pa"
    }
}

struct BoardBarometer: Codable, Sendable {
    let state: String?
    let temperatureC: Double?
    let pressurePa: UInt32?
    let extendedRange: Bool?

    enum CodingKeys: String, CodingKey {
        case state
        case temperatureC = "temperature_c"
        case pressurePa = "pressure_pa"
        case extendedRange = "extended_range"
    }
}

struct BoardExtraHumidity: Codable, Sendable {
    let state: String?
    let status: String?
    let temperatureC: Double?
    let humidityPercent: Double?

    enum CodingKeys: String, CodingKey {
        case state, status
        case temperatureC = "temperature_c"
        case humidityPercent = "humidity_percent"
    }
}

struct BoardRegulator: Codable, Sendable {
    let state: String?
    let spreaderC: Double?
    let peakC: Double?
    let throttleLevel: UInt8?
    let wifiTXCapDBM: Double?
    let throttleChanges: UInt32?
    let throttledSeconds: UInt32?
    let throttleC: Double?
    let fullC: Double?
    let releaseC: Double?

    enum CodingKeys: String, CodingKey {
        case state
        case spreaderC = "spreader_c"
        case peakC = "peak_c"
        case throttleLevel = "throttle_level"
        case wifiTXCapDBM = "wifi_tx_cap_dbm"
        case throttleChanges = "throttle_changes"
        case throttledSeconds = "throttled_s"
        case throttleC = "throttle_c"
        case fullC = "full_c"
        case releaseC = "release_c"
    }
}

struct BoardRTCTemperature: Codable, Sendable {
    let state: String?
    let temperatureC: Double?

    enum CodingKeys: String, CodingKey {
        case state
        case temperatureC = "temperature_c"
    }
}

struct BoardHumidityHeater: Codable, Sendable {
    let state: String?
    let trustedUTC: Bool?
    let lastRunReadable: Bool?
    let runsSinceBoot: UInt8?
    let atLeast95Seconds: UInt32?
    let atLeast98Seconds: UInt32?
    let condensingSeconds: UInt32?
    let lastRunUnixSeconds: UInt64?
    let latestRun: BoardHeaterRun?

    enum CodingKeys: String, CodingKey {
        case state
        case trustedUTC = "trusted_utc"
        case lastRunReadable = "last_run_readable"
        case runsSinceBoot = "runs_since_boot"
        case atLeast95Seconds = "humidity_at_least_95_s"
        case atLeast98Seconds = "humidity_at_least_98_s"
        case condensingSeconds = "condensing_streak_s"
        case lastRunUnixSeconds = "last_run_unix_seconds"
        case latestRun = "latest_run"
    }
}

struct BoardHeaterRun: Codable, Sendable {
    let startUptimeMS: UInt64?
    let onMS: UInt32?
    let recoveryMS: UInt32?
    let stopReason: String?
    let humidityBeforePercent: Double?
    let humidityAtStopPercent: Double?
    let hdc2080BeforeC: Double?
    let hdc2080PeakC: Double?
    let hdc2080EndC: Double?
    let mcp9808BeforeC: Double?
    let mcp9808PeakC: Double?
    let mcp9808EndC: Double?

    enum CodingKeys: String, CodingKey {
        case startUptimeMS = "start_uptime_ms"
        case onMS = "on_ms"
        case recoveryMS = "recovery_ms"
        case stopReason = "stop_reason"
        case humidityBeforePercent = "humidity_before_percent"
        case humidityAtStopPercent = "humidity_at_stop_percent"
        case hdc2080BeforeC = "hdc2080_before_c"
        case hdc2080PeakC = "hdc2080_peak_c"
        case hdc2080EndC = "hdc2080_end_c"
        case mcp9808BeforeC = "mcp9808_before_c"
        case mcp9808PeakC = "mcp9808_peak_c"
        case mcp9808EndC = "mcp9808_end_c"
    }
}

struct BoardRTC: Codable, Sendable {
    let flags: UInt8?
    let unixSeconds: UInt64?
    let sampledUptimeMS: UInt64?

    enum CodingKeys: String, CodingKey {
        case flags
        case unixSeconds = "unix_seconds"
        case sampledUptimeMS = "sampled_uptime_ms"
    }

    func hasFlag(_ flag: UInt8) -> Bool? { flags.map { $0 & flag == flag } }
}

/// What the board's RTC has shown of its backup supply at the latest loss of main
/// power it has evidence about. No board measures its cell, so nothing is learned
/// between losses. `state` is `unproven`, `proven` or `lost`; the two times bound
/// the loss that proved the backup and are present only when it is proven.
struct BoardRTCBackup: Codable, Sendable {
    let state: String?
    let powerDownUnixSeconds: UInt64?
    let powerUpUnixSeconds: UInt64?

    enum CodingKeys: String, CodingKey {
        case state
        case powerDownUnixSeconds = "power_down_unix_seconds"
        case powerUpUnixSeconds = "power_up_unix_seconds"
    }

    var isLost: Bool { state == "lost" }

    /// The loss of main power the clock counted through, when the board names one.
    var provingLoss: Range<Date>? {
        guard state == "proven", let down = powerDownUnixSeconds, let up = powerUpUnixSeconds, down < up,
              up < 4_102_444_800 else { return nil }
        return Date(timeIntervalSince1970: TimeInterval(down))..<Date(timeIntervalSince1970: TimeInterval(up))
    }
}

struct BoardATECC: Codable, Sendable {
    let checkedUptimeMS: UInt64?
    let revision: String?
    let configLock: String?
    let dataLock: String?
    let rngScreening: String?

    enum CodingKeys: String, CodingKey {
        case revision
        case checkedUptimeMS = "checked_uptime_ms"
        case configLock = "config_lock"
        case dataLock = "data_lock"
        case rngScreening = "rng_screening"
    }
}

struct BoardEEPROM: Codable, Sendable {
    let action: String?
    /// The manifest EEPROM's 128-bit factory serial: the board identity.
    let boardUIDKind: String?
    let boardUID: String?
    let capabilitiesValid: Bool?
    let revision: UInt8?
    let componentCount: UInt8?

    enum CodingKeys: String, CodingKey {
        case action, revision
        case boardUIDKind = "board_uid_kind"
        case boardUID = "board_uid"
        case capabilitiesValid = "capabilities_valid"
        case componentCount = "component_count"
    }
}

struct BoardResources: Codable, Sendable {
    let spoolPSRAM: Bool?
    let spoolUsedBytes: UInt32?
    let spoolCapacityBytes: UInt32?
    let spoolRecords: UInt32?
    let spoolDroppedRecords: UInt64?
    let internalFreeBytes: UInt32?
    let psramFreeBytes: UInt32?

    enum CodingKeys: String, CodingKey {
        case spoolPSRAM = "spool_psram"
        case spoolUsedBytes = "spool_used_bytes"
        case spoolCapacityBytes = "spool_capacity_bytes"
        case spoolRecords = "spool_records"
        case spoolDroppedRecords = "spool_dropped_records"
        case internalFreeBytes = "internal_free_bytes"
        case psramFreeBytes = "psram_free_bytes"
    }

    var spoolFraction: Double? {
        guard let used = spoolUsedBytes, let capacity = spoolCapacityBytes,
              capacity > 0, used <= capacity else { return nil }
        return Double(used) / Double(capacity)
    }
}

struct BoardReceiver: Codable, Sendable {
    let supportedMask: UInt8?
    let expectedMask: UInt8?
    let tracked: [UInt8]?
    let validMask: UInt8?
    let jammingState: UInt8?
    let spoofingState: UInt8?
    let rfUptimeMS: UInt64?
    let statusUptimeMS: UInt64?

    enum CodingKeys: String, CodingKey {
        case tracked
        case supportedMask = "supported_mask"
        case expectedMask = "expected_mask"
        case validMask = "valid_mask"
        case jammingState = "jamming_state"
        case spoofingState = "spoofing_state"
        case rfUptimeMS = "rf_uptime_ms"
        case statusUptimeMS = "status_uptime_ms"
    }
}

struct BoardTiming: Codable, Sendable {
    let clock: String?
    let resolutionHz: UInt32?
    let startedUptimeMS: UInt64?
    let elapsedMS: UInt64?
    let captureQueueDropped: UInt32?
    let rtcSquareWaveState: String?
    let rtcControl: UInt8?
    let rtcTrimRaw: UInt8?
    let rtcMinusGNSSPhaseTicks: Int32?
    let rtcMinusGNSSPhaseNS: Double?
    let nextTimepulseFlags: UInt8?
    let nextTimepulseReference: UInt8?
    let timepulseReceivedUptimeMS: UInt64?
    let gnss: BoardTimingChannel?
    let rtc: BoardTimingChannel?

    enum CodingKeys: String, CodingKey {
        case clock, gnss, rtc
        case resolutionHz = "resolution_hz"
        case startedUptimeMS = "started_uptime_ms"
        case elapsedMS = "elapsed_ms"
        case captureQueueDropped = "capture_queue_dropped"
        case rtcSquareWaveState = "rtc_square_wave_state"
        case rtcControl = "rtc_control"
        case rtcTrimRaw = "rtc_trim_raw"
        case rtcMinusGNSSPhaseTicks = "rtc_minus_gnss_phase_ticks"
        case rtcMinusGNSSPhaseNS = "rtc_minus_gnss_phase_ns"
        case nextTimepulseFlags = "next_timepulse_flags"
        case nextTimepulseReference = "next_timepulse_reference"
        case timepulseReceivedUptimeMS = "timepulse_received_uptime_ms"
    }
}

struct BoardTimingChannel: Codable, Sendable {
    let flags: UInt32?
    let periodTicks: UInt32?
    let widthTicks: UInt32?
    let minPeriodTicks: UInt32?
    let maxPeriodTicks: UInt32?
    let discontinuities: UInt32?
    let missingPulseEstimate: UInt64?
    let capturedRisingEdges: UInt64?
    let hardwarePulses: UInt64?
    let spanTicks: UInt64?
    let spanIntervals: UInt64?
    let lastRiseUptimeMS: UInt64?
    let counterDiscontinuities: UInt32?
    let periodNS: Double?
    let widthNS: Double?
    let spanPhaseNS: Double?
    let periodErrorPPM: Double?

    enum CodingKeys: String, CodingKey {
        case flags, discontinuities
        case periodTicks = "period_ticks"
        case widthTicks = "width_ticks"
        case minPeriodTicks = "min_period_ticks"
        case maxPeriodTicks = "max_period_ticks"
        case missingPulseEstimate = "missing_pulse_estimate"
        case capturedRisingEdges = "captured_rising_edges"
        case hardwarePulses = "hardware_pulses"
        case spanTicks = "span_ticks"
        case spanIntervals = "span_intervals"
        case lastRiseUptimeMS = "last_rise_uptime_ms"
        case counterDiscontinuities = "counter_discontinuities"
        case periodNS = "period_ns"
        case widthNS = "width_ns"
        case spanPhaseNS = "span_phase_ns"
        case periodErrorPPM = "period_error_ppm"
    }

    func hasFlags(_ mask: UInt32) -> Bool { flags.map { $0 & mask == mask } ?? false }
    var validHardwarePulses: UInt64? { hasFlags(3) ? hardwarePulses : nil }
    var validPeriodNS: Double? { hasFlags(13) ? periodNS : nil }
    var validWidthNS: Double? { hasFlags(21) ? widthNS : nil }
    var validPeriodErrorPPM: Double? { hasFlags(45) ? periodErrorPPM : nil }
}

struct BoardUpdate: Codable, Sendable {
    let mode: String?
    let channel: String?
    let state: String?
    let securityFlags: UInt8?
    let trustProfile: String?
    let partitionLayoutID: UInt16?
    let runningRelease: String?
    let availableRelease: String?
    let stagedRelease: String?
    let failedRelease: String?
    let bytesReceived: UInt32?
    let artifactLength: UInt32?
    let lastCheck: String?
    let nextCheck: String?
    let lastCommand: String?
    let error: String?
    enum CodingKeys: String, CodingKey {
        case mode, channel, state, error
        case securityFlags = "security_flags"
        case trustProfile = "trust_profile"
        case partitionLayoutID = "partition_layout_id"
        case runningRelease = "running_release"
        case availableRelease = "available_release"
        case stagedRelease = "staged_release"
        case failedRelease = "failed_release"
        case bytesReceived = "bytes_received"
        case artifactLength = "artifact_length"
        case lastCheck = "last_check"
        case nextCheck = "next_check"
        case lastCommand = "last_command"
    }
    var progress: Double? {
        guard let received = bytesReceived, let total = artifactLength, total > 0, received <= total else { return nil }
        return Double(received) / Double(total)
    }
    /// The hardware profile reported by the receiver for this sample.
    var reportedProfileDescription: String? {
        switch trustProfile {
        case "trusted": String(localized: "update.profile.trusted")
        case "open": String(localized: "update.profile.open")
        case "test": String(localized: "update.profile.test")
        default: nil
        }
    }
    var reportsOpenProfile: Bool { trustProfile == "open" }
    var isDevelopmentDevice: Bool { !reportsOpenProfile && securityFlags != 31 }
    var stateDescription: String {
        switch state {
        case "staged": String(localized: "update.downloaded")
        case "reboot-pending", "quiescing": String(localized: "update.rebooting")
        case "confirmed": String(localized: "update.confirmed")
        case "rolled-back": String(localized: "update.rolled_back")
        case "waiting-safe": String(localized: "update.waiting_safe")
        default: state?.replacingOccurrences(of: "-", with: " ").capitalized ?? StationFormat.unknown
        }
    }
}
