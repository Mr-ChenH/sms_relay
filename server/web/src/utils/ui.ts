import { formatInServerTimezone } from '../composables/useServerClock'
import type { AuditLog, Device, DeviceCommand, EsimProfile, Page } from '../types'

const shortDateTimeOptions: Intl.DateTimeFormatOptions = {
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  hour12: false
}

const hmsOptions: Intl.DateTimeFormatOptions = {
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false
}

const fullDateTimeOptions: Intl.DateTimeFormatOptions = {
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false
}

const monthDaySecOptions: Intl.DateTimeFormatOptions = {
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false
}

export function formatTime(value: string) {
  return formatInServerTimezone(value, 'short', shortDateTimeOptions)
}

export function formatLogTime(value: string) {
  return formatInServerTimezone(value, 'hms', hmsOptions)
}

export function formatFullTime(value: string) {
  return formatInServerTimezone(value, 'full', fullDateTimeOptions)
}

export function formatShortSecTime(value: string) {
  return formatInServerTimezone(value, 'mdsec', monthDaySecOptions)
}

export function sortDevices(devices: Device[]): Device[] {
  return [...devices].sort((a, b) => {
    const aOnline = a.status === 'online' ? 1 : 0
    const bOnline = b.status === 'online' ? 1 : 0
    if (aOnline !== bOnline) return bOnline - aOnline

    const aHasSlot = a.slot || a.serialPort || a.bridgeId ? 1 : 0
    const bHasSlot = b.slot || b.serialPort || b.bridgeId ? 1 : 0
    if (aHasSlot !== bHasSlot) return bHasSlot - aHasSlot

    const aBridge = (a.bridgeId || a.serialPort || '').trim()
    const bBridge = (b.bridgeId || b.serialPort || '').trim()
    if (aBridge !== bBridge) {
      return aBridge.localeCompare(bBridge, undefined, { numeric: true, sensitivity: 'base' })
    }

    const aSlotNum = a.slot && a.slot > 0 ? a.slot : Number.MAX_SAFE_INTEGER
    const bSlotNum = b.slot && b.slot > 0 ? b.slot : Number.MAX_SAFE_INTEGER
    if (aSlotNum !== bSlotNum) return aSlotNum - bSlotNum

    const aDevId = (a.deviceId || '').trim()
    const bDevId = (b.deviceId || '').trim()
    if (aDevId !== bDevId) {
      return aDevId.localeCompare(bDevId, undefined, { numeric: true, sensitivity: 'base' })
    }

    return (a.id || '').localeCompare(b.id || '', undefined, { numeric: true, sensitivity: 'base' })
  })
}

export function formatDeviceOption(device: Device): string {
  const online = device.status === 'online'
  const dot = online ? '●' : '○'
  const label = shortDeviceName(device.name, 18)
  const port = device.serialPort ? `${device.serialPort}${device.slot ? `#${device.slot}` : ''}` : ''
  const identity = device.phoneNumber || device.operator || port || device.deviceId
  const stateSuffix = online ? (port && identity !== port ? ` · ${port}` : '') : ' · 离线'
  return `${dot} ${label} (${identity}${stateSuffix})`
}

export function extractModemModel(hardwareModel?: string): string {
  const raw = (hardwareModel || '').trim()
  if (!raw) return ''
  const head = raw.split('·')[0].trim()
  if (!head || /^cellular modem$/i.test(head)) return ''
  return head
}

export function displayDeviceName(name: string): string {
  if (!name || name === '-') return '未命名终端'
  const trimmed = name.trim()
  const c3Match = /^c3-[0-9a-f]{6}([0-9a-f]{6})-(.+)$/i.exec(trimmed)
  if (c3Match) {
    const suffix = c3Match[2].replace(/^slot(\d+)$/i, '插槽$1')
    return `C3-${c3Match[1].toUpperCase()} · ${suffix}`
  }
  const usbMatch = /^usb-([0-9a-z]+)-(slot\d+|直连)$/i.exec(trimmed)
  if (usbMatch) {
    const shortId = usbMatch[1].length > 6 ? usbMatch[1].slice(-6).toUpperCase() : usbMatch[1].toUpperCase()
    return `USB-${shortId} · 直连`
  }
  const espMatch = /^esp32-[0-9a-f]{6}([0-9a-f]{6})$/i.exec(trimmed)
  if (espMatch) {
    return `ESP32-${espMatch[1].toUpperCase()}`
  }
  return name
}

export function shortDeviceName(name: string, maxLen = 20): string {
  const normalized = displayDeviceName(name)
  if (normalized.length <= maxLen) return normalized
  return `${normalized.slice(0, maxLen - 1)}…`
}

export function formatDeviceSlotLabel(device?: Device | null, fallbackName?: string, fallbackId?: string): string {
  if (!device) {
    return fallbackName ? displayDeviceName(fallbackName) : fallbackId || '未选择终端'
  }
  const base = displayDeviceName(device.name || device.deviceId)
  const hasSlotInName = /插槽\s*\d+|槽\s*\d+|slot\s*\d+/i.test(base)
  const slotTag = !hasSlotInName && device.slot ? ` · 槽 ${device.slot}` : ''
  const portTag = device.serialPort ? ` (${device.serialPort}${device.slot ? `#${device.slot}` : ''})` : ''
  return `${base}${slotTag}${portTag}`
}

export function shortSlotTitle(device?: Device | null, fallbackName?: string, fallbackId?: string): string {
  if (!device) {
    return fallbackName ? shortDeviceName(fallbackName, 16) : fallbackId || '未选择终端'
  }
  const base = displayDeviceName(device.name || device.deviceId)
  const hasSlotInName = /插槽\s*\d+|槽\s*\d+|slot\s*\d+/i.test(base)
  const withSlot = !hasSlotInName && device.slot ? `${base} · 槽 ${device.slot}` : base
  return withSlot.length <= 22 ? withSlot : `${withSlot.slice(0, 21)}…`
}

export function trustedDetectedPhone(profile?: EsimProfile | null): string {
  if (!profile) return ''
  if (profile.phoneNumberConflict || profile.phoneNumberSource === 'stale_modem_cache') {
    return ''
  }
  return (profile.detectedPhoneNumber || '').trim()
}

export function profileDisplayPhone(profile?: EsimProfile | null): string {
  if (!profile) return ''
  return (profile.phoneNumber || '').trim() || trustedDetectedPhone(profile)
}

function normalizeIccidKey(iccid?: string): string {
  return (iccid || '').trim().replace(/f+$/i, '').toLowerCase()
}

export function findActiveEsimProfile(device?: Device | null, profiles?: EsimProfile[]): EsimProfile | null {
  if (!device || !profiles?.length) return null
  const devIccid = normalizeIccidKey(device.iccid)
  if (!devIccid) return null
  const devProfiles = profiles.filter((p) => p.deviceId === device.id && p.available !== false)
  if (!devProfiles.length) return null
  return devProfiles.find((p) => normalizeIccidKey(p.iccid) === devIccid) ?? null
}

export function activeSimPhone(device?: Device | null, profiles?: EsimProfile[]): string {
  if (!device) return ''
  const direct = (device.phoneNumber || '').trim()
  if (direct) return direct
  return profileDisplayPhone(findActiveEsimProfile(device, profiles))
}

export function activeSimCarrierLabel(device?: Device | null, profiles?: EsimProfile[]): string {
  if (!device) return ''
  const activeProfile = findActiveEsimProfile(device, profiles)
  const profileLabel = activeProfile
    ? (activeProfile.nickname || activeProfile.profileName || activeProfile.provider || '').trim()
    : ''
  const operator = (device.operator || '').trim()
  if (profileLabel && operator && !profileLabel.toLowerCase().includes(operator.toLowerCase()) && !operator.toLowerCase().includes(profileLabel.toLowerCase())) {
    return `${profileLabel} (${operator})`
  }
  return profileLabel || operator
}

export function auditMatchesDeviceScope(
  row: AuditLog,
  scopeDeviceId: string,
  devices?: Device[],
  commands?: DeviceCommand[]
): boolean {
  if (!scopeDeviceId || scopeDeviceId === 'all') return true
  if (row.commandId && commands?.length) {
    const linked = commands.find((c) => c.id === row.commandId)
    if (linked) return linked.deviceId === scopeDeviceId
  }
  const dev = devices?.find((d) => d.id === scopeDeviceId)
  if (!dev) return (row.deviceName || '').trim() === scopeDeviceId
  const raw = (row.deviceName || '').trim()
  return raw === dev.name || raw === dev.deviceId || raw === dev.id || displayDeviceName(raw) === displayDeviceName(dev.name)
}

export interface DeviceSelectOptionItem {
  value: string
  label: string
  sub?: string
  meta?: string
  dot: 'ok' | 'off'
}

export function toDeviceSelectOptions(devices: Device[], profiles?: EsimProfile[]): DeviceSelectOptionItem[] {
  return sortDevices(devices).map((dev) => {
    const online = dev.status === 'online'
    const model = extractModemModel(dev.hardwareModel)
    const baseTitle = shortSlotTitle(dev)
    const label = model && !baseTitle.toUpperCase().includes(model.toUpperCase()) ? `${baseTitle} · ${model}` : baseTitle
    const carrier = activeSimCarrierLabel(dev, profiles)
    const phone = activeSimPhone(dev, profiles)
    const port = dev.serialPort ? `${dev.serialPort}${dev.slot ? `#${dev.slot}` : ''}` : ''
    const parts = [carrier, phone, port].filter(Boolean)
    const sub = parts.join(' · ') || dev.deviceId
    const meta = online
      ? dev.cellularRssi && dev.cellularRssi < 0
        ? `${dev.cellularRssi}dBm`
        : dev.vowifiStatus === 'registered'
          ? 'VoWiFi'
          : '在线'
      : '离线'
    return {
      value: dev.id,
      label,
      sub,
      meta,
      dot: online ? 'ok' : 'off'
    }
  })
}

export async function copyText(value: string): Promise<boolean> {
  if (!value) return false
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(value)
      return true
    } catch {
      // Fall back to execCommand below
    }
  }
  try {
    const textarea = document.createElement('textarea')
    textarea.value = value
    textarea.setAttribute('readonly', '')
    textarea.style.position = 'fixed'
    textarea.style.top = '-9999px'
    textarea.style.left = '-9999px'
    textarea.style.opacity = '0'
    document.body.appendChild(textarea)
    textarea.focus()
    textarea.select()
    const copied = document.execCommand('copy')
    document.body.removeChild(textarea)
    return copied
  } catch {
    return false
  }
}

export function sanitizeCsvCell(value: unknown): string {
  let text = value == null ? '' : String(value)
  if (/^[=+\-@\t\r]/.test(text)) {
    text = `'${text}`
  }
  return `"${text.replaceAll('"', '""')}"`
}

export function statusClass(status: string) {
  if (['online', 'success', 'enabled', 'succeeded', 'completed', 'registered', 'active'].includes(status)) return 'ok'
  if (['retrying', 'running', 'pending', 'claimed', 'submitted_unconfirmed', 'connecting', 'authenticating', 'reconnecting', 'ringing', 'dialing', 'early_media', 'action_required'].includes(status)) return 'warn'
  if (['offline', 'failed', 'timed_out', 'error', 'missed'].includes(status)) return 'danger'
  return 'gray'
}

export function localizedDeliveryLabel(status: string, summary?: string): string {
  const labels: Record<string, string> = {
    none: '仅本地入库',
    pending: '推送队列中',
    success: '已推送',
    succeeded: '已推送',
    retrying: '重试中',
    failed: '推送失败'
  }
  const cleanSummary = (summary || '').trim()
  if (cleanSummary && !/^[a-z_]+$/i.test(cleanSummary)) {
    // Keep status pill compact; full diagnostic text stays in SMS detail receipt & tooltip
    const shortPart = cleanSummary.split('·')[0].trim()
    if (shortPart.length > 0 && shortPart.length <= 18) {
      return shortPart
    }
  }
  return labels[status] || status || '已入库'
}

const otpKeywordRe = /验证码|校验码|动态码|确认码|激活码|安全码|登录码|提取码|verification|activation|security\s*code|passcode|one-time|\botp\b|\bcode\b|\bpin\b/i

export function extractVerificationCode(body: string, tag = ''): string {
  if (!body) return ''
  const hasKeyword = tag === '验证码' || otpKeywordRe.test(body)
  if (!hasKeyword) return ''

  const cleaned = body.replace(/https?:\/\/\S+/gi, ' ')
  const matches = Array.from(cleaned.matchAll(/(?<![0-9A-Za-z-])(\d{4,8})(?![0-9A-Za-z])/g))
  if (matches.length === 0) return ''

  const kwMatch = otpKeywordRe.exec(cleaned)
  const kwPos = kwMatch ? kwMatch.index : 0

  const candidates = matches
    .map((m) => ({ code: m[1], index: m.index ?? 0 }))
    .filter((item) => {
      if (item.code.length === 4) {
        const n = Number(item.code)
        if (n >= 2020 && n <= 2035 && matches.length > 1) return false
      }
      return true
    })

  const pool = candidates.length > 0 ? candidates : matches.map((m) => ({ code: m[1], index: m.index ?? 0 }))
  pool.sort((a, b) => {
    const aLenScore = a.code.length === 6 ? 0 : 1
    const bLenScore = b.code.length === 6 ? 0 : 1
    if (aLenScore !== bLenScore) return aLenScore - bLenScore
    return Math.abs(a.index - kwPos) - Math.abs(b.index - kwPos)
  })
  return pool[0]?.code || ''
}

export const VALID_PAGES: Page[] = [
  'overview',
  'devices',
  'dialer',
  'sms',
  'send',
  'esim',
  'esim-profiles',
  'esim-subscriptions',
  'routes',
  'tools',
  'logs',
  'audit',
  'backup'
]

export function primaryNavPage(page: Page): Page {
  if (page === 'send') return 'sms'
  if (page === 'esim-profiles' || page === 'esim-subscriptions') return 'esim'
  if (page === 'logs' || page === 'audit') return 'tools'
  return page
}

export interface NavItemSpec {
  page: Page
  icon: string
  label: string
  shortLabel: string
  group: string
  section?: string
}

export const navItems: NavItemSpec[] = [
  { page: 'overview', icon: 'dashboard', label: '运行总览', shortLabel: '总览', group: '核心工作台', section: '核心工作台' },
  { page: 'sms', icon: 'inbox', label: '短信中心', shortLabel: '短信', group: '核心工作台' },
  { page: 'dialer', icon: 'phone', label: '电话与 VoWiFi', shortLabel: '电话', group: '核心工作台' },
  { page: 'esim', icon: 'sim', label: 'eSIM 与保号', shortLabel: 'eSIM', group: '核心工作台' },
  { page: 'devices', icon: 'cpu', label: '终端与桥接', shortLabel: '终端', group: '核心工作台' },
  { page: 'routes', icon: 'route', label: 'Hermes 联动', shortLabel: '联动', group: '系统与运维', section: '系统与运维' },
  { page: 'tools', icon: 'terminal', label: '诊断与审计', shortLabel: '运维', group: '系统与运维' },
  { page: 'backup', icon: 'database', label: '备份与迁移', shortLabel: '备份', group: '系统与运维' }
]

export const mobileBottomNavItems: NavItemSpec[] = [
  navItems[0], // 总览
  navItems[1], // 短信
  navItems[2], // 电话
  navItems[3], // eSIM
  navItems[6]  // 运维
]
