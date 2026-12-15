import Foundation
import Observation

@MainActor
@Observable
final class StationStore {
    private(set) var observers: [Observer] = []
    private(set) var events: [GNSSAPIEvent] = []
    private(set) var errorMessage: String?
    private(set) var eventStreamMessage: String?
    private(set) var isRefreshing = false
    private(set) var isEventStreamConnected = false
    private(set) var lastUpdated: Date?
    private(set) var isShowingCachedSnapshot = false
    private(set) var authorizationLost = false
    private(set) var activeSession: ReadSession?

    @ObservationIgnored var notifications: StationNotifications?

    /// Set by the owner. Runs after this store has retired a session whose
    /// discovery revision moved (docs/OUTPUT.md §0.1: a collector restart or an
    /// ingest-policy change). The owner re-runs discovery with its stored
    /// credential and starts a fresh session; the store itself never
    /// re-discovers, because only the owner holds the credential and the
    /// audience preference.
    @ObservationIgnored var rediscoveryHandler: (@MainActor (ReadSession) async -> Void)?

    var selectedStationIDs: [String] = []

    private let feedClient: FeedClient
    private let eventStream: EventStream
    private let cache: SnapshotCache
    private var pollTask: Task<Void, Never>?
    private var streamTask: Task<Void, Never>?
    private var ageAtFetch: [String: TimeInterval] = [:]
    private var fetchedAt: ContinuousClock.Instant?
    private var boardServerTime: Date?
    private var conditions = ConditionState()
    private var lastEventID: String?
    private var generation: UInt64 = 0
    private var cacheAccess: CacheAccess?
    private var isForeground = false
    private var refreshingBoard = false
    private var fullRefreshPending = false
    private var queuedRefresh: Task<Void, Never>?

    private func isCurrent(_ session: ReadSession, generation: UInt64) -> Bool {
        self.generation == generation && activeSession == session && !Task.isCancelled
    }

    init(
        feedClient: FeedClient = FeedClient(),
        eventStream: EventStream = EventStream(),
        cache: SnapshotCache = SnapshotCache()
    ) {
        self.feedClient = feedClient
        self.eventStream = eventStream
        self.cache = cache
    }

    var selectedObservers: [Observer] {
        let selected = Set(selectedStationIDs)
        return observers.filter { selected.contains($0.id) }
    }

    func activeEvents(for stationID: String) -> [GNSSAPIEvent] {
        conditions.active.filter { $0.stationID == stationID }
    }

    /// The collector serves `disabled` for a station that is configured but
    /// deliberately not collected (docs/OUTPUT.md §1.3). Its silence is not an
    /// outage: it keeps its own health and a badge on the list and detail
    /// screens, but never drives the rollup behind the menu bar and the
    /// overview header. With every selected station disabled there is
    /// nothing to roll up, which reads as unknown.
    func isDisabled(_ stationID: String) -> Bool {
        observers.first(where: { $0.id == stationID })?.disabled == true
    }

    var rollupHealth: HealthState {
        HealthState.rollup(selectedStationIDs.filter { !isDisabled($0) }.map(health(for:)))
    }

    func health(for stationID: String) -> HealthState {
        let severities = conditions.active.compactMap { event -> EventSeverity? in
            guard event.stationID == stationID else { return nil }
            return event.severity
        }
        return HealthState.station(
            lastSeenSeconds: currentLastSeenAge(for: stationID),
            activeEventSeverities: severities,
            conditionsKnown: conditions.isKnown,
            receptionAlarm: observers.first(where: { $0.id == stationID })?.board?.hasReceptionAlarm == true
        )
    }

    func currentLastSeenAge(for stationID: String) -> TimeInterval? {
        guard let base = ageAtFetch[stationID] else { return nil }
        guard let fetchedAt else { return base }
        return base + fetchedAt.duration(to: .now).timeInterval
    }

    var collectorTime: Date? {
        guard let boardServerTime, let fetchedAt else { return nil }
        return boardServerTime.addingTimeInterval(fetchedAt.duration(to: .now).timeInterval)
    }

    /// How long ago a collector epoch-second timestamp was: on the collector's own
    /// clock when the feed gave one, and on this device's otherwise. A timestamp
    /// ahead of that clock reads as now.
    func currentAge(sinceCollectorEpoch seconds: TimeInterval?) -> TimeInterval? {
        guard let seconds, seconds.isFinite else { return nil }
        return max(0, (collectorTime ?? .now).timeIntervalSince1970 - seconds)
    }

    func handleExternalReadFailure(_ error: Error, session: ReadSession) async {
        guard activeSession == session else { return }
        _ = await handleAuthorizationLoss(error, session: session, generation: generation)
    }

    func boardFreshness(_ sample: BoardSample?, stale: Bool?, timing: Bool = false, reception: Bool = false) -> BoardFreshness {
        guard let sample else { return .unknown }
        return sample.freshness(serverTime: boardServerTime,
                                elapsed: fetchedAt?.duration(to: .now).timeInterval ?? 0,
                                stale: stale, cached: isShowingCachedSnapshot,
                                threshold: reception ? 15 : timing ? 5 : 660)
    }

    /// The view owns this task, so leaving the detail screen or backgrounding
    /// cancels the fast poll. Ordinary refresh still reconciles grants, events
    /// and the disk cache. All observer requests share the refresh gate.
    func monitorBoard(for stationID: String) async {
        guard let session = activeSession, session.audience.isPrivate else { return }
        let generation = self.generation
        while isCurrent(session, generation: generation) {
            let board = observers.first(where: { $0.id == stationID })?.board
            if board?.timing != nil || board?.reception != nil {
                await refreshBoard(session: session, generation: generation)
            }
            do { try await Task.sleep(for: .seconds(1)) } catch { return }
        }
    }

    private func refreshBoard(session: ReadSession, generation: UInt64) async {
        guard isCurrent(session, generation: generation), !isRefreshing else { return }
        isRefreshing = true
        refreshingBoard = true
        defer { finishBoard(session: session, generation: generation) }
        do {
            try await fetchObservers(session: session, generation: generation)
            guard isCurrent(session, generation: generation) else { return }
            errorMessage = nil
        } catch is CancellationError {
            return
        } catch {
            if await handleAuthorizationLoss(error, session: session, generation: generation) { return }
            guard isCurrent(session, generation: generation) else { return }
            errorMessage = error.localizedDescription
        }
    }

    private func finishBoard(session: ReadSession, generation: UInt64) {
        guard self.generation == generation else { return }
        refreshingBoard = false
        guard fullRefreshPending, let access = cacheAccess else {
            isRefreshing = false
            return
        }
        // Reserve the gate for validation even if the detail view went away
        // while a foreground or scheduled refresh was waiting.
        queuedRefresh = Task { [weak self] in
            guard let self, isCurrent(session, generation: generation) else { return }
            fullRefreshPending = false
            isRefreshing = false
            await refresh(session: session, generation: generation, access: access)
        }
    }

    @discardableResult
    private func fetchObservers(session: ReadSession, generation: UInt64) async throws -> ObserversSnapshot {
        let envelope = try await feedClient.fetchObservers(session: session)
        guard isCurrent(session, generation: generation), !fullRefreshPending else { throw CancellationError() }
        guard let payload = envelope.data else { throw FeedError.missingData }
        guard WireSchema.isSupported(payload.schema), payload.audience == session.audience.rawValue
        else { throw FeedError.invalidResponse }
        let snapshot = ObserversSnapshot(receivedAt: Date(), scope: session.cacheKey,
                                         serverTime: envelope.time, payload: payload.redacted(),
                                         cacheAge: envelope.cacheAge)
        try apply(snapshot, cached: false)
        return snapshot
    }

    func start(session: ReadSession, stationIDs: [String]) {
        stop()
        resetPresentation()
        activeSession = session
        notifications?.activate(session)
        selectedStationIDs = stationIDs
        let generation = self.generation
        let access = CacheAccess()
        cacheAccess = access

        pollTask = Task { [weak self] in
            guard let self else { return }
            await restoreCache(session: session, generation: generation)
            guard isCurrent(session, generation: generation), !Task.isCancelled else { return }
            streamTask = Task { [weak self] in
                await self?.runEventStream(session: session, generation: generation, access: access)
            }
            while !Task.isCancelled {
                await refresh(session: session, generation: generation, access: access)
                do {
                    // docs/OUTPUT.md §5 gives observers a 30-second cache cadence.
                    try await Task.sleep(for: .seconds(30))
                } catch { return }
            }
        }
    }

    func stop() {
        notifications?.retire()
        generation += 1
        cacheAccess?.invalidate()
        cacheAccess = nil
        isRefreshing = false
        refreshingBoard = false
        fullRefreshPending = false
        queuedRefresh?.cancel()
        queuedRefresh = nil
        pollTask?.cancel()
        streamTask?.cancel()
        pollTask = nil
        streamTask = nil
        isEventStreamConnected = false
    }

    func disconnect(clearCachedScope: Bool) async {
        let key = activeSession?.cacheKey
        stop()
        activeSession = nil
        resetPresentation()
        if clearCachedScope, let key {
            try? await cache.clear(key)
        }
    }

    func clearPrivateCaches(forServer server: String, principal: String? = nil) async {
        if let session = activeSession, session.audience.isPrivate,
           session.baseURL.absoluteString == server,
           principal == nil || session.principalID == principal { stop() }
        try? await cache.clearPrivate(forServer: server, principal: principal)
    }

    func refresh() async {
        guard let activeSession, let access = cacheAccess else { return }
        await refresh(session: activeSession, generation: generation, access: access)
    }

    private func refresh(session: ReadSession, generation: UInt64, access: CacheAccess) async {
        guard isCurrent(session, generation: generation) else { return }
        if isRefreshing {
            if refreshingBoard { fullRefreshPending = true }
            return
        }
        isRefreshing = true
        defer { if self.generation == generation { isRefreshing = false } }

        do {
            try await validateAuthorization(session: session)
            guard isCurrent(session, generation: generation) else { return }
            let snapshot = try await fetchObservers(session: session, generation: generation)
            try? await cache.saveObservers(snapshot, for: session.cacheKey, access: access)
            guard isCurrent(session, generation: generation) else { return }
            errorMessage = nil
            authorizationLost = false
        } catch is CancellationError {
            return
        } catch {
            if await handleAuthorizationLoss(error, session: session, generation: generation) { return }
            guard isCurrent(session, generation: generation) else { return }
            errorMessage = error.localizedDescription
        }

        do {
            try await reconcileConditions(session: session, generation: generation)
            guard isCurrent(session, generation: generation) else { return }
            let envelope = try await feedClient.fetchEvents(session: session)
            guard isCurrent(session, generation: generation) else { return }
            guard let payload = envelope.data else { throw FeedError.missingData }
            guard WireSchema.isSupported(payload.schema),
                  payload.audience == session.audience.rawValue
            else { throw FeedError.invalidResponse }
            guard isCurrent(session, generation: generation) else { return }
            try mergeEvents(payload.events ?? [])
            eventStreamMessage = nil
        } catch is CancellationError {
            return
        } catch {
            if await handleAuthorizationLoss(error, session: session, generation: generation) { return }
            guard isCurrent(session, generation: generation) else { return }
            // Event history can be unavailable while the live observers feed is
            // healthy; keep that failure separate from the main error banner.
            eventStreamMessage = error.localizedDescription
        }
    }

    private func restoreCache(session: ReadSession, generation: UInt64) async {
        guard observers.isEmpty else { return }
        do {
            let cursor = try await cache.loadCursor(for: session.cacheKey)
            guard isCurrent(session, generation: generation) else { return }
            lastEventID = cursor
            if let access = cacheAccess,
               let snapshot = try await cache.restoreObservers(for: session.cacheKey, access: access),
               snapshot.scope == session.cacheKey,
               WireSchema.isSupported(snapshot.payload.schema),
               snapshot.payload.audience == session.audience.rawValue,
               isCurrent(session, generation: generation) {
                try apply(snapshot, cached: true)
            }
        } catch {
            // A corrupt cache is not data. The first live fetch will replace it.
        }
    }

    func apply(_ snapshot: ObserversSnapshot, cached: Bool, now: Date = Date()) throws {
        try snapshot.payload.validate()
        observers = snapshot.payload.redacted().observers ?? []
        lastUpdated = snapshot.receivedAt
        isShowingCachedSnapshot = cached
        // A document that a shared cache held for `cacheAge` seconds was current
        // that long before it arrived. Anchoring the fetch instant back by that
        // much carries the residence into every derived age, board freshness and
        // the collector clock, instead of stamping the snapshot as fresh.
        let cacheAge = snapshot.cacheAge.flatMap { $0.isFinite && $0 >= 0 ? $0 : nil } ?? 0
        fetchedAt = .now - .seconds(min(cacheAge, FeedClient.maximumCacheAge))
        // The collector envelope truncates UTC to whole seconds, while board
        // timestamps retain fractions. Use the end of that second so a newly
        // received pulse is not mistaken for a future timestamp; freshness can
        // expire up to one second early. Never compare with the phone's clock.
        boardServerTime = WireDate.parse(snapshot.serverTime).map {
            $0.addingTimeInterval(snapshot.serverTime?.contains(".") == true ? 0 : 1)
        }

        let received = snapshot.receivedAt.timeIntervalSince1970
        let elapsed = now.timeIntervalSince(snapshot.receivedAt)
        // Pre-GNSS dates, nonfinite dates, and backwards cache clocks cannot
        // establish freshness. Keep the station visible with unknown age.
        let cacheTimeValid = received.isFinite && received >= 315964800 &&
            now.timeIntervalSince1970.isFinite && elapsed.isFinite && elapsed >= 0 &&
            (snapshot.lastRestoredAt.map { $0.timeIntervalSince1970.isFinite && now >= $0 } ?? true)
        let residence = cached ? elapsed : 0
        // An absolute `last_seen` can only be aged against the collector's own
        // `time`. Without it the age is unknown, for a live snapshot as for a
        // cached one: the device clock would turn clock skew into liveness.
        let servedAt = WireDate.parse(snapshot.serverTime)
        ageAtFetch = Dictionary(uniqueKeysWithValues: observers.compactMap { observer in
            guard !cached || cacheTimeValid else { return nil }
            let age: TimeInterval
            if let relative = observer.lastSeenS {
                age = relative
            } else if let epoch = observer.lastSeen ?? observer.rf?.lastSeen,
                      epoch.isFinite, epoch >= 315964800, let servedAt {
                age = servedAt.timeIntervalSince1970 - epoch
            } else { return nil }
            guard age.isFinite, age >= 0, (age + residence).isFinite else { return nil }
            return (observer.id, age + residence)
        })
    }

    private func streamFailed(session: ReadSession, generation: UInt64) {
        guard isCurrent(session, generation: generation) else { return }
        // The producer can overflow while this consumer awaits cursor storage.
        // Mark health unknown immediately, before its bounded queue drains.
        conditions.invalidate()
        isEventStreamConnected = false
    }

    private func runEventStream(session: ReadSession, generation: UInt64, access: CacheAccess) async {
        var retrySeconds = ReconnectBackoff.initialSeconds
        while !Task.isCancelled, isCurrent(session, generation: generation) {
            do {
                let updates = try eventStream.updates(session: session, lastEventID: lastEventID) { [weak self] in
                    await self?.streamFailed(session: session, generation: generation)
                }
                for try await update in updates {
                    try Task.checkCancellation()
                    guard isCurrent(session, generation: generation) else { return }
                    switch update {
                    // apply the transition FIRST, then advance and
                    // persist the cursor. Advancing first turned a safe duplicate
                    // replay into a skipped transition: a crash after the cache
                    // write, or a throw from apply/resolve (ConditionState.apply
                    // can throw FeedError.inputLimit), left the in-memory cursor
                    // already advanced with nothing rolling it back, so the next
                    // connection asked only for later ids. Applying first makes the
                    // crash window at-least-once instead — application is idempotent
                    // by event id, so a duplicate replay is harmless — and a failed
                    // apply now reaches the outer catch with the id unacknowledged,
                    // which invalidates conditions and reconciles.
                    case .event(let event, let cursor):
                        try applyLiveEvent(event)
                        guard isCurrent(session, generation: generation) else { return }
                        await record(cursor: cursor, session: session, generation: generation, access: access)
                    case .resolved(let event, let cursor):
                        try resolve(event)
                        guard isCurrent(session, generation: generation) else { return }
                        await record(cursor: cursor, session: session, generation: generation, access: access)
                    case .status(let status):
                        if status == "replay_gap" || status == "reset" { conditions.invalidate() }
                        if !conditions.isKnown {
                            try await reconcileConditions(session: session, generation: generation)
                            guard isCurrent(session, generation: generation) else { return }
                        }
                        isEventStreamConnected = true
                        eventStreamMessage = nil
                    }
                    retrySeconds = ReconnectBackoff.initialSeconds
                }
            } catch is CancellationError {
                return
            } catch {
                if await handleAuthorizationLoss(error, session: session, generation: generation) { return }
                guard isCurrent(session, generation: generation) else { return }
                isEventStreamConnected = false
                conditions.invalidate()
                eventStreamMessage = error.localizedDescription
            }

            do {
                try await Task.sleep(for: ReconnectBackoff.delay(seconds: retrySeconds))
            } catch { return }
            retrySeconds = ReconnectBackoff.next(after: retrySeconds)
        }
    }

    private func validateAuthorization(session: ReadSession) async throws {
        let envelope = try await feedClient.fetchAudiences(
            baseURL: session.baseURL,
            token: session.token
        )
        guard let discovery = envelope.data?.validated(),
              discovery.audiences.contains(session.audience)
        else { throw FeedError.audienceLost }
        if session.audience.isPrivate, discovery.principalID != session.principalID {
            throw FeedError.audienceLost
        }
        // The audience is still granted to this principal, so a different
        // revision is a partition boundary (restart, policy epoch), not a
        // withdrawn credential: erase and re-discover rather than sign out.
        guard discovery.authorizationRevision == session.authorizationRevision else {
            throw FeedError.revisionChanged
        }
    }

    // record advances the durable SSE cursor. It runs only AFTER the event that
    // cursor names has been applied, so the id is never
    // acknowledged for a transition this client did not take. A failed cache
    // write is deliberately tolerated: the consequence is that the id replays on
    // the next start, which application is idempotent against.
    private func record(cursor: String?, session: ReadSession, generation: UInt64, access: CacheAccess) async {
        guard let cursor, isCurrent(session, generation: generation) else { return }
        if let next = Int64(cursor), let previous = lastEventID.flatMap(Int64.init), next <= previous { return }
        lastEventID = cursor
        try? await cache.saveCursor(cursor, for: session.cacheKey, access: access)
    }

    private func handleAuthorizationLoss(_ error: Error, session: ReadSession, generation: UInt64) async -> Bool {
        guard isCurrent(session, generation: generation),
              let feedError = error as? FeedError
        else { return false }
        if feedError == .revisionChanged {
            await retireChangedRevision(session: session)
            return true
        }
        guard feedError.isAuthorizationLoss else { return false }

        stop()
        activeSession = nil
        resetPresentation()
        authorizationLost = true
        errorMessage = feedError.localizedDescription
        eventStreamMessage = feedError.localizedDescription
        await erasePartition(of: session)
        return true
    }

    /// A moved discovery revision retires the session and erases its partition
    /// (including the SSE cursor, which must not be reused across a revision),
    /// then hands control to the owner for re-discovery. Only a rejected
    /// credential or an audience absent from the new discovery ends in
    /// `authorizationLost`; a collector restart must not strand the app.
    private func retireChangedRevision(session: ReadSession) async {
        stop()
        activeSession = nil
        resetPresentation()
        await erasePartition(of: session)
        guard let rediscoveryHandler else { return }
        // stop() cancelled the poll or stream task this runs on; the owner's
        // discovery requests need a task that is not already cancelled.
        Task { await rediscoveryHandler(session) }
    }

    private func erasePartition(of session: ReadSession) async {
        if session.audience.isPrivate {
            try? await cache.clearPrivate(
                forServer: session.baseURL.absoluteString,
                principal: session.principalID
            )
        } else {
            try? await cache.clear(session.cacheKey)
        }
    }

    private func resetPresentation() {
        isRefreshing = false
        observers = []
        events = []
        conditions = ConditionState()
        ageAtFetch = [:]
        fetchedAt = nil
        boardServerTime = nil
        lastEventID = nil
        lastUpdated = nil
        isShowingCachedSnapshot = false
        isEventStreamConnected = false
        errorMessage = nil
        eventStreamMessage = nil
        authorizationLost = false
    }

    private func mergeEvents(_ incoming: [GNSSAPIEvent]) throws {
        // Query results are newest-first. Replaying oldest-first reconstructs
        // the latest server-classified condition state without client thresholds.
        for event in incoming.reversed() {
            try updateActiveCondition(with: event)
        }

        var byID = Dictionary(uniqueKeysWithValues: events.compactMap { event in
            event.id.map { ($0, event) }
        })
        for event in incoming {
            if let id = event.id { byID[id] = event }
        }
        events = byID.values.sorted(by: Self.isNewer).prefix(200).map { $0 }
    }

    private func applyLiveEvent(_ event: GNSSAPIEvent) throws {
        try applyLiveTransition(event)
        if let id = event.id, events.contains(where: { $0.id == id }) { return }
        events.insert(event, at: 0)
        if events.count > 200 { events.removeLast(events.count - 200) }
    }

    private func updateActiveCondition(with event: GNSSAPIEvent) throws {
        try conditions.apply(event)
    }

    private func resolve(_ event: GNSSAPIEvent) throws {
        try applyLiveTransition(event, resolved: true)
    }

    private func applyLiveTransition(_ event: GNSSAPIEvent, resolved: Bool = false) throws {
        let known = conditions.isKnown
        let previous = conditions.active.first { $0.conditionKey == event.conditionKey }
        if try conditions.apply(event, resolved: resolved), known, let session = activeSession {
            notifications?.transition(event, previous: previous,
                active: !resolved && event.isActiveStationCondition == true, session: session)
        }
    }

    /// Scene-phase changes do not touch condition health: the live stream keeps
    /// running, or fails and invalidates on its own, and the refresh on return
    /// to the foreground reconciles against the complete snapshot. Marking
    /// conditions unknown here only turned every online station grey on each
    /// phase change.
    func setForeground(_ active: Bool) {
        guard active != isForeground else { return }
        isForeground = active
        notifications?.setForeground(active)
        if active { Task { await refresh() } }
    }

    private func reconcileConditions(session: ReadSession, generation: UInt64) async throws {
        for _ in 0..<2 {
            let envelope = try await feedClient.fetchConditions(session: session)
            guard isCurrent(session, generation: generation) else { throw CancellationError() }
            guard let snapshot = envelope.data, WireSchema.isSupported(snapshot.schema),
                  snapshot.audience == session.audience.rawValue else { throw FeedError.invalidResponse }
            if try conditions.install(snapshot) { return }
        }
        throw FeedError.invalidResponse
    }

    private static func isNewer(_ lhs: GNSSAPIEvent, _ rhs: GNSSAPIEvent) -> Bool {
        if let lhsID = lhs.id, let rhsID = rhs.id, lhsID != rhsID { return lhsID > rhsID }
        return (WireDate.parse(lhs.time) ?? .distantPast) > (WireDate.parse(rhs.time) ?? .distantPast)
    }
}

private extension Duration {
    var timeInterval: TimeInterval {
        let components = self.components
        return TimeInterval(components.seconds) + TimeInterval(components.attoseconds) / 1e18
    }
}
