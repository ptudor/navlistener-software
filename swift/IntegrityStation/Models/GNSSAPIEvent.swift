import Foundation

struct ConditionsPayload: Codable, Sendable {
    let schema: String
    let audience: String
    let complete: Bool
    let epoch: String
    let cursor: Int64
    let events: [GNSSAPIEvent]
}


struct EventsPayload: Codable, Sendable {
    let schema: String?
    let audience: String?
    let total: Int?
    let events: [GNSSAPIEvent]?
}

/// The shared query/SSE event object from docs/OUTPUT.md §3. `sv` is named by
/// the wire but is an opaque subject: station events carry the station id here.
struct GNSSAPIEvent: Codable, Sendable {
    let id: Int64?
    let time: String?
    let subject: String?
    let type: String?
    let oldValue: String?
    let newValue: String?
    /// The severity exactly as served, including values this build does not
    /// know. `severity` is the lenient rank used for health and notices.
    let severityValue: Int?
    let message: String?
    let params: [String: JSONValue]?
    let raw: [String: JSONValue]?

    var severity: EventSeverity? { severityValue.map(EventSeverity.init(lenient:)) }

    enum CodingKeys: String, CodingKey {
        case id, time, type, message, params, raw
        case subject = "sv"
        case oldValue = "old_value"
        case newValue = "new_value"
        case severityValue = "severity"
    }

    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        id = try container.decodeIfPresent(Int64.self, forKey: .id)
        time = try container.decodeIfPresent(String.self, forKey: .time)
        subject = try container.decodeIfPresent(String.self, forKey: .subject)
        type = try container.decodeIfPresent(String.self, forKey: .type)
        oldValue = try container.decodeIfPresent(String.self, forKey: .oldValue)
        newValue = try container.decodeIfPresent(String.self, forKey: .newValue)
        // A severity outside the known vocabulary, or not an integer at all,
        // never fails the row: the condition it reports must stay visible.
        severityValue = try? container.decodeIfPresent(Int.self, forKey: .severityValue)
        message = try container.decodeIfPresent(String.self, forKey: .message)
        params = try container.decodeIfPresent([String: JSONValue].self, forKey: .params)
        raw = try container.decodeIfPresent([String: JSONValue].self, forKey: .raw)
    }
}

extension GNSSAPIEvent {
    private static let stationTypes: Set<String> = [
        "station_offline",
        "jamming_detected",
        "spoofing_suspected",
        "station_assurance",
        "station_rf_degraded",
        "receiver_interference",
        "receiver_authenticity",
        "receiver_nav_status",
        "antenna_fault",
        "capability_signal_lost",
        "capability_impossible",
        "environment_sensor_health",
        "environmental_change",
        "regional_pressure_anomaly",
        "barometric_height_consistency",
        "rtc_backup",
        "boot_loop",
    ]

    var stationID: String? {
        guard let type, Self.stationTypes.contains(type) else { return nil }
        return params?["station"]?.stringValue ?? subject
    }

    /// The server classifies these state words; the client only tracks whether
    /// the latest transition for a condition is active. No metric threshold is
    /// duplicated here.
    var isActiveStationCondition: Bool? {
        guard let type, let newValue else { return nil }
        return switch type {
        case "station_offline": newValue == "offline"
        case "jamming_detected": newValue != "ok"
        case "spoofing_suspected": newValue != "ok"
        case "station_assurance": newValue != "assured"
        case "station_rf_degraded": newValue == "degraded"
        case "antenna_fault": newValue == "fault"
        case "capability_signal_lost": newValue == "lost"
        case "capability_impossible": newValue == "impossible"
        case "environment_sensor_health": newValue != "ok"
        case "environmental_change": newValue != "normal"
        case "regional_pressure_anomaly": newValue != "coherent"
        case "barometric_height_consistency": newValue != "consistent"
        case "rtc_backup": newValue == "lost"
        case "boot_loop": newValue == "suspected"
        default: nil
        }
    }

    var conditionKey: String? {
        guard let stationID, let type else { return nil }
        let gnss = params?["gnss"]?.integerValue.map(String.init) ?? ""
        let sig = params?["sig"]?.integerValue.map(String.init) ?? ""
        return "\(stationID)|\(type)|\(gnss)|\(sig)"
    }
}

enum JSONValue: Codable, Equatable, Sendable {
    case string(String)
    case number(Double)
    case bool(Bool)
    case object([String: JSONValue])
    case array([JSONValue])
    case null

    init(from decoder: Decoder) throws {
        let container = try decoder.singleValueContainer()
        if container.decodeNil() { self = .null }
        else if let value = try? container.decode(Bool.self) { self = .bool(value) }
        else if let value = try? container.decode(Double.self) { self = .number(value) }
        else if let value = try? container.decode(String.self) { self = .string(value) }
        else if let value = try? container.decode([String: JSONValue].self) { self = .object(value) }
        else if let value = try? container.decode([JSONValue].self) { self = .array(value) }
        else {
            throw DecodingError.dataCorruptedError(in: container, debugDescription: "Unsupported JSON value")
        }
    }

    func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .string(let value): try container.encode(value)
        case .number(let value): try container.encode(value)
        case .bool(let value): try container.encode(value)
        case .object(let value): try container.encode(value)
        case .array(let value): try container.encode(value)
        case .null: try container.encodeNil()
        }
    }

    var stringValue: String? {
        guard case .string(let value) = self else { return nil }
        return value
    }

    var integerValue: Int? {
        guard case .number(let value) = self,
              value.isFinite,
              value.rounded(.towardZero) == value
        else { return nil }
        return Int(exactly: value)
    }
}
