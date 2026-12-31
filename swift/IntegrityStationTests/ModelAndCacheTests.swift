import Foundation
import Testing
@testable import IntegrityStation

@Test
func observerDecodingKeepsAbsentFieldsUnknown() throws {
    let data = Data(#"""
    {
      "ok": true,
      "time": "2026-08-10T12:00:00Z",
      "data": {
        "schema": "2.0",
        "audience": "public",
        "observers": [{
          "id": "00-04-a3-ff-fe-12-34-56",
          "remark": "roof",
          "last_seen": 1786388398,
          "rf": {
            "rf_trust": 0.75,
            "bands": [{"block": 0, "noise_level": 23, "jam_state": 1}]
          },
          "svs": {
            "J03@0": {"name": "J03", "gnssid": 5, "sigid": 0, "cn0_db_hz": 44}
          }
        }]
      }
    }
    """#.utf8)

    let envelope = try JSONDecoder().decode(APIEnvelope<ObserversPayload>.self, from: data)
    let observer = try #require(envelope.data?.observers?.first)
    #expect(observer.id == "00-04-a3-ff-fe-12-34-56")
    #expect(observer.owner == nil)
    #expect(observer.latitudeDeg == nil)
    #expect(observer.disabled == nil)
    #expect(observer.rf?.rfTrust == 0.75)
    #expect(observer.rf?.bands?.first?.noiseLevel == 23)
    #expect(observer.svs?["J03@0"]?.gnssid == 5)
    #expect(observer.svs?["J03@0"]?.used == nil)
}

@Test
func stationEventUsesOpaqueSubjectAndServerClassifiedState() throws {
    let data = Data(#"""
    {
      "id": 42,
      "time": "2026-08-10T12:00:00.125Z",
      "sv": "rx-observer16.example.invalid",
      "type": "capability_signal_lost",
      "old_value": "present",
      "new_value": "lost",
      "severity": 1,
      "params": {"station": "rx-observer16.example.invalid", "gnss": 7, "sig": 0}
    }
    """#.utf8)

    let event = try JSONDecoder().decode(GNSSAPIEvent.self, from: data)
    #expect(event.stationID == "rx-observer16.example.invalid")
    #expect(event.isActiveStationCondition == true)
    #expect(event.conditionKey == "rx-observer16.example.invalid|capability_signal_lost|7|0")
    #expect(WireDate.parse(event.time) != nil)
}

@Test
func environmentAndBootEventsRemainVisibleStationConditions() throws {
    let states = [
        ("boot_loop", "suspected", true),
        ("boot_loop", "ok", false),
        ("environment_sensor_health", "fault", true),
        ("environment_sensor_health", "ok", false),
        ("environmental_change", "unknown", true),
        ("environmental_change", "normal", false),
        ("regional_pressure_anomaly", "severe", true),
        ("regional_pressure_anomaly", "coherent", false),
        ("barometric_height_consistency", "diverged", true),
        ("barometric_height_consistency", "consistent", false),
    ]
    for (index, state) in states.enumerated() {
        let event = try JSONDecoder().decode(GNSSAPIEvent.self, from: Data("""
        {"id":\(index + 1),"time":"2026-11-06T12:00:00Z","sv":"roof","type":"\(state.0)",
         "new_value":"\(state.1)","severity":1,"params":{"station":"roof"}}
        """.utf8))
        #expect(event.stationID == "roof")
        #expect(event.isActiveStationCondition == state.2, "\(state.0) \(state.1)")
    }
}

/// A station whose RTC backup did not hold keeps that condition until the board
/// reports the loss answered; the clear names what answered it and is not active.
@Test
func lostRTCBackupIsAStationConditionUntilItIsAnswered() throws {
    let states = [("lost", "lost", true), ("ok", "proven", false), ("ok", "unproven", false)]
    for (index, state) in states.enumerated() {
        let event = try JSONDecoder().decode(GNSSAPIEvent.self, from: Data("""
        {"id":\(index + 1),"time":"2026-12-04T12:00:00Z","sv":"roof","type":"rtc_backup",
         "new_value":"\(state.0)","severity":\(state.2 ? 1 : 0),"params":{"station":"roof","backup":"\(state.1)"}}
        """.utf8))
        #expect(event.stationID == "roof")
        #expect(event.isActiveStationCondition == state.2, "\(state.0) \(state.1)")
        #expect(event.conditionKey == "roof|rtc_backup||")
    }
}

@Test
func collectorEndpointAcceptsOnlyHTTPCollectors() throws {
    let base = try #require(URL(string: "https://collector.invalid/site"))
    #expect(try CollectorEndpoint.url(baseURL: base, path: "/gnss/api/v2/observers").absoluteString
            == "https://collector.invalid/site/gnss/api/v2/observers")

    let fileURL = try #require(URL(string: "file:///tmp/collector"))
    #expect(throws: FeedError.invalidBaseURL) {
        try CollectorEndpoint.url(baseURL: fileURL, path: "gnss/api/v2/observers")
    }
}

@Test
func observersSnapshotCacheRoundTrips() async throws {
    let directory = FileManager.default.temporaryDirectory
        .appending(path: "integrity-station-tests-\(UUID().uuidString)", directoryHint: .isDirectory)
    defer { try? FileManager.default.removeItem(at: directory) }

    let json = Data(#"""
    {"schema":"2.0","audience":"organization:customer-a","observers":[{"id":"station-1","remark":"ridge"}]}
    """#.utf8)
    let payload = try JSONDecoder().decode(ObserversPayload.self, from: json)
    let audience = try #require(ReadAudience("organization:customer-a"))
    let key = AudienceCacheKey(
        server: "https://collector.invalid",
        principal: "viewer-a",
        audience: audience,
        authorizationRevision: "grant-v1"
    )
    let snapshot = ObserversSnapshot(
        receivedAt: Date(timeIntervalSince1970: 1_786_388_400),
        scope: key,
        serverTime: "2026-08-10T12:00:00Z",
        payload: payload
    )
    let cache = SnapshotCache(directory: directory)

    try await cache.saveObservers(snapshot, for: key)
    try await cache.saveCursor("private-cursor-12", for: key)
    let loaded = try #require(try await cache.loadObservers(for: key))
    #expect(loaded.payload.schema == "2.0")
    #expect(loaded.scope == key)
    #expect(loaded.payload.observers?.first?.id == "station-1")
    #expect(loaded.payload.observers?.first?.hwVersion == nil)
    #expect(try await cache.loadCursor(for: key) == "private-cursor-12")

    let otherKey = AudienceCacheKey(
        server: key.server,
        principal: AudienceCacheKey.anonymousPrincipal,
        audience: .publicAudience,
        authorizationRevision: "public"
    )
    #expect(try await cache.loadObservers(for: otherKey) == nil)
    #expect(try await cache.loadCursor(for: otherKey) == nil)

    let revisedKey = AudienceCacheKey(
        server: key.server,
        principal: key.principal,
        audience: audience,
        authorizationRevision: "grant-v2"
    )
    #expect(try await cache.loadObservers(for: revisedKey) == nil)
    #expect(try await cache.loadCursor(for: revisedKey) == nil)

    let publicPayload = try JSONDecoder().decode(
        ObserversPayload.self,
        from: Data(#"{"schema":"2.0","audience":"public","observers":[{"id":"public-station"}]}"#.utf8)
    )
    try await cache.saveObservers(
        ObserversSnapshot(
            receivedAt: snapshot.receivedAt,
            scope: otherKey,
            serverTime: snapshot.serverTime,
            payload: publicPayload
        ),
        for: otherKey
    )
    try await cache.clearPrivate(forServer: key.server, principal: key.principal)
    #expect(try await cache.loadObservers(for: key) == nil)
    #expect(try await cache.loadObservers(for: otherKey)?.payload.observers?.first?.id == "public-station")
}

@Test
func audienceKeysAreCanonicalAndSessionsFailClosed() throws {
    #expect(ReadAudience("public") == .publicAudience)
    #expect(ReadAudience("organization:customer-a")?.kind == .organization)
    #expect(ReadAudience("collection:airport:f")?.kind == .collection)
    #expect(ReadAudience("customer-a") == nil)
    #expect(ReadAudience("organization:") == nil)
    #expect(ReadAudience("unknown:customer-a") == nil)

    let baseURL = try #require(URL(string: "https://collector.invalid"))
    let privateAudience = try #require(ReadAudience("organization:customer-a"))
    #expect(ReadSession(
        baseURL: baseURL,
        principalID: "viewer-a",
        audience: privateAudience,
        authorizationRevision: "grant-v1",
        token: nil
    ) == nil)
    #expect(ReadSession(
        baseURL: baseURL,
        principalID: "viewer-a",
        audience: privateAudience,
        authorizationRevision: "grant-v1",
        token: "read-token"
    ) != nil)
    #expect(ReadSession(
        baseURL: baseURL,
        principalID: "viewer-a",
        audience: privateAudience,
        authorizationRevision: nil,
        token: "read-token"
    ) == nil)

    let publicSession = try #require(
        ReadSession(
            baseURL: baseURL,
            principalID: "viewer-a",
            audience: .publicAudience,
            authorizationRevision: "grant-v1",
            token: "read-token"
        )
    )
    #expect(publicSession.principalID == AudienceCacheKey.anonymousPrincipal)
    #expect(publicSession.authorizationRevision == "grant-v1")
    #expect(publicSession.token == nil)
}

@Test
func audienceDiscoveryRequiresAuthorizationRevisionForPrivateGrants() throws {
    let valid = try JSONDecoder().decode(
        AudienceDiscoveryPayload.self,
        from: Data(#"{"schema":"2.0","principal":"viewer-a","revision":"grant-v1","audiences":["public","organization:customer-a"]}"#.utf8)
    )
    #expect(valid.validated()?.authorizationRevision == "grant-v1")

    let missingRevision = try JSONDecoder().decode(
        AudienceDiscoveryPayload.self,
        from: Data(#"{"schema":"2.0","principal":"viewer-a","audiences":["public","organization:customer-a"]}"#.utf8)
    )
    #expect(missingRevision.validated() == nil)
}

/// A Septentrio station serves front ends in dB where a u-blox one serves bands in
/// counts, and a station whose RF baseline healed itself carries the collector's
/// 48-hour mark with what it accepted. Every one of these fields is optional: an
/// older collector, or a station that never healed, simply has none.
@Test
func stationRFDecodesFrontEndsAndTheSelfHealedMark() throws {
    let data = Data(#"""
    {
      "ok": true,
      "time": "2026-11-20T12:00:00Z",
      "data": {
        "schema": "2.0",
        "audience": "operator:collector-a",
        "observers": [{
          "id": "p3",
          "rf": {
            "id": "p3", "last_seen": 1795000000, "num_sats": 0, "rf_trust": 1,
            "front_ends": [
              {"id": 0, "name": "GPSL1/E1", "antenna": 0, "locked": true, "gain_db": 30, "gain_departure_db": 0.5,
               "sample_variance": 98, "blanked_percent": 1,
               "baseline_relearned_at": 1794990000, "gain_departure_accepted_db": 10},
              {"id": 5, "name": "L5/E5a/B2a", "antenna": 0, "locked": false, "blanked_percent": 0}
            ],
            "baseline_relearned_at": 1794990000
          }
        }, {
          "id": "ublox",
          "rf": {
            "rf_trust": 0.3,
            "bands": [{"block": 0, "agc": 5500, "agc_departure": 0, "cw_suppress": 0, "noise_level": 20,
                       "jam_state": 1, "ant_status": 2,
                       "baseline_relearned_at": 1794999000, "agc_departure_accepted": -1500}],
            "baseline_relearned_at": 1794999000
          }
        }, {
          "id": "quiet",
          "rf": {"rf_trust": 1, "bands": [{"block": 0, "agc": 4000, "agc_departure": 3}]}
        }]
      }
    }
    """#.utf8)

    let observers = try #require(try JSONDecoder().decode(APIEnvelope<ObserversPayload>.self, from: data).data?.observers)
    let p3 = try #require(observers.first { $0.id == "p3" }?.rf)
    #expect(p3.bands == nil)
    #expect(p3.baselineRelearnedAt == 1_794_990_000)
    let l1 = try #require(p3.frontEnds?.first)
    #expect(l1.name == "GPSL1/E1")
    #expect(l1.gainDb == 30)
    #expect(l1.gainDepartureDb == 0.5)
    #expect(l1.sampleVariance == 98)
    #expect(l1.baselineRelearnedAt == 1_794_990_000)
    #expect(l1.gainDepartureAcceptedDb == 10)
    let l5 = try #require(p3.frontEnds?.last)
    #expect(l5.locked == false)
    #expect(l5.gainDb == nil)
    #expect(l5.gainDepartureDb == nil)
    #expect(l5.baselineRelearnedAt == nil)

    let ublox = try #require(observers.first { $0.id == "ublox" }?.rf)
    #expect(ublox.frontEnds == nil)
    #expect(ublox.baselineRelearnedAt == 1_794_999_000)
    #expect(ublox.bands?.first?.agcDepartureAccepted == -1500)

    let quiet = try #require(observers.first { $0.id == "quiet" }?.rf)
    #expect(quiet.baselineRelearnedAt == nil)
    #expect(quiet.bands?.first?.baselineRelearnedAt == nil)
    #expect(quiet.bands?.first?.agcDepartureAccepted == nil)
}
