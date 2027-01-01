#if os(iOS)
import Foundation
@preconcurrency import ESPProvision

/// All library callbacks enter the main actor. An operation has one result even
/// when cancellation, a late library callback and its deadline race each other.
@MainActor
private final class ProvisioningRequest<Value: Sendable> {
    private var continuation: CheckedContinuation<Value, any Error>?
    private var deadline: Task<Void, Never>?

    func run(seconds: Int = 30,
             start: (@escaping @Sendable (Result<Value, ObserverSetupError>) -> Void) -> Void) async throws -> Value {
        try await withTaskCancellationHandler {
            try Task.checkCancellation()
            return try await withCheckedThrowingContinuation { continuation in
                self.continuation = continuation
                deadline = Task { [weak self] in
                    do { try await Task.sleep(for: .seconds(seconds)) } catch { return }
                    self?.finish(.failure(ObserverSetupError.timeout))
                }
                start { [weak self] result in
                    Task { @MainActor in self?.finish(result.mapError { $0 as any Error }) }
                }
            }
        } onCancel: {
            Task { @MainActor in self.finish(.failure(CancellationError())) }
        }
    }

    private func finish(_ result: Result<Value, any Error>) {
        guard let continuation else { return }
        self.continuation = nil
        deadline?.cancel()
        deadline = nil
        continuation.resume(with: result)
    }
}

/// The label chooses the transport. The standard observer is set up over its WPA2 setup
/// network: ESPProvision joins it with `NEHotspotConfiguration` (iOS asks the operator first),
/// then runs Security 2 over HTTP to the observer. A BLE label uses Bluetooth instead.
///
/// The `@preconcurrency` conformance gives the main-actor delegate witnesses
/// a runtime isolation check, so this relies on ESPProvision 3.1.0 (pinned in
/// project.yml) invoking `ESPDeviceConnectionDelegate` on the main queue: the
/// BLE central is created with `queue: nil` (main), and `initialiseSession`,
/// the only caller of `getProofOfPossesion`/`getUsername`, is reached through
/// `DispatchQueue.main.async` in `ESPDevice.getDeviceVersionInfo` on both transports.
/// Re-check that before moving the pin; off-main callbacks would need `nonisolated`
/// witnesses that hop to the main actor.
@MainActor
final class ESPObserverTransport: ObserverProvisioningTransport, @preconcurrency ESPDeviceConnectionDelegate {
    private var device: ESPDevice?
    private var label: ObserverSetupLabel?
    private var generation = 0
    private var onDisconnect: (@Sendable () -> Void)?
    private var hasStartedSearch = false
    private(set) var supportsTunnel = false
    private(set) var uploadMask: UInt8?
    private(set) var supportsIdentity = false
    private(set) var supportsEnrollment = false

    func connect(label: ObserverSetupLabel) async throws {
        disconnect()
        self.label = label
        let operation = generation
        defer { if generation == operation { onDisconnect = nil } }
        ESPProvisionManager.shared.enableLogs(false)
        let transport = Self.transport(for: label)
        do {
            // Joining the setup network waits for the operator to answer iOS's prompt.
            try await ProvisioningRequest<Void>().run(seconds: transport == .softap ? 90 : 30) { complete in
                onDisconnect = { complete(.failure(.connection)) }
                // Only a BLE device search is ever stopped (see disconnect()).
                hasStartedSearch = transport == .ble
                // Supply the password through the delegate only after proto-ver
                // confirms Security 2 and our application capability. Over the SoftAP the
                // same label password first joins the WPA2 setup network.
                ESPProvisionManager.shared.createESPDevice(deviceName: label.name, transport: transport,
                                                           security: .secure2,
                                                           softAPPassword: transport == .softap ? label.pop : nil,
                                                           network: .wifi) { [weak self] device, error in
                    Task { @MainActor in
                        guard let self, self.generation == operation else { return }
                        guard error == nil, let device, device.name == label.name else {
                            complete(.failure(.connection)); return
                        }
                        self.device = device
                        device.connect(delegate: self) { [weak self] status in
                            Task { @MainActor in
                                guard let self, self.generation == operation else { return }
                                switch status {
                                case .connected:
                                    if self.supports(device) {
                                        let version = device.versionInfo as? [String: Any]
                                        do {
                                            self.uploadMask = try ObserverSetupContract.uploadMask(version)
                                            self.supportsEnrollment = try ObserverSetupContract.supportsEnrollment(version)
                                        }
                                        catch { complete(.failure(.incompatibleDevice)); return }
                                        self.supportsTunnel = ObserverSetupContract.supportsTunnel(version)
                                        self.supportsIdentity = ObserverSetupContract.supportsIdentity(version)
                                        complete(.success(()))
                                    } else {
                                        complete(.failure(.incompatibleDevice))
                                    }
                                case .failedToConnect: complete(.failure(.connection))
                                case .disconnected:
                                    self.onDisconnect?()
                                    complete(.failure(.connection))
                                }
                            }
                        }
                    }
                }
            }
        } catch {
            if generation == operation { disconnect() }
            throw error
        }
    }

    func networks() async throws -> [String] {
        let device = try connectedDevice()
        let operation = generation
        defer { if generation == operation { onDisconnect = nil } }
        return try await ProvisioningRequest<[String]>().run { complete in
            onDisconnect = { complete(.failure(.connection)) }
            device.scanWifiList { networks, error in
                guard error == nil, let networks else { complete(.failure(.wifi)); return }
                complete(.success(Array(Set(networks.map(\.ssid))).sorted()))
            }
        }
    }

    func configure(_ data: Data) async throws -> ObserverSetupReply {
        try await send(path: "nav-config", data: data)
    }

    func configureTunnel(_ data: Data) async throws -> ObserverSetupReply {
        guard supportsTunnel else { throw ObserverSetupError.tunnelUnsupported }
        return try await send(path: "nav-tunnel", data: data)
    }

    func identity() async throws -> String? {
        guard supportsIdentity else { throw ObserverSetupError.incompatibleDevice }
        return try await exchange(path: "nav-identity", data: ObserverSetupIdentity.request,
                                  parse: ObserverSetupIdentity.parse)
    }

    func enrollment() async throws -> ObserverEnrollment? {
        guard supportsEnrollment else { throw ObserverSetupError.incompatibleDevice }
        return try await exchange(path: "nav-identity", data: ObserverEnrollment.request,
                                  parse: ObserverEnrollment.parse)
    }

    private func send(path: String, data: Data) async throws -> ObserverSetupReply {
        try await exchange(path: path, data: data, parse: ObserverSetupReply.parse)
    }

    private func exchange<Value: Sendable>(path: String, data: Data,
                                           parse: @escaping @Sendable (Data) throws -> Value) async throws -> Value {
        let device = try connectedDevice()
        let operation = generation
        defer { if generation == operation { onDisconnect = nil } }
        return try await ProvisioningRequest<Value>().run { complete in
            onDisconnect = { complete(.failure(.connection)) }
            device.sendData(path: path, data: data) { response, error in
                guard error == nil, let response else { complete(.failure(.connection)); return }
                do { complete(.success(try parse(response))) }
                catch { complete(.failure(.invalidResponse)) }
            }
        }
    }

    func provisionWiFi(ssid: String, password: String) async throws {
        let device = try connectedDevice()
        let operation = generation
        defer { if generation == operation { onDisconnect = nil } }
        try await ProvisioningRequest<Void>().run(seconds: 60) { complete in
            onDisconnect = { complete(.failure(.connection)) }
            device.provision(ssid: ssid, passPhrase: password) { status in
                switch status {
                case .success: complete(.success(()))
                case .configApplied: break
                case .failure(let error):
                    switch error {
                    case .wifiStatusAuthenticationError, .wifiStatusNetworkNotFound,
                         .wifiStatusDisconnected: complete(.failure(.wifi))
                    default: complete(.failure(.connection))
                    }
                }
            }
        }
    }

    func disconnect() {
        let callback = onDisconnect
        onDisconnect = nil
        generation += 1
        ESPProvisionManager.shared.enableLogs(false)
        // ESPProvision's stop method force-unwraps its BLE transport. Closing the
        // setup screen before the first scan, or after a SoftAP setup, must never call it.
        // Disconnecting a SoftAP device removes its network, so the phone rejoins its own.
        if hasStartedSearch {
            hasStartedSearch = false
            ESPProvisionManager.shared.stopESPDevicesSearch()
        }
        device?.delegate = nil
        device?.disconnect()
        device = nil
        label = nil
        supportsTunnel = false
        uploadMask = nil
        supportsIdentity = false
        supportsEnrollment = false
        callback?()
    }

    func getProofOfPossesion(forDevice device: ESPDevice, completionHandler: @escaping (String) -> Void) {
        guard supports(device), let label, device === self.device else {
            completionHandler(""); return
        }
        completionHandler(label.pop)
    }

    func getUsername(forDevice device: ESPDevice, completionHandler: @escaping (String?) -> Void) {
        guard supports(device), let label, device === self.device else {
            completionHandler(nil); return
        }
        completionHandler(label.username)
    }

    private func supports(_ device: ESPDevice) -> Bool {
        guard let label else { return false }
        return device.transport == Self.transport(for: label) && device.security == .secure2 &&
            ObserverSetupContract.supports(device.versionInfo as? [String: Any])
    }

    private static func transport(for label: ObserverSetupLabel) -> ESPTransport {
        switch label.transport {
        case .softap: .softap
        case .ble: .ble
        }
    }

    private func connectedDevice() throws -> ESPDevice {
        guard let device, supports(device), device.isSessionEstablished() else {
            throw ObserverSetupError.incompatibleDevice
        }
        return device
    }
}
#endif
