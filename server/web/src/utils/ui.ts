import { formatInServerTimezone } from '../composables/useServerClock'
import type { AuditLog, CallRecord, CapabilityState, Device, DeviceCommand, EsimProfile, Page } from '../types'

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

export function normalizeIccidKey(iccid?: string): string {
  return (iccid || '').trim().replace(/f+$/i, '').toLowerCase()
}

export function findEsimProfileByIccid(
  deviceId?: string,
  iccid?: string,
  profiles?: EsimProfile[]
): EsimProfile | null {
  const norm = normalizeIccidKey(iccid)
  if (!norm || !profiles?.length) return null
  if (deviceId) {
    const exact = profiles.find((p) => p.deviceId === deviceId && normalizeIccidKey(p.iccid) === norm)
    if (exact) return exact
  }
  return profiles.find((p) => normalizeIccidKey(p.iccid) === norm) ?? null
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
    textarea.style.top = '0'
    textarea.style.left = '0'
    textarea.style.width = '1px'
    textarea.style.height = '1px'
    textarea.style.opacity = '0'
    textarea.style.pointerEvents = 'none'
    document.body.appendChild(textarea)
    textarea.focus({ preventScroll: true })
    textarea.select()
    textarea.setSelectionRange(0, value.length)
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
  return `"${text.replace(/"/g, '""')}"`
}

export function statusClass(status: string) {
  if (['online', 'success', 'enabled', 'succeeded', 'completed', 'registered', 'active'].includes(status)) return 'ok'
  if (['retrying', 'running', 'pending', 'claimed', 'submitted_unconfirmed', 'connecting', 'authenticating', 'reconnecting', 'ringing', 'dialing', 'early_media', 'action_required', 'switch_limited'].includes(status)) return 'warn'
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
  const otpRe = /(?:^|[^0-9A-Za-z-])(\d{4,8})(?![0-9A-Za-z])/g
  const matches: Array<{ code: string; index: number }> = []
  let m: RegExpExecArray | null
  while ((m = otpRe.exec(cleaned)) !== null) {
    const code = m[1]
    const prefixLen = m[0].length - code.length
    matches.push({ code, index: m.index + prefixLen })
  }
  if (matches.length === 0) return ''

  const kwMatch = otpKeywordRe.exec(cleaned)
  const kwPos = kwMatch ? kwMatch.index : 0

  const candidates = matches
    .filter((item) => {
      if (item.code.length === 4) {
        const n = Number(item.code)
        if (n >= 2020 && n <= 2035 && matches.length > 1) return false
      }
      return true
    })

  const pool = candidates.length > 0 ? candidates : [...matches]
  pool.sort((a, b) => {
    const aLenScore = a.code.length === 6 ? 0 : 1
    const bLenScore = b.code.length === 6 ? 0 : 1
    if (aLenScore !== bLenScore) return aLenScore - bLenScore
    return Math.abs(a.index - kwPos) - Math.abs(b.index - kwPos)
  })
  return pool[0]?.code || ''
}

export function formatCallDuration(sec: number): string {
  const s = Math.max(0, Math.floor(sec || 0))
  const hh = Math.floor(s / 3600)
  const mm = String(Math.floor((s % 3600) / 60)).padStart(2, '0')
  const ss = String(s % 60).padStart(2, '0')
  return hh > 0 ? `${hh}:${mm}:${ss}` : `${mm}:${ss}`
}

export function computeCallElapsedSec(call: CallRecord | null | undefined, nowMs: number): number {
  if (!call) return 0
  if (call.state === 'active') {
    const answeredMs = call.answeredAt ? Date.parse(call.answeredAt) : Number.NaN
    if (!Number.isNaN(answeredMs)) {
      return Math.max(call.durationSec || 0, Math.floor((nowMs - answeredMs) / 1000))
    }
    return Math.max(0, call.durationSec || 0)
  }
  const startedMs = call.startedAt ? Date.parse(call.startedAt) : Number.NaN
  if (!Number.isNaN(startedMs)) {
    return Math.max(0, Math.floor((nowMs - startedMs) / 1000))
  }
  return Math.max(0, call.durationSec || 0)
}

export function getDeviceCellularVoiceState(device?: Device | null): CapabilityState {
  if (!device) return 'unknown'
  if (device.capabilities?.cellularVoiceState) {
    return device.capabilities.cellularVoiceState
  }
  if (device.capabilities) {
    return device.capabilities.cellularVoice ? 'supported' : 'unsupported'
  }
  const upper = (device.hardwareModel || '').toUpperCase()
  if (!upper) return 'unknown'
  if (upper.includes('ML307R-DL') || upper.includes('ML307A') || upper.includes('ML307B')) return 'supported'
  if (upper.includes('ML307R')) return 'unsupported'
  if (upper.includes('EC20CEFAG') || upper.includes('EC20CEFA') || upper.includes('EC20CEFILG')) return 'supported'
  if (upper.includes('EC20CFD') || upper.includes('EC20CEFD') || upper.includes('EC20CEHCLG-CB') || upper.includes('EC20CEHDLG-CB')) {
    return 'unsupported'
  }
  if (upper.includes('AIR780EHV') || upper.includes('AIR780EPV') || upper.includes('AIR780EHM') || upper.includes('AIR724')) {
    return 'supported'
  }
  if (upper.includes('AIR780E') || upper.includes('ME906E') || upper.includes('LT4112')) return 'unsupported'
  return 'unknown'
}

export interface CallAnswerSupport {
  canAnswer: boolean
  canAttemptInDialer: boolean
  state: CapabilityState
  modelLabel: string
  hint: string
}

export function getCallAnswerSupport(call: CallRecord | null | undefined, devices: Device[]): CallAnswerSupport {
  if (!call) {
    return { canAnswer: false, canAttemptInDialer: false, state: 'unknown', modelLabel: '', hint: '' }
  }
  if (call.channel === 'vowifi') {
    return { canAnswer: true, canAttemptInDialer: true, state: 'supported', modelLabel: '', hint: '' }
  }
  const dev = devices.find((d) => d.id === call.deviceId) ?? null
  const state = getDeviceCellularVoiceState(dev)
  const modelLabel = extractModemModel(dev?.hardwareModel)
  if (state === 'supported') {
    return { canAnswer: true, canAttemptInDialer: true, state, modelLabel, hint: '' }
  }
  if (state === 'unsupported') {
    return {
      canAnswer: false,
      canAttemptInDialer: false,
      state,
      modelLabel,
      hint: modelLabel ? `${modelLabel} 不支持蜂窝接听，仅支持拒接` : '当前模组不支持蜂窝接听，仅支持拒接'
    }
  }
  return {
    canAnswer: false,
    canAttemptInDialer: true,
    state,
    modelLabel,
    hint: modelLabel ? `${modelLabel} 未确认蜂窝语音，仅建议拒接或前往拨号台` : '当前模组未确认支持蜂窝接听'
  }
}

export interface DeviceCapabilityBadge {
  key: string
  label: string
  state: CapabilityState
  detail: string
}

export function getDeviceCapabilityBadges(device?: Device | null): DeviceCapabilityBadge[] {
  if (!device) return []
  const caps = device.capabilities
  const voiceState = getDeviceCellularVoiceState(device)
  const smsOk = caps ? caps.smsReceive || caps.smsSend : true
  const esimState: CapabilityState = caps?.esimState || (caps ? (caps.esim ? 'supported' : 'unsupported') : 'unknown')
  const vowifiState: CapabilityState =
    device.vowifiStatus === 'registered'
      ? 'supported'
      : caps?.vowifiState || (caps ? (caps.vowifi ? 'supported' : 'unsupported') : 'unknown')
  const pingState: CapabilityState = caps?.dataPingState || (caps ? (caps.dataPing ? 'supported' : 'unsupported') : 'unknown')
  const ussdState: CapabilityState = caps?.ussdState || (caps ? (caps.ussd ? 'supported' : 'unsupported') : 'unknown')

  return [
    {
      key: 'sms',
      label: '短信',
      state: smsOk ? 'supported' : 'unsupported',
      detail: caps?.smsReadyNote || (smsOk ? '支持收发短信' : '短信能力未就绪')
    },
    {
      key: 'voice',
      label: '蜂窝语音',
      state: voiceState,
      detail:
        voiceState === 'supported'
          ? '支持蜂窝语音拨打与接听'
          : voiceState === 'unsupported'
            ? '数传模组，不支持蜂窝基站语音'
            : '蜂窝语音能力尚未实测确认'
    },
    {
      key: 'vowifi',
      label: 'VoWiFi',
      state: vowifiState,
      detail:
        device.vowifiStatus === 'registered'
          ? 'Wi-Fi Calling 已注册'
          : vowifiState === 'unsupported'
            ? '当前模组不支持 SIM APDU 鉴权，无法启用 VoWiFi'
            : '支持通过 SIM EAP-AKA 配置 Wi-Fi Calling（取决于运营商）'
    },
    {
      key: 'esim',
      label: 'eSIM',
      state: esimState,
      detail:
        esimState === 'supported'
          ? '已识别 SGP.22 eUICC 芯片，支持切卡与下载'
          : esimState === 'unsupported'
            ? '普通实体 SIM 或不支持 eSIM APDU'
            : 'eSIM 能力待探测'
    },
    {
      key: 'ping',
      label: '流量 Ping',
      state: pingState,
      detail: pingState === 'supported' ? '支持蜂窝 AT Ping 流量保活' : '未适配蜂窝 AT Ping 指令'
    },
    {
      key: 'ussd',
      label: 'USSD',
      state: ussdState,
      detail: ussdState === 'supported' ? '支持蜂窝/IMS USSD 查询' : ussdState === 'unsupported' ? '不支持蜂窝 USSD' : 'USSD 能力取决于模组固件与运营商'
    }
  ]
}

export const VALID_PAGES: Page[] = [
  'overview',
  'sms',
  'send',
  'dialer',
  'dialer-settings',
  'esim',
  'esim-profiles',
  'esim-subscriptions',
  'devices',
  'tools',
  'logs',
  'audit',
  'routes',
  'mcp',
  'backup'
]

export function primaryNavPage(page: Page): Page {
  if (page === 'send') return 'sms'
  if (page === 'dialer-settings') return 'dialer'
  if (page === 'esim-profiles' || page === 'esim-subscriptions') return 'esim'
  if (page === 'tools' || page === 'logs' || page === 'audit') return 'devices'
  if (page === 'mcp' || page === 'backup') return 'routes'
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
  { page: 'overview', icon: 'dashboard', label: '概览', shortLabel: '概览', group: '通信工作台', section: '通信工作台' },
  { page: 'sms', icon: 'inbox', label: '短信', shortLabel: '短信', group: '通信工作台' },
  { page: 'dialer', icon: 'phone', label: '通话', shortLabel: '通话', group: '通信工作台' },
  { page: 'esim', icon: 'sim', label: '卡与保号', shortLabel: '卡池', group: '卡与硬件', section: '卡与硬件' },
  { page: 'devices', icon: 'cpu', label: '硬件与运维', shortLabel: '硬件', group: '卡与硬件' },
  { page: 'routes', icon: 'route', label: '集成与系统', shortLabel: '系统', group: '系统配置', section: '系统配置' }
]

export const mobileBottomNavItems: NavItemSpec[] = [
  navItems[0], // 概览
  navItems[1], // 短信
  navItems[2], // 通话
  navItems[3]  // 卡池
]
