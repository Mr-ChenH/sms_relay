import { computed, ref } from 'vue'

export interface ServerClockMeta {
  serverTime?: string
  timezone?: string
  utcOffset?: string
}

const serverClockOffsetMs = ref(0)
const serverTimezone = ref('')
const serverUtcOffset = ref('')

const browserTimezone = (() => {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || ''
  } catch {
    return ''
  }
})()

export function syncServerClock(meta?: ServerClockMeta | null) {
  if (!meta) return
  if (meta.serverTime) {
    const parsed = Date.parse(meta.serverTime)
    if (!Number.isNaN(parsed)) {
      serverClockOffsetMs.value = parsed - Date.now()
    }
  }
  if (meta.timezone) {
    serverTimezone.value = meta.timezone
  }
  if (meta.utcOffset) {
    serverUtcOffset.value = meta.utcOffset
  }
}

export function syncServerTimestamp(isoTs?: string) {
  if (!isoTs) return
  const tsMs = Date.parse(isoTs)
  if (Number.isNaN(tsMs)) return
  const candidateOffset = tsMs - Date.now()
  if (Math.abs(candidateOffset - serverClockOffsetMs.value) > 1500) {
    serverClockOffsetMs.value = candidateOffset
  }
}

export function syncedNowMs(): number {
  return Date.now() + serverClockOffsetMs.value
}

export const resolvedServerIanaTimezone = computed<string | undefined>(() => {
  const candidate = serverTimezone.value.trim()
  if (!candidate) return undefined
  try {
    new Intl.DateTimeFormat('zh-CN', { timeZone: candidate })
    return candidate
  } catch {
    return undefined
  }
})

export const fixedServerUtcOffsetMinutes = computed<number | null>(() => {
  if (resolvedServerIanaTimezone.value) return null
  const raw = (serverUtcOffset.value || serverTimezone.value || '').trim()
  const m = /^UTC([+-])(\d{2}):(\d{2})$/i.exec(raw)
  if (!m) return null
  const sign = m[1] === '-' ? -1 : 1
  return sign * (Number(m[2]) * 60 + Number(m[3]))
})

const formatterCache = new Map<string, Intl.DateTimeFormat>()

function getCachedFormatter(key: string, options: Intl.DateTimeFormatOptions): Intl.DateTimeFormat {
  let fmt = formatterCache.get(key)
  if (!fmt) {
    try {
      fmt = new Intl.DateTimeFormat('zh-CN', options)
    } catch {
      const fallbackOpts = { ...options }
      delete fallbackOpts.timeZone
      fmt = new Intl.DateTimeFormat(undefined, fallbackOpts)
    }
    formatterCache.set(key, fmt)
  }
  return fmt
}

export function prepareServerDateTarget(msOrDate: number | Date): { targetDate: Date; timeZone?: string } {
  const ms = typeof msOrDate === 'number' ? msOrDate : msOrDate.getTime()
  const iana = resolvedServerIanaTimezone.value
  if (iana) {
    return { targetDate: new Date(ms), timeZone: iana }
  }
  const fixedMin = fixedServerUtcOffsetMinutes.value
  if (fixedMin !== null) {
    return { targetDate: new Date(ms + fixedMin * 60_000), timeZone: 'UTC' }
  }
  return { targetDate: new Date(ms), timeZone: undefined }
}

export function formatInServerTimezone(
  value: string | number | Date,
  styleKey: 'short' | 'hms' | 'full' | 'mdsec',
  options: Intl.DateTimeFormatOptions
): string {
  if (value === '' || value === null || value === undefined) return '-'
  const rawDate = value instanceof Date ? value : new Date(value)
  if (Number.isNaN(rawDate.getTime())) return typeof value === 'string' ? value : '-'
  try {
    const { targetDate, timeZone } = prepareServerDateTarget(rawDate)
    const cacheKey = `${styleKey}::${timeZone || 'local'}`
    const fmt = getCachedFormatter(cacheKey, timeZone ? { ...options, timeZone } : options)
    return fmt.format(targetDate)
  } catch {
    return rawDate.toLocaleString()
  }
}

export function getServerDateParts(msOrDate: number | Date) {
  const { targetDate, timeZone } = prepareServerDateTarget(msOrDate)
  const cacheKey = `parts::${timeZone || 'local'}`
  const fmt = getCachedFormatter(cacheKey, {
    ...(timeZone ? { timeZone } : {}),
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    weekday: 'short',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false
  })
  const parts = fmt.formatToParts(targetDate)
  const get = (type: Intl.DateTimeFormatPartTypes) => parts.find((p) => p.type === type)?.value || ''
  const year = get('year')
  const month = get('month').padStart(2, '0')
  const day = get('day').padStart(2, '0')
  const weekday = get('weekday')
  const rawHour = get('hour')
  const hour = (rawHour === '24' ? '00' : rawHour).padStart(2, '0')
  const minute = get('minute').padStart(2, '0')
  const second = get('second').padStart(2, '0')
  return {
    year,
    month,
    day,
    weekday,
    hour,
    minute,
    second,
    yearNum: Number(year),
    monthIndex: Math.max(0, Number(month) - 1),
    dayNum: Number(day),
    dateKey: `${year}-${month}-${day}`
  }
}

export function toServerDateKey(msOrDate: number | Date): string {
  return getServerDateParts(msOrDate).dateKey
}

export function serverCalendarDayDiff(targetIso: string, baseMs = syncedNowMs()): number | null {
  const parsed = Date.parse(targetIso)
  if (Number.isNaN(parsed)) return null
  const targetParts = getServerDateParts(parsed)
  const todayParts = getServerDateParts(baseMs)
  const targetUtcMidnight = Date.UTC(targetParts.yearNum, targetParts.monthIndex, targetParts.dayNum)
  const todayUtcMidnight = Date.UTC(todayParts.yearNum, todayParts.monthIndex, todayParts.dayNum)
  return Math.round((targetUtcMidnight - todayUtcMidnight) / 86_400_000)
}

export function toServerDateTimeLocalInput(isoValue?: string): string {
  const ms = isoValue ? Date.parse(isoValue) : syncedNowMs()
  const validMs = Number.isNaN(ms) ? syncedNowMs() : ms
  const p = getServerDateParts(validMs)
  return `${p.year}-${p.month}-${p.day}T${p.hour}:${p.minute}`
}

export function parseServerDateTimeLocalInput(localInput: string): Date {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec((localInput || '').trim())
  if (!m) {
    return new Date(localInput)
  }
  const year = Number(m[1])
  const monthIdx = Number(m[2]) - 1
  const day = Number(m[3])
  const hour = Number(m[4])
  const minute = Number(m[5])
  const second = Number(m[6] || '0')

  const fixedMin = fixedServerUtcOffsetMinutes.value
  if (!resolvedServerIanaTimezone.value && fixedMin !== null) {
    return new Date(Date.UTC(year, monthIdx, day, hour, minute, second) - fixedMin * 60_000)
  }
  const iana = resolvedServerIanaTimezone.value
  if (!iana) {
    return new Date(year, monthIdx, day, hour, minute, second)
  }
  // Iteratively align UTC timestamp so its wall-clock representation in `iana` equals (year, month, day, hour, minute, second)
  const desiredWallUtc = Date.UTC(year, monthIdx, day, hour, minute, second)
  let guess = desiredWallUtc
  for (let i = 0; i < 2; i++) {
    const p = getServerDateParts(guess)
    const actualWallUtc = Date.UTC(p.yearNum, p.monthIndex, p.dayNum, Number(p.hour), Number(p.minute), Number(p.second))
    guess += desiredWallUtc - actualWallUtc
  }
  return new Date(guess)
}

export function useServerClock() {
  return {
    serverClockOffsetMs,
    serverTimezone,
    serverUtcOffset,
    browserTimezone,
    resolvedServerIanaTimezone,
    fixedServerUtcOffsetMinutes,
    syncServerClock,
    syncServerTimestamp,
    syncedNowMs
  }
}
