export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B'
  const k = 1024
  const sizes = ['B', 'KB', 'MB', 'GB', 'TB']
  const i = Math.min(Math.floor(Math.log(bytes) / Math.log(k)), sizes.length - 1)
  return `${(bytes / Math.pow(k, i)).toFixed(2)} ${sizes[i]}`
}

/**
 * A byte sum that skipped sizes Docker did not measure (-1) is a floor:
 * `known` false prefixes "at least" so it never reads as exact (agent-os-rwik).
 */
export function atLeastBytes(bytes: number, known: boolean): string {
  return known ? formatBytes(bytes) : `at least ${formatBytes(bytes)}`
}

export function formatDurationShort(ms: number): string {
  if (ms < 1000) return `${ms}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

export function formatDate(dateString: string | number | null, fallback = '-'): string {
  if (dateString === null || dateString === undefined || dateString === 0) return fallback
  const date = typeof dateString === 'number' ? new Date(dateString * 1000) : new Date(dateString)
  return date.toLocaleDateString(undefined, {
    month: 'short',
    day: 'numeric',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  })
}

export function formatDateFull(dateString: string | number | null | undefined): string {
  if (!dateString) return 'N/A'
  return new Date(dateString).toLocaleString()
}

export function formatDateTimeLocal(date: Date): string {
  const year = date.getFullYear()
  const month = String(date.getMonth() + 1).padStart(2, '0')
  const day = String(date.getDate()).padStart(2, '0')
  const hours = String(date.getHours()).padStart(2, '0')
  const minutes = String(date.getMinutes()).padStart(2, '0')
  return `${year}-${month}-${day}T${hours}:${minutes}`
}

export function formatUptime(startedAt: string): string {
  if (!startedAt) return '—'
  const start = new Date(startedAt)
  // Guard unset/zero timestamps: a stopped or never-started container reports
  // Go's zero time (0001-01-01T00:00:00Z), which would otherwise render as ~739766d.
  if (isNaN(start.getTime()) || start.getUTCFullYear() < 2000) return '—'
  const now = new Date()
  const diffMs = now.getTime() - start.getTime()
  if (diffMs < 0) return '—'
  const diffMins = Math.floor(diffMs / 60000)
  if (diffMins < 60) return `${diffMins}m`
  const diffHours = Math.floor(diffMins / 60)
  if (diffHours < 24) return `${diffHours}h ${diffMins % 60}m`
  const diffDays = Math.floor(diffHours / 24)
  return `${diffDays}d ${diffHours % 24}h`
}

/** "in 5h" for an instant ahead. formatRelativeTime only reads the past: a
 *  future instant there prints negative seconds (agent-os-zvfo). A past or
 *  current instant reads "in under a minute". */
export function formatTimeUntil(iso: string): string {
  const ms = new Date(iso).getTime() - Date.now()
  if (!Number.isFinite(ms)) return iso
  const minutes = Math.max(0, Math.round(ms / 60_000))
  if (minutes < 1) return 'in under a minute'
  if (minutes < 60) return `in ${minutes}m`
  const hours = Math.round(minutes / 60)
  if (hours < 48) return `in ${hours}h`
  return `in ${Math.round(hours / 24)}d`
}

export function formatRelativeTime(dateString: string | null | undefined, fallback = '-'): string {
  if (!dateString) return fallback
  try {
    const date = new Date(dateString)
    const now = new Date()
    const diffMs = now.getTime() - date.getTime()
    const diffSeconds = Math.floor(diffMs / 1000)
    const diffMinutes = Math.floor(diffSeconds / 60)
    const diffHours = Math.floor(diffMinutes / 60)
    const diffDays = Math.floor(diffHours / 24)

    if (diffSeconds < 60) return `${diffSeconds}s ago`
    if (diffMinutes < 60) return `${diffMinutes}m ago`
    if (diffHours < 24) return `${diffHours}h ago`
    if (diffDays < 30) return `${diffDays}d ago`
    return date.toLocaleDateString()
  } catch {
    return dateString
  }
}

/**
 * The week Monday first, as people read it, with Go weekday ints as values
 * (0 = Sunday), as the API sends them. The two orders do not line up, and that
 * is deliberate: the wire contract is Go's, the reading order is not.
 */
export const WEEKDAYS: readonly { value: number; label: string; short: string }[] = [
  { value: 1, label: 'Monday', short: 'Mon' },
  { value: 2, label: 'Tuesday', short: 'Tue' },
  { value: 3, label: 'Wednesday', short: 'Wed' },
  { value: 4, label: 'Thursday', short: 'Thu' },
  { value: 5, label: 'Friday', short: 'Fri' },
  { value: 6, label: 'Saturday', short: 'Sat' },
  { value: 0, label: 'Sunday', short: 'Sun' },
]

/** "at 04:00 every day", or "at 04:00 on Mon, Wed and Fri" (agent-os-27xld). */
export function formatSchedule(time: string, days: readonly number[]): string {
  const picked = WEEKDAYS.filter((d) => days.includes(d.value)).map((d) => d.short)
  if (picked.length === WEEKDAYS.length) return `at ${time} every day`
  const list =
    picked.length <= 1 ? picked.join('') : `${picked.slice(0, -1).join(', ')} and ${picked[picked.length - 1]}`
  return `at ${time} on ${list}`
}
