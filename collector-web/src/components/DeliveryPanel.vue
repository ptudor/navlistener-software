<script setup>
import { computed, ref } from 'vue'
import { point, sequenceCoverage, summarize, target, trace } from '../delivery.js'
import { utcTime } from '../interference.js'

const props = defineProps({ active: Object, bins: Array, now: Number })
const at = ref(null)
const current = computed(() => point(props.active, props.now))
const stats = computed(() => summarize(props.bins))
const sequence = computed(() => sequenceCoverage(props.active))
const series = computed(() => stats.value.series)
const focus = computed(() => series.value[at.value ?? series.value.length - 1])
const fixed = (v, digits = 0) => Number.isFinite(v) ? v.toLocaleString('en-US', { maximumFractionDigits: digits }) : '—'
const pct = v => !Number.isFinite(v) ? '—' : v < 1 && v > 0.9999 ? '>99.99%' : fixed(100 * v, 2) + '%'
const span = v => !Number.isFinite(v) ? '—' : v < 1 ? fixed(v * 1000) + ' ms'
  : v < 60 ? Math.floor(v) + ' s' : v < 3600 ? Math.floor(v / 60) + 'm ' + Math.floor(v % 60) + 's'
    : Math.floor(v / 3600) + 'h ' + Math.floor(v / 60 % 60) + 'm'
const stamp = v => new Date(v * 1000).toISOString().slice(5, 19).replace('T', ' ')
const rows = computed(() => [
  ['age', 'Observation age', span, 'var(--galileo)', target],
  ['delay', 'Arrival delay', span, 'var(--gps)', target],
  ['records', 'Queued records', fixed, 'var(--accent)', 10],
  ['load', 'Buffer used', pct, 'var(--glonass)', 1],
].map(([key, label, format, color, floor]) => ({
  key, label, format, color, ...trace(series.value, key, floor),
})))
function move(e) {
  const rect = e.currentTarget.getBoundingClientRect()
  at.value = Math.round(Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width)) * (series.value.length - 1))
}
</script>

<template>
  <section class="rf-box delivery" aria-labelledby="delivery-title">
    <header>
      <h2 id="delivery-title">Delivery</h2>
      <strong :class="current.status.toLowerCase().replace(' ', '-')">{{ current.status }}</strong>
      <slot />
    </header>
    <div class="stats">
      <div>
        Observation age
        <b>{{ span(current.age) }}</b>
        <span v-if="current.receipt != null">Received {{ span(current.receipt) }} ago</span>
        <span v-else>Receipt time unavailable</span>
      </div>
      <div>
        Real-time availability
        <b>{{ pct(stats.live / stats.known) }}</b>
        {{ fixed(stats.known) }} of {{ fixed(series.length) }} samples known
      </div>
      <div>
        Sequence completeness
        <b>{{ sequence ? pct(sequence.ratio) : '—' }}</b>
        <template v-if="sequence">
          {{ fixed(sequence.got) }} of {{ fixed(sequence.total) }} records
          <span v-if="sequence.gaps"> · {{ fixed(sequence.gaps) }} missing so far</span>
          <span v-else-if="current.status !== 'Live'"> · pending recovery</span>
        </template>
        <span v-else>Awaiting a comparable span</span>
      </div>
      <div>
        Buffer used
        <b>{{ pct(current.load) }}</b>
        {{ fixed(current.records) }} queued · {{ fixed(current.drops) }} dropped this boot
        <div v-if="current.queueAt != null">Sampled {{ span(now - current.queueAt) }} ago</div>
      </div>
    </div>
    <p>
      Availability counts known samples with observations under {{ target }} seconds old and no disconnection.
      Completeness counts unique records from the first through the highest sequence seen in this session
      since collector startup. Unsent records beyond that range are still unknown.
    </p>

    <div v-if="focus" class="plot">
      <div class="time">
        <span>{{ stamp(series[0].at) }}</span>
        <b>{{ utcTime(focus.at) }} UTC · {{ focus.status }}</b>
        <span>{{ stamp(series.at(-1).at) }}</span>
      </div>
      <div v-for="row in rows" :key="row.key" class="strip">
        <div>{{ row.label }}<b>{{ row.format(focus[row.key]) }}</b></div>
        <svg viewBox="0 0 1000 52" preserveAspectRatio="none" aria-hidden="true"
          @pointermove="move" @pointerdown="move" @pointerleave="at = null">
          <path v-if="row.path" :d="row.path" :stroke="row.color" />
          <line v-if="at != null" :x1="1000 * at / (series.length - 1)" y1="0"
            :x2="1000 * at / (series.length - 1)" y2="52" />
        </svg>
        <div class="scale">{{ row.path ? row.format(row.cap) : 'No data' }}<br />0</div>
      </div>
      <input aria-label="Inspect delivery history in UTC" type="range" min="0"
        :max="series.length - 1" :value="at ?? series.length - 1"
        :aria-valuetext="stamp(focus.at) + ' UTC, ' + focus.status + ', observation age ' + span(focus.age)"
        @input="at = Number($event.target.value)" @blur="at = null" />
      <p>Arrival delay compares station time with collector receipt. Older history only measures age since the last live observation. Gaps mean no recent measurement. Clock error can affect both time charts.</p>
    </div>
    <div v-if="current.report != null" class="device">
      <b>Station report · {{ span(current.report) }} ago</b>
      <span>Oldest unacknowledged {{ span(active.delivery_oldest) }} · boot peak {{ span(active.delivery_peak_age) }}</span>
      <span>Time since ACK advanced {{ span(active.delivery_ack_age) }}</span>
      <span v-if="active.delivery_replies != null">
        Gateway replies {{ active.delivery_replies }}/6 · {{ span(active.delivery_probe_age) }} before report
      </span>
      <span v-if="active.delivery_active || active.delivery_active_drops">
        Backlog open {{ span(active.delivery_active) }} · {{ fixed(active.delivery_active_drops) }} dropped
      </span>
      <span v-if="active.delivery_end_age != null">
        Last backlog lasted {{ span(active.delivery_duration) }} · {{ fixed(active.delivery_last_drops) }} dropped
        · cleared {{ span(active.delivery_end_age) }} before report
      </span>
    </div>
    <details v-if="stats.events.length" open>
      <summary>Delivery interruptions and delays · {{ stats.events.length }}</summary>
      <div class="events">
        <div v-for="e in stats.events" :key="e.start" class="event">
          <b>{{ e.partial ? 'By ' : '' }}{{ stamp(e.start) }} UTC</b>
          <span v-if="e.end">Live by {{ utcTime(e.end) }} UTC · {{ e.partial ? 'at least ' : 'about ' }}{{ span(e.end - e.start) }}</span>
          <span v-else>{{ e.uncertain ? 'Coverage ended' : 'Recovery pending' }}</span>
          <span v-if="e.legacy">Age of last live observation up to {{ span(e.age) }} · older collector</span>
          <span v-else>Peak age {{ span(e.age) }} · peak arrival delay {{ span(e.delay) }}</span>
          <span v-if="e.queue != null || e.load != null">Highest sampled queue {{ fixed(e.queue) }} · {{ pct(e.load) }} used</span>
          <span v-else>No queue sample during interval</span>
          <span v-if="e.drops != null">{{ fixed(e.drops) }} dropped between reports</span>
          <span v-if="e.apChanged || e.newChannel">{{ e.apChanged ? 'Access point changed' : 'Wi-Fi channel changed' }}
            <template v-if="e.newChannel"> · channel {{ e.channel }} → {{ e.newChannel }}</template>
          </span>
        </div>
      </div>
      <p>Times and peaks reflect observed samples. A dash means insufficient evidence. Link changes alone cannot establish the cause.</p>
    </details>
  </section>
</template>

<style scoped>
header, .time, .event, .device { display: flex; align-items: center; flex-wrap: wrap; gap: 6px 16px }
header strong { margin-right: auto; color: var(--muted) }
header .live { color: var(--gps) }
header .delayed, header .catching-up { color: var(--warning) }
header .interrupted { color: var(--error) }
.stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 180px), 1fr)); gap: 12px; margin-top: 16px }
.stats, .plot, .device, .event, p { font-size: 12px; color: var(--muted); font-variant-numeric: tabular-nums }
.stats b, .strip b { display: block; color: var(--text); font-weight: 600 }
.stats b { font-size: 21px; margin: 3px 0 }
.plot, .device, details { margin-top: 14px; padding-top: 12px; border-top: 1px solid var(--line) }
.time { justify-content: space-between; font: 11px var(--mono); margin-bottom: 8px }
.time b, .event b, .device b { color: var(--text) }
.strip { display: grid; grid-template-columns: 118px 1fr 66px; gap: 8px; align-items: center; margin: 5px 0 }
.strip b { font: 13px var(--mono) }
.scale { text-align: right; font: 11px/2 var(--mono) }
svg { display: block; width: 100%; height: 48px; background: var(--deep); cursor: crosshair; touch-action: pan-y }
path, line { fill: none; stroke-width: 1.8; vector-effect: non-scaling-stroke; stroke-linecap: round }
line { stroke: var(--text); stroke-width: 1 }
input { margin: 0 74px 0 126px; width: calc(100% - 200px); accent-color: var(--accent) }
summary { color: var(--accent-hover); cursor: pointer }
.events { max-height: 220px; overflow: auto }
.event { padding: 9px 0; border-bottom: 1px solid var(--soft-line) }
@media (max-width: 580px) {
  .time b { order: -1; flex-basis: 100% }
  .strip { grid-template-columns: 80px 1fr 47px; gap: 4px }
  .scale, .time { font-size: 10px }
  input { margin: 0 51px 0 84px; width: calc(100% - 135px) }
}
</style>
