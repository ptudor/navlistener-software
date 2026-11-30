# NavListen control plane

`go/cmd/navcontrol` is the dedicated Go enrollment API. It owns the fresh
PostgreSQL enrollment schema, authority registrations, service history and
collector authorization views. It does not depend on Django or share a radio
application's device table. No prototype records or schemas are imported.

The boundaries are deliberate:

| Component | Responsibility |
|---|---|
| Factory CA Root, slot 5 | Sign permanent core attestations and commissioning records |
| Factory-role unit | Relay manufacturer batches to a Root; never sign them locally |
| Registered Issuing intermediate | Sign operational observer certificates; held by the project's Observer Factory, a Factory-role unit at the bench, never by a server |
| `navcontrol` | Validate controlled enrollment evidence, assign authority/policy, activate and revoke credentials |
| Collector | Authenticate the enrolled credential and exact issuer, verify session evidence, isolate audiences |

Root slot-0 CA keys are not manufacturer keys. Customer deployments run the same
firmware and wire formats. Names, key mappings, pairings and product policy are
configuration/control-plane data, not firmware branches.

## Authority registration

`navcontrol` and the collector read one reviewed authority file. The collector names
it with `authority_file`; `navcontrol` loads it with `-authorities`. The file holds
only the authority tables, so the control plane never reads the collector's
credentials or push TLS key and can run under its own account.
[COMMISSIONING.md §10](COMMISSIONING.md#10-collector-configuration) shows the TOML.
Each `[[operational_authority]]` registers an ID, enabled state, self-signed root
certificates, exact Issuing certificates and permitted manufacturer IDs. Issuing
certificates must be non-root CAs with `pathLen=0` and validate against those
roots. Dual-issued certificates carrying the same SPKI map to the same authority.

Each `[[manufacturer_authority]]` registers separate slot-5 public keys, registry
public keys, one registry/floor stream and explicit product/revision/RTC policies.
The full SPKI SHA-256 is the administrative key identity; short wire key IDs are
only record selectors. Issuing/manufacturer/registry keys cannot be assigned to
two authorities or reused across roles. The database reserves historical key
ownership even when an authority is disabled or removed from current config.

For example, NavListen A/B form one manufacturer authority. Customer C/D form
another, with separate policies even if both use product number 1. A customer's
operational authority may explicitly permit both manufacturers. An A/B board
then retains its A/B manufacturer while receiving customer-issued credentials.
There is no flat A/B/C/D manufacturer bundle and no authority discovery from a
device claim, registry payload, CA subject name or root-chain success alone.

Without authority tables the bootstrap config registers only the token-only
`local` operational authority. Bootstrap observer rows cannot assert manufacturer
provenance. Enroll hardware through `navcontrol`; use database authorization for
those stations. Software enrollment has SQL NULL manufacturer authority and
cannot gain hardware trust from its token or certificate.

## Run the API

Build without installing or starting a service:

```sh
cd go
go build -o build/navcontrol ./cmd/navcontrol
```

Start explicitly with the shared authority file, a private regular DSN file
(0600), and a high-entropy operator bearer token whose SHA-256 is supplied as
`-operator-token-sha256`. Keep the actual token in private operator tooling,
never a command example, source file or URL.

```sh
build/navcontrol -authorities /usr/local/etc/navlistener/authorities.toml \
  -dsn-file /usr/local/etc/navcontrol/control.dsn \
  -operator enrollment-operator \
  -operator-token-sha256 OPERATOR_TOKEN_SHA256
```

Add `-check` to validate the flags, authority file and DSN file and exit without
connecting; a service script runs it before starting the API under supervision.
The authority file must not be group- or world-writable. `navcontrol` does not
read the collector's `registry_state`; its own registry floor is the
`navl_registry_floors` table, enforced in each enrollment transaction.

The API binds loopback `127.0.0.1:5581` by default and refuses non-loopback binds.
Remote access requires an authenticated TLS reverse proxy. This initial API is
for a single trusted enrollment/service operator, not an end-user account or
self-enrollment service. Do not expose its bearer token to devices or customers.
At startup it upgrades the schema and synchronizes authority registrations.
Start the updated navcontrol before starting the updated collector so the
observer authorization view exposes both credential bindings.
Use a separate read-only database role for the collector, granting SELECT on
`navlistener_observer_authorization_v3` and `navlistener_read_authorization_v1`.
Database initialization and writes require only the control service's role.

## Controlled enrollment and certificate issuance

1. Read the typed board UID, product/revision and ATECC serial live at the
   controlled bench. Read back the permanent 72-byte attestation and complete
   252-byte commissioning record. Validate component expectations and the live
   identity checks in [the commissioning procedure](COMMISSIONING.md).
2. For hardware mTLS, run `commission csr` on the observer's USB console.
   Validate the CSR against the observed board ID and the provisioned ATECC slot-0 key.
   A copied record plus an arbitrary software CSR is not proof of hardware key
   custody. Record this controlled check in the private bench ledger; its stable
   reference is `hardware_validation` in the API request.
3. Give the same CSR to each of the two registered Observer Factories. Use
   `cactl sign` and its verified-result/retry procedure for each leaf.
   A single available issuer can also enroll a device. Each unit shows its request on its display
   and signs only after its SIGN button is pressed; no server holds or reaches a
   signing unit. Do not use a Root slot-5 key or add a file-based CA fallback.
   Store the public ceremony request/result with the bench entry so an
   interrupted issuance can be reconciled by exact retry.
4. POST the request to `/v1/enrollments/validate`, then `/v1/enrollments`, with
   `Authorization: Bearer <operator-token>`. Validation alone changes no database
   state. Activation returns an `enrollment_id` and a newly generated device token
   once. Only its digest is stored. Responses are `no-store`. If the activation
   response is lost (a client timeout or a reset after the commit), POST
   `{"observer_id":"..."}` to `/v1/enrollments/current`: it returns the
   `enrollment_id` the station currently names, whether it is active, and when it
   was created or revoked, and changes nothing. The token cannot be recovered;
   enroll a replacement naming that id as `replace_enrollment_id`.
5. Install the public leaves with `commission credentials` on the observer's USB console,
   reconnect, and confirm collector admission and the independently evaluated
   hardware evidence. Offline signature validation does not establish `trusted`;
   that requires the commissioned MCU's proof bound to the actual TLS session.

The API validates CSR proof of possession, exact sole DNS SAN, leaf/CSR SPKI
equality, P-256 for hardware operational keys, certificate validity/client usage
and the exact registered issuing SPKI. It does not open a serial device, generate
hardware keys, flash, burn eFuses or claim it can prove non-extractability remotely.
The GPS signs its TLS handshake with the enrolled ATECC key. The collector pins
each leaf fingerprint to its issuing key and records the pair used on each
session. Both leaves share the same observer, token, grants and revocation.
Each leaf expires independently. With two installed, the GPS tries the other
once on the same endpoint after TLS or admission failure and prefers the one
most recently admitted for the rest of the boot. Hardware commissioning evidence
and the MCU proof required for `trusted` remain independent of leaf selection.

Required request fields are `observer_id`, `operational_authority_id`,
`organization_id`, `collector_instance_id` and `feed_grants` (any of `ubx`, `rtcm` and
`sbf`; a P3 observer pushes `sbf`).
Hardware adds `manufacturer_authority_id`, `hardware_validation`, integer
`product`/`revision`, `board_uid_kind` and lowercase unseparated hex `board_uid`, `atecc_serial`,
`core_record` and `commissioning_record`. The observer ID is exactly lowercase
`board-<four-digit kind code>-<full lowercase UID hex>`. Software omits all hardware fields,
and its observer ID may not begin `board-` in any letter case: that namespace belongs to
hardware enrollment, and the database enforces it independently of the API. A database
created before the reservation refuses to upgrade while a software station holds such a
name, and names it; revoke that station and enroll it again under a name of its own.
For mTLS supply `csr_pem`, `certificate_pem` and, for a dual enrollment,
`alternate_certificate_pem`. Each certificate field contains one PEM leaf for
the same CSR, issued by a different registered key of the same operational
authority. Omit all three for bearer enrollment. The server record controls
organization and manufacturer identity.

Optional `collection_ids`, `declared_capabilities` and `publication` are
operator-controlled policy. Omitted publication is private, metadata hidden and
raw export denied. `publication` uses the same names as `[[push.observer]]`:
`aggregate_use`, `station_metadata`, `event_visibility`, `raw_export`,
`federation_peers`, `publish_signals` and `policy_revision`. Signal selectors in
`publish_signals` and `declared_capabilities` are `{"gnss_id":0,"sig_id":0}`.
Feed and audience grants do not come from ordinary device messages. Bodies are bounded to
64 KiB; unknown fields, duplicate JSON keys and trailing content are rejected.

## Policy changes

POST to `/v1/enrollments/policy` to change an active enrollment's policy without a
new device credential: `enrollment_id`, `feed_grants`, `collection_ids`,
`declared_capabilities` and `publication`, restated in full. The device keeps its
token and enrollment ID, so adding a station to a collection or changing its
publication needs no reprovisioning. `publication.policy_revision` must be one
this enrollment has never carried, not merely different from the current one:
collector receipts stamp the revision they were received under, so earlier
observations stay attributed to the earlier policy, and a revision that came
back would make its stamp span two policy intervals. The service history is the
record of what has been used. The previous snapshot is kept as a `policy`
service event. Organization, authorities,
evidence and credentials are not policy; changing them is a service transition.
Connected feeders are closed on their next authorization recheck and reconnect
under the new policy.

## Read credentials

Read credentials are deliberately separate from enrollment. Enrolling an observer
or knowing the operator API token does not grant access to historical or private
observations.

POST `{"principal_id":"...","audience_grants":["organization:..."],"revision":"..."}`
to `/v1/read-credentials`. Grants follow the collector's rules: at least one
private audience, none public or repeated. The response carries `principal_id`,
`token` and `token_sha256`; the token is returned only this once and only its
digest is stored. POST `{"token_sha256":"..."}` to `/v1/read-credentials/disable`
to withdraw one. A principal may hold more than one enabled credential, so a new
token can be issued and deployed before the old digest is disabled. Disabled rows
remain, so a digest is never reissued. Every change is recorded by digest in
`navl_read_credential_events` and notifies the collector.

A request the operator can correct, such as an unchanged `policy_revision`, a
public audience grant or evidence that does not verify, answers 422 with its
reason. A transaction the control plane could not complete (a serialization
failure or deadlock between concurrent requests, or a request cancelled before
it committed) answers 503 with `Retry-After`; retry the same request. Trust
material the control plane itself cannot read or verify (manufacturer keys, the
registry or its state file) also answers 503, naming the material and never its
path; the detail is in the navcontrol log. Other failures answer 409 without
detail.

## Service, revocation and receipts

Service enrollment names `replace_enrollment_id` explicitly. In one serializable
transaction the API validates the existing station, enforces identity uniqueness
and manufacturer registry floor, snapshots the new evidence/policy, revokes the
old credential, updates the current device and appends an operator service event.
The old enrollment ID remains required after revocation. Concurrent or stale
requests fail rather than silently replacing a more recent enrollment.

An operational key/authority/owner change preserves the permanent core and
manufacturer. An MCU change requires a different valid commissioning record
with strictly greater generation. The record's RTC fields are history: an RTC
replacement needs no new record, and a new generation may record the part now
fitted. ATECC replacement requires
`service_action: "replace_atecc"`, a stable `service_approval` ledger reference,
a changed ATECC serial, a newly signed core and a higher-generation commissioning
record. A replacement authority is permitted only with that new valid chain and
an allowed operational/manufacturer pairing; relabeling an existing core fails.

EEPROM/PCB replacement has a new board-derived observer ID. Revoke the old
enrollment and enroll the new identity separately; record administrative
continuity in the service ledger, never as an alternate observer-ID parser.

POST `{"enrollment_id":"..."}` to `/v1/enrollments/revoke` to withdraw a credential.
The view filters active credentials, expiry, enabled authorities and current
pairing policy. PostgreSQL NOTIFY invalidates collector caches; configured TTL
and session reconciliation bound withdrawal if notification is unavailable.

For physical replacement: revoke/stop the old session first when its binding is
compromised; record progress in the bench ledger; prepare/install the new signed
record, publish a higher-sequence current registry, activate the replacement and
reconnect. Do not keep both MCU/core bindings current. An interrupted transition
may lose hardware trust; restoration is a new generation, not rollback.

Enrollment history retains the exact core and commissioning bytes, full signer
and issuer pins, certificate, registry sequence/signer and policy snapshot.
Collector raw and board-sample rows independently retain receipt-time operational
and manufacturer authorities, commissioning fingerprint and signer evidence.
Service changes do not relabel history. Board and ATECC IDs are globally unique.
Recorded RTC models and EUI-64s are history and may repeat; an RTC moved to
another board is recorded on both. Metadata privacy still applies to all identifiers.

## Verification and release boundary

`make -C go check` covers Go/C/Python contract tests. Set
`NAVLISTENER_CONTROL_TEST_DSN` to a disposable PostgreSQL instance to run the
additional `go test ./internal/control` transaction tests; each creates and drops
only its own randomly named schema. Store integration tests additionally need
the documented TimescaleDB test instance. Synthetic A/B/C/D tests cover independent
keys, mixed allowed pairings, wrong-issuer/cross-manufacturer rejection, product
policies, registry streams/floors and service snapshots.

Portable no-RTC and model-only fixtures and open/trusted firmware builds are not
a physical basic-board qualification. Before first enrollment, a reviewed board
port must pass cold boot/time bootstrap, reconnect, interrupted commissioning,
live board UID/ATECC/MCU mismatch and actual MCU session-proof checks. A new model code
alone does not add a driver. No bench result is implied by host tests.

## Remote GPS certificate renewal

A commissioned hardware GPS checks for renewal on its authenticated GNF1 push
connection at startup and every five minutes while connected. NavControl asks
for a CSR 365 days before the earlier leaf expires, or one third of the
certificate lifetime before expiry for terms shorter than three years. The GPS
signs the CSR with its enrolled ATECC slot-0 key. An operator can start the
same exchange at any time. A disconnected GPS picks it up on reconnect.

Deploy NavControl first, enable the relay on the collector, then install the
renewal-capable GPS firmware while its existing credentials are valid. Both
service processes need access to the same local Unix socket. Give its directory
to the NavControl service account, set its group to a dedicated group shared
with the collector, and set directory mode 2750. Start NavControl with
`-renewal-socket /var/run/navcontrol/renewal.sock`. Configure the collector
with `renewal_socket = "/var/run/navcontrol/renewal.sock"` in
`[authorization]`, its existing database DSN and
`require_client_certificate = true` in `[push]`. The collector keeps its
read-only database grants. Existing GPS firmware continues streaming with
its current credentials.

### Request, approve and deliver

Set `NAVCONTROL_TOKEN_FILE` to the private operator token file (mode 0600).
The tool uses the loopback operator API by default. Set `NAVCONTROL_URL` to
the authenticated HTTPS operator endpoint for a remote bench. Supply a
station's enrolled observer ID as `OBSERVER`.

```sh
python3 tools/renew_observer.py start "$OBSERVER"
python3 tools/renew_observer.py list
python3 tools/renew_observer.py due
python3 tools/renew_observer.py status "$OBSERVER"
```

When the state is `pending`, inspect the observer, request ID, key fingerprint
and expiry. For a rehearsal that exercises upload only, cancel the request you started for the drill with
`python3 tools/renew_observer.py cancel "$OBSERVER" "$ID"` here. The installed
certificates continue working. A cancellation suppresses automatic retries for
24 hours. A new manual request can start immediately.

For a full renewal, approve the exact request and save its CSR. Review the
observer ID and key on each issuing unit. Sign the same CSR once with each
configured independent issuer. With Factory CA, the commands below save the
verified public results. Use the normal hardware approval once per issuer.
The operator can move a single serial adapter between the two commands.

```sh
python3 tools/renew_observer.py approve "$OBSERVER" "$ID" --csr-out "$ID.csr.pem"
cactl -port "$ISSUER_C_PORT" -root "$ROOT_BUNDLE" -subject "$OBSERVER" -kind observer \
  -csr "$ID.csr.pem" sign > "$ID.c.json"
cactl -port "$ISSUER_D_PORT" -root "$ROOT_BUNDLE" -subject "$OBSERVER" -kind observer \
  -csr "$ID.csr.pem" sign > "$ID.d.json"
python3 tools/renew_observer.py publish "$OBSERVER" "$ID" "$ID.c.json" "$ID.d.json"
python3 tools/renew_observer.py status "$OBSERVER"
```

The tool also accepts leaf PEM files. Keep each CA's signing receipt. If a
signing reply is lost, recover the original CA request using its recorded
request ID before initiating another signature. Repeating a publish with
the same results is safe. A leaf must fit within the selected issuing chain's
validity. Renew the intermediate chain in time, or select a shorter leaf term.

`offered` means the server has validated both leaves and accepts both
generations. The GPS atomically stages the new pair alongside the old pair.
The previous firmware can still read the installed credential record during a trial.
After the GPS authenticates to its collector with a new leaf and durably promotes
the pair, its next poll records `installed` and the fingerprint the collector
actually saw. Either new issuer can complete that exchange. An interrupted
delivery or restart resumes on reconnect. The token, slot key, enrollment ID,
feed grants and publication policy carry through renewal. Revoking the
enrollment withdraws both generations under the normal collector recheck bounds.

Use `list` for pending approvals and `due` for fleet expiry, including offline units. A station that remains
offline until every credential expires needs bench recovery. A station with
legacy firmware needs its firmware update before expiry. The standard GPS signing term is five calendar years.
