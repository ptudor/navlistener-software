import { computed, ref } from 'vue'
import { observerAreas } from './observers.js'
import { serverOffset } from './geometry.js'

const validAudience = (key) => key === 'public' || (typeof key === 'string' &&
  /^(operator|organization|collection):[A-Za-z0-9][A-Za-z0-9._:-]{0,252}$/.test(key))

// Manual edits replace only the field actually edited.
function coordinate() {
  const value = ref('0')
  let fromStation = false
  return {
    field: computed({ get: () => value.value, set: (next) => { fromStation = false; value.value = next } }),
    station(next) { fromStation = true; value.value = String(next) },
    clear() { if (fromStation) value.value = '' },
  }
}

export function useCoverageAccess(full, t, resetMap, recalculate) {
  const tokenInput = ref('')
  const audience = ref('')
  const audiences = ref([])
  const accessStatus = ref('')
  const failure = ref('')
  const envelope = ref(null)
  const areas = ref([])
  const lat = coordinate()
  const lon = coordinate()
  let token = ''
  let clockOffset = 0
  let request
  let timer
  let disposed = false

  function clearPrivateData() {
    clockOffset = 0
    lat.clear()
    lon.clear()
    areas.value = []
    envelope.value = null
    audiences.value = []
    accessStatus.value = ''
    resetMap()
  }

  async function read(path, headers, signal) {
    const response = await fetch('/gnss/api/v2/' + path, { headers, signal, cache: 'no-store', credentials: 'same-origin' })
    if (!response.ok) {
      throw new Error(response.status === 401 || response.status === 403
        ? t('map.access_unavailable')
        : t('map.request_failed', { status: response.status }))
    }
    const offset = serverOffset(response.headers.get('Date'))
    const body = await response.json()
    if (body?.ok !== true || typeof body.data?.schema !== 'string' || !/^2\.\d+$/.test(body.data.schema)) {
      throw new Error(t('map.invalid_response'))
    }
    return { body, data: body.data, offset }
  }

  async function refresh() {
    if (disposed) return
    clearTimeout(timer)
    request?.abort()
    const current = new AbortController()
    request = current
    const selected = audience.value
    const headers = Object.freeze({
      Accept: 'application/json',
      ...(token && { Authorization: 'Bearer ' + token }),
      ...(selected && { 'X-GNSS-Audience': selected }),
    })
    const timeout = setTimeout(() => current.abort(), 15000)
    try {
      const [coverage, stations, grants] = await Promise.all([
        read('coverage', headers, current.signal),
        read('observers', headers, current.signal).catch((error) => {
          if (full) throw error
          return null
        }),
        full ? read('audiences', headers, current.signal) : null,
      ])
      if (current !== request) return
      current.signal.throwIfAborted()
      const key = coverage.data.audience
      if (!validAudience(key) || (selected && selected !== key) ||
          (!stations && key !== 'public') || (stations && (stations.data.audience !== key ||
            stations.data.schema !== coverage.data.schema || !Array.isArray(stations.data.observers))) ||
          (full && (!Array.isArray(grants.data.audiences) || !grants.data.audiences.every(validAudience)))) {
        throw new Error(t('map.invalid_response'))
      }
      if (full) {
        audiences.value = grants.data.audiences
        accessStatus.value = grants.data.principal ? t('map.authenticated') : t('map.public_view')
      }
      clockOffset = coverage.offset ?? clockOffset
      areas.value = observerAreas(stations?.data.observers)
      envelope.value = coverage.body
      failure.value = ''
      recalculate()
    } catch (error) {
      if (current !== request) return
      current.abort()
      clearPrivateData()
      failure.value = error.name === 'AbortError' ? t('map.timeout') : error.message
    } finally {
      clearTimeout(timeout)
      if (current === request) {
        timer = setTimeout(() => { if (current === request) refresh() }, document.hidden ? 60000 : 30000)
      }
    }
  }

  function changeAccess() {
    clearPrivateData()
    failure.value = ''
    return refresh()
  }

  function connect() {
    token = tokenInput.value.trim()
    tokenInput.value = ''
    audience.value = ''
    return changeAccess()
  }

  function clearAccess() {
    tokenInput.value = ''
    return connect()
  }

  function dispose() {
    disposed = true
    clearTimeout(timer)
    request?.abort()
    request = null
    tokenInput.value = token = audience.value = ''
    clearPrivateData()
  }

  return {
    tokenInput, audience, audiences, accessStatus, failure, areas, envelope,
    latitude: lat.field, longitude: lon.field, now: () => Date.now() + clockOffset,
    setArea(area) { lat.station(area.lat); lon.station(area.lon) },
    connect, clearAccess, changeAccess, refresh, clearPrivateData, dispose,
  }
}
