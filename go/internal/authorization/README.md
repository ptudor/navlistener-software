# `internal/authorization` — control-plane authorization cache

The production collector reads a stable, read-only SQL contract owned by
[`navcontrol`](../../../docs/CONTROL-PLANE.md), not application tables on its ingest
hot path. `navlistener_observer_authorization_v3` has one enabled row per
active enrollment and exposes:

```text
token_sha256, observer_id, organization_id, enrollment_id, collector_instance_id,
operational_authority_id, manufacturer_authority_id, issuer_spki, core_signer_spki,
core_attestation_fingerprint, hardware_product, hardware_revision,
collection_ids[], feed_grants[], declared_capabilities[], credential_tier, credential_fingerprint,
attestation_tier, aggregate_use, station_metadata, event_visibility, raw_export,
federation_peers[], publish_signals[], policy_revision, enabled,
alternate_issuer_spki, alternate_credential_fingerprint
```

Each nonempty credential fingerprint and the token digest use lowercase SHA-256 hex.
The two additional columns are empty for a single credential. When the first
leaf expires, the view returns the still-valid second leaf in the primary
columns. A revoked enrollment or one with all its leaves expired returns no row. The view
must already intersect enabled device, active enrollment/credential, current memberships,
feed grants, and effective owner-narrowed policy. Duplicate active rows fail closed.

Manufacturer authority is SQL NULL for software observers. Hardware enrollment
retains its manufacturer independently of session trust and operational authority.
The verified Issuing SPKI must map exactly to the operational authority, and that
authority must explicitly permit the manufacturer pairing. A trusted root alone
does not authorize an enrollment. New schema only: no prototype view fallback.

The cache key contains only the token digest plus presented station/feed. PostgreSQL
`NOTIFY navlistener_authorization_changed` clears positive and negative entries immediately;
the configured TTL remains the revocation bound if the listener is disconnected. Lookup or
row-validation failure denies the connection. There is no config fallback when database
authorization is enabled.

`navlistener_read_authorization_v1` is the corresponding read contract:

```text
token_sha256, principal_id, audience_grants[], revision, enabled
```

Each `audience_grants` entry is canonical `operator:<instance>`,
`organization:<organization>`, or `collection:<collection>`. Public needs no credential and is
rejected as a stored private grant. Duplicate rows, malformed audiences, and empty grant sets
fail closed. The same cache TTL, generation-safe invalidation, and digest-only key discipline
apply to read credentials.

A verdict and a failure to verify are kept apart. `VerifyAuthorization` and
`ReconcileObserver` return an error wrapping `ErrUnavailable` when the control plane could
not answer — a transport failure, a timeout, a malformed row, a lookup that raced an
invalidation — and `ok=false` with a nil error only for the control plane's own denial. A
handshake that cannot verify is denied. A live session whose periodic recheck cannot verify
keeps the authority the control plane last confirmed until that confirmation is older than
the revocation bound (cache TTL plus recheck interval), and only then is withdrawn; a
revocation the control plane answers still closes the session at the next recheck.

Retained push contributors are also reconciled while disconnected. The push server retains
only credential digests, with a ceiling of 1,024 observer policy identities and eight
credential/feed pairs per current policy. New admissions beyond those ceilings fail closed;
existing unresolved policy evidence is not evicted to make room. Every configured recheck
interval, up to 16 workers bypass the authorization cache under one five-second sweep
budget, querying only policies the control plane has not confirmed within the cache TTL
(an admission, a live recheck or an earlier sweep each count) and at most 1,024
credential/feed pairs per sweep, least recently confirmed first, so a larger retained fleet
is covered round-robin. A changed or denied identity advances the ingest policy generation
and enqueues an ordered audience reset, independent of another device connection. The
offline withdrawal bound for a fleet within one sweep's cap is the cache TTL plus the recheck
interval plus five seconds and ordered decoder-drain latency; a larger fleet adds one recheck
interval per further 1,024 pairs. A check the control plane could not answer, or that the
sweep budget cut off, changes nothing for that contributor: it is counted
(`navlistener_push_authorization_unavailable_total{path="sweep"}`), logged once per sweep,
and is first in line for the next sweep. Raw history keeps its immutable receipt-time
context. A process restart starts a new derived history epoch. Normal shutdown cancels and
joins reconciliation before closing ingest.
