-- NavListen control plane v1. This is a fresh schema, with no prototype import.
CREATE TABLE IF NOT EXISTS navl_authorities (
    kind text NOT NULL CHECK (kind IN ('operational','manufacturer')),
    id text NOT NULL, enabled boolean NOT NULL, configuration jsonb NOT NULL,
    PRIMARY KEY(kind,id)
);
CREATE TABLE IF NOT EXISTS navl_authority_keys (
    spki text PRIMARY KEY CHECK (spki ~ '^[0-9a-f]{64}$'),
    kind text NOT NULL, authority_id text NOT NULL,
    role text NOT NULL CHECK(role IN ('issuing','manufacturer','registry')),
    FOREIGN KEY(kind,authority_id) REFERENCES navl_authorities(kind,id)
);
CREATE TABLE IF NOT EXISTS navl_authority_pairings (
    operational_authority_id text NOT NULL, manufacturer_authority_id text NOT NULL,
    PRIMARY KEY(operational_authority_id,manufacturer_authority_id)
);
CREATE TABLE IF NOT EXISTS navl_registry_floors (
    manufacturer_authority_id text PRIMARY KEY,
    sequence numeric(20,0) NOT NULL CHECK(sequence > 0)
);
CREATE TABLE IF NOT EXISTS navl_devices (
    observer_id text PRIMARY KEY,
    manufacturer_authority_id text,
    board_uid text CHECK(board_uid ~ '^[0-9a-f]+$'),
    board_uid_kind text,
    UNIQUE(board_uid_kind,board_uid),
    CHECK ((board_uid IS NULL) = (board_uid_kind IS NULL)),
    atecc_serial text UNIQUE CHECK(atecc_serial ~ '^[0-9a-f]{18}$'),
    -- The RTC the commissioning record describes: history, not identity.
    rtc_eui64 text CHECK(rtc_eui64 ~ '^[0-9a-f]{16}$'),
    rtc_model_id integer NOT NULL DEFAULT 0 CHECK(rtc_model_id BETWEEN 0 AND 65535),
    hardware_product integer NOT NULL DEFAULT 0 CHECK(hardware_product BETWEEN 0 AND 65535),
    hardware_revision integer NOT NULL DEFAULT 0 CHECK(hardware_revision BETWEEN 0 AND 65535),
    core_record bytea, core_attestation_fingerprint text NOT NULL DEFAULT '',
    core_signer_spki text NOT NULL DEFAULT '',
    commissioning_record bytea, commissioning_generation bigint NOT NULL DEFAULT 0,
    commissioning_signer_spki text NOT NULL DEFAULT '',
    current_enrollment_id text NOT NULL,
    CHECK ((manufacturer_authority_id IS NULL) = (board_uid IS NULL)),
    CHECK ((board_uid IS NULL) = (atecc_serial IS NULL)),
    CONSTRAINT navl_devices_uid_v4_kind CHECK
        (board_uid_kind IN ('serial128','st_uid128')),
    CONSTRAINT navl_devices_uid_v4_length CHECK
        (length(board_uid)=32 OR board_uid_kind IS NULL),
    CONSTRAINT navl_devices_uid_v4_evidence CHECK
        ((board_uid IS NULL AND core_record IS NULL AND commissioning_record IS NULL
          AND rtc_eui64 IS NULL AND rtc_model_id=0)
         OR (board_uid IS NOT NULL AND observer_id='board-' || CASE board_uid_kind
             WHEN 'serial128' THEN '0003' WHEN 'st_uid128' THEN '0004' END || '-' || board_uid
             AND core_record IS NOT NULL AND octet_length(core_record)=72
             AND commissioning_record IS NOT NULL AND octet_length(commissioning_record)=252)),
    -- Board names belong to boards: a software station may not take one, in any case.
    CONSTRAINT navl_devices_board_namespace CHECK
        (board_uid IS NOT NULL OR lower(left(observer_id, 6)) <> 'board-')
);
-- Upgrade typed identity constraints in existing v1-v3 databases atomically.
-- v1 used PostgreSQL's unnamed check names; v2 and v3 named them. v3 named the kinds
-- after esp_hardware_discovery. v4 accepts only 128-bit factory serials: a board
-- identity is never 64 bits, so a database that still holds one stops here rather
-- than keeping or silently dropping it. Wire codes and observer IDs are unchanged.
DO $upgrade$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='navl_devices'::regclass
                   AND conname='navl_devices_uid_v4_kind') THEN
        IF EXISTS (SELECT 1 FROM navl_devices WHERE board_uid_kind IN ('eui64','microchip_eui64')) THEN
            RAISE EXCEPTION 'navl_devices holds 64-bit board identities, which are not supported: %',
                (SELECT string_agg(observer_id, ', ') FROM navl_devices
                 WHERE board_uid_kind IN ('eui64','microchip_eui64'))
                USING HINT = 'Every board identity is a 128-bit factory serial. Remove these devices and their enrollments before upgrading.';
        END IF;
        ALTER TABLE navl_devices
            DROP CONSTRAINT IF EXISTS navl_devices_board_uid_kind_check,
            DROP CONSTRAINT IF EXISTS navl_devices_check1,
            DROP CONSTRAINT IF EXISTS navl_devices_check4,
            DROP CONSTRAINT IF EXISTS navl_devices_uid_v2_kind,
            DROP CONSTRAINT IF EXISTS navl_devices_uid_v2_length,
            DROP CONSTRAINT IF EXISTS navl_devices_uid_v2_evidence,
            DROP CONSTRAINT IF EXISTS navl_devices_uid_v3_kind,
            DROP CONSTRAINT IF EXISTS navl_devices_uid_v3_length,
            DROP CONSTRAINT IF EXISTS navl_devices_uid_v3_evidence;
        UPDATE navl_devices SET board_uid_kind = 'serial128' WHERE board_uid_kind = 'microchip_cs128';
        ALTER TABLE navl_devices
            ADD CONSTRAINT navl_devices_uid_v4_kind CHECK
                (board_uid_kind IN ('serial128','st_uid128')),
            ADD CONSTRAINT navl_devices_uid_v4_length CHECK
                (length(board_uid)=32 OR board_uid_kind IS NULL),
            ADD CONSTRAINT navl_devices_uid_v4_evidence CHECK
                ((board_uid IS NULL AND core_record IS NULL AND commissioning_record IS NULL
                  AND rtc_eui64 IS NULL AND rtc_model_id=0)
                 OR (board_uid IS NOT NULL AND observer_id='board-' || CASE board_uid_kind
                     WHEN 'serial128' THEN '0003' WHEN 'st_uid128' THEN '0004' END || '-' || board_uid
                     AND core_record IS NOT NULL AND octet_length(core_record)=72
                     AND commissioning_record IS NOT NULL AND octet_length(commissioning_record)=252));
    END IF;
END $upgrade$;
-- Reserve the board namespace in a database created before it was reserved. A
-- software station already holding a board name stops the upgrade and is named:
-- revoke it and enroll it again under a name of its own.
DO $namespace$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='navl_devices'::regclass
                   AND conname='navl_devices_board_namespace') THEN
        IF EXISTS (SELECT 1 FROM navl_devices
                   WHERE board_uid IS NULL AND lower(left(observer_id, 6)) = 'board-') THEN
            RAISE EXCEPTION 'software stations hold names reserved for boards: %',
                (SELECT string_agg(observer_id, ', ') FROM navl_devices
                 WHERE board_uid IS NULL AND lower(left(observer_id, 6)) = 'board-')
                USING HINT = 'Observer ids beginning "board-" are derived from a board''s factory serial. Revoke these stations and enroll them under other names before upgrading.';
        END IF;
        ALTER TABLE navl_devices ADD CONSTRAINT navl_devices_board_namespace CHECK
            (board_uid IS NOT NULL OR lower(left(observer_id, 6)) <> 'board-');
    END IF;
END $namespace$;
-- The recorded RTC is not part of a board's identity. An RTC moved to another
-- board is recorded there too, so its factory serial need not be unique.
ALTER TABLE navl_devices DROP CONSTRAINT IF EXISTS navl_devices_rtc_eui64_key;

CREATE TABLE IF NOT EXISTS navl_enrollments (
    id text PRIMARY KEY,
    observer_id text NOT NULL REFERENCES navl_devices(observer_id),
    operational_authority_id text NOT NULL,
    manufacturer_authority_id text,
    organization_id text NOT NULL, collector_instance_id text NOT NULL,
    token_sha256 text NOT NULL UNIQUE CHECK(token_sha256 ~ '^[0-9a-f]{64}$'),
    issuer_spki text NOT NULL DEFAULT '',
    credential_fingerprint text NOT NULL DEFAULT '',
    credential_tier text NOT NULL CHECK(credential_tier IN ('token','software_mtls','hardware_mtls')),
    certificate_pem text NOT NULL DEFAULT '', certificate_expires timestamptz,
    attestation_tier text NOT NULL CHECK(attestation_tier IN ('none','verified_v1_core')),
    snapshot jsonb NOT NULL,
    core_record bytea, commissioning_record bytea,
    registry_sequence numeric(20,0) NOT NULL CHECK(registry_sequence >= 0),
    registry_signer_spki text NOT NULL,
    feed_grants text[] NOT NULL,
    collection_ids text[] NOT NULL DEFAULT '{}',
    declared_capabilities text[] NOT NULL DEFAULT '{}',
    aggregate_use text NOT NULL, station_metadata text NOT NULL,
    event_visibility text NOT NULL, raw_export text NOT NULL,
    federation_peers text[] NOT NULL DEFAULT '{}', publish_signals text[] NOT NULL DEFAULT '{}',
    policy_revision text NOT NULL,
    active boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(), revoked_at timestamptz
);
CREATE UNIQUE INDEX IF NOT EXISTS navl_current_enrollment ON navl_enrollments(observer_id) WHERE active;
ALTER TABLE navl_enrollments ADD COLUMN IF NOT EXISTS alternate_issuer_spki text NOT NULL DEFAULT '';
ALTER TABLE navl_enrollments ADD COLUMN IF NOT EXISTS alternate_credential_fingerprint text NOT NULL DEFAULT '';
ALTER TABLE navl_enrollments ADD COLUMN IF NOT EXISTS alternate_certificate_pem text NOT NULL DEFAULT '';
ALTER TABLE navl_enrollments ADD COLUMN IF NOT EXISTS alternate_certificate_expires timestamptz;
CREATE TABLE IF NOT EXISTS navl_service_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    observer_id text NOT NULL, enrollment_id text NOT NULL,
    kind text NOT NULL, operator_id text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(), detail jsonb NOT NULL
);
-- Read credentials are administered separately from observer enrollment. No
-- observer or operator API bearer token implicitly grants historical reads.
CREATE TABLE IF NOT EXISTS navl_read_credentials (
    token_sha256 text PRIMARY KEY CHECK(token_sha256 ~ '^[0-9a-f]{64}$'),
    principal_id text NOT NULL, audience_grants text[] NOT NULL,
    revision text NOT NULL, enabled boolean NOT NULL DEFAULT false
);
-- Every read-credential change made through the operator API, by digest only.
CREATE TABLE IF NOT EXISTS navl_read_credential_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    token_sha256 text NOT NULL, principal_id text NOT NULL,
    kind text NOT NULL CHECK(kind IN ('create','disable')), operator_id text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(), detail jsonb NOT NULL
);
CREATE OR REPLACE VIEW navlistener_read_authorization_v1 AS
SELECT token_sha256,principal_id,audience_grants,revision,enabled FROM navl_read_credentials;
CREATE OR REPLACE VIEW navlistener_observer_authorization_v3 AS
SELECT e.token_sha256, e.observer_id, e.organization_id, e.id AS enrollment_id,
 e.collector_instance_id, e.operational_authority_id, e.manufacturer_authority_id,
 CASE WHEN e.certificate_expires <= now() THEN e.alternate_issuer_spki ELSE e.issuer_spki END AS issuer_spki,
 e.snapshot->>'CoreSignerSPKI' AS core_signer_spki,
 e.snapshot->>'CoreAttestationFingerprint' AS core_attestation_fingerprint,
 (e.snapshot->>'HardwareProduct')::integer AS hardware_product,
 (e.snapshot->>'HardwareRevision')::integer AS hardware_revision,
 e.collection_ids, e.feed_grants, e.declared_capabilities,
 e.credential_tier, CASE WHEN e.certificate_expires <= now() THEN e.alternate_credential_fingerprint ELSE e.credential_fingerprint END AS credential_fingerprint, e.attestation_tier,
 e.aggregate_use, e.station_metadata, e.event_visibility, e.raw_export,
 e.federation_peers, e.publish_signals, e.policy_revision, true AS enabled,
 CASE WHEN e.certificate_expires > now() AND e.alternate_certificate_expires > now()
      THEN e.alternate_issuer_spki ELSE '' END AS alternate_issuer_spki,
 CASE WHEN e.certificate_expires > now() AND e.alternate_certificate_expires > now()
      THEN e.alternate_credential_fingerprint ELSE '' END AS alternate_credential_fingerprint
FROM navl_enrollments e
JOIN navl_authorities o ON o.kind='operational' AND o.id=e.operational_authority_id AND o.enabled
LEFT JOIN navl_authorities m ON m.kind='manufacturer' AND m.id=e.manufacturer_authority_id
WHERE e.active AND (e.certificate_expires IS NULL OR e.certificate_expires > now() OR e.alternate_certificate_expires > now())
 AND (e.manufacturer_authority_id IS NULL OR (m.enabled AND EXISTS (
 SELECT 1 FROM navl_authority_pairings p WHERE p.operational_authority_id=e.operational_authority_id
 AND p.manufacturer_authority_id=e.manufacturer_authority_id)));

-- One operator decision and one immutable CSR per renewal. Keep the previous
-- exact leaf/issuer bindings until a new credential authenticates after storage.
CREATE TABLE IF NOT EXISTS navl_renewals (
    sequence bigint GENERATED ALWAYS AS IDENTITY,
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{32}$'),
    enrollment_id text NOT NULL REFERENCES navl_enrollments(id),
    state text NOT NULL CHECK (state IN ('requested','pending','approved','offered','installed','canceled')),
    requested_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
    changed_at timestamptz NOT NULL DEFAULT now(), csr_pem text NOT NULL DEFAULT '',
    approved_by text NOT NULL DEFAULT '', confirmed_fingerprint text NOT NULL DEFAULT '',
    prior_expires timestamptz, prior_alt_expires timestamptz,
    prior_fingerprint text NOT NULL DEFAULT '', prior_issuer text NOT NULL DEFAULT '',
    prior_alt_fingerprint text NOT NULL DEFAULT '', prior_alt_issuer text NOT NULL DEFAULT '',
    certificate_pem text NOT NULL DEFAULT '', alternate_certificate_pem text NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS navl_open_renewal ON navl_renewals(enrollment_id)
 WHERE state IN ('requested','pending','approved','offered');
CREATE INDEX IF NOT EXISTS navl_renewal_history ON navl_renewals(enrollment_id,sequence DESC);
