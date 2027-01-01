export const target = 30
const elapsed = (at, now) =>
  Number.isFinite(at) && at > 0 && at <= now + 2 ? Math.max(0, now - at) : null

// A negotiated report may arrive before DATA. It establishes neither a new
// observation nor the end of an interruption. Legacy delivery_time includes
// live observations only and cannot describe the latency of a replay.
export function point(r, at) {
  const age = elapsed(r.delivery_epoch == null ? r.delivery_time : r.delivery_observed, at)
  const receipt = elapsed(r.delivery_receipt, at)
  const report = elapsed(r.delivery_report, at)
  const network = elapsed(r.network_time, at)
  const buffer = elapsed(r.buffer_time, at)
  const board = report != null && report < 75
  // Prior firmware checks in every five minutes on two independent
  // schedules. Match the collector's expiry and keep each sample together.
  const freshNetwork = network != null && network < 660 && (report == null || network < report)
  const resource = buffer != null && buffer < 660 && (report == null || buffer < report) && (!freshNetwork || buffer < network)
  const queueAt = board ? r.delivery_report : resource ? r.buffer_time : freshNetwork ? r.network_time : null
  const load = board ? r.delivery_load : resource ? r.buffer_fraction : freshNetwork ? r.queue_fraction : null
  const records = board ? r.delivery_records : resource ? r.buffer_records : freshNetwork ? r.queue_records : null
  const drops = board ? r.delivery_drops : resource ? r.buffer_drops : freshNetwork ? r.net_drops : null
  const advancing = receipt != null && receipt < target
  const delay = advancing ? r.delivery_delay : null
  const quiet = receipt ?? age
  const status = r.connected === 0 || (quiet != null && quiet >= 120) ? 'Interrupted'
    : age == null ? 'Unknown' : age < target ? 'Live'
      : advancing && r.delivery_peak_delay > delay + 3 && r.delivery_start > 0 && !r.delivery_end
        ? 'Catching up' : 'Delayed'
  return {
    at, age, receipt, delay, status, report, records, drops, load, queueAt, epoch: r.delivery_epoch,
    ap: freshNetwork ? r.wifi_ap : null, channel: freshNetwork ? r.wifi_channel : null,
    start: r.delivery_start, end: r.delivery_end, peak: r.delivery_peak_delay, maxQueue: r.delivery_peak_records,
    // A session by itself says nothing about availability. Disconnected
    // observations count as unavailable even during the initial grace period.
    live: r.connected === 0 ? false : age == null ? null : age < target,
  }
}

export function sequenceCoverage(r) {
  const { delivery_received: got, delivery_expected: total } = r
  if (!Number.isSafeInteger(got) || !Number.isSafeInteger(total) || got < 1 || got > total) return null
  return { got, total, gaps: total - got, ratio: got / total }
}

const higher = (a, b) => b == null ? a : a == null ? b : Math.max(a, b)

// Reconstruct only bracketed episodes. A missing scrape or new sequence
// baseline cuts the interval. A retained peak can also reveal a full
// interruption and recovery between adjacent scrapes.
export function summarize(bins) {
  const series = bins.map(({ readings, at }) => {
    const p = point(readings, at)
    // The latest sample is useful on the card. On the timeline never
    // extend it through minutes without a fresh queue measurement.
    if (p.queueAt == null || p.at - p.queueAt >= 75) p.records = p.load = null
    return p
  })
  let previous, event, known = 0, live = 0
  const events = []
  for (const p of series) {
    if (p.live != null) known++
    if (p.live) live++
    if (p.live == null || p.epoch !== previous?.epoch) {
      if (event) event.uncertain = true
      event = previous = null
      if (p.live == null) continue
    }
    const crossed = p.end && previous && p.end > previous.at && p.end <= p.at && p.start != null
    if (!event && (!p.live || crossed)) {
      event = {
        start: crossed ? p.start : previous?.at ?? p.at, partial: !previous,
        legacy: p.epoch == null, ap: previous?.ap, channel: previous?.channel, baseline: previous?.drops,
      }
      events.push(event)
    }
    if (event) {
      if (!p.live) event.age = higher(event.age, p.age)
      event.delay = higher(event.delay, p.delay)
      if (p.queueAt != null && p.queueAt > event.start) {
        event.queue = higher(event.queue, p.records)
        event.load = higher(event.load, p.load)
      }
      const matches = p.start != null && p.start <= p.at && (!p.end || p.end > event.start)
      if (matches) {
        event.delay = higher(event.delay, p.peak)
        event.queue = higher(event.queue, p.maxQueue)
      }
      if (event.baseline != null && p.drops != null && p.drops >= event.baseline && p.epoch != null && p.queueAt > event.start)
        event.drops = p.drops - event.baseline
      if (event.ap != null && p.ap != null && event.ap !== p.ap) event.apChanged = true
      if (event.channel != null && p.channel != null && p.channel !== event.channel) event.newChannel = p.channel
      if (p.live) {
        event.end = matches && p.end >= event.start && p.end <= p.at ? p.end : p.at
        event = null
      }
    }
    previous = p
  }
  return { series, events: events.reverse(), known, live }
}

// Draw disconnected paths. Missing diagnostics are never zero-valued samples.
export function trace(series, field, floor) {
  const values = series.map((p) => p[field])
  const peak = values.reduce(higher, null)
  const cap = Math.max(floor, peak || 0)
  let path = '', connected = false
  values.forEach((v, i) => {
    if (!Number.isFinite(v)) { connected = false; return }
    const x = (1000 * i / Math.max(1, values.length - 1)).toFixed(2)
    const y = (48 - 44 * v / cap).toFixed(2)
    if (i && series[i].epoch !== series[i - 1].epoch) connected = false
    path += (connected ? 'L' : 'M') + x + ' ' + y + (connected ? '' : 'h0.01')
    connected = true
  })
  return { path, cap, peak }
}
