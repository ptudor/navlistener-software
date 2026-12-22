<script setup>
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { sensorName, stamp } from '../model.js'

const props = defineProps({ sample: Object, now: Number, locale: String })
const { t } = useI18n()
const sampleTime = computed(() => Date.parse(props.sample?.sample_time))
const current = computed(() => props.now >= sampleTime.value && props.now - sampleTime.value <= 11 * 60 * 1000)
const format = computed(() => new Intl.NumberFormat(props.locale, { maximumFractionDigits: 3 }))
</script>

<template>
  <details class="station-sensors">
    <summary>{{ t('receiver.sensors') }}</summary>
    <template v-if="current && sample?.readings?.length">
      <p class="feed-note">{{ t('receiver.sensor_sample', { time: stamp(sampleTime) }) }}</p>
      <div class="table-wrap">
        <table class="capabilities">
          <caption class="sr-only">{{ t('receiver.sensors') }}</caption>
          <thead><tr><th scope="col">{{ t('receiver.sensor_part') }}</th><th scope="col">{{ t('receiver.measurement') }}</th><th scope="col">{{ t('receiver.reading') }}</th></tr></thead>
          <tbody>
            <tr v-for="row in sample.readings" :key="row.sensor + '/' + row.quantity">
              <td>{{ sensorName(row, t) }}</td><td>{{ t('receiver.quantities.' + row.quantity) }}</td>
              <td class="mono">{{ format.format(row.value) }} {{ row.unit }}</td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>
    <p v-else class="feed-note">{{ t('receiver.waiting_for_sensors') }}</p>
  </details>
</template>
