const whole = new Intl.NumberFormat('en-US')
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 })

export const count = (n: number) => (Math.abs(n) < 10_000 ? whole.format(Math.round(n)) : compact.format(n))

export function money(n: number): string {
  const size = Math.abs(n)
  if (size === 0) return '$0'
  const digits = size >= 1000 ? 0 : size >= 0.995 ? 2 : size >= 0.01 ? 3 : 5
  return `${n < 0 ? '−' : ''}$${size.toLocaleString('en-US', { minimumFractionDigits: Math.min(digits, 2), maximumFractionDigits: digits })}`
}

export const percent = (share: number, digits = 0) => `${(100 * share).toFixed(digits)}%`

export function duration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)} ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)} s`
  if (ms < 3_600_000) return `${Math.round(ms / 60_000)} min`
  return `${(ms / 3_600_000).toFixed(1)} h`
}

const relative = new Intl.RelativeTimeFormat('en', { numeric: 'auto' })

export function ago(time?: string): string {
  if (!time) return 'never'
  const seconds = (new Date(time).getTime() - Date.now()) / 1000
  for (const [unit, size] of [
    ['day', 86_400],
    ['hour', 3600],
    ['minute', 60],
  ] as const) {
    if (Math.abs(seconds) >= size) return relative.format(Math.round(seconds / size), unit)
  }
  return seconds > 1 ? 'in a moment' : 'just now'
}

export const date = (time?: string) =>
  time ? new Date(time).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' }) : ''
export const dateTime = (time?: string) =>
  time
    ? new Date(time).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit' })
    : ''

// A day key such as 2026-12-30 names a day in UTC.
export const dayLabel = (day: string) =>
  new Date(`${day}T12:00:00Z`).toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' })

// words turns an identifier such as "code_review" into "Code review".
export function words(id: string): string {
  const text = id.replaceAll('_', ' ')
  return text.charAt(0).toUpperCase() + text.slice(1)
}

export const person = (actor: string) => actor.replace(/^user:/, '')

// shortModel drops the publisher from a model ID.
export const shortModel = (id: string) => id.slice(id.indexOf('/') + 1)
