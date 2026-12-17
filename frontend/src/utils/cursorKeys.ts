export interface CursorKeyConfig {
  key: string
  requests_per_minute: number
  max_concurrency: number
}

export interface CursorKeyStatus extends Omit<CursorKeyConfig, 'key'> {
  masked_key: string
  active_concurrency: number
  requests_last_minute: number
  key_totals?: { active_concurrency: number; requests_last_minute: number }
  remaining_quota: number | null
  state: 'ready' | 'busy' | 'cooling' | 'disabled'
  cooldown_until?: string
}

export const newCursorKey = (key = ''): CursorKeyConfig => ({
  key, requests_per_minute: 100, max_concurrency: 3
})

// Null means "invalid", not "clear the pool". Do not silently discard a row
// with a typo, a duplicate credential, or a blank limit.
export function cursorKeysForSave(rows: CursorKeyConfig[]): CursorKeyConfig[] | null {
  if (!rows.length || rows.length > 64) return null
  const result = rows.map(({ key, requests_per_minute, max_concurrency }) => ({
    key: key.trim(), requests_per_minute, max_concurrency
  }))
  if (result.some(r => !r.key || r.key.length > 4096 || /[:\r\n]/.test(r.key) ||
    !Number.isInteger(r.requests_per_minute) || r.requests_per_minute < 1 || r.requests_per_minute > 10000 ||
    !Number.isInteger(r.max_concurrency) || r.max_concurrency < 1 || r.max_concurrency > 1000)) return null
  return new Set(result.map(r => r.key)).size === result.length ? result : null
}
