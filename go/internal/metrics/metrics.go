// Package metrics defines the Prometheus collectors for navlistener.
//
// Collectors are package-level via promauto so any pipeline stage (ingest,
// decode, state) can record without plumbing a registry through — the same
// shape as the radiolistener sibling. Labels stay low-cardinality: source name,
// numeric gnssId (0..7), signal id, and short kinds — never a per-SV identifier.
//
// One bounded exception to the numeric gnssId domain : the regression fix
// defense-in-depth gate in state.Apply rejects a frame whose gnssId is outside
// 0..7-minus-IMES and records it as DecodeErrorsTotal{gnssid="out_of_range",
// kind="gnssid_range"} — the raw byte is deliberately NOT printed, since an
// attacker-supplied id would otherwise mint an unbounded label set. So the
// gnssid label's domain is the numeric ids PLUS that one fixed sentinel;
// cardinality stays bounded. A query written against `gnssid=~"[0-7]"` silently
// drops the very series that flags id corruption — match the sentinel too.
//
// The reusable github.com/ptudor/gnss library never imports this package; the
// daemon records metrics from the typed results and errors the library returns.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/ptudor/navlistener/internal/version"
)

var startTime = time.Now()

var (
	ReceiverEdgesLost = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_receiver_transitions_lost_total",
		Help: "Receiver transitions omitted when the pending queue is full.",
	}, []string{"kind"})

	// BuildInfo is a constant 1 carrying version labels.
	BuildInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_build_info",
		Help: "Build identity; value is always 1.",
	}, []string{"version", "build_number", "revision", "build_time"})

	// FramesTotal counts raw nav frames ingested, by source and constellation:
	// word frames and receiver-verified Septentrio navigation pages alike.
	FramesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_frames_total",
		Help: "Raw nav frames and receiver-verified SBF navigation pages ingested, by source and gnssId.",
	}, []string{"source", "gnssid"})

	LiveProjectionRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_live_projection_rejected_total",
		Help: "Receipts excluded from live state by observation freshness; historian persistence is unaffected.",
	}, []string{"source", "reason"})

	// IngestErrorsTotal counts connection/framing errors per source.
	IngestErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_ingest_errors_total",
		Help: "Ingest connection/framing errors, by source and kind.",
	}, []string{"source", "kind"})

	// SourceUp is 1 when a source's connection is currently established.
	SourceUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_source_up",
		Help: "1 if the ingest source connection is up, 0 otherwise.",
	}, []string{"source", "type"})

	// SourceConnectsTotal counts successful (re)connections per source.
	SourceConnectsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_source_connects_total",
		Help: "Connection attempts that succeeded, by source.",
	}, []string{"source"})

	// SourceLastFrameTimestamp is the Unix time each dial source last emitted a
	// decoded frame. Alert on time() - this while source_up == 1: a
	// receiver streaming bytes that never frame (an F9 reset to NMEA-only output,
	// a mis-pointed TCP port) keeps source_up at 1 and frames_total frozen — byte
	// silence trips the idle timeout, frame silence trips the watchdog and shows
	// here. Timestamp, not age: the Prometheus idiom (age is computed at query
	// time and cannot go stale between scrapes), mirroring
	// serve_feed_refresh_timestamp_seconds. regression fix alert-threshold caveat: the
	// regression fix connect-time seed means every watchdog-driven re-dial resets this
	// gauge, capping the observable age near max_frame_silence + backoff — an
	// age alert only fires reliably for thresholds BELOW max_frame_silence; the
	// frame_silence error counter is the unconditional signal for longer
	// outages.
	SourceLastFrameTimestamp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_source_last_frame_timestamp_seconds",
		Help: "Unix time of the last decoded frame per dial source.",
	}, []string{"source"})
	SourceSecurityDegraded = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_source_security_degraded",
		Help: "1 when a source is explicitly using a degraded unauthenticated transport.",
	}, []string{"source", "reason"})

	// NavCRCFailTotal counts frames dropped for a failed parity/CRC check
	// (docs/CONSTELLATIONS.md §2). When the historian is enabled, raw bytes are
	// enqueued before live-state decode and remain available for forensics even
	// when this check rejects the frame.
	NavCRCFailTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_nav_crc_fail_total",
		Help: "Nav frames dropped for failed parity/CRC, by gnssId, sigId, and source.",
		// the source label makes a single noisy push/federation link
		// visible — the GLONASS Hamming check is deliberately detection-only
		// (no rule-(b) correction), so an elevated per-source reject rate is
		// the operational signal that trade relies on. Cardinality is bounded
		// by the fleet size.
	}, []string{"gnssid", "sigid", "source"})

	// DecodeTotal counts nav frames decoded into a typed message, by
	// constellation and GNF1 message type.
	DecodeTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_decode_total",
		Help: "Nav frames decoded into a typed message, by gnssId and msg type.",
	}, []string{"gnssid", "msg_type"})

	// DecodeErrorsTotal counts frames the dispatcher/decoder rejected for a
	// reason other than CRC (unknown type, out-of-range field, short frame).
	// this is the one collector whose gnssid label can carry the
	// non-numeric "out_of_range" sentinel — see the package doc above.
	DecodeErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_decode_errors_total",
		Help: `Nav frames rejected by decode (non-CRC), by gnssId and kind. gnssId is numeric (0..7) except for the clamped "out_of_range" sentinel emitted when the id itself is outside the domain.`,
	}, []string{"gnssid", "kind"})

	// DecodePanicsTotal counts frames dropped by decodeLoop's per-frame recover
	//. A decoder that panics on a specific broadcast bit pattern
	// panics on every recurrence — the same SV re-transmits it every few
	// seconds, or crafted frames replay it deliberately (this is a PNT-defense
	// product; malformed frames are the threat model) — so this is the
	// alertable signal for the failure class decode_errors_total (which counts
	// *rejections*, never panics) can structurally never see. Label bounded:
	// gnssId 0..7.
	DecodePanicsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_decode_panics_total",
		Help: "Nav frames dropped after a recovered decode panic, by gnssId.",
	}, []string{"gnssid"})
	RawObsInvalidTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_raw_observation_invalid_total",
		Help: "RAWX observations rejected before estimator mutation, by source and field.",
	}, []string{"source", "field"})
	CapturedOnlyTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_captured_only_frames_total",
		Help: "Valid raw frames persisted but intentionally not decoded into live state.",
	}, []string{"source", "format"})

	// HASMessagesTotal counts Galileo High Accuracy Service messages by what
	// became of them. Pages are frames and are counted with the frames
	// (decode_total has_page and has_dummy); a message is several pages.
	HASMessagesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_has_messages_total",
		Help: "Galileo HAS messages assembled from E6-B pages, by result: decoded, mask_pending (its mask not received yet), incomplete (timed out short of its pages), inconsistent (pages that disagree), malformed.",
	}, []string{"result"})
	// HASRelays is how many Galileo satellites were heard on E6-B in the last
	// five minutes, split by whether they relayed HAS data or only dummy pages.
	HASRelays = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_has_relaying_satellites",
		Help: "Galileo satellites heard on E6-B in the last five minutes, by page content (data, dummy).",
	}, []string{"content"})
	// HASCorrectedSatellites is how many satellites hold a current correction.
	HASCorrectedSatellites = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_has_corrected_satellites",
		Help: "Satellites with a current Galileo HAS correction, by constellation and block (orbit, clock).",
	}, []string{"constellation", "block"})
	HASLastMessageTimestamp = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_has_last_message_timestamp_seconds",
		Help: "Unix time the last Galileo HAS message was decoded.",
	})

	// L1SMessagesTotal counts QZSS L1S messages by what they are. Every one is
	// also a decoded frame (decode_total l1s).
	L1SMessagesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_l1s_messages_total",
		Help: "QZSS L1S messages received, by type: test, dc_report, dcx, stations, mask, issue, correction, health, null, other.",
	}, []string{"type"})
	// L1SRelays is how many QZSS satellites were heard on L1S in the last five
	// minutes, split by whether they are in test mode.
	L1SRelays = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_l1s_relaying_satellites",
		Help: "QZSS satellites heard on L1S in the last five minutes, by mode (normal, test).",
	}, []string{"mode"})
	// L1SReports is how many distinct disaster and crisis reports were relayed
	// in the last five minutes.
	L1SReports = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_l1s_dc_reports",
		Help: "Distinct QZSS disaster and crisis reports relayed in the last five minutes, by classification (maximum_priority, priority, regular, training_test, reserved).",
	}, []string{"classification"})
	// L1SSLASSatellites is how many satellites the current SLAS mask augments.
	L1SSLASSatellites = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_l1s_slas_satellites",
		Help: "Satellites in the current QZSS SLAS PRN mask, by constellation.",
	}, []string{"constellation"})

	// LiveSVs is the current count of SVs held in live state, by constellation.
	LiveSVs = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_live_svs",
		Help: "SVs currently held in live state, by constellation.",
	}, []string{"constellation"})

	// SVsExpiredTotal counts SVs aged out of live state.
	SVsExpiredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_svs_expired_total",
		Help: "SVs expired from live state after their TTL elapsed.",
	})

	// EventsTotal counts confirmed integrity events emitted, by type and severity.
	EventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_events_total",
		Help: "Confirmed operator detector events by type and severity, excluding audience copies.",
	}, []string{"type", "severity"})

	// SpoofGatesWired / SpoofGateQuorumGauge publish the spoofing
	// detector's coverage honestly: spoofing_suspected needs quorum-many
	// independent physics domains agreeing, and were wired < quorum the event
	// would be arithmetically unreachable — a state that would otherwise be
	// invisible (a permanently silent spoofing channel reads the same as "no
	// spoofing observed"). Set once at startup from the detect constants; alert
	// on wired < quorum. These describe the collector; which domains a given
	// station contributes is in its integrity assessment.
	SpoofGatesWired = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_spoof_gates_wired",
		Help: "Independent spoofing physics domains implemented (max the fusion can count).",
	})
	SpoofGateQuorumGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_spoof_gate_quorum",
		Help: "Physics domains that must agree before spoofing_suspected fires; wired < quorum means the detector is dormant.",
	})

	// EventWriteErrorsTotal counts integrity events that failed to persist.
	EventWriteErrorsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_event_write_errors_total",
		Help: "Integrity events that failed to persist to the historian.",
	})

	// PushConnectsTotal counts authenticated feeder connections, by observer.
	PushConnectsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_connects_total",
		Help: "Authenticated feeder connections accepted, by observer.",
	}, []string{"observer"})

	// PushObserversUp is the number of feeder connections currently established, by observer.
	PushObserversUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_push_observers_up",
		Help: "Feeder connections currently established, by observer.",
	}, []string{"observer"})
	PushServerCertNotAfterSeconds = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_push_server_cert_not_after_seconds",
		Help: "Unix timestamp at which the configured push TLS server certificate expires.",
	})

	// PushAuthFailuresTotal counts rejected feeder handshakes.
	PushAuthFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_push_auth_failures_total",
		Help: "Feeder handshakes rejected for a bad token or feed grant.",
	})
	PushAuthFailuresByReasonTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_auth_failures_by_reason_total",
		Help: "Feeder handshakes rejected, by bounded authentication failure reason.",
	}, []string{"reason"})

	// PushErrorsTotal counts per-connection push errors, by observer and kind.
	PushErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_errors_total",
		Help: "Push connection errors, by observer and kind.",
	}, []string{"observer", "kind"})
	PushDisconnectsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_disconnects_total",
		Help: "Feeder streams ending on a read failure, by observer and reason (idle_timeout, eof, read_error).",
	}, []string{"observer", "reason"})

	// Serve-tier self-observability. The read tier is the daemon's
	// reason to exist, and before these collectors it emitted nothing: a feed
	// frozen on stale cache bytes by a marshal failure, or an SSE consumer being
	// buffer-overflow-kicked in a reconnect loop, was invisible for months.
	// Labels bounded: feed ∈ the five feed-name constants; SSE metrics unlabeled.

	// ServeFeedMarshalErrorsTotal counts feed refreshes whose envelope failed to
	// marshal — the cache then keeps serving the previous (stale) bytes.
	ServeFeedMarshalErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_serve_feed_marshal_errors_total",
		Help: "Feed refreshes whose envelope failed to marshal (cache left serving stale bytes), by feed.",
	}, []string{"feed"})

	// ServeFeedRefreshTimestamp is the Unix time of each feed's last successful
	// refresh; alert on time() - this exceeding a few refresh intervals. (The
	// review sketched an age gauge; a timestamp is the Prometheus idiom — age
	// is computed at query time and cannot go stale between scrapes.)
	ServeFeedRefreshTimestamp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_serve_feed_refresh_timestamp_seconds",
		Help: "Unix time of the last successful refresh of each served feed.",
	}, []string{"feed"})

	// SSEClients is the number of currently-connected SSE event streams (out of
	// the sseMaxClients cap — also the signal for an attacker parking streams).
	SSEClients = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_sse_clients",
		Help: "SSE event-stream clients currently connected.",
	})

	// SSEEventsDroppedTotal counts events dropped toward a slow client (whose
	// stream is then kicked so EventSource reconnects and replays the gap). A
	// steadily-climbing value is a consumer (intsat) in a kick/reconnect loop.
	SSEEventsDroppedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_sse_events_dropped_total",
		Help: "Events dropped toward a slow SSE client (client kicked to reconnect+replay).",
	})

	// SSESubscribeRejectedTotal counts subscriptions refused at the stream cap.
	SSESubscribeRejectedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_sse_subscribe_rejected_total",
		Help: "SSE subscriptions rejected at the concurrent-stream cap.",
	})

	// StoreRowsTotal counts navigation frames, board samples and RF samples persisted.
	StoreRowsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_store_rows_total",
		Help: "Navigation frames, board samples and RF samples written to TimescaleDB.",
	})

	StoreBoardRowsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_store_board_rows_total",
		Help: "Board samples committed to TimescaleDB, by timing/environment kind.",
	}, []string{"kind"})

	StoreRFRowsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_store_rf_rows_total",
		Help: "Receiver RF samples committed to TimescaleDB, by reception/jamming/solution kind.",
	}, []string{"kind"})

	// EvidenceBundlesTotal / EvidenceCaptureErrorsTotal make station event evidence
	// capture visible: bundles written, and sweeps that failed and will retry.
	EvidenceBundlesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_evidence_bundles_total",
		Help: "Station event evidence bundles captured into durable storage.",
	})
	EvidenceCaptureErrorsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_evidence_capture_errors_total",
		Help: "Evidence capture sweeps that failed; uncaptured events are retried while their inputs remain.",
	})

	// StoreDroppedTotal counts frames dropped because the writer queue was full.
	StoreDroppedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_store_dropped_total",
		Help: "Historian records dropped under DB backpressure (queue full).",
	})

	// StoreErrorsTotal counts failed batch-flush attempts (each retry increments).
	StoreErrorsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_store_errors_total",
		Help: "Failed historian batch-flush attempts (includes retries).",
	})

	// StoreQuarantinedTotal counts frames permanently dropped after retries were
	// exhausted or a poison row was quarantined. It keeps its original union
	// semantics for existing dashboards; the two counters below split it.
	StoreQuarantinedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_store_quarantined_total",
		Help: "Historian records dropped after a flush for any reason: poison rows quarantined plus rows dropped after retries were exhausted (the sum of navlistener_store_quarantined_rows_total and navlistener_store_retry_dropped_total).",
	})

	// StoreQuarantinedRowsTotal counts rows quarantined as poison (deterministic
	// row content that no retransmit can fix; acked to the feeder), by table.
	StoreQuarantinedRowsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_store_quarantined_rows_total",
		Help: "Historian rows quarantined as poison (deterministic row content), by table.",
	}, []string{"table"})

	// StoreRetryDroppedTotal counts rows dropped unacked after flush retries,
	// the wall budget, or a constraint every row trips; the feeder's spool still
	// holds them for reconnect replay.
	StoreRetryDroppedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_store_retry_dropped_total",
		Help: "Historian rows dropped unacked after retries, the wall budget or a systemic constraint failure (replayable from the feeder's spool).",
	})

	// StoreEmptyRawTotal counts frames dropped at Enqueue for having an empty Raw
	// (would otherwise trip nav_frames.raw's NOT NULL constraint, regression fix).
	StoreEmptyRawTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_store_empty_raw_total",
		Help: "Nav frames dropped at enqueue for having empty Raw bytes (would violate raw NOT NULL).",
	})
)

// Init records build identity and registers the uptime gauge. Call once at startup.
func Init() {
	BuildInfo.WithLabelValues(version.Version, version.BuildNumber, version.Revision, version.BuildTime).Set(1)
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "navlistener_uptime_seconds",
		Help: "Seconds since process start.",
	}, func() float64 { return time.Since(startTime).Seconds() })
}

// Admission-boundary counters added by the astra-6 verification pass. None
// carries an audience, organization or collection label: /metrics is public,
// and regression fix forbids leaking private scope ids through label cardinality.
// `source` is the observer id, which existing decode counters already expose.
var (
	// DurableReceiptsRejectedTotal counts DATA records the durable tracker
	// refused before decoder handoff (the stream then closes for replay). A
	// nonzero rate is the regression fix budget doing its job — or a crash-looping
	// feeder / historian outage consuming it; the reason says which.
	DurableReceiptsRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_durable_receipts_rejected_total",
		Help: "Sequenced push records refused by the durable ACK tracker, by budget reason (sessions, observer_sessions, outstanding, session_outstanding).",
	}, []string{"reason"})
	// DurableHolesAbandonedTotal counts unresolved received sequences dropped
	// from tracking because their session was silent for durableHoleAbandonAfter
	// — far past every feeder's ACK-stall/reconnect window, so no replay is
	// coming. They were never acknowledged; this is bounded forgetting, loudly.
	DurableHolesAbandonedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_durable_holes_abandoned_total",
		Help: "Unresolved received sequences abandoned after their push session stayed silent past the abandonment window, by observer.",
	}, []string{"source"})
	// DurableSessionsEvictedTotal counts fully resolved sessions dropped at
	// the per-observer session cap to admit a new session of the same observer
	// (a station that restarts often mints a session per start). Nothing
	// outstanding is lost: a resolved session holds no holes.
	DurableSessionsEvictedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_durable_sessions_evicted_total",
		Help: "Fully resolved push sessions evicted at the per-observer session cap to admit a new session, by observer.",
	}, []string{"source"})
	// PushAdmissionRefusedTotal counts sessions refused by the policy admission
	// step at the handshake, by reason. The feeder sees the refusal in its
	// WELCOME, and this is the collector's side of the same event.
	PushAdmissionRefusedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_admission_refused_total",
		Help: "Push sessions refused by policy admission at the handshake, by reason (observer_ceiling, observer_sessions, canceled, stale_lookup, reset_blocked).",
	}, []string{"reason"})
	// PushConnectionsRefusedTotal counts connections the push listener turned
	// away before or at authentication, by reason: address_inflight and
	// address_rate (one remote address over its pre-auth bounds) and
	// preauth_budget (every pre-auth slot held by a connection still in its
	// handshake) are closed at accept, before any TLS work; fleet_capacity is
	// an authenticated HELLO with no MaxConns slot free, answered
	// WELCOME{ok:false} so the feeder backs off knowing why.
	PushConnectionsRefusedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_connections_refused_total",
		Help: "Push connections refused before or at authentication, by reason (address_inflight, address_rate, preauth_budget, fleet_capacity).",
	}, []string{"reason"})
	// PushAuthorizationUnavailableTotal counts authorization rechecks the
	// control plane could not answer — a transport failure, a timeout, a
	// lookup that raced an invalidation — by path (session: a live session's
	// periodic recheck; sweep: the offline reconciliation sweep). Neither path
	// withdraws authority on such a check; a live session is withdrawn only
	// once it has stayed unverifiable past the documented revocation bound.
	PushAuthorizationUnavailableTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_authorization_unavailable_total",
		Help: "Authorization rechecks the control plane could not answer, by path (session, sweep); authority is kept until the revocation bound passes.",
	}, []string{"path"})
	// SSEPublishRejectedTotal counts committed events refused at SSE broker
	// admission because the audience's policy generation advanced between the
	// pre-write guard and admission. Rare and expected around a
	// policy reset; a sustained rate means a detector is racing invalidation.
	SSEPublishRejectedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_sse_publish_rejected_total",
		Help: "Events refused at SSE broker admission because the audience policy generation had advanced.",
	})
	// AudienceViewsRefusedTotal counts authorized private observations dropped
	// because the dynamic-view ceiling was reached (regression fix sibling
	// regression fix). Previously ApplyPrivate ignored the refusal, so a
	// collector past the ceiling silently stopped projecting valid tenant state
	// with nothing in metrics or logs to say so. No audience/organization label:
	// regression fix forbids leaking private scope ids through label cardinality.
	AudienceViewsRefusedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navlistener_audience_views_refused_total",
		Help: "Authorized private observations dropped because the dynamic audience-view ceiling was reached.",
	})
	// AudienceViewsMaterialized reports how many dynamic organization/collection
	// views exist, so the ceiling's headroom is visible before it is hit.
	AudienceViewsMaterialized = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_audience_views_materialized",
		Help: "Dynamic organization/collection state views currently materialized.",
	})
	// PushObserverPoliciesTracked reports how many observer policies the push
	// server retains for reconciliation. Policies are retained
	// for the process lifetime, so this only ever rises; watching it approach
	// its ceiling is the warning that the next new observer identity will be
	// refused with PushAdmissionRefusedTotal{reason="observer_ceiling"} until a
	// restart. No observer label: this is a capacity number, not a per-station one.
	PushObserverPoliciesTracked = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_push_observer_policies_tracked",
		Help: "Observer policies retained by the push server for offline reconciliation.",
	})
)

// Hardware-evidence collectors (docs/COMMISSIONING.md). Trust values and
// rejection reasons are small fixed sets, and none carries an observer label: a
// per-station view belongs to the update and board outputs, which are
// authorized, while /metrics is not.
var (
	// PushHardwareTrustSessionsTotal counts admitted push sessions by what the
	// collector verified about their hardware. Sessions that presented no
	// evidence count as none.
	PushHardwareTrustSessionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_hardware_trust_sessions_total",
		Help: "Admitted push sessions by verified hardware trust (none, open, test, trusted).",
	}, []string{"trust"})
	// PushEvidenceRejectedTotal counts evidence that established nothing. A
	// rejection never refuses the session; it is the alert that a commissioned
	// station is reporting as untrusted, and why.
	PushEvidenceRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_evidence_rejected_total",
		Help: "Hardware evidence that established no trust, by reason (unconfigured, malformed, signature, product, identity, unlisted, revoked, superseded, proof_missing, proof).",
	}, []string{"reason"})
	// PushUpdateStatusRejectedTotal counts observer reports whose update-status
	// tag this collector could not decode (an enum, range or length outside its
	// strict contract — typically firmware newer than the collector). The tag is
	// skippable: the rest of the report is kept and no update state is stored
	// from it, so a rising counter means "upgrade the collector", not lost
	// telemetry.
	PushUpdateStatusRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_push_update_status_rejected_total",
		Help: "Observer reports whose update-status tag was undecodable and skipped; the rest of each report was kept.",
	}, []string{"observer"})
	// HardwareRegistrySequence, -IssuedTimestampSeconds and -Boards describe the
	// registry in force. A collector whose sequence or issue time stops advancing
	// while the manufacturer keeps publishing is holding a stale copy, and a
	// stale registry cannot withdraw a board.
	HardwareRegistrySequence = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_hardware_registry_sequence",
		Help: "Sequence number of the hardware registry in force; 0 when none is loaded.",
	}, []string{"manufacturer_authority_id"})
	HardwareRegistryIssuedTimestampSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_hardware_registry_issued_timestamp_seconds",
		Help: "Unix time at which the hardware registry in force was issued; 0 when none is loaded.",
	}, []string{"manufacturer_authority_id"})
	HardwareRegistryBoards = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_hardware_registry_boards",
		Help: "Boards listed by the hardware registry in force.",
	}, []string{"manufacturer_authority_id"})
	HardwareRegistryStateDegraded = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "navlistener_hardware_registry_state_degraded",
		Help: "One while the current hardware registry sequence is awaiting durable storage.",
	}, []string{"manufacturer_authority_id"})
	// HardwareRegistryReloadFailuresTotal counts registry files that did not
	// verify or were older than the one in force — the earlier registry stays in
	// force, so this is the only signal that a published update was not adopted
	// — and registries adopted whose sequence could not be recorded for the next
	// restart. The log line says which.
	HardwareRegistryReloadFailuresTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_hardware_registry_reload_failures_total",
		Help: "Hardware registry loads refused (the registry already in force was kept), or adopted without their sequence being recorded.",
	}, []string{"manufacturer_authority_id"})
	// FleetReportsTotal counts attempts to deliver the opt-in field report to
	// the manufacturer ([fleet_report], docs/FLEET-REPORTS.md). A steady run of
	// refused means the manufacturer stopped accepting this collector's token;
	// failed is retried with the same report and is normal in short bursts.
	FleetReportsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "navlistener_fleet_reports_total",
		Help: "Field report delivery attempts, by result: accepted, duplicate, refused (not retried) or failed (retried).",
	}, []string{"result"})
	FleetReportBoards = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "navlistener_fleet_report_boards",
		Help: "Boards in the latest field report built.",
	})
)
