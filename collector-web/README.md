# Collector dashboard

This Vue 3 application is the public status view at `https://in.intsat.net/in/`.
It is a static export: Apache serves the generated HTML, CSS, JavaScript, fonts,
and language catalogs directly, while the browser reads live public data from
the collector's existing `/gnss/api/v2/` endpoints.

The overview opens with the live coverage map. A complete analysis view is
exported at `/in/map/`, with a localized map page beside every locale overview.
The collector supplies coverage data through its API and does not serve page
content.

### Private interference view

Open `/in/#interference` with an active same-origin Grafana session. The
browser queries Prometheus through Grafana. Public collector data supplies
display names when available. The static export contains no credentials.

The receiver selector shows the session and the age of the most recent live
receiver observation separately. A warning appears above it on disconnect or
after 120 seconds without fresh observations, even during an authenticated
replay. A missing timestamp shows as unknown. For a desktop warning without
an open dashboard, see the [macOS monitor](../tools/uplink-watch/README.md).

The current cards show the latest fresh readings. A canceled RF band means
the receiver reports mitigation. The lamp reflects the device's attention
policy. NAV-STATUS and SEC-SIG have separate reporting rates and warning
counts, so a clear report on one cannot hide a warning on the other.
Receiver warnings alone do not establish spoofing.

The timeline uses changes in report counters between scrapes. Gaps indicate
insufficient data. A warning can clear between refreshes and still appear
in the last day of activity. Reviewing it only affects this browser and
cannot dismiss a current warning.

**Network and outage buffer** shows the collector session separately from
the board's last path and queue samples. Compare AP codes across stations
to spot a shared radio. The code is a truncated hash and can collide.
Counts on the left cover changes received during the selected window.
Counts on the right cover the current boot. Delayed increments appear at
recovery. The first report after a restart establishes a new baseline.
The reserve estimate divides free bytes and free record slots by their
respective input rates, then uses the shorter time. A second check-in is
required. A reboot loses the volatile buffer.

**Signal and connection history** groups reports by UTC second, using the
highest severity within each second. The warning duration excludes seconds
with only successful cancellation. Gaps have no assumed state. For sparse
receivers, the sampled duration covers only the seconds actually observed.
State changes include recovery and follow detector debounce rules.

**Receiver security history** shows the latest UBX-SEC-SIGLOG snapshot.
Each row is one receiver event. The estimated UTC is the observation time
minus the reported event age. An empty log confirms that the receiver
answered with zero events. A missing report leaves its history unknown.

Choose a longer signal history window to inspect earlier log versions.
Repeated polls with unchanged contents share one entry in the selector.
The latest log can contain events older than the window. A receiver restart
clears the onboard log. In Grafana, set the dashboard's range end to inspect
the snapshot available at that time. Both views use private Prometheus
samples and can miss changes between scrapes.

### Satellite status

The satellite table shows health and reception age for each signal. Health
filters match any signal on a satellite, so a satellite can appear in more than
one category. GPS L5's expected pre-operational health flag has its own category;
the original broadcast health remains in the details and the API is unchanged.
Additional accuracy alerts, broadcast-week mismatches, and no-accuracy-prediction
indices keep that signal in the other-flags category.

Galileo uses the collector's derived SIS status, not SHS alone. Dummy navigation,
SHS, DVS and SISA are presented with their defined precedence: Healthy,
Marginal, Extended Operations Mode, Unhealthy or an inconsistent broadcast
combination. EOM has its own category because it is a usable reduced-accuracy
operating state, not an unhealthy signal.

A signal the collector has received but whose broadcast health it has not
decoded is presented as `Reception only`, in every constellation, with a note
explaining the term. The collector serves `health_code=0` for such a row: a
signal with no decoder here (BeiDou B2I, or a BeiDou GEO's D2 message), a
Septentrio page the collector does not decode (an I/NAV page built from both
bands), or a row whose health words have not arrived yet, such as a Galileo
E5a/E5b row with incomplete SHS/DVS/SISA evidence. The details show the raw
report as `Not decoded` and the API is
unchanged. It is the collector's limit, not a flag on the satellite, so it has a
neutral tone and no summary count. A decoded health value or an additional flag
always takes precedence.

The High Accuracy Service section appears once the collector's `has` feed carries the
service, which needs a public station that receives Galileo E6. It shows the status the
satellites broadcast, when the last message was decoded, which satellites are relaying it
and which send dummy pages, and the corrections in a table that opens on request. A set of
corrections is shown only inside the validity it was broadcast with, and the page ages the
snapshot itself, so a clock set valid for a minute can leave the table between two refreshes.
After five minutes without an E6 page the status reads as silence, not as the last status
heard. The section reports the broadcast: it applies no correction and makes no accuracy
claim. Its feed is fetched with the others but is not part of the page's status line,
because a collector that hears no E6 has not failed to update.

A Galileo satellite heard on E6 also gains an `E6` signal row. E6-B carries the service,
not its own satellite's health, and no Galileo message carries a health for E6, so the
row is not called `Reception only`: that term is for health the collector has yet to
decode. The row is named for what the satellite is sending, taken from the `has` feed's
list of satellites heard in the last five minutes: `Relaying HAS` (or `HAS in test`,
`HAS: do not use`, by the status its pages carry) or `Dummy pages`. A satellite not in
that list, or any E6 row while the `has` feed is unavailable, reads `HAS signal`. None of
these is a health state. They form their own category, outside the health filters and the
flag counts, and the detail card says no health is broadcast for E6. The `svs` feed is
unchanged: the row is still served with `health_code=0`.

The QZSS L1S section appears once the collector's `l1s` feed carries a message, which
needs a public station that receives L1S while a QZSS satellite is in its sky. It shows
which satellites are relaying, the satellites the augmentation service covers, the
monitoring stations sending corrections, and the disaster and crisis reports relayed in
the last day by category, priority, type and time of issue. Each JMA report opens to its
decoded content, including the places and warnings named in the broadcast. A separate
table shows DCX tests, alerts, updates and all-clear messages with their provider,
instructions and target areas. Idle transmissions only update relay status. The corrections open on
request, one row per monitoring station. Each part of the augmentation set is shown only
inside the validity period of its message, and the page ages the snapshot itself. The
reports are information of the QZSS DC Report service, whose terms ask that its Disclaimer
of Liability and Additional Terms of Use be shown wherever the reports are passed on: the
feed carries both texts and the section shows them, and it withholds the reports from a
feed that lacks either. Like the High Accuracy Service's, this feed is not part of the
page's status line.

A QZSS satellite heard on L1S gains an `L1S` signal row, named the same way as an E6 row
because L1S carries no health of the signal itself: `Relaying L1S`, `L1S in test` for the
minute after the satellite announces a test, or `L1S signal` when it is not among the
satellites heard in the last five minutes. A BeiDou satellite's `B1C` row is an ordinary
decoded row, with health from the B1C message.

OSNMA is displayed only as protocol-data observation on Galileo E1-B. The
collector does not yet verify the TESLA root, chain keys or navigation-data tags,
so the dashboard never labels the current `osnma`/`osnma_data_status` evidence as
authenticated. A recent all-zero field means that satellite is not distributing;
it does not rule out cross-authentication by another Galileo satellite.

`GPS_L5_SERVICE_STATUS` in `src/model.js` records the presentation policy, source,
and review date. Review the [GPS.gov CNAV service status](https://www.gps.gov/civil-navigation-cnav-message)
and update the policy when L5 becomes operational. This annotation does not infer
navigation accuracy or the cause of an individual unhealthy broadcast.

The export writes real directories for the source English page and four English
regional placeholders. Apache retains ordinary 404 behavior because there is no
single-page fallback. Replace a placeholder catalog in `src/i18n/locales/` when
translated copy is ready; every build checks its keys against `en.json`.

```sh
npm ci
gmake build
gmake deploy-dry SSH_CONF=/path/to/config SSH_KEY=/path/to/key
gmake deploy SSH_CONF=/path/to/config SSH_KEY=/path/to/key
```

Deployment requires a clean `main` whose exact commit is present on `origin`.
The preview inspects the destination and reports directory or permission
changes before simulating the file transfer. Only `deploy` prepares the directory.
The build is published under `/usr/local/www/navlistener/in/`; `/gnss/` remains
the separately proxied collector API.
