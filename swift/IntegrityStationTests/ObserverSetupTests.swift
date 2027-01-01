import Foundation
import Testing
@testable import IntegrityStation

@Test func setupLabelRequiresThePhysicalS3Contract() throws {
    let valid = #"{"ver":"v1","name":"navfeeder-A1B2C3","username":"navfeeder-A1B2C3","pop":"FakePass2345","transport":"ble"}"#
    #expect(try ObserverSetupLabel.parse(valid).name == "navfeeder-A1B2C3")
    #expect(try ObserverSetupLabel.parse(valid).transport == .ble)
    for invalid in [valid.replacingOccurrences(of: "v1", with: "v2"),
                    valid.replacingOccurrences(of: "ble", with: "softap"),
                    valid.replacingOccurrences(of: "A1B2C3", with: "a1b2c3"),
                    valid.replacingOccurrences(of: "FakePass2345", with: "short"),
                    valid.replacingOccurrences(of: #""username":"navfeeder-A1B2C3""#, with: #""username":"different""#),
                    String(repeating: "x", count: 513)] {
        #expect(throws: (any Error).self) { try ObserverSetupLabel.parse(invalid) }
    }
}

@Test func wifiSetupLabelCarriesTheSetupNetworkCredential() throws {
    let valid = "WIFI:T:WPA;S:navfeeder-A1B2C3;P:FakePass2345;;"
    let label = try ObserverSetupLabel.parse(valid)
    #expect(label.name == "navfeeder-A1B2C3" && label.username == label.name)
    #expect(label.pop == "FakePass2345" && label.transport == .softap)
    for invalid in [valid.replacingOccurrences(of: "T:WPA", with: "T:nopass"),
                    valid.replacingOccurrences(of: "A1B2C3", with: "a1b2c3"),
                    valid.replacingOccurrences(of: "FakePass2345", with: "FakePass234"),
                    valid.replacingOccurrences(of: "FakePass2345", with: "FakePass234!"),
                    valid.replacingOccurrences(of: "FakePass2345", with: "Fake;Pass234"),
                    valid.replacingOccurrences(of: ";P:", with: ";H:true;P:"),
                    String(valid.dropLast()),
                    "WIFI:T:WPA;S:;;",
                    "WIFI:"] {
        #expect(throws: (any Error).self, "\(invalid)") { try ObserverSetupLabel.parse(invalid) }
    }
}

@Test func provisioningRequestMatchesFirmwareNVF1BytesAndLimits() throws {
    let config = ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "roof", enrollmentToken: "ingest-token")
    let data = try config.encoded()
    #expect(Array(data.prefix(10)) == [0x4e, 0x56, 0x46, 0x31, 0, 0x15, 0xcc, 17, 4, 12])
    #expect(String(data: data.dropFirst(10), encoding: .utf8) == "collector.invalidroofingest-token")
    let largest = ObserverSetupConfig(host: String(repeating: "h", count: 63), port: 65535,
                                     stationID: String(repeating: "s", count: 32), enrollmentToken: String(repeating: "t", count: 128))
    #expect(try largest.encoded().count == 233)
    for bad in [ObserverSetupConfig(host: "collector.invalid", port: 0, stationID: "s", enrollmentToken: "t"),
                ObserverSetupConfig(host: "https://collector.invalid", port: 1, stationID: "s", enrollmentToken: "t"),
                ObserverSetupConfig(host: "collector.invalid", port: 1, stationID: "s", enrollmentToken: "token\n"),
                ObserverSetupConfig(host: "collector.invalid", port: 1, stationID: String(repeating: "s", count: 33), enrollmentToken: "t"),
                ObserverSetupConfig(host: "collector.invalid", port: 1, stationID: "é", enrollmentToken: "t")] {
        #expect(throws: (any Error).self) { try bad.encoded() }
    }
    // Printable station IDs/tokens are preserved exactly, including whitespace.
    #expect(try ObserverSetupConfig(host: "collector.invalid", port: 1, stationID: " s ", enrollmentToken: " t ").encoded().suffix(6) == Data(" s  t ".utf8))
    // A commissioned observer is sent no station ID: its length byte is zero.
    let unnamed = try ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "", enrollmentToken: "ingest-token").encoded()
    #expect(unnamed[8] == 0 && String(data: unnamed.dropFirst(10), encoding: .utf8) == "collector.invalidingest-token")
}

@Test func identityResponseCarriesOnlyACanonicalBoardName() throws {
    let name = "board-0003-00112233445566778899aabbccddeeff"
    #expect(ObserverSetupIdentity.request == Data("NVI1".utf8))
    #expect(try ObserverSetupIdentity.parse(Data("NVI1".utf8) + [UInt8(name.utf8.count)] + Data(name.utf8)) == name)
    #expect(try ObserverSetupIdentity.parse(Data("NVI1".utf8) + [0]) == nil)
    let framed: (String) -> Data = { Data("NVI1".utf8) + [UInt8($0.utf8.count)] + Data($0.utf8) }
    for invalid in [Data(), Data("NVI1".utf8), Data("NVI2".utf8) + [0], Data("NVI1".utf8) + [1],
                    Data("NVI1".utf8) + [0, 0x62], framed("roof"), framed("board-0003-"),
                    framed("board-0003-0"), framed("BOARD-0003-0011"), framed("board-0003-00AA"),
                    framed("board-003-0011"), framed("board-00030011"),
                    framed("board-0003-" + String(repeating: "ab", count: 33))] {
        #expect(throws: (any Error).self) { try ObserverSetupIdentity.parse(invalid) }
    }
    #expect(ObserverSetupIdentity.isBoardObserver("board-0004-20e00eff445566778899aabbccddeeff"))
}

@Test func provisioningResponsesAndSecurityNegotiationFailClosed() throws {
    for status in UInt8(0)...5 {
        #expect(try ObserverSetupReply.parse(Data([0x4e, 0x56, 0x52, 0x31, status])).rawValue == status)
    }
    for invalid in [Data(), Data("NVR1".utf8), Data([0x4e, 0x56, 0x52, 0x31, 6]), Data("NVR10extra".utf8)] {
        #expect(throws: (any Error).self) { try ObserverSetupReply.parse(invalid) }
    }
    let app: [String: Any] = ["cap": ["nav-config-v1"]]
    #expect(ObserverSetupContract.supports(["prov": ["sec_ver": 2], "navfeeder": app]))
    #expect(!ObserverSetupContract.supports(["prov": ["sec_ver": 1], "navfeeder": app]))
    #expect(!ObserverSetupContract.supports(["prov": ["sec_ver": 0], "navfeeder": app]))
    #expect(!ObserverSetupContract.supports(["prov": ["sec_ver": 2], "navfeeder": ["cap": ["other"]]]))
    #expect(!ObserverSetupContract.supports(nil))
    #expect(!ObserverSetupContract.supportsIdentity(["prov": ["sec_ver": 2], "navfeeder": app]))
    #expect(ObserverSetupContract.supportsIdentity(["prov": ["sec_ver": 2], "navfeeder": ["cap": ["nav-config-v1", "nav-identity-v1"]]]))
    #expect(!ObserverSetupContract.supportsIdentity(["prov": ["sec_ver": 1], "navfeeder": ["cap": ["nav-config-v1", "nav-identity-v1"]]]))
}

@Test func retainedEnrollmentUsesOnlyDestinationAndMatchingGeneration() throws {
    let generation = Data([1, 2, 3, 4, 5, 6, 7, 8])
    let empty = Data("NVE1".utf8) + Data(repeating: 0, count: 8)
    #expect(try ObserverEnrollment.parse(empty) == nil)
    let data = Data("NVE1".utf8) + generation + Data([25, 0x15, 0xcc, 17, 4]) + Data("collector.exampleroof".utf8)
    let parsed = try ObserverEnrollment.parse(data)
    let saved = try #require(parsed)
    #expect(saved.host == "collector.example" && saved.stationID == "roof" && saved.port == 5580 && saved.withhold == 25)
    #expect(try ObserverSetupConfig.reuse(saved, withhold: 127).encoded() == Data("NVF3".utf8) + [127] + generation)
    for n in 0..<data.count {
        #expect(throws: ObserverSetupError.self) { try ObserverEnrollment.parse(data.prefix(n)) }
    }
    for invalid in [empty + [1], data + [1], Data("NVI1".utf8) + generation, data.dropLast() + [0]] {
        #expect(throws: ObserverSetupError.self) { try ObserverEnrollment.parse(invalid) }
    }
    let base = ["nav-config-v1", "nav-identity-v1", "nav-sharing-v1-19"]
    func version(_ caps: [String]) -> [String: Any] { ["prov": ["sec_ver": 2], "navfeeder": ["cap": caps]] }
    #expect(try !ObserverSetupContract.supportsEnrollment(version(base)))
    #expect(try ObserverSetupContract.supportsEnrollment(version(base + ["nav-enrollment-v1"])))
    for bad in [base + ["nav-enrollment-v2"], base + ["nav-enrollment-v1", "nav-enrollment-v1"],
                ["nav-config-v1", "nav-enrollment-v1"]] {
        #expect(throws: ObserverSetupError.self) { try ObserverSetupContract.supportsEnrollment(version(bad)) }
    }
}

@MainActor private final class SetupTransportStub: ObserverProvisioningTransport {
    var reply = ObserverSetupReply.waitingForWiFi
    var tunnelReply = ObserverSetupReply.waitingForWiFi
    var wifiError: ObserverSetupError?
    var calls: [String] = []
    var gate: ConnectionBarrier?
    var supportsTunnel = false
    var uploadMask: UInt8?
    var supportsIdentity = false
    var supportsEnrollment = false
    var saved: ObserverEnrollment?
    var frame: Data?
    func enrollment() async throws -> ObserverEnrollment? {
        calls.append("enrollment")
        return saved
    }
    var commissioned: String?
    var identityError: ObserverSetupError?
    func connect(label: ObserverSetupLabel) async throws { calls.append("connect") }
    func identity() async throws -> String? {
        calls.append("identity")
        if let identityError { throw identityError }
        return commissioned
    }
    func networks() async throws -> [String] {
        if let gate { await gate.hold() }
        return ["Test Wi-Fi"]
    }
    func configure(_ data: Data) async throws -> ObserverSetupReply { frame = data; calls.append("config"); return reply }
    func configureTunnel(_ data: Data) async throws -> ObserverSetupReply { calls.append("tunnel"); return tunnelReply }
    func provisionWiFi(ssid: String, password: String) async throws {
        calls.append("wifi")
        if let wifiError { throw wifiError }
    }
    func disconnect() { calls.append("disconnect") }
}


@MainActor @Suite struct ObserverProvisionerTests {
    private var label: ObserverSetupLabel {
        ObserverSetupLabel(ver: "v1", name: "navfeeder-A1B2C3", username: "navfeeder-A1B2C3", pop: "FakePass2345", transport: .softap)
    }
    private var config: ObserverSetupConfig {
        ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "roof", enrollmentToken: "ingest-token")
    }

    @Test func resumeNeverSendsATokenOrFallsBackToFirstEnrollment() async throws {
        for commissioned: String? in [nil, "board-0003-0011"] {
            let transport = SetupTransportStub()
            let setup = ObserverProvisioner(transport: transport)
            transport.supportsEnrollment = true
            transport.supportsIdentity = true
            transport.commissioned = commissioned
            transport.uploadMask = 0
            let saved = ObserverEnrollment(generation: 7, withhold: 25, host: "collector.example", port: 5580,
                                           stationID: commissioned == nil ? "roof" : "")
            transport.saved = saved
            await setup.connect(label)
            #expect(setup.uploadMask == 25 && setup.savedEnrollment == saved)
            await setup.provision(config, ssid: "test", password: "")
            #expect(transport.frame == nil)
            let request = ObserverSetupConfig.reuse(saved, withhold: 25)
            transport.reply = .invalid
            await setup.provision(request, ssid: "test", password: "")
            #expect(setup.stage == .ready && !transport.calls.contains("wifi"))
            #expect(transport.frame == Data("NVF3".utf8) + [25, 0, 0, 0, 0, 0, 0, 0, 7])
            transport.reply = .waitingForWiFi
            await setup.provision(request, ssid: "test", password: "")
            #expect(setup.stage == .awaitingCollector && setup.stationID == (commissioned ?? "roof"))
            transport.saved = nil
            transport.frame = nil
            await setup.connect(label)
            #expect(setup.savedEnrollment == nil)
            await setup.provision(request, ssid: "test", password: "")
            #expect(transport.frame == nil)
        }
    }

    @Test func uploadSettingsUseTheBoardChoiceAndNeverFallBack() async throws {
        let transport = SetupTransportStub()
        let setup = ObserverProvisioner(transport: transport)
        var selected = config
        selected.withhold = ObserverSetupConfig.limited
        await setup.connect(label)
        await setup.provision(selected, ssid: "test", password: "")
        #expect(!transport.calls.contains("config"))
        transport.uploadMask = 0x7f
        await setup.connect(label)
        #expect(setup.uploadMask == 0x7f)
        await setup.provision(config, ssid: "test", password: "")
        #expect(!transport.calls.contains("config"))
        await setup.provision(selected, ssid: "test", password: "")
        #expect(transport.calls.contains("config"))
        setup.cancel()
        #expect(setup.uploadMask == nil)
    }

    @Test func wifiSuccessAndDisconnectBothRequireCollectorConfirmation() async {
        for failure in [nil, ObserverSetupError.connection] {
            let transport = SetupTransportStub()
            transport.wifiError = failure
            let setup = ObserverProvisioner(transport: transport)
            await setup.connect(label)
            await setup.provision(config, ssid: "Test Wi-Fi", password: "test-password")
            #expect(setup.stage == .awaitingCollector)
            #expect(transport.calls.suffix(3) == ["config", "wifi", "disconnect"])
            #expect(setup.stationID == "roof")
            setup.confirm()
            #expect(setup.stage == .confirmed)
        }
    }

    @Test func failedSaveNeverSendsWiFiAndFailedWiFiCanRetry() async {
        let transport = SetupTransportStub()
        let setup = ObserverProvisioner(transport: transport)
        await setup.connect(label)
        transport.reply = .saveFailed
        await setup.provision(config, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .ready)
        #expect(!transport.calls.contains("wifi"))
        transport.reply = .waitingForWiFi
        transport.wifiError = .wifi
        await setup.provision(config, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .ready)
        transport.wifiError = nil
        await setup.provision(config, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .awaitingCollector)
    }

    @Test func commissionedObserverIsSentNoStationAndConfirmedUnderItsOwnName() async {
        let name = "board-0003-00112233445566778899aabbccddeeff"
        let transport = SetupTransportStub()
        transport.supportsIdentity = true
        transport.commissioned = name
        let setup = ObserverProvisioner(transport: transport)
        await setup.connect(label)
        #expect(setup.stage == .ready && setup.commissionedStationID == name)
        // A typed station would displace the record's name; it is refused before any BLE call.
        await setup.provision(config, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .ready && !transport.calls.contains("config"))
        let unnamed = ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "", enrollmentToken: "ingest-token")
        await setup.provision(unnamed, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .awaitingCollector && setup.stationID == name)
        #expect(transport.calls.suffix(3) == ["config", "wifi", "disconnect"])
        setup.cancel()
        #expect(setup.commissionedStationID == nil)
    }

    @Test func uncommissionedObserverNeedsAStationAndAFailedIdentityFailsTheConnection() async {
        let transport = SetupTransportStub()
        transport.supportsIdentity = true
        let setup = ObserverProvisioner(transport: transport)
        await setup.connect(label)
        #expect(setup.stage == .ready && setup.commissionedStationID == nil && transport.calls.contains("identity"))
        let unnamed = ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "", enrollmentToken: "ingest-token")
        await setup.provision(unnamed, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .ready && !transport.calls.contains("config"))
        await setup.provision(config, ssid: "Test Wi-Fi", password: "test-password")
        #expect(setup.stage == .awaitingCollector && setup.stationID == "roof")

        // Firmware without nav-identity is never asked; one that cannot answer is not guessed at.
        let older = SetupTransportStub()
        let olderSetup = ObserverProvisioner(transport: older)
        await olderSetup.connect(label)
        #expect(olderSetup.stage == .ready && !older.calls.contains("identity"))
        let failing = SetupTransportStub()
        failing.supportsIdentity = true
        failing.identityError = .connection
        let failingSetup = ObserverProvisioner(transport: failing)
        await failingSetup.connect(label)
        #expect(failingSetup.stage == .idle && failingSetup.message != nil)
    }

    @Test func cancellingSetupRetiresALateScanResult() async {
        let transport = SetupTransportStub()
        let gate = ConnectionBarrier()
        transport.gate = gate
        let setup = ObserverProvisioner(transport: transport)
        let task = Task { await setup.connect(label) }
        await gate.waitUntilEntered()
        setup.cancel()
        await gate.release()
        await task.value
        #expect(setup.stage == .idle)
        #expect(setup.networks.isEmpty)
    }
}

private let tunnelProfile = """
[Interface]
PrivateKey = AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=
Address = 10.77.0.12/24

[Peer]
PublicKey = ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=
Endpoint = wg.collector.invalid:51820
AllowedIPs = 10.77.0.1/32
PersistentKeepalive = 25
"""

@Test func tunnelProfileParsesAndEncodesTheFirmwareNVT1Bytes() throws {
    let config = try ObserverTunnelConfig.parse(tunnelProfile)
    #expect(config.endpointHost == "wg.collector.invalid" && config.endpointPort == 51820)
    #expect(config.address == (10, 77, 0, 12) && config.prefix == 24)
    #expect(config.collector == (10, 77, 0, 1) && config.keepalive == 25)
    let data = Array(try config.encoded())
    #expect(data.count == 135)
    #expect(Array(data.prefix(5)) == [0x4e, 0x56, 0x54, 0x31, 0])
    #expect(data[5] == 0 && data[37] == 0x20)        // first byte of each decoded key
    #expect(Array(data[69..<101]) == Array(repeating: 0, count: 32)) // no preshared key
    #expect(Array(data[101...105]) == [10, 77, 0, 12, 24])
    #expect(Array(data[106...109]) == [10, 77, 0, 1])
    #expect(data[110] == 0xca && data[111] == 0x6c)  // port 51820, big-endian
    #expect(data[112] == 0 && data[113] == 25)       // keepalive 25
    #expect(data[114] == 20)
    #expect(String(bytes: data[115...], encoding: .utf8) == "wg.collector.invalid")

    // A preshared key and "off" keepalive both round-trip; a bare Address is a /32 host.
    let withPSK = tunnelProfile
        .replacingOccurrences(of: "PersistentKeepalive = 25", with: "PresharedKey = QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8=\nPersistentKeepalive = off")
        .replacingOccurrences(of: "Address = 10.77.0.12/24", with: "Address = 10.77.0.12")
    let cfg2 = try ObserverTunnelConfig.parse(withPSK)
    #expect(cfg2.keepalive == 0 && cfg2.prefix == 32 && cfg2.presharedKey != Data(count: 32))
    let ip = try ObserverTunnelConfig.parse(tunnelProfile.replacingOccurrences(
        of: "Endpoint = wg.collector.invalid:51820", with: "Endpoint = 203.0.113.5:443"))
    #expect(ip.endpointHost == "203.0.113.5" && ip.endpointPort == 443)
}

@Test func tunnelProfileRejectsMalformedInput() throws {
    let bad = [
        "",                                                                  // empty
        tunnelProfile.replacingOccurrences(of: "AllowedIPs = 10.77.0.1/32", with: "AllowedIPs = 10.77.0.0/24"),   // not a /32
        tunnelProfile.replacingOccurrences(of: "AllowedIPs = 10.77.0.1/32", with: "AllowedIPs = 0.0.0.0/0"),      // default route
        tunnelProfile.replacingOccurrences(of: "AllowedIPs = 10.77.0.1/32", with: "AllowedIPs = 10.77.0.12/32"),  // equals self
        tunnelProfile.replacingOccurrences(of: "Endpoint = wg.collector.invalid:51820", with: "Endpoint = wg.collector.invalid"), // no port
        tunnelProfile.replacingOccurrences(of: "Endpoint = wg.collector.invalid:51820", with: "Endpoint = [2001:db8::1]:51820"),  // IPv6
        tunnelProfile.replacingOccurrences(of: "Address = 10.77.0.12/24", with: "Address = fd00::12/64"),         // IPv6 address
        tunnelProfile.replacingOccurrences(of: "PrivateKey = AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=", with: "PrivateKey = not-a-key"),
        tunnelProfile.replacingOccurrences(of: "[Peer]", with: "[Peer]\nColour = blue"),   // unknown key
        tunnelProfile + "\n[Peer]\n",                                        // second section
        String(repeating: "#comment\n", count: 200),                        // over 1 KiB
    ]
    for profile in bad {
        #expect(throws: ObserverSetupError.self) { try ObserverTunnelConfig.parse(profile) }
    }
    // A canonical WireGuard key is 44 base64 chars, '=' padded, standard alphabet.
    #expect(throws: (any Error).self) { try ObserverTunnelConfig.decodeKey("short") }
    #expect(throws: (any Error).self) {
        try ObserverTunnelConfig.decodeKey("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh_=") // url-safe alphabet
    }
}

@MainActor @Test func provisioningSendsTheTunnelBetweenCollectorAndWiFi() async throws {
    let config = ObserverTunnelConfig(privateKey: Data(0..<32), peerPublicKey: Data(32..<64),
        presharedKey: Data(count: 32), endpointHost: "wg.collector.invalid", endpointPort: 51820,
        address: (10, 77, 0, 12), prefix: 24, collector: (10, 77, 0, 1), keepalive: 25)
    let transport = SetupTransportStub()
    transport.supportsTunnel = true
    let setup = ObserverProvisioner(transport: transport)
    let label = ObserverSetupLabel(ver: "v1", name: "navfeeder-A1B2C3", username: "navfeeder-A1B2C3", pop: "FakePass2345", transport: .softap)
    await setup.connect(label)
    #expect(setup.supportsTunnel)
    let collector = ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "roof", enrollmentToken: "ingest-token")
    await setup.provision(collector, ssid: "Test Wi-Fi", password: "test-password", tunnel: config)
    #expect(setup.stage == .awaitingCollector)
    #expect(transport.calls.suffix(4) == ["config", "tunnel", "wifi", "disconnect"])
}

@MainActor @Test func tunnelIsRefusedWhenTheDeviceLacksSupportOrArrivesTooLate() async throws {
    let config = ObserverTunnelConfig(privateKey: Data(0..<32), peerPublicKey: Data(32..<64),
        presharedKey: Data(count: 32), endpointHost: "wg.collector.invalid", endpointPort: 51820,
        address: (10, 77, 0, 12), prefix: 24, collector: (10, 77, 0, 1), keepalive: 25)
    let label = ObserverSetupLabel(ver: "v1", name: "navfeeder-A1B2C3", username: "navfeeder-A1B2C3", pop: "FakePass2345", transport: .softap)
    let collector = ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "roof", enrollmentToken: "ingest-token")

    // The device did not advertise nav-tunnel: the profile is refused before any BLE call.
    let noSupport = SetupTransportStub()
    let a = ObserverProvisioner(transport: noSupport)
    await a.connect(label)
    #expect(!a.supportsTunnel)
    await a.provision(collector, ssid: "Test Wi-Fi", password: "pw", tunnel: config)
    #expect(a.stage == .ready)
    #expect(!noSupport.calls.contains("tunnel") && !noSupport.calls.contains("wifi"))

    // The firmware already saved before the tunnel arrived: the app surfaces it, no Wi-Fi.
    let late = SetupTransportStub()
    late.supportsTunnel = true
    late.tunnelReply = .alreadySaved
    let b = ObserverProvisioner(transport: late)
    await b.connect(label)
    await b.provision(collector, ssid: "Test Wi-Fi", password: "pw", tunnel: config)
    #expect(b.stage == .ready)
    #expect(late.calls.contains("tunnel") && !late.calls.contains("wifi"))
}

@Test func confirmationRequiresANewBootReceivedAfterSetupStarted() throws {
    let payload = try BoardFixture.payload()
    let now = try #require(WireDate.parse("2026-09-14T11:59:59Z"))
    #expect(ObserverSetupConfirmation(stationID: "observer-s3", previousBoot: "boot-old", collectorTime: now).matches(payload))
    #expect(!ObserverSetupConfirmation(stationID: "observer-s3", previousBoot: "boot-a", collectorTime: now).matches(payload))
    #expect(!ObserverSetupConfirmation(stationID: "other", previousBoot: nil, collectorTime: now).matches(payload))
    #expect(!ObserverSetupConfirmation(stationID: "observer-s3", previousBoot: nil, collectorTime: now.addingTimeInterval(2)).matches(payload))
}

@Test func sharingWireFormatAndCapabilities() throws {
    func version(_ choices: [String]) -> [String: Any] {
        ["prov": ["sec_ver": 2], "navfeeder": ["cap": ["nav-config-v1"] + choices]]
    }
    #expect(try ObserverSetupContract.uploadMask(version([])) == nil)
    #expect(try ObserverSetupContract.uploadMask(version(["nav-sharing-v1-19"])) == ObserverSetupConfig.limited)
    for invalid in [["nav-sharing-v1-+1"], ["nav-sharing-v1-80"], ["nav-sharing-v1-00", "nav-sharing-v1-19"], ["nav-sharing-v2-00"]] {
        #expect(throws: ObserverSetupError.self) { try ObserverSetupContract.uploadMask(version(invalid)) }
    }
    var config = ObserverSetupConfig(host: "collector.invalid", port: 5580, stationID: "", enrollmentToken: "token")
    let original = try config.encoded()
    for mask in UInt8(0)...127 {
        config.withhold = mask
        let request = try config.encoded()
        #expect(request.prefix(5) == Data([0x4e, 0x56, 0x46, 0x32, mask]))
        #expect(request.dropFirst(5) == original.dropFirst(5))
    }
    config.withhold = 128
    #expect(throws: ObserverSetupError.self) { try config.encoded() }
}
