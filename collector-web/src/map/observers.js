// The map consumes only the public observer metadata returned for this audience.
export function observerAreas(rows) {
  const cells = new Map()
  const seen = new Set()
  for (const row of Array.isArray(rows) ? rows : []) {
    if (!row || typeof row.id !== 'string' || seen.has(row.id)) continue
    const { lat_deg: lat, lon_deg: lon, position_source: source } = row
    if (!['surveyed', 'derived'].includes(source) || !Number.isFinite(lat) || !Number.isFinite(lon) ||
        Math.abs(lat) > 90 || Math.abs(lon) > 180) continue
    seen.add(row.id)
    const key = [lat, lon].join(',')
    const cell = cells.get(key) || { key, lat, lon, count: 0 }
    cell.count += 1
    cells.set(key, cell)
  }
  return [...cells.values()]
}
