import Foundation

enum ObserverSetupError: Error, LocalizedError {
    case invalidLabel, invalidConfig, invalidTunnel, incompatibleDevice, invalidResponse, saveFailed, powerCycle
    case tunnelUnsupported, tunnelTooLate, connection, wifi, timeout, enrollmentChanged

    var errorDescription: String? {
        switch self {
        case .invalidLabel: String(localized: "setup.error.label")
        case .invalidConfig: String(localized: "setup.error.config")
        case .invalidTunnel: String(localized: "setup.error.tunnel")
        case .incompatibleDevice: String(localized: "setup.error.incompatible")
        case .invalidResponse: String(localized: "setup.error.response")
        case .saveFailed: String(localized: "setup.error.save")
        case .powerCycle: String(localized: "setup.error.power_cycle")
        case .tunnelUnsupported: String(localized: "setup.error.tunnel_unsupported")
        case .tunnelTooLate: String(localized: "setup.error.tunnel_late")
        case .connection: String(localized: "setup.error.connection")
        case .wifi: String(localized: "setup.error.wifi")
        case .timeout: String(localized: "setup.error.timeout")
        case .enrollmentChanged: String(localized: "setup.error.enrollment_changed")
        }
    }
}


/// The physical label is a recovery credential, not a collector read token. The standard
/// observer image prints a Wi-Fi network QR for its WPA2 setup network, and the app sets the
/// observer up over that network. An `NVF_BLE_PROVISIONING` image prints the ESP Provisioning
/// BLE payload (JSON) and is set up over Bluetooth. Both use the device name as the Security 2
/// username and the label password as its proof of possession.
struct ObserverSetupLabel: Decodable, Sendable {
    enum Transport: String, Decodable, Sendable { case ble, softap }

    let ver: String
    let name: String
    let username: String
    let pop: String
    let transport: Transport

    static func parse(_ text: String) throws -> Self {
        guard text.utf8.count <= 512 else { throw ObserverSetupError.invalidLabel }
        let label: Self
        if text.hasPrefix("WIFI:") {
            label = try wifi(text)
        } else {
            guard let decoded = try? JSONDecoder().decode(Self.self, from: Data(text.utf8)),
                  decoded.transport == .ble
            else { throw ObserverSetupError.invalidLabel }
            label = decoded
        }
        try label.validate()
        return label
    }

    /// Exactly the firmware's `WIFI:T:WPA;S:<device>;P:<password>;;`. Neither field may hold a
    /// character the form escapes, so the password must be ASCII letters and digits.
    private static func wifi(_ text: String) throws -> Self {
        let prefix = "WIFI:T:WPA;S:", separator = ";P:", suffix = ";;"
        guard text.hasPrefix(prefix), text.hasSuffix(suffix),
              text.utf8.count >= prefix.utf8.count + separator.utf8.count + suffix.utf8.count
        else { throw ObserverSetupError.invalidLabel }
        let fields = text.index(text.startIndex, offsetBy: prefix.count)
        let end = text.index(text.endIndex, offsetBy: -suffix.count)
        guard fields <= end, let split = text.range(of: separator, range: fields..<end)
        else { throw ObserverSetupError.invalidLabel }
        let name = String(text[fields..<split.lowerBound])
        let password = String(text[split.upperBound..<end])
        guard password.utf8.allSatisfy({ (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0) })
        else { throw ObserverSetupError.invalidLabel }
        return Self(ver: "v1", name: name, username: name, pop: password, transport: .softap)
    }

    func validate() throws {
        let suffix = name.dropFirst("navfeeder-".count)
        guard ver == "v1", username == name,
              name.hasPrefix("navfeeder-"), suffix.utf8.count == 6,
              suffix.utf8.allSatisfy({ (48...57).contains($0) || (65...70).contains($0) }),
              pop.utf8.count == 12, pop.utf8.allSatisfy({ (33...126).contains($0) })
        else { throw ObserverSetupError.invalidLabel }
    }
}

/// Only public fields of the retained record travel back inside Security 2.
/// The station is empty when the commissioned name comes from NVI1.
struct ObserverEnrollment: Equatable, Sendable {
    static let request = Data("NVE1".utf8)
    let generation: UInt64
    let withhold: UInt8
    let host: String
    let port: UInt16
    let stationID: String

    static func parse(_ data: Data) throws -> Self? {
        let bytes = Array(data)
        guard bytes.count >= 12, bytes.prefix(4).elementsEqual(request) else { throw ObserverSetupError.invalidResponse }
        let generation = bytes[4..<12].reduce(UInt64(0)) { $0 << 8 | UInt64($1) }
        if generation == 0 {
            guard bytes.count == 12 else { throw ObserverSetupError.invalidResponse }
            return nil
        }
        guard bytes.count >= 17, bytes[12] <= 0x7f else { throw ObserverSetupError.invalidResponse }
        let port = UInt16(bytes[13]) << 8 | UInt16(bytes[14])
        let h = Int(bytes[15]), s = Int(bytes[16])
        guard port > 0, (1...63).contains(h), s <= 32, bytes.count == 17 + h + s,
              bytes[17...].allSatisfy({ (32...126).contains($0) }),
              bytes[17..<(17 + h)].contains(where: { $0 != 32 }),
              s == 0 || bytes.suffix(s).contains(where: { $0 != 32 })
        else { throw ObserverSetupError.invalidResponse }
        return Self(generation: generation, withhold: bytes[12],
                    host: String(decoding: bytes[17..<(17 + h)], as: UTF8.self), port: port,
                    stationID: String(decoding: bytes.suffix(s), as: UTF8.self))
    }
}

struct ObserverSetupConfig: Sendable {
    let host: String
    let port: UInt16
    let stationID: String
    let enrollmentToken: String

    // nil selects the legacy contract only on devices without sharing support.
    var withhold: UInt8? = nil
    private(set) var saved: ObserverEnrollment? = nil
    static let limited: UInt8 = 0x19

    static func reuse(_ saved: ObserverEnrollment, withhold: UInt8) -> Self {
        Self(host: saved.host, port: saved.port, stationID: saved.stationID, enrollmentToken: "",
             withhold: withhold, saved: saved)
    }

    /// NVF1/2 submit enrollment and NVF3 reuses the saved record. Never normalize tokens
    /// or opaque station IDs, and never accept URLs in the host field. The station is
    /// empty for a commissioned observer, which names itself (`ObserverSetupIdentity`).
    func encoded() throws -> Data {
        if let saved {
            guard enrollmentToken.isEmpty, host == saved.host, port == saved.port,
                  stationID == saved.stationID, saved.generation != 0, let withhold, withhold <= 0x7f
            else { throw ObserverSetupError.invalidConfig }
            var data = Data("NVF3".utf8)
            data.append(withhold)
            withUnsafeBytes(of: saved.generation.bigEndian) { data.append(contentsOf: $0) }
            return data
        }
        let hostBytes = Array(host.utf8)
        let stationBytes = Array(stationID.utf8)
        let tokenBytes = Array(enrollmentToken.utf8)
        guard (withhold ?? 0) <= 0x7f, port > 0, (1...63).contains(hostBytes.count),
              (0...32).contains(stationBytes.count), (1...128).contains(tokenBytes.count),
              [hostBytes, stationBytes, tokenBytes].allSatisfy({ $0.allSatisfy { (32...126).contains($0) } }),
              !host.contains("://"), !host.contains("/"), !host.contains("@"),
              !host.contains(" "), !host.contains("?"), !host.contains("#")
        else { throw ObserverSetupError.invalidConfig }
        return Data([0x4e, 0x56, 0x46, withhold == nil ? 0x31 : 0x32, withhold ?? 0, UInt8(port >> 8), UInt8(port & 0xff),
                     UInt8(hostBytes.count), UInt8(stationBytes.count), UInt8(tokenBytes.count)]
                    + hostBytes + stationBytes + tokenBytes)
    }
}

/// nav-identity v1 (esp32/docs/PROVISIONING.md): a commissioned observer answers with the
/// observer id its commissioning record names. The collector accepts its evidence only under
/// that name, so the app sends no station ID and confirms the observer under this one.
enum ObserverSetupIdentity {
    static let request = Data("NVI1".utf8)

    /// The commissioned observer id, or nil for an observer that must be given a station ID.
    /// Anything but a canonical `board-<four hex>-<hex>` name is refused, so a faulty device
    /// cannot place an arbitrary string in the app's station list.
    static func parse(_ data: Data) throws -> String? {
        let bytes = Array(data)
        guard bytes.count >= 5, bytes.prefix(4).elementsEqual(Array("NVI1".utf8)),
              Int(bytes[4]) == bytes.count - 5 else { throw ObserverSetupError.invalidResponse }
        if bytes[4] == 0 { return nil }
        guard let name = String(bytes: bytes[5...], encoding: .ascii), isBoardObserver(name)
        else { throw ObserverSetupError.invalidResponse }
        return name
    }

    /// `board-` + four lowercase hex kind digits + `-` + a whole number of lowercase hex
    /// bytes (docs/BOARD-IDENTITY.md). Values are 1 to 32 bytes on the wire.
    static func isBoardObserver(_ name: String) -> Bool {
        let bytes = Array(name.utf8)
        let hex: (UInt8) -> Bool = { (48...57).contains($0) || (97...102).contains($0) }
        let value = bytes.dropFirst(11)
        return bytes.count > 11 && bytes.prefix(6).elementsEqual(Array("board-".utf8)) &&
            bytes[6...9].allSatisfy(hex) && bytes[10] == UInt8(ascii: "-") &&
            value.count % 2 == 0 && value.count <= 64 && value.allSatisfy(hex)
    }
}

enum ObserverSetupReply: UInt8, Sendable {
    case waitingForWiFi = 0, saved = 1, invalid = 2, saveFailed = 3, powerCycle = 4, alreadySaved = 5

    static func parse(_ data: Data) throws -> Self {
        let bytes = Array(data)
        guard bytes.count == 5, bytes.prefix(4).elementsEqual([0x4e, 0x56, 0x52, 0x31]),
              let reply = Self(rawValue: bytes[4]) else { throw ObserverSetupError.invalidResponse }
        return reply
    }
}

enum ObserverSetupContract {
    /// Check before disclosing the label password, and again before sending
    /// enrollment/Wi-Fi credentials; ESPProvision can negotiate older security.
    static func supports(_ version: [String: Any]?) -> Bool {
        guard let prov = version?["prov"] as? [String: Any], prov["sec_ver"] as? Int == 2,
              let app = version?["navfeeder"] as? [String: Any],
              let capabilities = app["cap"] as? [String], capabilities.contains("nav-config-v1")
        else { return false }
        return true
    }

    // The firmware supplies the selection, including on first setup. Never
    // default a malformed or repeated sharing capability to unrestricted.
    static func uploadMask(_ version: [String: Any]?) throws -> UInt8? {
        guard supports(version), let app = version?["navfeeder"] as? [String: Any],
              let caps = app["cap"] as? [String] else { throw ObserverSetupError.incompatibleDevice }
        let sharing = caps.filter { $0.hasPrefix("nav-sharing-") }
        guard !sharing.isEmpty else { return nil }
        let prefix = "nav-sharing-v1-"
        guard sharing.count == 1, sharing[0].hasPrefix(prefix), sharing[0].count == prefix.count + 2,
              sharing[0].suffix(2).allSatisfy(\.isHexDigit),
              let mask = UInt8(sharing[0].suffix(2), radix: 16), mask <= 0x7f
        else { throw ObserverSetupError.incompatibleDevice }
        return mask
    }

    /// True when the device can report a commissioned name (nav-identity-v1). A device
    /// without it always needs the station ID typed in.
    static func supportsIdentity(_ version: [String: Any]?) -> Bool {
        guard supports(version), let app = version?["navfeeder"] as? [String: Any],
              let capabilities = app["cap"] as? [String], capabilities.contains("nav-identity-v1")
        else { return false }
        return true
    }

    static func supportsEnrollment(_ version: [String: Any]?) throws -> Bool {
        guard supports(version), let app = version?["navfeeder"] as? [String: Any],
              let capabilities = app["cap"] as? [String] else { throw ObserverSetupError.incompatibleDevice }
        let flags = capabilities.filter { $0.hasPrefix("nav-enrollment-") }
        if flags.isEmpty { return false }
        guard flags == ["nav-enrollment-v1"], supportsIdentity(version), try uploadMask(version) != nil
        else { throw ObserverSetupError.incompatibleDevice }
        return true
    }

    /// True only when the device advertises the WireGuard capability. A build without it
    /// must never be sent a profile: the tunnel endpoint would not exist and the private
    /// key would be lost, so the app hides the field instead.
    static func supportsTunnel(_ version: [String: Any]?) -> Bool {
        guard supports(version), let app = version?["navfeeder"] as? [String: Any],
              let capabilities = app["cap"] as? [String], capabilities.contains("nav-tunnel-v1")
        else { return false }
        return true
    }
}

/// The optional WireGuard profile, parsed in the app from a pasted wg-quick(8) `.conf` so
/// the private key never leaves the phone except inside the encrypted Security 2 session.
/// The parse rules and the `nav-tunnel` (NVT1) byte layout mirror the firmware exactly
/// (`esp32/components/netcfg/src/netcfg_tunnel.c`, `esp32/docs/PROVISIONING.md`): one
/// `[Interface]` and one `[Peer]`, IPv4 only, and `AllowedIPs` naming exactly one /32, the
/// collector's address inside the tunnel.
struct ObserverTunnelConfig: Sendable, Equatable {
    var privateKey: Data       // 32 bytes
    var peerPublicKey: Data    // 32 bytes
    var presharedKey: Data     // 32 bytes, all-zero means none
    var endpointHost: String
    var endpointPort: UInt16
    var address: (UInt8, UInt8, UInt8, UInt8)
    var prefix: UInt8          // 1...32
    var collector: (UInt8, UInt8, UInt8, UInt8)
    var keepalive: UInt16      // 0 = off

    static func == (a: Self, b: Self) -> Bool {
        a.privateKey == b.privateKey && a.peerPublicKey == b.peerPublicKey &&
        a.presharedKey == b.presharedKey && a.endpointHost == b.endpointHost &&
        a.endpointPort == b.endpointPort && a.address == b.address && a.prefix == b.prefix &&
        a.collector == b.collector && a.keepalive == b.keepalive
    }

    /// Canonical WireGuard base64: exactly 44 characters, '=' padded, trailing bits zero,
    /// standard alphabet. wg(8) refuses anything else and so does the firmware, so the app
    /// does too, rather than sending a key the device will reject.
    static func decodeKey(_ text: String) throws -> Data {
        let bytes = Array(text.utf8)
        guard bytes.count == 44, bytes[43] == UInt8(ascii: "="),
              !text.contains("-"), !text.contains("_"),
              let data = Data(base64Encoded: text), data.count == 32 else {
            throw ObserverSetupError.invalidTunnel
        }
        return data
    }

    private static func parseIPv4(_ text: Substring) -> (UInt8, UInt8, UInt8, UInt8)? {
        let parts = text.split(separator: ".", omittingEmptySubsequences: false)
        guard parts.count == 4 else { return nil }
        var octets: [UInt8] = []
        for part in parts {
            guard (1...3).contains(part.count), part.allSatisfy(\.isNumber),
                  part.count == 1 || part.first != "0", let value = UInt8(part) else { return nil }
            octets.append(value)
        }
        return (octets[0], octets[1], octets[2], octets[3])
    }

    private static func parseCIDR(_ text: Substring, defaultPrefix: UInt8) -> ((UInt8, UInt8, UInt8, UInt8), UInt8)? {
        let parts = text.split(separator: "/", omittingEmptySubsequences: false)
        guard let ip = parseIPv4(parts[0]) else { return nil }
        if parts.count == 1 { return (ip, defaultPrefix) }
        guard parts.count == 2, let p = UInt8(parts[1]), p <= 32 else { return nil }
        return (ip, p)
    }

    static func parse(_ text: String) throws -> Self {
        guard text.utf8.count < 1024 else { throw ObserverSetupError.invalidTunnel }
        var section = ""
        var priv: Data?, pub: Data?, psk = Data(count: 32)
        var host: String?, port: UInt16?
        var addr: (UInt8, UInt8, UInt8, UInt8)?, prefix: UInt8 = 32
        var collector: (UInt8, UInt8, UInt8, UInt8)?
        var keepalive: UInt16 = 0
        var seen = Set<String>()
        let ignoredInterface: Set<String> = ["listenport", "dns", "mtu", "table", "fwmark",
            "preup", "postup", "predown", "postdown", "saveconfig"]

        for rawLine in text.split(separator: "\n", omittingEmptySubsequences: false) {
            var line = rawLine
            if let hash = line.firstIndex(of: "#") { line = line[line.startIndex..<hash] }
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.isEmpty { continue }
            if trimmed.hasPrefix("[") {
                guard trimmed.hasSuffix("]") else { throw ObserverSetupError.invalidTunnel }
                let name = trimmed.dropFirst().dropLast().lowercased()
                guard name == "interface" || name == "peer", !seen.contains("[\(name)]")
                else { throw ObserverSetupError.invalidTunnel }
                seen.insert("[\(name)]")
                section = name
                continue
            }
            guard let eq = trimmed.firstIndex(of: "=") else { throw ObserverSetupError.invalidTunnel }
            let key = trimmed[trimmed.startIndex..<eq].trimmingCharacters(in: .whitespaces).lowercased()
            let value = trimmed[trimmed.index(after: eq)...].trimmingCharacters(in: .whitespaces)
            guard !key.isEmpty, !value.isEmpty, !seen.contains("\(section).\(key)")
            else { throw ObserverSetupError.invalidTunnel }
            seen.insert("\(section).\(key)")

            switch (section, key) {
            case ("interface", "privatekey"): priv = try decodeKey(value)
            case ("interface", "address"):
                guard !value.contains(","), let (ip, p) = parseCIDR(value[...], defaultPrefix: 32),
                      (1...32).contains(p) else { throw ObserverSetupError.invalidTunnel }
                addr = ip; prefix = p
            case ("interface", let k) where ignoredInterface.contains(k): break
            case ("peer", "publickey"): pub = try decodeKey(value)
            case ("peer", "presharedkey"): psk = try decodeKey(value)
            case ("peer", "endpoint"):
                guard let colon = value.lastIndex(of: ":") else { throw ObserverSetupError.invalidTunnel }
                let h = String(value[value.startIndex..<colon])
                guard !h.contains(":"), isHost(h), let p = UInt16(value[value.index(after: colon)...]), p > 0
                else { throw ObserverSetupError.invalidTunnel }
                host = h; port = p
            case ("peer", "allowedips"):
                guard !value.contains(","), let (ip, p) = parseCIDR(value[...], defaultPrefix: 32), p == 32
                else { throw ObserverSetupError.invalidTunnel }
                collector = ip
            case ("peer", "persistentkeepalive"):
                if value.lowercased() == "off" { keepalive = 0 }
                else { guard let k = UInt16(value) else { throw ObserverSetupError.invalidTunnel }; keepalive = k }
            default: throw ObserverSetupError.invalidTunnel
            }
        }
        guard let priv, let pub, let host, let port, let addr, let collector
        else { throw ObserverSetupError.invalidTunnel }
        let config = Self(privateKey: priv, peerPublicKey: pub, presharedKey: psk,
                          endpointHost: host, endpointPort: port, address: addr, prefix: prefix,
                          collector: collector, keepalive: keepalive)
        _ = try config.encoded() // enforce the shared validation before returning
        return config
    }

    private static func isHost(_ s: String) -> Bool {
        let bytes = Array(s.utf8)
        guard (1...63).contains(bytes.count), s.first != ".", s.last != "." else { return false }
        return bytes.allSatisfy { (48...57).contains($0) || (65...90).contains($0) ||
                                  (97...122).contains($0) || $0 == UInt8(ascii: "-") || $0 == UInt8(ascii: ".") }
    }

    /// Exact NVT1 framing. Validates the same rule the firmware applies before storing.
    func encoded() throws -> Data {
        let hostBytes = Array(endpointHost.utf8)
        let zero = Data(count: 32)
        guard privateKey.count == 32, privateKey != zero,
              peerPublicKey.count == 32, peerPublicKey != zero,
              presharedKey.count == 32, (1...63).contains(hostBytes.count),
              Self.isHost(endpointHost), endpointPort > 0, (1...32).contains(prefix),
              address != (0, 0, 0, 0), collector != (0, 0, 0, 0), address != collector
        else { throw ObserverSetupError.invalidTunnel }
        var data = Data([0x4e, 0x56, 0x54, 0x31, 0])
        data.append(privateKey)
        data.append(peerPublicKey)
        data.append(presharedKey)
        data.append(contentsOf: [address.0, address.1, address.2, address.3, prefix,
                                 collector.0, collector.1, collector.2, collector.3,
                                 UInt8(endpointPort >> 8), UInt8(endpointPort & 0xff),
                                 UInt8(keepalive >> 8), UInt8(keepalive & 0xff),
                                 UInt8(hostBytes.count)])
        data.append(contentsOf: hostBytes)
        return data
    }
}

