# ESP32-S3 provisioning contract

Whenever its complete operating configuration is absent, the custom observer
raises a WPA2 SoftAP named for the device. It can be set up over that network in
two ways, each with the password on the setup label:

1. the Station app, which joins the network and provisions the observer through
   [ESP-IDF Unified Provisioning][unified] with Security 2 (SRP6a
   authentication and key exchange, then AES-GCM); or
2. the browser form at `http://192.168.4.1/`.

Both are available at the same time, on the same web server, and commit the
same validated `netcfg` record before the observer reboots into station mode.
Bluetooth is off in the S3 image ([BLE transport](#ble-transport)).

Both also accept an **optional WireGuard profile**, which carries the GNF1/TLS
session inside a tunnel to the collector whenever the peer is up and falls back
to the public collector endpoint otherwise
([WireGuard profile](#wireguard-profile)).

## Collector sharing

Open **Sharing** in the browser or **Share with the collector** in the
Station app. Pick a preset or use **Custom** to adjust individual switches. A checked
switch allows that field when available. The selection applies after reboot.

| Choice | What the observer sends |
| --- | --- |
| **Full** (default) | The existing feed for the installed receiver |
| **Limited** | Satellite broadcasts, station health, signal strength, satellite angles, pseudorange residuals and environmental readings. Receiver coordinates, raw pseudoranges and carrier phase stay off the collector |
| **Custom** | The fields you select, plus satellite broadcasts and basic station health |

**Limited** keeps pressure, temperature and humidity available. Turn off
**Satellite azimuth and elevation** or **Pseudorange residuals** independently
if those fields are sensitive. Angles, residuals, timing and visibility can
help infer a location. These choices do not anonymize the observer. Check
which measurements and transfers are permitted before connecting. The
station ID and connection address remain visible to the collector.

The optional [LAN recorder](../README.md#record-native-receiver-data-on-the-lan)
is independent and off by default. When explicitly enabled, it receives native
receiver data including coordinates and raw measurements, even under Limited.
Keep it off where local access is restricted. Local processing, the display
and local diagnostics continue to work.

### Receiver differences

- The UBX upload carries broadcast words and processed receiver telemetry.
  Enabling raw measurements does not start a new RAWX upload. Turning off
  position removes the position and velocity block while retaining separate
  receiver clock and status blocks.
- On the P3, one native measurement block carries pseudoranges, carrier phase
  and C/N0. It requires **all three** permissions. If any is off, the observer
  sends only the permitted tracking information, with whole-degree angles
  from visibility samples within five seconds. Restricted feeds also omit
  receiver setup, extra measurements and other unreviewed diagnostic blocks.
- Disabling position also removes the access point identifier and local
  addresses from collector diagnostics. Disabling signal strength omits C/N0
  samples and power reports. Disabling environmental sensors omits weather,
  motion and sensor temperature readings. Receiver and power supply health
  remain independent.

### Changing or verifying the selection

Firmware upgrades preserve the selection. Earlier configurations retain
Full. To change it, have the site Wi-Fi credentials ready, use
[Wi-Fi recovery](#wi-fi-recovery) and open **Sharing** before saving.
Recovery retires the local recorder permission and keeps the upload
selection. An older setup client leaves that selection in place. Erasing
the entire configuration store loses it.

The serial boot log reports Full, Limited or Custom and a hexadecimal mask.
With an updated collector the private board diagnostics also show the choice.
The setting controls future ESP32 uploads. It does not remove existing data,
alter an independently configured station survey or set publication permissions.
Update the collector first so it understands partial satellite reports.
An older collector discards those reports and cannot show the selection.

## Device name and setup credential

The setup SoftAP's SSID is:

```text
navfeeder-XXYYZZ
```

`XXYYZZ` is the final three bytes of the Wi-Fi SoftAP MAC in uppercase hex. The
Security 2 username is the same string, and a BLE build advertises it too.

On an Open board's first setup boot, firmware creates a random 12-character password from
an alphabet that omits visually ambiguous characters. It stores the name,
username, and password as a versioned CRC-protected record at
`nvf_setup/credential_v1`. Later setup boots load that record. A malformed
record fails closed instead of silently creating a password that disagrees
with the label.

The password is deliberately random, not derived from the MAC address. It is
all of the following:

- the SoftAP WPA2 password;
- the Security 2 password (`pop`) used by the app; and
- the device's physical setup recovery secret.

Wi-Fi recovery preserves `nvf_setup`, so the label and any stored app credential
continue to work. Never erase the complete NVS partition on locked hardware.

Development builds print the persistent setup credential on every setup boot,
including an ordinary reboot while unprovisioned and the eight-second
configuration reset. `NVF_SETUP_CONSOLE_PASSWORD` defaults on. A repeated label
is prefixed `DEVELOPMENT SETUP LABEL`; first creation uses:

```text
NEW SETUP LABEL — print and attach before deployment: WIFI:T:WPA;S:...;;
```

On Open hardware disabling `NVF_SETUP_CONSOLE_PASSWORD` leaves only the first
creation line. Locked observers suppress both lines. On a locked board with
no credential the AP stays off until an attended USB installation. The
[locked setup procedure](LOCKED-OBSERVERS.md#4-recoverable-setup-and-the-device-key)
saves the password privately before sending it, verifies its storage, and
describes recovery and replacement. The switch never changes eFuses.

For an Open unit, capture the first-creation line. For both profiles, print
and verify the QR label and attach
it inside the enclosure or another physically controlled recovery location
before the observer leaves the bench. The label should also print the device
name and password as text so setup does not depend on a phone that reads QR
codes. `tools/provisioning_label.py` validates a captured line and can invoke
`qrencode` or Swift on macOS to create the QR SVG.

The QR content is a Wi-Fi network QR. The Station app reads the device name and
password from it, and a phone camera offers to join the network:

```text
WIFI:T:WPA;S:navfeeder-A1B2C3;P:FakePass2345;;
```

Neither the device name nor the password alphabet contains a character that
form escapes. A BLE build prints Espressif's provisioning schema instead:

```json
{"ver":"v1","name":"navfeeder-A1B2C3","username":"navfeeder-A1B2C3","pop":"FakePass2345","transport":"ble"}
```

The real password is secret. Do not put a real payload in source control, shared
CI/build logs, issue trackers, or release artifacts. The attended workflow below
keeps its local capture in private files ignored by Git.

## Open development cable workflow

From the `esp32` directory, keep the S3 connected through its native USB console
and run:

```sh
export IDF_PATH=/path/to/esp-idf
PORT=/dev/cu.usbmodemXXXX make first-boot-flash
```

The target builds, flashes, and monitors the S3. Each run creates a unique
mode-0700 capture directory under `build/s3`, with mode-0600 files inside, so a
later board cannot overwrite an earlier credential. On a blank NVS partition,
keep monitoring until `NEW SETUP LABEL` appears, then leave the monitor with
**Ctrl-]**. The target extracts the line and validates it with
`tools/provisioning_label.py`. If `qrencode` is installed, it also creates a
private QR SVG. Print the QR and text device name/password before deployment.
Set `FIRST_BOOT_DIR=/new/private/path` to select a new capture directory; an
existing path is rejected.

`first-boot-flash` never erases NVS. If no label line appears, a credential
may already exist. Development builds with password logging enabled can
reprint it on return to setup. A whole-NVS erase on Open hardware destroys
identity history and the setup secret and requires a new label.

## Wi-Fi recovery

On firmware 36 and later, let the S3 start normally. Hold **BOOT** until
the green row flashes or the display prompts you to release, about eight
seconds. Release to forget the site Wi-Fi and restart setup. A longer hold
has the same effect. The observer keeps its collector address, station ID,
enrollment token, WireGuard profile, sharing selection and setup password.
Authorize the LAN recorder again only if the new network is trusted.

On firmware 37 and later, an operator with an enclosed station can use
[`commission reset-wifi <mcu_mac> WIFI-ONLY`](COMMISSIONING.md#collector-enrollment)
on native USB. It retains the same enrollment and restarts setup. Allow for
loss of queued samples in RAM. Firmware 36 requires the physical button.

**Check the installed firmware before using BOOT.** Earlier versions can
erase the token. On those versions, update first or have a replacement
token available. The separate
[`commission erase-enrollment` command](COMMISSIONING.md#collector-enrollment)
removes the token.

## Browser setup

Join `navfeeder-XXYYZZ` with the password printed on the label (or scan its QR),
then open `http://192.168.4.1/`. On an enrolled observer enter the local
2.4 GHz network name and password. Review **Sharing** and choose
**Save & restart**. Stay on the setup network while the observer joins
Wi-Fi and obtains an address. This can take 15 seconds. If it fails, check
the credentials and retry. The phone may briefly disconnect when the
observer changes channels. This check does not verify collector access.

For a new enrollment the form also asks for the token. **Collector** defaults
to `in.intsat.net` on port `5580`. Change it before entering a token if using
another collector. For a saved enrollment the destination is read-only and
the browser never receives the saved token or private tunnel keys.

- An observer **without** a commissioning record needs one: the name its
  enrollment token was issued for.
- A **commissioned** observer names itself. It connects as the observer ID its
  record names, `board-<kind>-<serial>`
  ([board identity](../../docs/BOARD-IDENTITY.md)), because a collector accepts
  its hardware evidence only under that name. The form shows that ID in place of
  the station field and refuses a submitted one, so a typed name can never
  displace the record's. Saving also drops a station stored before the board was
  commissioned.

A commissioned observer that still holds a station provisioned before it was
commissioned ignores it and logs a warning at boot. If the token was issued
for the old name, use USB service to replace the enrollment.

On an `NVF_WIREGUARD` build open **Collector → WireGuard** to paste the
per-device [WireGuard profile](#wireguard-profile). A new enrollment defaults
to direct TLS. A saved profile stays in place unless you replace it or uncheck
**Keep saved WireGuard profile** and leave the box empty. The portal validates the
complete record, saves it atomically, then reboots. Update-key pairing remains
available only through this protected setup AP.

The ZED/X20 starts its Ethernet DHCP client during setup and after provisioning.
Plugging in a cable is enough to request a lease. After USB enrollment,
join the protected setup AP and open the browser portal. Check the fixed
station ID and collector. If the portal still asks for a token, stop and
check the station ID and service receipt. For Ethernet only, leave
**Add Wi-Fi as a backup** unchecked. For wireless service, select it and
enter the network details. Review sharing and select **Save & restart**.
This activates the stored enrollment for forwarding.

On the MAX the form shows the stored mains frequency for the thermocouple
(60 or 50 Hz) and the motion profile (surface or aerial).
They are saved to the `nvf_sensor` namespace before the network record,
survive the configuration-reset gesture, and are set only through this form; the
app's endpoints do not carry them. The app always verifies a Wi-Fi network
before it saves, so a wired-only observer is set up through this form.

One per-unit setting is not on the form. The ZED/X20's receiver has a mode for its
internal LNAs that depends on the antenna the unit is installed with: `rf lna` on
the USB console reports it and `rf lna low` or `rf lna normal` sets it, in setup or
in service ([The ZED-X20P's LNA mode](../README.md#the-zed-x20ps-lna-mode)). It is
kept in the `nvf_rx` namespace and survives the configuration-reset gesture too.

Setup runs only while the observer is unprovisioned. Treat the label as
physical setup access; setup never removes the need for a valid collector
enrollment token.

## WireGuard profile

The optional WireGuard profile carries the GNF1/TLS session inside a tunnel to
the collector whenever the peer session is up, and falls back to the public
collector endpoint otherwise, so the tunnel is an uplink upgrade and never a
single point of failure. The tunnel is IPv4-only. Only the collector's tunnel
address is routed through it; SNTP, OTA downloads and DNS keep the ordinary
uplink. The first handshake waits for a plausible wall clock, because a
WireGuard handshake carries a timestamp the peer rejects if it is not newer than
the last it accepted from that key.

The collector operator runs a WireGuard peer and issues one profile per
observer. Generate the observer's keypair, add the observer as a peer on the
server with its tunnel address as a `/32`, and hand the operator a wg-quick(8)
`.conf` whose `[Peer]` `AllowedIPs` is the collector's tunnel address as a
single `/32`:

```ini
[Interface]
PrivateKey = <observer private key>
Address = 10.77.0.12/24

[Peer]
PublicKey = <collector public key>
Endpoint = wg.collector.invalid:51820
AllowedIPs = 10.77.0.1/32
PersistentKeepalive = 25
```

The browser form and the Station app parse exactly this format: one
`[Interface]` and one `[Peer]`, an IPv4 `Address`, an `Endpoint` of `host:port`
(IPv4 or DNS), and `AllowedIPs` naming the collector's single `/32`. wg-quick
host-side keys (`ListenPort`, `DNS`, `MTU`, `Table`, `PreUp`, and the like) are
accepted and ignored; any other key, a second section, or an IPv6 literal is
refused. Treat the profile as a secret: it contains the observer's private key.

## Station app setup

On an enrolled observer with `nav-enrollment-v1`, Station shows the saved
collector and station as read-only. Check the destination, select the site
Wi-Fi, review sharing and save. The token stays on the board. A saved tunnel
stays in place unless the app supplies a replacement. First enrollment still
requires a token, even on a commissioned board that already has a name.
For an earlier app or firmware without this capability, use the browser on
firmware 36 or later to reuse the enrollment without entering its token.

The app uses Espressif's [`ESPProvision` Swift package][ios] with its SoftAP
transport and Security 2. The observer serves Unified Provisioning's endpoints
(`proto-ver`, `prov-session`, `prov-config`, `prov-scan`, `prov-ctrl`) and the
custom ones below as HTTP POSTs on the browser form's server at
`http://192.168.4.1/`. The app should:

1. scan the physical QR (or take the device name and password as typed);
2. create the ESPProvision SoftAP device with the device name and the label
   password as the network passphrase. It joins the setup network through
   `NEHotspotConfiguration`, which iOS asks the operator to allow, and so needs
   the Hotspot Configuration entitlement and local-network access;
3. read `proto-ver`, then establish the Security 2 session with the device name
   as username and the label password as `pop`;
4. require the `navfeeder` app capability `nav-config-v1` (and check for the
   optional `nav-tunnel-v1` capability before offering a WireGuard profile);
5. if the device advertises `nav-identity-v1`, ask the `nav-identity` endpoint
   whether the observer is commissioned, and if it is, show its name instead of
   asking for a station ID;
6. if `nav-enrollment-v1` is present, query the saved enrollment as described
   below. Send the matching reuse request or new collector settings to
   `nav-config`;
7. if the operator supplied a WireGuard profile and the device advertised
   `nav-tunnel-v1`, send it to the `nav-tunnel` endpoint;
8. use the standard provisioning API to scan for and submit the Wi-Fi SSID and
   password; and
9. wait for Wi-Fi verification and the observer reboot.

Firmware disables provisioning auto-stop, so the `nav-config`, `nav-tunnel` and
Wi-Fi steps may arrive in any order. Sending `nav-config` (then `nav-tunnel`)
before Wi-Fi gives the clearest error handling, because the record is saved only
once Wi-Fi has verified: a profile that arrives after that save is rejected with
status 5 rather than silently dropped. Firmware saves only after it has a valid
custom request and ESP-IDF has successfully connected with the submitted Wi-Fi
credentials. Failed Wi-Fi authentication leaves the encrypted session available
for another attempt.

To verify Wi-Fi the observer joins the submitted network as a station, a second
after replying, and its SoftAP moves to that network's channel. The phone may
drop off the setup network for a moment. The session survives a new connection,
because the observer identifies it by a cookie that ESPProvision returns.

Store a remembered setup password in the iOS Keychain with a
device-only accessibility class. The physical label remains the recovery
source after app removal, phone replacement, or Keychain loss. Treat QR
possession as physical setup access. Setup runs only while the observer is
unprovisioned, and neither path removes the need for a valid collector
enrollment token.

A label with the ESP Provisioning BLE payload (JSON, `"transport":"ble"`) comes
from a [BLE build](#ble-transport); the app then uses ESPProvision's BLE
transport with the same sequence.

## `nav-config` endpoint

Endpoint name: `nav-config`

Maximum request size: 233 bytes, which also fits the Security 2 BLE transport limit.

For a retained enrollment, a client supporting `nav-enrollment-v1` sends exactly
13 bytes. These are ASCII `NVF3`, the selected withholding mask, then the
nonzero eight-byte big-endian generation from the encrypted `NVE1` response.
This frame carries no destination or credentials. The observer checks the
generation against its stored enrollment before accepting it and again at
save, after Wi-Fi verification. If the enrollment changed or was erased,
reconnect and check it again. Never retry with a different frame type.

For first enrollment and older clients, use the following contract.

The observer advertises `nav-sharing-v1-XX` with the current two-digit
hexadecimal withholding mask. A supporting client uses `NVF2` only with that
capability. A legacy client uses `NVF1` and leaves the selection unchanged.
Older firmware rejects `NVF2`. Never retry a restricted request as `NVF1`.

The request is a byte string. Integer fields are unsigned and big-endian.
String fields contain printable ASCII bytes (`0x20` through `0x7e`) without a
terminating NUL.

| Offset | Size | Value |
| --- | ---: | --- |
| 0 | 4 | ASCII `NVF1` or `NVF2` |
| 4 | 1 | Zero in `NVF1`, withheld categories in `NVF2` |
| 5 | 2 | Collector TCP port, 1–65535 |
| 7 | 1 | Collector host length, 1–63 |
| 8 | 1 | Station ID length, 0–32; see below |
| 9 | 1 | Enrollment token length, 1–128 |
| 10 | variable | Collector host bytes |
| next | variable | Station ID bytes |
| next | variable | Enrollment token bytes |

In `NVF2`, bits 0 through 6 withhold position, geometry, residuals,
pseudorange, phase, signal strength and environmental readings respectively.
Bit 7 is reserved and must be zero. Full is `0x00` and Limited is `0x19`.
The browser submits `sharing=1` and one `shareN=1` for each enabled category.
Unchecked categories are withheld.

The frame must end exactly after the token. Unknown flags, control bytes,
length mismatch, an empty host or token, and invalid ports are rejected. The
endpoint cannot set the development-only `insecure` flag.

The station ID follows the rule under [Browser setup](#browser-setup): an
observer without a commissioning record needs one, and an empty station ID is
rejected; a commissioned observer names itself, and a non-empty station ID is
rejected.

The five-byte response is ASCII `NVR1` followed by one status byte:

| Status | Meaning |
| ---: | --- |
| 0 | Custom settings accepted; waiting for verified Wi-Fi |
| 1 | Complete configuration saved; reboot scheduled |
| 2 | Invalid request |
| 3 | NVS save failed; retry is allowed |
| 4 | Configuration saved, but task creation failed; power-cycle the observer |

The endpoint response may be status 0 even though the later standard Wi-Fi
operation completes the save and reboots the observer. A disconnect shortly
after Wi-Fi success is therefore expected. On reconnect, the app should confirm
that the observer appears as an enrolled station rather than assuming success
from the disconnect alone.

## `nav-identity` endpoint

Endpoint name: `nav-identity`. Advertised by the `nav-identity-v1` capability.
Like every custom endpoint it answers only inside the Security 2 session, so the
observer's name reaches a holder of the device label, not anyone in radio range
or on the setup network.

The identity request is exactly the four ASCII bytes `NVI1`. The response
is `NVI1`, one length byte, and that many
bytes of printable ASCII:

| Length | Meaning |
| ---: | --- |
| 0 | No commissioning record: send a station ID in `nav-config` |
| 1–75 | The commissioned observer ID: send an empty station ID, and confirm the observer at the collector under this name |

The app accepts only a canonical `board-<four hex>-<hex>` name and treats
anything else as an invalid response. A board reads its commissioning record at
boot, so a record installed at the bench names the observer from its next boot.

### Saved enrollment

The additional capability `nav-enrollment-v1` requires both identity and
sharing support. Send exactly `NVE1` to `nav-identity` inside Security 2.
The answer starts with `NVE1` and an eight-byte big-endian generation. Zero
ends the answer and means no retained enrollment is available. Otherwise
the remaining bytes are the saved withholding mask, two-byte big-endian port,
one-byte host length, one-byte station length, then the host and station
as printable ASCII. An empty station is valid only when `NVI1` provided the
commissioned name. The response excludes tokens and tunnel keys. A failed
or malformed query stops setup.

## `nav-tunnel` endpoint

Endpoint name: `nav-tunnel`. Present only on a build with `NVF_WIREGUARD`, which
advertises the `nav-tunnel-v1` capability. An app must check that capability
before sending; a build without it has no such endpoint.

The profile is described under [WireGuard profile](#wireguard-profile).

Maximum request size: 178 bytes, which also fits the Security 2 BLE transport limit.
Integer fields are unsigned and big-endian. The keys are the raw 32-byte values,
not base64. An all-zero preshared key means none. The endpoint host is printable
ASCII (`0x20`–`0x7e`, restricted to a DNS name or IPv4 literal) with no NUL.

| Offset | Size | Value |
| --- | ---: | --- |
| 0 | 4 | ASCII `NVT1` |
| 4 | 1 | Flags; must be zero |
| 5 | 32 | Interface private key |
| 37 | 32 | Peer public key |
| 69 | 32 | Peer preshared key (all zero = none) |
| 101 | 4 | This observer's tunnel address (IPv4) |
| 105 | 1 | Address prefix length, 1–32 |
| 106 | 4 | Collector's tunnel address (IPv4), the sole AllowedIPs /32 |
| 110 | 2 | Endpoint UDP port, 1–65535 |
| 112 | 2 | Persistent keepalive seconds, 0 = off |
| 114 | 1 | Endpoint host length, 1–63 |
| 115 | variable | Endpoint host bytes |

The frame must end exactly after the host. Unknown flags, a zero key, an
address equal to the collector, an out-of-range prefix or port, a non-printable
host, and any length mismatch are rejected. The five-byte response is ASCII
`NVR1` followed by the same status byte as `nav-config`, plus one value specific
to this endpoint:

| Status | Meaning |
| ---: | --- |
| 0 | Profile accepted; waiting for verified Wi-Fi |
| 2 | Invalid request |
| 3 | NVS save failed; retry is allowed |
| 5 | Configuration already saved; the profile was not applied |

Status 5 means Wi-Fi verification completed the save before the profile
arrived. The app must send the profile before Wi-Fi; on status 5 it should
reset the device and provision again, tunnel first.

## BLE transport

An image built with `NVF_BLE_PROVISIONING` runs the Station app's provisioning
over Bluetooth Low Energy instead of the setup network, with the same Security 2
session and endpoints. The SoftAP and browser form still run, and the setup
label is the ESP Provisioning BLE payload. The S3 image leaves Bluetooth off,
because the BLE stack does not fit beside the SoftAP in internal RAM.

Measured on the universal image in October 2026: with stock settings, Wi-Fi
initialization left 72 KB of internal heap, starting BLE provisioning exhausted
it, the SoftAP failed to allocate its beacon, and the board reset in a loop.
With NimBLE trimmed to one peripheral connection and two controller activities,
and Wi-Fi's IRAM optimizations turned off to free 18 KB more, BLE provisioning
started and took 67 KB, leaving 12 KB free at the setup low point and 28 KB
once setup was idle, before any app session. Without Bluetooth, and with app
provisioning on the SoftAP's web server, the image keeps 65 KB at the low point
and 79 KB idle.

Two ways to make room for BLE were set aside. Placing Wi-Fi and lwIP packet
buffers in PSRAM would put the setup form's plaintext submissions there, while
this board keeps secrets and ordinary allocations in internal RAM. Running the
Bluetooth controller from flash disturbs Bluetooth during flash erases, which
provisioning performs when it saves. BLE would therefore need internal RAM freed
elsewhere, or setup that does not run BLE and the SoftAP together.

`NVF_BLE_PROVISIONING` requires NimBLE with `WIFI_PROV_BLE_SEC_CONN`. The build
refuses Bluetooth enabled without it: that is an `sdkconfig` generated before
the S3 image turned Bluetooth off. Start such a build directory afresh.

## Physical label and flash protection

The setup secret is visible on the physical label by design. Production flash
encryption, Secure Boot, and NVS encryption still protect collector, Wi-Fi,
update, and identity material against flash extraction and modification. Their
production transition is specified in [SOFTWARE-UPDATES.md](SOFTWARE-UPDATES.md#production-esp32-security);
this repository's current development/service profile does not burn those
irreversible eFuses.

[unified]: https://docs.espressif.com/projects/esp-idf/en/latest/esp32s3/api-reference/provisioning/provisioning.html
[ios]: https://github.com/espressif/esp-idf-provisioning-ios
