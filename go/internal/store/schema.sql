-- navlistener persistence schema (docs/OUTPUT.md §4).
--
-- nav_frames is the forensic system of record: the raw broadcast nav frame bytes
-- side by side with a decoded JSONB projection, organized on the near-monotonic
-- INGEST clock (radio/GNSS arrives late and out of order, so event time is a
-- separate indexed column). Raw + decoded means a decoder fix can re-derive every
-- historical ephemeris from `raw` without re-collecting.
--
-- The same startup schema also creates the durable integrity-event and periodic
-- feed-snapshot tables below.

-- Schema compatibility marker. The store writes the version this build knows
-- (store.go schemaVersion) after applying this file, and refuses to start
-- against a newer one. Every migration here is additive and idempotent, so an
-- older binary keeps working until a NOT NULL column without a default or a
-- tightened CHECK lands — exactly the changes that must bump schemaVersion,
-- because an older writer would trip them on every row.
CREATE TABLE IF NOT EXISTS navlistener_schema (
    singleton  BOOLEAN     PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    version    INTEGER     NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS nav_frames (
    ts          TIMESTAMPTZ NOT NULL,   -- ingest time (hypertable dimension)
    received_at TIMESTAMPTZ NOT NULL,   -- receiver/host reception time (indexed)
    source_id   TEXT        NOT NULL,   -- ingest source / observer id
    -- Server-resolved receipt-time scope (GROUPS-AND-FEDERATION.md §5). These
    -- fields are immutable evidence: a later transfer/policy change must not
    -- rewrite what authority admitted or disclosed this observation.
    organization_id       TEXT   NOT NULL DEFAULT 'local-unassigned',
    enrollment_id         TEXT   NOT NULL DEFAULT 'legacy-unassigned',
    collector_instance_id TEXT   NOT NULL DEFAULT 'local',
    collection_ids        TEXT[] NOT NULL DEFAULT '{}',
	feed_grants           TEXT[] NOT NULL DEFAULT '{}',
	declared_capabilities TEXT[] NOT NULL DEFAULT '{}',
    provenance            TEXT   NOT NULL DEFAULT 'local',
    credential_tier       TEXT   NOT NULL DEFAULT 'local_dial',
    credential_fingerprint TEXT  NOT NULL DEFAULT '',
    attestation_tier      TEXT   NOT NULL DEFAULT 'none',
    -- What the collector verified from the session's hardware evidence
    -- (docs/COMMISSIONING.md): none, open, test or trusted, with the SHA-256 of
    -- the verified commissioning record. Receipt evidence like the rest.
    hardware_trust        TEXT   NOT NULL DEFAULT 'none',
    manufacturer_authority_id TEXT,
    operational_authority_id TEXT NOT NULL DEFAULT '',
    authority_evidence JSONB NOT NULL DEFAULT '{}',
    commissioning_fingerprint TEXT NOT NULL DEFAULT '',
    aggregate_use         TEXT   NOT NULL DEFAULT 'private',
    station_metadata      TEXT   NOT NULL DEFAULT 'none',
    event_visibility      TEXT   NOT NULL DEFAULT 'private',
    raw_export            TEXT   NOT NULL DEFAULT 'deny',
    federation_peers      TEXT[] NOT NULL DEFAULT '{}',
    publish_signals       TEXT[] NOT NULL DEFAULT '{}',
    policy_revision       TEXT   NOT NULL DEFAULT 'legacy-private-v1',
    gnssid      SMALLINT    NOT NULL,   -- gnssId 0..7 (docs/CONSTELLATIONS.md §0)
    svid        SMALLINT    NOT NULL,
    sigid       SMALLINT    NOT NULL,
    -- GLONASS FDMA channel carrier as the receiver reported it (k = freqid - 7,
    -- docs/CONSTELLATIONS.md §5). Receiver metadata that does NOT survive in `raw`
    -- (RawBytes serialises only the nav words), so a GLONASS frame cannot be replayed
    -- faithfully without it. NOT NULL by design decision: the alternative was a nullable
    -- column plus a "was this recorded?" flag threaded through every layer, permanently,
    -- to serve rows that raw_retention deletes within a week anyway.
    freqid      SMALLINT    NOT NULL,
    msg_type    SMALLINT    NOT NULL,   -- GNF1 nav message type (docs/CONSTELLATIONS.md §6)
    raw         BYTEA       NOT NULL,   -- the broadcast nav frame, untouched (re-decodable)
    decoded     JSONB,                  -- normalized projection (ephemeris/almanac params), nullable
    decoder_ver TEXT
);

SELECT create_hypertable('nav_frames', 'ts',
    chunk_time_interval => INTERVAL '1 day', if_not_exists => TRUE);
-- An hour holds only about 50k production rows and creates roughly 8,800
-- chunks over the 365-day retention window. Wider future chunks reduce
-- planning and lock-table pressure; existing chunks remain unchanged.
SELECT set_chunk_time_interval('nav_frames', INTERVAL '1 day');

-- Additive migration for deployments created before audience/provenance
-- scoping. Every legacy row becomes explicitly private/unassigned; no absence
-- can be interpreted as public by a newer read/export path.
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS organization_id       TEXT   NOT NULL DEFAULT 'local-unassigned';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS enrollment_id         TEXT   NOT NULL DEFAULT 'legacy-unassigned';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS collector_instance_id TEXT   NOT NULL DEFAULT 'local';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS collection_ids        TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS feed_grants           TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS declared_capabilities TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS provenance            TEXT   NOT NULL DEFAULT 'local';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS credential_tier       TEXT   NOT NULL DEFAULT 'local_dial';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS credential_fingerprint TEXT  NOT NULL DEFAULT '';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS attestation_tier      TEXT   NOT NULL DEFAULT 'none';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS hardware_trust        TEXT   NOT NULL DEFAULT 'none';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS manufacturer_authority_id TEXT;
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS operational_authority_id TEXT NOT NULL DEFAULT '';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS authority_evidence JSONB NOT NULL DEFAULT '{}';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS commissioning_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS aggregate_use         TEXT   NOT NULL DEFAULT 'private';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS station_metadata      TEXT   NOT NULL DEFAULT 'none';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS event_visibility      TEXT   NOT NULL DEFAULT 'private';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS raw_export            TEXT   NOT NULL DEFAULT 'deny';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS federation_peers      TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS publish_signals       TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS policy_revision       TEXT   NOT NULL DEFAULT 'legacy-private-v1';

-- additive SBF framing metadata. NULL preserves the legacy unknown
-- revision; raw remains the unchanged body. New SBF captures retain all eight
-- header bytes (sync, CRC, revision/block ID and length), with no live decoding.
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS sbf_header BYTEA;

-- Receipt-order migration: existing rows deliberately retain NULL ordering/provenance. A
-- separate ALTER DEFAULT avoids backfilling invented arrival IDs (and works
-- with legacy compressed chunks). New rows get a stable first-storage admission
-- order, including inserts from older writers during a rolling upgrade.
CREATE SEQUENCE IF NOT EXISTS nav_frames_receipt_order_seq AS BIGINT NO CYCLE;
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS receipt_order BIGINT;
ALTER TABLE nav_frames ALTER COLUMN receipt_order SET DEFAULT nextval('nav_frames_receipt_order_seq');
-- Part of this additive migration (the order test strips the whole block to build
-- the preceding schema). Replay orders by receipt_order; without an index in the same
-- NULLS FIRST order the planner sorts the whole window externally (~0.6 kB of
-- temp file per row at the default 2.5 M-row limit). Verified to create over
-- already compressed chunks and to re-apply idempotently.
CREATE INDEX IF NOT EXISTS idx_nav_frames_receipt_order ON nav_frames (receipt_order NULLS FIRST);
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS source_session TEXT;
ALTER TABLE nav_frames ADD COLUMN IF NOT EXISTS source_seq BIGINT;

-- Query paths: per-SV history, and the recent-by-reception forensic scan.
CREATE INDEX IF NOT EXISTS idx_nav_frames_sv   ON nav_frames (gnssid, svid, ts DESC);
CREATE INDEX IF NOT EXISTS idx_nav_frames_recv ON nav_frames (received_at DESC);
CREATE INDEX IF NOT EXISTS idx_nav_frames_org_recv ON nav_frames (organization_id, received_at DESC);

-- Dedup contract : on feeder reconnect, navfeeder replays every DATA frame
-- past the last ack it received (docs/DESIGN.md §2). decode/live-state tolerate the
-- resulting duplicate ("replay is harmless" — push.go), but the raw historian must
-- not, or a routine reconnect (any collector restart, any regression fix-class hang) permanently
-- duplicates rows for one receiver, polluting the dedup-on-read "N receivers saw this
-- SV" integrity signal with single-receiver replay artifacts. nav_frames itself can't
-- carry a UNIQUE dedup constraint — Timescale requires a hypertable's
-- unique index to include its partition column, and `ts` legitimately differs between
-- a frame and its replay (ingest time, not broadcast time). So the dedup key lives in
-- a small side ledger with a real (non-partitioned) unique constraint: the writer
-- claims each push-path frame's (source, session, feeder_seq) here in the same
-- transaction that CopyFrom's the newly seen rows. A copy/commit failure therefore
-- rolls the claim back and leaves the edge replay retryable.
--
-- The session is the feeder's boot/session identity from the GNF1
-- HELLO: replay identity is (canonical observer, session, seq), NOT
-- (observer, seq). Without it, a feeder that restarted without a recoverable
-- spool (or any ESP32 reboot — RAM-only ring) reset its sequence to zero and
-- this ledger's old rows classified every fresh post-reboot frame as a replay
-- until the new counter passed the old high-water mark — silent loss of fresh
-- forensic raw frames after a routine reboot. A fresh session per sequence
-- space makes that collision structurally impossible; the feeder persists the
-- session in its disk-spool header so a spool-recovering restart continues
-- session and sequence together.
--
-- The (source, session) pair is normalised into nav_frames_sessions and the
-- ledger is keyed by its BIGINT session_key: one row per sequenced frame at
-- ~26 frames/s per receiver is ~16 M rows per receiver-week, and two TEXT key
-- columns (a 32-character session id, a free-form observer id) in the heap and
-- again in the primary key cost ~3 GB per receiver-week — several times the
-- compressed frames the ledger protects. Keyed as (BIGINT, BIGINT) a row is
-- 24 bytes of payload with a 16-byte index entry. The writer resolves a
-- session's key once per process (creating the row inside the claim
-- transaction, so a rolled-back commit rolls the session back too).
--
-- Dial-mode frames carry no feeder sequence and always pass through unfiltered —
-- duplicates across *different* receivers remain intentional and untouched by this
-- table. Pruned by the store on the same interval as raw_retention (store.go
-- pruneSeqSeen), in bounded chunks on a goroutine of its own — entries older
-- than that are moot, since nav_frames itself has already retired them; a
-- session with no entries left is retired after the same window.
--
-- Migration (documented no-compat, schemaVersion 2): an earlier ledger shape —
-- the pre-session two-column one, or the three-column TEXT-keyed one — holds
-- rows that can never match a session_key claim, so the old-shape table is pure
-- dead weight: drop and recreate. The ledger is rebuildable dedup state, not
-- forensic record; the worst case is one bounded window of duplicate raw rows,
-- which dedup-on-read tolerates by design. The schema marker keeps a
-- version-1 binary, whose own migration block would drop the re-keyed table,
-- from starting against it.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.tables
               WHERE table_schema = current_schema() AND table_name = 'nav_frames_seq_seen')
       AND NOT EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = current_schema() AND table_name = 'nav_frames_seq_seen'
                 AND column_name = 'session_key') THEN
        DROP TABLE nav_frames_seq_seen;
    END IF;
END $$;
CREATE TABLE IF NOT EXISTS nav_frames_sessions (
    session_key BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id   TEXT        NOT NULL,
    session_id  TEXT        NOT NULL,
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, session_id)
);
CREATE TABLE IF NOT EXISTS nav_frames_seq_seen (
    session_key BIGINT      NOT NULL,
    feeder_seq  BIGINT      NOT NULL,
    seen_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (session_key, feeder_seq)
);
CREATE INDEX IF NOT EXISTS idx_nav_frames_seq_seen_prune ON nav_frames_seq_seen (seen_at);

-- Upgrade note — nav_frames.freqid (design decision, no back-compat). There is
-- deliberately NO `ALTER TABLE ... ADD COLUMN` here. The column is NOT NULL and old
-- rows cannot be back-filled (freqid never appears in `raw`), so the only honest
-- options were to invent a channel for historical GLONASS frames or to drop them.
-- Dropping wins on the merits: nav_frames is a short-window forensic record
-- (raw_retention defaults to 7 days), so any pre-migration row expires within a week
-- regardless, and the coming rollout is already a coordinated no-compat deploy.
--
-- This file will NOT destroy data at startup. On an existing deployment the regression fix
-- column check fails fast with an actionable message; the operator then drops the
-- table and restarts, and CREATE TABLE above rebuilds it:
--
--     DROP TABLE nav_frames CASCADE;
--
-- Fresh installs need no action.

-- Columnar compression: segment by constellation, order by SV then time so the
-- repetitive nav bitstream compresses hard. The compress/retention POLICIES are
-- applied (config-tunable) by the store at startup.
ALTER TABLE nav_frames SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'gnssid',
    timescaledb.compress_orderby   = 'svid, ts DESC'
);

-- gnss_events: confirmed integrity transitions (docs/OUTPUT.md §4). navlistener
-- writes; the native SSE broker publishes its selected audience directly. A
-- public-only v2 NOTIFY channel is provided for migrated external consumers;
-- the legacy unscoped channel is intentionally not used because its global ids
-- leak private event volume and can make an old consumer fetch the wrong row.
CREATE TABLE IF NOT EXISTS gnss_events (
    id         BIGSERIAL,
    time       TIMESTAMPTZ NOT NULL,
    audience   TEXT        NOT NULL DEFAULT 'legacy-operator',
    audience_seq BIGINT    NOT NULL,
    redaction_class TEXT   NOT NULL DEFAULT 'private',
    sv         TEXT        NOT NULL,
    event_type TEXT        NOT NULL,
    old_value  TEXT,
    new_value  TEXT,
    severity   SMALLINT    NOT NULL DEFAULT 0,
    message    TEXT,
    raw        JSONB,
    dedupe_key TEXT -- regression fix idempotency key (see below); NULL on legacy rows
);
SELECT create_hypertable('gnss_events', 'time', if_not_exists => TRUE);
-- WriteEvent's INSERT can commit while the client observes a
-- timeout/connection error; the bounded retry would then store, notify, and
-- serve the same confirmed transition twice (two rows, two durable SSE ids).
-- Every event therefore carries an internal dedupe key generated once per
-- confirmed transition, BEFORE the first write attempt (cmd prepareEvent), and
-- the retry becomes an idempotent upsert against this index. A hypertable's
-- unique index must include the partition column, so the key is (time,
-- dedupe_key) — safe because retries reuse the identical EventRow, time
-- included. The ALTER is the migration for deployments whose gnss_events
-- pre-dates this column (CREATE TABLE IF NOT EXISTS never alters); NULL keys
-- (legacy/intsat rows) never conflict under PostgreSQL's NULLS DISTINCT.
ALTER TABLE gnss_events ADD COLUMN IF NOT EXISTS dedupe_key TEXT;
ALTER TABLE gnss_events ADD COLUMN IF NOT EXISTS audience TEXT NOT NULL DEFAULT 'legacy-operator';
ALTER TABLE gnss_events ADD COLUMN IF NOT EXISTS redaction_class TEXT NOT NULL DEFAULT 'private';
-- The collector that confirmed the event. Evidence capture selects a collector's own
-- events when several share a database. Rows written before this column are NULL.
ALTER TABLE gnss_events ADD COLUMN IF NOT EXISTS collector_instance_id TEXT;

CREATE TABLE IF NOT EXISTS gnss_event_audience_cursors (
    audience TEXT PRIMARY KEY,
    last_seq BIGINT NOT NULL CHECK (last_seq > 0)
);
-- Audience-cursor migration for a gnss_events that pre-dates audience_seq.
-- Legacy rows are operator-only: their old global id is safe as a one-time
-- sequence inside that non-public audience, and the cursor table is seeded from
-- the highest one per audience; new public/private streams allocate
-- independently. Guarded on the column's NOT NULL state so it runs once: SET
-- NOT NULL takes an ACCESS EXCLUSIVE lock on gnss_events and the seed scans the
-- whole retention-less table, neither of which a routine restart of one
-- collector sharing the database may repeat behind other collectors' writes.
-- A fresh install creates the column NOT NULL above and skips the block.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                   WHERE attrelid = 'gnss_events'::regclass AND attname = 'audience_seq' AND NOT attisdropped) THEN
        ALTER TABLE gnss_events ADD COLUMN audience_seq BIGINT;
    END IF;
    IF NOT (SELECT attnotnull FROM pg_attribute
            WHERE attrelid = 'gnss_events'::regclass AND attname = 'audience_seq' AND NOT attisdropped) THEN
        UPDATE gnss_events SET audience_seq = id WHERE audience_seq IS NULL;
        ALTER TABLE gnss_events ALTER COLUMN audience_seq SET NOT NULL;
        INSERT INTO gnss_event_audience_cursors (audience, last_seq)
        SELECT audience, max(audience_seq) FROM gnss_events GROUP BY audience
        ON CONFLICT (audience) DO UPDATE
        SET last_seq = GREATEST(gnss_event_audience_cursors.last_seq, EXCLUDED.last_seq);
    END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS idx_gnss_events_dedupe ON gnss_events (time, dedupe_key);
CREATE INDEX IF NOT EXISTS idx_gnss_events_audience_seq  ON gnss_events (audience, audience_seq DESC);
CREATE INDEX IF NOT EXISTS idx_gnss_events_audience_time ON gnss_events (audience, time DESC);
CREATE INDEX IF NOT EXISTS idx_gnss_events_sv_time       ON gnss_events (sv, time DESC);
CREATE INDEX IF NOT EXISTS idx_gnss_events_type_time     ON gnss_events (event_type, time DESC);
CREATE INDEX IF NOT EXISTS idx_gnss_events_severity_time ON gnss_events (severity, time DESC);
-- The current-conditions snapshot (conditions.go) selects one audience's rows of
-- the eight station-condition types since the policy epoch; this lets it range
-- over exactly those instead of filtering the audience's whole history.
CREATE INDEX IF NOT EXISTS idx_gnss_events_audience_type_time ON gnss_events (audience, event_type, time DESC);
-- the notify contract directs external LISTENers to fetch the full row by id
-- (the trigger below carries only id/sv/type/severity). A hypertable PK must include the
-- partition column (time), so id has no index by default; without this, every notify-driven
-- `SELECT ... WHERE id = $1` seq-scans all chunks of this retention-less table — a cost that
-- lands invisibly on the consumer since navlistener itself never queries by id.
CREATE INDEX IF NOT EXISTS idx_gnss_events_id            ON gnss_events (id);

-- compress-enable gnss_events like the other two hypertables. Events are
-- deliberately retention-less (confirmed integrity transitions are the durable
-- record — no retention policy, ever), which is exactly why old chunks must not
-- stay row-oriented forever: a flapping detector over a multi-month run
-- accumulates uncompressed chunks without bound, and enabling compression later
-- requires this ALTER first — a policy alone cannot do it. The compression
-- POLICY (30 days) is applied by the store at startup (applyPolicies), like
-- nav_frames'. Segment by audience + event_type so compressed scans cannot
-- cross an authorization boundary.
ALTER TABLE gnss_events SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'audience,event_type',
    timescaledb.compress_orderby   = 'time DESC'
);

-- pg_notify has a hard ~8000-byte payload limit; a long NEW.message would raise in
-- this trigger and fail the whole INSERT in the same transaction. The
-- payload carries only the fields needed to identify the public row. `id` is
-- the public audience-local cursor; row_id is internal lookup provenance. Only
-- public events notify, so an operator incident cannot perturb the channel.
CREATE OR REPLACE FUNCTION notify_gnss_event() RETURNS trigger AS $$
BEGIN
    IF NEW.audience = 'public' THEN
        PERFORM pg_notify('gnss_event_v2', json_build_object(
            'id', NEW.audience_seq, 'row_id', NEW.id, 'audience', NEW.audience,
            'sv', NEW.sv, 'type', NEW.event_type, 'severity', NEW.severity)::text);
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- The trigger is created once. Dropping and recreating it on every start took
-- an ACCESS EXCLUSIVE lock on gnss_events — queued behind any long read and
-- blocking other collectors' WriteEvent in a shared database for the duration.
-- The function body above is replaced freely (CREATE OR REPLACE locks only the
-- function); the trigger definition has not changed since it shipped, and a
-- change to it must drop the old trigger here under a guard of its own.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_trigger
                   WHERE tgrelid = 'gnss_events'::regclass AND tgname = 'gnss_event_notify') THEN
        CREATE TRIGGER gnss_event_notify AFTER INSERT ON gnss_events
            FOR EACH ROW EXECUTE FUNCTION notify_gnss_event();
    END IF;
END $$;

CREATE OR REPLACE VIEW gnss_events_public AS
SELECT audience_seq AS id, time, sv, event_type, old_value, new_value,
       severity, message, raw, redaction_class
  FROM gnss_events
 WHERE audience = 'public';

-- gnss_snapshots: periodic feed dumps for replay/backfill (docs/OUTPUT.md §4).
CREATE TABLE IF NOT EXISTS gnss_snapshots (
    time     TIMESTAMPTZ NOT NULL,
    audience TEXT        NOT NULL DEFAULT 'legacy-operator',
    endpoint TEXT        NOT NULL,  -- 'svs' | 'global' | 'observers' | 'almanac' | 'almanac-records' | 'sbas' | 'has' | 'l1s'
    data     JSONB       NOT NULL
);
SELECT create_hypertable('gnss_snapshots', 'time', if_not_exists => TRUE);
ALTER TABLE gnss_snapshots ADD COLUMN IF NOT EXISTS audience TEXT NOT NULL DEFAULT 'legacy-operator';
CREATE INDEX IF NOT EXISTS idx_gnss_snapshots_audience_endpoint ON gnss_snapshots (audience, endpoint, time DESC);
ALTER TABLE gnss_snapshots SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'audience,endpoint',
    timescaledb.compress_orderby   = 'time DESC'
);

-- Private board/environment/clock evidence. Receipt-time authority is recorded
-- even if it permits public GNSS contribution; no public view exposes this table.
CREATE TABLE IF NOT EXISTS observer_samples (
    ts TIMESTAMPTZ NOT NULL,
    received_at TIMESTAMPTZ NOT NULL,
    source_id TEXT NOT NULL,
    organization_id       TEXT   NOT NULL DEFAULT 'local-unassigned',
    enrollment_id         TEXT   NOT NULL DEFAULT 'legacy-unassigned',
    collector_instance_id TEXT   NOT NULL DEFAULT 'local',
    collection_ids        TEXT[] NOT NULL DEFAULT '{}',
	feed_grants           TEXT[] NOT NULL DEFAULT '{}',
	declared_capabilities TEXT[] NOT NULL DEFAULT '{}',
    provenance            TEXT   NOT NULL DEFAULT 'local',
    credential_tier       TEXT   NOT NULL DEFAULT 'local_dial',
    credential_fingerprint TEXT  NOT NULL DEFAULT '',
    attestation_tier      TEXT   NOT NULL DEFAULT 'none',
    -- What the collector verified from the session's hardware evidence
    -- (docs/COMMISSIONING.md): none, open, test or trusted, with the SHA-256 of
    -- the verified commissioning record. Receipt evidence like the rest.
    hardware_trust        TEXT   NOT NULL DEFAULT 'none',
    manufacturer_authority_id TEXT,
    operational_authority_id TEXT NOT NULL DEFAULT '',
    authority_evidence JSONB NOT NULL DEFAULT '{}',
    commissioning_fingerprint TEXT NOT NULL DEFAULT '',
    aggregate_use         TEXT   NOT NULL DEFAULT 'private',
    station_metadata      TEXT   NOT NULL DEFAULT 'none',
    event_visibility      TEXT   NOT NULL DEFAULT 'private',
    raw_export            TEXT   NOT NULL DEFAULT 'deny',
    federation_peers      TEXT[] NOT NULL DEFAULT '{}',
    publish_signals       TEXT[] NOT NULL DEFAULT '{}',
    policy_revision       TEXT   NOT NULL DEFAULT 'legacy-private-v1',
    sample_time TIMESTAMPTZ, -- NULL if the feeder had no accepted UTC stamp
    kind TEXT NOT NULL CHECK (kind IN ('environment', 'timing', 'network')),
    raw BYTEA NOT NULL,      -- original ObserverDetails wire body
    data JSONB NOT NULL,     -- decoded units, validity, uptime and clock metadata
    decoder_ver TEXT,
    source_session TEXT,
    source_seq BIGINT
);
SELECT create_hypertable('observer_samples', 'ts',
    chunk_time_interval => INTERVAL '1 day', if_not_exists => TRUE);
-- Additive migration for deployments created before hardware evidence. Every
-- earlier sample becomes explicitly unverified; a constant default is the form
-- that also applies over chunks that are already compressed.
ALTER TABLE observer_samples ADD COLUMN IF NOT EXISTS hardware_trust        TEXT   NOT NULL DEFAULT 'none';
ALTER TABLE observer_samples ADD COLUMN IF NOT EXISTS manufacturer_authority_id TEXT;
ALTER TABLE observer_samples ADD COLUMN IF NOT EXISTS operational_authority_id TEXT NOT NULL DEFAULT '';
ALTER TABLE observer_samples ADD COLUMN IF NOT EXISTS authority_evidence JSONB NOT NULL DEFAULT '{}';
ALTER TABLE observer_samples ADD COLUMN IF NOT EXISTS commissioning_fingerprint TEXT NOT NULL DEFAULT '';
-- Replace the earlier two-kind check only once, including on hypertable chunks.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_constraint
               WHERE conrelid = 'observer_samples'::regclass
                 AND conname = 'observer_samples_kind_check'
                 AND position('network' in pg_get_constraintdef(oid)) = 0) THEN
        ALTER TABLE observer_samples DROP CONSTRAINT observer_samples_kind_check;
        ALTER TABLE observer_samples ADD CONSTRAINT observer_samples_kind_check
            CHECK (kind IN ('environment', 'timing', 'network'));
    END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_observer_samples_source_time
    ON observer_samples (source_id, kind, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_observer_samples_org_time
    ON observer_samples (organization_id, received_at DESC);
ALTER TABLE observer_samples SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'organization_id,source_id,kind',
    timescaledb.compress_orderby = 'ts DESC'
);

-- Private receiver RF evidence. Raw contains the exact versioned telemetry
-- body used by the live detector; data is a decoded projection for analysis.
-- A receiver_status row is a Septentrio ReceiverStatus block: raw is the whole
-- SBF block, header and CRC included, and data its decoded fields.
-- This table is deliberately separate from broadcast navigation words and
-- board sensors, while sharing their immutable receipt provenance and replay
-- ledger transaction.
CREATE TABLE IF NOT EXISTS rf_samples (
    ts TIMESTAMPTZ NOT NULL,
    received_at TIMESTAMPTZ NOT NULL,
    source_id TEXT NOT NULL,
    organization_id       TEXT   NOT NULL DEFAULT 'local-unassigned',
    enrollment_id         TEXT   NOT NULL DEFAULT 'legacy-unassigned',
    collector_instance_id TEXT   NOT NULL DEFAULT 'local',
    collection_ids        TEXT[] NOT NULL DEFAULT '{}',
    feed_grants           TEXT[] NOT NULL DEFAULT '{}',
    declared_capabilities TEXT[] NOT NULL DEFAULT '{}',
    provenance            TEXT   NOT NULL DEFAULT 'local',
    credential_tier       TEXT   NOT NULL DEFAULT 'local_dial',
    credential_fingerprint TEXT  NOT NULL DEFAULT '',
    attestation_tier      TEXT   NOT NULL DEFAULT 'none',
    hardware_trust        TEXT   NOT NULL DEFAULT 'none',
    manufacturer_authority_id TEXT,
    operational_authority_id TEXT NOT NULL DEFAULT '',
    authority_evidence JSONB NOT NULL DEFAULT '{}',
    commissioning_fingerprint TEXT NOT NULL DEFAULT '',
    aggregate_use         TEXT   NOT NULL DEFAULT 'private',
    station_metadata      TEXT   NOT NULL DEFAULT 'none',
    event_visibility      TEXT   NOT NULL DEFAULT 'private',
    raw_export            TEXT   NOT NULL DEFAULT 'deny',
    federation_peers      TEXT[] NOT NULL DEFAULT '{}',
    publish_signals       TEXT[] NOT NULL DEFAULT '{}',
    policy_revision       TEXT   NOT NULL DEFAULT 'legacy-private-v1',
    sample_time TIMESTAMPTZ NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('reception', 'jamming', 'combined', 'solution', 'receiver_status')),
    raw BYTEA NOT NULL,
    data JSONB NOT NULL,
    decoder_ver TEXT,
    source_session TEXT,
    source_seq BIGINT
);
SELECT create_hypertable('rf_samples', 'ts',
    chunk_time_interval => INTERVAL '1 day', if_not_exists => TRUE);
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS hardware_trust        TEXT   NOT NULL DEFAULT 'none';
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS manufacturer_authority_id TEXT;
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS operational_authority_id TEXT NOT NULL DEFAULT '';
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS authority_evidence JSONB NOT NULL DEFAULT '{}';
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS commissioning_fingerprint TEXT NOT NULL DEFAULT '';
-- The clocks the live station checks used, so a replay reproduces them exactly:
-- the collector-local receipt instant (received_at is the observer's stamp when it
-- sent one), and the independent wall-clock stamp the receiver's UTC was compared
-- with, NULL when there was none. NULL on rows stored before these columns.
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS local_received_at TIMESTAMPTZ;
ALTER TABLE rf_samples ADD COLUMN IF NOT EXISTS wall_clock_stamp TIMESTAMPTZ;
-- Receiver solutions (telemetry 0x03), and then Septentrio ReceiverStatus
-- blocks, joined the kinds after the table first shipped. Widen an older inline
-- constraint in place; this is a no-op once the constraint already admits
-- 'receiver_status'. An older build's own block looks only for 'solution', which
-- the widened constraint still names, so it leaves this one alone.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'rf_samples'::regclass AND conname = 'rf_samples_kind_check'
          AND pg_get_constraintdef(oid) NOT LIKE '%receiver_status%'
    ) THEN
        ALTER TABLE rf_samples DROP CONSTRAINT rf_samples_kind_check;
        ALTER TABLE rf_samples ADD CONSTRAINT rf_samples_kind_check
            CHECK (kind IN ('reception', 'jamming', 'combined', 'solution', 'receiver_status'));
    END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_rf_samples_source_time
    ON rf_samples (source_id, kind, sample_time DESC);
CREATE INDEX IF NOT EXISTS idx_rf_samples_org_time
    ON rf_samples (organization_id, sample_time DESC);
ALTER TABLE rf_samples SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'organization_id,source_id,kind',
    timescaledb.compress_orderby = 'ts DESC'
);

-- Latest compact server-side received-power model per configured station. The
-- blob is versioned and carries its site/configuration fingerprint; changing
-- the antenna epoch makes an old model fail closed during restore.
--
-- Point state is keyed by the collector that learned it, like every receipt
-- table: collectors sharing a database each checkpoint and restore their own
-- stations, and two collectors configured for the same station (failover) no
-- longer overwrite each other's row every five minutes. Rows from before the
-- column belong to the default collector instance ('local').
CREATE TABLE IF NOT EXISTS reception_power_models (
    collector_instance_id TEXT NOT NULL DEFAULT 'local',
    source_id TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    model_id TEXT NOT NULL,
    data BYTEA NOT NULL,
    PRIMARY KEY (collector_instance_id, source_id)
);

-- Durable point state: each station's learned AGC baselines (docs/DEFENSE-PNT.md §2),
-- checkpointed every five minutes and at orderly shutdown and restored at startup, so
-- a restart does not repeat the ten-minute warm-up. epoch is the station's antenna
-- epoch (power_model_epoch); a checkpoint from another epoch is not restored.
-- Keyed by collector like reception_power_models above.
CREATE TABLE IF NOT EXISTS agc_baselines (
    collector_instance_id TEXT NOT NULL DEFAULT 'local',
    source_id TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    epoch TEXT NOT NULL,
    data JSONB NOT NULL,
    PRIMARY KEY (collector_instance_id, source_id)
);

-- Migration for point-state tables created with source_id alone as the key
-- (schemaVersion 3): add the collector column, then re-key the primary key to
-- (collector_instance_id, source_id). The guard is the single-column primary
-- key, so the block is a no-op once re-keyed and on a fresh install. The
-- upsert's ON CONFLICT names the two-column key, which is why the marker
-- bumps: an older binary's ON CONFLICT (source_id) has no matching constraint
-- after this and every one of its checkpoints would fail.
ALTER TABLE reception_power_models ADD COLUMN IF NOT EXISTS collector_instance_id TEXT NOT NULL DEFAULT 'local';
ALTER TABLE agc_baselines ADD COLUMN IF NOT EXISTS collector_instance_id TEXT NOT NULL DEFAULT 'local';
DO $$
DECLARE
    point_table TEXT;
    single_key  TEXT;
BEGIN
    FOREACH point_table IN ARRAY ARRAY['reception_power_models', 'agc_baselines'] LOOP
        SELECT conname INTO single_key FROM pg_constraint
         WHERE conrelid = point_table::regclass AND contype = 'p' AND array_length(conkey, 1) = 1;
        IF single_key IS NOT NULL THEN
            EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', point_table, single_key);
            EXECUTE format('ALTER TABLE %I ADD PRIMARY KEY (collector_instance_id, source_id)', point_table);
        END IF;
    END LOOP;
END $$;

-- Durable evidence for station integrity events (docs/proposals/STATION-ASSURANCE.md
-- §7, item 2.1). Raw samples expire with raw_retention while events are kept
-- forever, so when a station event confirms, the collector copies the bounded
-- window of that station's stored RF, receiver-solution and board samples here,
-- scoped to the event's audience. One event_evidence row per captured event,
-- keyed like the event's public identity; it exists even when the window held no
-- stored sample. Existing sealed bundles have no reconciliation schedule.
CREATE TABLE IF NOT EXISTS event_evidence (
    audience TEXT NOT NULL,
    audience_seq BIGINT NOT NULL,
    event_time TIMESTAMPTZ NOT NULL,
    collector_instance_id TEXT NOT NULL,
    source_id TEXT NOT NULL,
    window_start TIMESTAMPTZ NOT NULL,
    window_end TIMESTAMPTZ NOT NULL,
    captured_at TIMESTAMPTZ NOT NULL,
    rf_samples INTEGER NOT NULL,
    board_samples INTEGER NOT NULL,
    truncated BOOLEAN NOT NULL,
    PRIMARY KEY (audience, audience_seq)
);

ALTER TABLE event_evidence ADD COLUMN IF NOT EXISTS reconcile_until TIMESTAMPTZ;
ALTER TABLE event_evidence ADD COLUMN IF NOT EXISTS next_capture_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_evidence_reconcile
    ON event_evidence (collector_instance_id, next_capture_at) WHERE next_capture_at IS NOT NULL;

-- The copied samples: rf_samples and observer_samples share one column layout,
-- kept here with origin naming the source table. No retention policy, like events.
CREATE TABLE IF NOT EXISTS event_evidence_samples (
    audience TEXT NOT NULL,
    audience_seq BIGINT NOT NULL,
    event_time TIMESTAMPTZ NOT NULL,
    origin TEXT NOT NULL CHECK (origin IN ('rf', 'board')),
    ts TIMESTAMPTZ NOT NULL,
    received_at TIMESTAMPTZ NOT NULL,
    source_id TEXT NOT NULL,
    organization_id       TEXT   NOT NULL,
    enrollment_id         TEXT   NOT NULL,
    collector_instance_id TEXT   NOT NULL,
    collection_ids        TEXT[] NOT NULL,
    feed_grants           TEXT[] NOT NULL,
    declared_capabilities TEXT[] NOT NULL,
    provenance            TEXT   NOT NULL,
    credential_tier       TEXT   NOT NULL,
    credential_fingerprint TEXT  NOT NULL,
    attestation_tier      TEXT   NOT NULL,
    hardware_trust        TEXT   NOT NULL,
    manufacturer_authority_id TEXT,
    commissioning_fingerprint TEXT NOT NULL,
    operational_authority_id TEXT NOT NULL,
    authority_evidence JSONB NOT NULL,
    aggregate_use         TEXT   NOT NULL,
    station_metadata      TEXT   NOT NULL,
    event_visibility      TEXT   NOT NULL,
    raw_export            TEXT   NOT NULL,
    federation_peers      TEXT[] NOT NULL,
    publish_signals       TEXT[] NOT NULL,
    policy_revision       TEXT   NOT NULL,
    sample_time TIMESTAMPTZ,
    kind TEXT NOT NULL,
    raw BYTEA NOT NULL,
    data JSONB NOT NULL,
    decoder_ver TEXT,
    source_session TEXT,
    source_seq BIGINT,
    local_received_at TIMESTAMPTZ,
    wall_clock_stamp TIMESTAMPTZ
);
SELECT create_hypertable('event_evidence_samples', 'event_time',
    chunk_time_interval => INTERVAL '7 days', if_not_exists => TRUE);
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS hardware_trust        TEXT   NOT NULL DEFAULT 'none';
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS manufacturer_authority_id TEXT;
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS operational_authority_id TEXT NOT NULL DEFAULT '';
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS authority_evidence JSONB NOT NULL DEFAULT '{}';
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS commissioning_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS local_received_at TIMESTAMPTZ;
ALTER TABLE event_evidence_samples ADD COLUMN IF NOT EXISTS wall_clock_stamp TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_event_evidence_samples_event
    ON event_evidence_samples (audience, audience_seq, origin, received_at);
ALTER TABLE event_evidence_samples SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'audience,source_id',
    timescaledb.compress_orderby = 'audience_seq, origin, received_at'
);
