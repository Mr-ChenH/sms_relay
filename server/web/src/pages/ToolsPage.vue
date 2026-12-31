<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import UiSelect, { type UiSelectOption } from '../components/UiSelect.vue'
import { useToast } from '../composables/useToast'
import type { Device, DeviceCommand, EsimProfile, USSDResponse, VoWiFiStateSnapshot } from '../types'
import {
  copyText,
  formatDeviceSlotLabel,
  formatFullTime,
  formatShortSecTime,
  normalizeIccidKey,
  profileDisplayPhone,
  shortSlotTitle,
  statusClass
} from '../utils/ui'

const props = defineProps<{
  devices: Device[]
  profiles?: EsimProfile[]
  vowifiStates?: VoWiFiStateSnapshot[]
  commands: DeviceCommand[]
  result: string
  lastDispatchedCommandId?: string
  ussdBusy?: boolean
  ussdResponse?: USSDResponse | null
  initialUssdCode?: string
}>()

const deviceId = defineModel<string>('deviceId', { required: true })
const ussdIccid = defineModel<string>('ussdIccid', { default: '' })
const atCommand = defineModel<string>('atCommand', { required: true })
const activeCommandId = defineModel<string>('activeCommandId', { required: true })

const emit = defineEmits<{
  runCommand: [type: string, payload?: Record<string, unknown>, targetDeviceId?: string]
  sendUssd: [code: string, reply: boolean, cancel: boolean]
  refresh: []
  inspectLogs: [command: DeviceCommand]
  inspectAudit: [command: DeviceCommand]
  openDevices: []
}>()

const { toastSuccess } = useToast()

const pingHost = ref('8.8.8.8')
const ussdInput = ref(props.initialUssdCode || '*100#')
const allowOfflineQueue = ref(false)

watch(
  () => props.initialUssdCode,
  (code) => {
    if (code && code.trim()) {
      ussdInput.value = code.trim()
    }
  }
)

function triggerQuickUssd(code: string) {
  ussdInput.value = code
  emit('sendUssd', code, false, false)
}

function submitUssd() {
  const text = ussdInput.value.trim()
  if (!text) return
  const isReply = Boolean(props.ussdResponse?.waitingReply && !text.startsWith('*') && !text.startsWith('#'))
  emit('sendUssd', text, isReply, false)
  if (isReply) {
    ussdInput.value = ''
  }
}
const commandFilter = ref('all')
const commandFilterOptions: UiSelectOption[] = [
  { value: 'all', label: '全部状态' },
  { value: 'pending', label: '等待 / 执行中', dot: 'warn' },
  { value: 'success', label: '成功', dot: 'ok' },
  { value: 'failed', label: '失败 / 超时', dot: 'danger' }
]
const commandPage = ref(1)
const commandPageSize = ref(8)
const copiedId = ref('')
const advancedOpen = ref(false)
const resultCardRef = ref<HTMLElement | null>(null)

const deviceById = computed(() => {
  const map = new Map<string, Device>()
  for (const dev of props.devices) {
    map.set(dev.id, dev)
  }
  return map
})

const selectedDevice = computed(() => deviceById.value.get(deviceId.value) || null)
const offline = computed(() => selectedDevice.value?.status !== 'online')
const canDispatch = computed(() => Boolean(selectedDevice.value && (!offline.value || allowOfflineQueue.value)))
const currentSlotLabel = computed(() => formatDeviceSlotLabel(selectedDevice.value, undefined, deviceId.value))
const currentShortSlot = computed(() => shortSlotTitle(selectedDevice.value, undefined, deviceId.value))

const ussdLineOptions = computed<UiSelectOption[]>(() => {
  const dev = selectedDevice.value
  if (!dev) return []
  const devNorm = normalizeIccidKey(dev.iccid)
  const seen = new Set<string>()
  const out: UiSelectOption[] = []

  const unavailableNorms = new Set<string>()
  for (const p of props.profiles || []) {
    if (p.deviceId === dev.id && p.available === false && p.iccid) {
      unavailableNorms.add(normalizeIccidKey(p.iccid))
    }
  }

  const pushLine = (iccidRaw: string, title: string, phone: string, fallbackState?: VoWiFiStateSnapshot) => {
    const pNorm = normalizeIccidKey(iccidRaw)
    if (!pNorm || seen.has(pNorm) || unavailableNorms.has(pNorm)) return
    seen.add(pNorm)
    const isCardActive = Boolean(devNorm && pNorm === devNorm)
    const vw = (props.vowifiStates || []).find((s) => s.deviceId === dev.id && normalizeIccidKey(s.iccid) === pNorm) ?? fallbackState
    const sub =
      vw?.active && isCardActive
        ? '蜂窝 + VoWiFi 在线'
        : vw?.active
          ? 'VoWiFi 常驻在线 (IMS USSD)'
          : isCardActive
            ? '4G 蜂窝当前驻网 (AT+CUSD)'
            : '待机（需先连 VoWiFi）'
    out.push({
      value: iccidRaw,
      label: phone ? `${title} (${phone})` : title,
      sub,
      dot: vw?.active || isCardActive ? 'ok' : 'off'
    })
  }

  for (const p of props.profiles || []) {
    if (p.deviceId === dev.id && p.available !== false && p.iccid) {
      pushLine(p.iccid, p.nickname || p.profileName || p.provider || '未命名 Profile', profileDisplayPhone(p))
    }
  }
  for (const st of props.vowifiStates || []) {
    if (st.deviceId === dev.id && st.iccid) {
      pushLine(st.iccid, st.profileName || `卡号 …${st.iccid.slice(-4)}`, st.phoneNumber || '', st)
    }
  }
  if (dev.iccid) {
    pushLine(dev.iccid, dev.operator || '当前激活卡', dev.phoneNumber || '')
  }

  return out.length > 1 ? out : []
})

const lastWatchedToolsDevId = ref('')

watch(
  [() => selectedDevice.value?.id, ussdLineOptions],
  ([devId, opts]) => {
    if (!devId) return
    const devSwitched = lastWatchedToolsDevId.value !== '' && lastWatchedToolsDevId.value !== devId
    lastWatchedToolsDevId.value = devId

    if (opts.length === 0) {
      const hasLoadedDeviceProfiles = (props.profiles || []).some((p) => p.deviceId === devId)
      if (devSwitched || (!ussdIccid.value && hasLoadedDeviceProfiles)) {
        ussdIccid.value = selectedDevice.value?.iccid || ''
      }
      return
    }
    const curNorm = normalizeIccidKey(ussdIccid.value)
    if (!devSwitched && curNorm && opts.some((o) => normalizeIccidKey(String(o.value)) === curNorm)) {
      return
    }
    const devNorm = normalizeIccidKey(selectedDevice.value?.iccid)
    const activeOpt = opts.find((o) => normalizeIccidKey(String(o.value)) === devNorm)
    ussdIccid.value = String(activeOpt?.value || opts[0]?.value || '')
  },
  { immediate: true }
)

const selectedUssdLineVoWiFi = computed(() => {
  const dev = selectedDevice.value
  if (!dev) return null
  const targetNorm = normalizeIccidKey(ussdIccid.value || dev.iccid)
  if (!targetNorm) {
    return (props.vowifiStates || []).find((s) => s.deviceId === dev.id && s.active) ?? null
  }
  return (props.vowifiStates || []).find((s) => s.deviceId === dev.id && normalizeIccidKey(s.iccid) === targetNorm) ?? null
})

const isStandbyUssdWithoutVoWiFi = computed(() => {
  const dev = selectedDevice.value
  if (!dev || !ussdIccid.value) return false
  const wantNorm = normalizeIccidKey(ussdIccid.value)
  const devNorm = normalizeIccidKey(dev.iccid)
  return Boolean(wantNorm && devNorm && wantNorm !== devNorm && !selectedUssdLineVoWiFi.value?.active)
})

const canSendUssd = computed(() =>
  Boolean(selectedDevice.value && !isStandbyUssdWithoutVoWiFi.value && (!offline.value || selectedUssdLineVoWiFi.value?.active))
)

const supportsDataPing = computed(() =>
  selectedDevice.value?.capabilities
    ? selectedDevice.value.capabilities.dataPing
    : (selectedDevice.value?.hardwareModel || '').toUpperCase().includes('ML307')
)
const iccidPresetCmd = computed(() => {
  const driver = selectedDevice.value?.capabilities?.driver || ''
  if (driver === 'quectel') return 'AT+QCCID'
  if (driver === 'clm920' || driver === 'simcom' || driver === 'generic') return 'AT+CCID'
  return 'AT+MCCID'
})

const deviceCommands = computed(() =>
  props.commands
    .filter((command) => command.deviceId === deviceId.value)
    .sort((a, b) => new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime())
)
const filteredCommands = computed(() =>
  commandFilter.value === 'all'
    ? deviceCommands.value
    : deviceCommands.value.filter((command) => statusGroup(command.status) === commandFilter.value)
)
const commandTotalPages = computed(() => Math.max(1, Math.ceil(filteredCommands.value.length / commandPageSize.value)))
const pagedCommands = computed(() => {
  const page = Math.min(commandPage.value, commandTotalPages.value)
  const start = (page - 1) * commandPageSize.value
  return filteredCommands.value.slice(start, start + commandPageSize.value)
})
const failureCount = computed(() =>
  deviceCommands.value.filter((command) => ['failed', 'error', 'timed_out'].includes(command.status)).length
)
const activeCommand = computed(
  () => deviceCommands.value.find((command) => command.id === activeCommandId.value) || deviceCommands.value[0] || null
)
const activeCommandRunning = computed(() =>
  Boolean(activeCommand.value && ['pending', 'claimed', 'running'].includes(activeCommand.value.status))
)
const activeCommandFailed = computed(() =>
  Boolean(activeCommand.value && ['failed', 'error', 'timed_out'].includes(activeCommand.value.status))
)
const activeCommandModeLabel = computed(() => {
  if (!activeCommand.value) return ''
  return props.lastDispatchedCommandId && activeCommand.value.id === props.lastDispatchedCommandId ? '本次命令' : '历史回放'
})
const activeCommandDeviceLabel = computed(() => {
  if (!activeCommand.value) return currentSlotLabel.value
  const dev = deviceById.value.get(activeCommand.value.deviceId)
  return formatDeviceSlotLabel(dev, activeCommand.value.deviceId, activeCommand.value.deviceId)
})
const activeCommandShortSlot = computed(() => {
  if (!activeCommand.value) return currentShortSlot.value
  const dev = deviceById.value.get(activeCommand.value.deviceId)
  return shortSlotTitle(dev, activeCommand.value.deviceId, activeCommand.value.deviceId)
})

watch(deviceId, (next, prev) => {
  if (next === prev) return
  allowOfflineQueue.value = false
  if (!deviceCommands.value.some((cmd) => cmd.id === activeCommandId.value)) {
    activeCommandId.value = deviceCommands.value[0]?.id || ''
  }
  commandPage.value = 1
})

watch([commandFilter, commandPageSize], () => {
  commandPage.value = 1
})

watch(commandTotalPages, (totalPages) => {
  if (commandPage.value > totalPages) commandPage.value = totalPages
})

function statusGroup(status: string) {
  if (['succeeded', 'success'].includes(status)) return 'success'
  if (['failed', 'error', 'timed_out'].includes(status)) return 'failed'
  return 'pending'
}

function statusLabel(status: string) {
  const labels: Record<string, string> = {
    pending: '等待执行',
    claimed: '等待回执',
    running: '等待回执',
    succeeded: '成功',
    success: '成功',
    failed: '失败',
    error: '失败',
    timed_out: '超时'
  }
  return labels[status] || status
}

function commandLabel(type: string) {
  const labels: Record<string, string> = {
    send_sms: '发送短信',
    at_command: 'AT 指令',
    query_signal: '查询信号',
    query_sim: '查询 SIM / SMSC',
    query_network: '查询网络',
    query_status: '全量状态刷新',
    ping: '网络 Ping',
    data_keepalive: '流量 Ping 保活',
    modem_airplane_toggle: '切换飞行模式',
    modem_hardreset: '模组硬重启',
    modem_poweroff: '槽位关机断电',
    modem_poweron: '槽位上电开机',
    esim_enable_profile: '启用 eSIM Profile',
    esim_disable_profile: '停用 eSIM Profile',
    esim_delete_profile: '删除 eSIM Profile',
    esim_refresh_profiles: '刷新 eSIM Profile'
  }
  return labels[type] || type.replace(/_/g, ' ')
}

const formatTime = formatShortSecTime

function formatPayload(command: DeviceCommand) {
  if (command.type === 'at_command') return String(command.payload.command || '-')
  if (command.type === 'ping') return String(command.payload.host || '-')
  const entries = Object.entries(command.payload || {})
  return entries.length ? entries.map(([key, value]) => `${key}=${String(value)}`).join(' · ') : '无附加参数'
}

function emptyResultMessage(command: DeviceCommand): string {
  if (command.status === 'timed_out') return '等待回执超时'
  if (command.status === 'failed' || command.status === 'error') return '执行失败，未返回错误详情'
  if (command.status === 'succeeded' || command.status === 'success') return '执行成功，无返回正文'
  if (command.status === 'pending') return '已入队等待执行'
  return '执行中，等待回执'
}

function summarizeHistoryRow(command: DeviceCommand): string {
  const raw = (command.result || '').trim()
  if (raw) {
    const firstLine = raw.split(/\r?\n/).map((line) => line.trim()).find(Boolean) || ''
    return firstLine.length > 64 ? `${firstLine.slice(0, 63)}…` : firstLine
  }
  const payloadText = formatPayload(command)
  if (payloadText && payloadText !== '无附加参数') {
    return `${payloadText} · ${emptyResultMessage(command)}`
  }
  return emptyResultMessage(command)
}

function onAdvancedToggle(ev: Event) {
  advancedOpen.value = (ev.target as HTMLDetailsElement).open
}

function scrollToResultCard() {
  resultCardRef.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

function selectHistoryCommand(command: DeviceCommand) {
  activeCommandId.value = command.id
  if (typeof window !== 'undefined' && window.innerWidth < 1200) {
    scrollToResultCard()
  }
}

function run(type: string, payload: Record<string, unknown> = {}) {
  const target = selectedDevice.value
  if (!target || !canDispatch.value) return
  emit('runCommand', type, payload, target.id)
}

function runAT() {
  const command = atCommand.value.trim()
  if (!command || !canDispatch.value) return
  run('at_command', { command })
}

function runPing() {
  const host = pingHost.value.trim()
  if (!host || !canDispatch.value) return
  run('ping', { host })
}

async function copyCommand(command: DeviceCommand) {
  const dev = deviceById.value.get(command.deviceId)
  const deviceLabel = formatDeviceSlotLabel(dev, command.deviceId, command.deviceId)
  const body = (command.result || '').trim() || emptyResultMessage(command)
  const content = [
    `终端: ${deviceLabel} [${command.deviceId}]`,
    `命令 ID: ${command.id}`,
    `时间: ${formatFullTime(command.completedAt || command.createdAt)}`,
    `状态: ${statusLabel(command.status)} (${command.status})`,
    `动作: ${commandLabel(command.type)} (${command.type})`,
    `参数: ${formatPayload(command)}`,
    `报文:\n${body}`
  ].join('\n')
  if (!(await copyText(content))) return
  copiedId.value = command.id
  toastSuccess(`已复制命令 ${command.id} 报文`)
  window.setTimeout(() => {
    if (copiedId.value === command.id) copiedId.value = ''
  }, 1500)
}
</script>

<template>
  <section class="page tools-page">
    <!-- Offline Guard Bar (auto-resets per slot) -->
    <div v-if="offline" class="card offline-guard-bar">
      <div>
        <b>{{ currentSlotLabel }} 当前离线</b>
        <small>诊断默认锁定；开启预入队后将在上线执行，切槽自动重置。</small>
      </div>
      <label class="toolbar" style="cursor: pointer">
        <span style="font-size: 12.5px; font-weight: 600">允许离线预入队</span>
        <span class="ui-switch">
          <input v-model="allowOfflineQueue" type="checkbox" />
          <span class="ui-switch-track"></span>
        </span>
      </label>
    </div>

    <!-- Compact Two-Column Cockpit: Left Controls + Right Result & History -->
    <div :class="['tools-cockpit', { 'top-gap': offline }]">
      <!-- Left Column: Quick Diagnostics + Advanced + Power/Reset -->
      <div class="tools-col-left">
        <section class="card tools-panel">
          <div class="card-head compact-head">
            <div style="min-width: 0">
              <b>快捷诊断</b>
              <small class="truncate-line">{{ currentSlotLabel }}</small>
            </div>
            <span :class="['status', offline ? 'danger' : 'ok']">
              {{ offline ? (allowOfflineQueue ? '离线预入队' : '离线') : '在线' }}
            </span>
          </div>

          <div class="tools-actions-grid">
            <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('at_command', { command: 'ATI' })">
              <b>模组固件</b>
              <span>ATI 型号</span>
            </button>
            <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('query_signal')">
              <b>信号质量</b>
              <span>AT+CSQ</span>
            </button>
            <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('query_sim')">
              <b>SIM / SMSC</b>
              <span>IMSI · 中心号</span>
            </button>
            <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('query_network')">
              <b>网络附着</b>
              <span>运营商注册</span>
            </button>
          </div>

          <!-- Inline execution status strip (crucial on mobile where result card is below) -->
          <div
            v-if="activeCommand"
            :class="['tools-inline-status', `is-${statusClass(activeCommand.status)}`]"
            role="status"
            aria-live="polite"
          >
            <button type="button" class="tools-inline-status-main" @click="scrollToResultCard">
              <span class="tools-inline-title">
                <b>{{ activeCommandShortSlot }} · {{ commandLabel(activeCommand.type) }} · {{ statusLabel(activeCommand.status) }}</b>
                <span class="mono tools-inline-id">{{ activeCommand.id }}</span>
              </span>
              <span class="tools-inline-link">查看结果 ↓</span>
            </button>
            <button
              v-if="activeCommandFailed"
              type="button"
              class="btn small"
              @click="emit('inspectLogs', activeCommand)"
            >
              查看日志
            </button>
          </div>

          <!-- Collapsible Advanced Diagnostics (Ping + Custom AT + Presets) -->
          <details class="tools-advanced-drawer" :open="advancedOpen" @toggle="onAdvancedToggle">
            <summary class="tools-advanced-summary">
              <div>
                <b>高级诊断</b>
                <small>网络 Ping · 自定义 AT 指令</small>
              </div>
              <span class="tools-advanced-caret">{{ advancedOpen ? '收起 ▴' : '展开 ▾' }}</span>
            </summary>

            <div class="tools-ping">
              <div>
                <label>
                  模组网络 Ping
                  <small v-if="!supportsDataPing" class="muted">（当前模组型号暂未适配蜂窝 AT Ping）</small>
                </label>
                <input
                  v-model="pingHost"
                  class="field mono"
                  placeholder="8.8.8.8"
                  :disabled="!canDispatch || !supportsDataPing"
                  @keydown.enter="runPing"
                />
              </div>
              <button
                class="btn primary small"
                type="button"
                :disabled="!canDispatch || !supportsDataPing || !pingHost.trim()"
                :title="supportsDataPing ? '通过模组蜂窝网络执行 Ping 探测' : '当前模组型号暂未适配蜂窝 AT Ping 流量保活'"
                @click="runPing"
              >
                Ping
              </button>
            </div>

            <div class="tools-at-body">
              <label>自定义 AT 指令</label>
              <div class="tools-at-input">
                <input v-model="atCommand" class="field mono" placeholder="AT+CSQ" :disabled="!canDispatch" @keydown.enter="runAT" />
                <button class="btn primary small" type="button" :disabled="!canDispatch || !atCommand.trim()" @click="runAT">发送</button>
              </div>
              <div class="tools-at-presets">
                <button class="pill-btn" type="button" @click="atCommand = 'AT+CSQ'">AT+CSQ</button>
                <button class="pill-btn" type="button" @click="atCommand = 'AT+CSCA?'">AT+CSCA?</button>
                <button class="pill-btn" type="button" @click="atCommand = 'AT+CNUM'">AT+CNUM</button>
                <button class="pill-btn" type="button" @click="atCommand = iccidPresetCmd">{{ iccidPresetCmd }}</button>
                <button class="pill-btn" type="button" @click="atCommand = 'AT+CIMI'">AT+CIMI</button>
                <button class="pill-btn" type="button" @click="atCommand = 'AT+COPS?'">AT+COPS?</button>
                <button class="pill-btn" type="button" @click="atCommand = 'AT+CEREG?'">AT+CEREG?</button>
              </div>
            </div>
          </details>
        </section>

        <!-- Operator USSD Query Console (moved from crowded Dialer tabs) -->
        <section class="card tools-panel tools-ussd-card">
          <div class="card-head compact-head">
            <div style="min-width: 0">
              <b>运营商 USSD 查询</b>
              <small class="truncate-line">Wi-Fi Calling 已注册时优先走 IMS，否则走蜂窝 AT+CUSD</small>
            </div>
            <span v-if="ussdResponse?.waitingReply" class="status warn">等待回复</span>
            <span v-else class="status gray">USSD</span>
          </div>

          <div class="tools-ussd-body">
            <div v-if="ussdLineOptions.length > 0" class="send-field-group">
              <label>查询号码 / 线路</label>
              <UiSelect
                v-model="ussdIccid"
                :options="ussdLineOptions"
                size="sm"
                block
                aria-label="选择 USSD 查询号码线路"
              />
            </div>

            <div class="filter-pills">
              <button class="pill-btn" type="button" :disabled="ussdBusy || !canSendUssd" @click="triggerQuickUssd('*100#')">*100# 查余额</button>
              <button class="pill-btn" type="button" :disabled="ussdBusy || !canSendUssd" @click="triggerQuickUssd('*#100#')">*#100# 本机号</button>
              <button class="pill-btn" type="button" :disabled="ussdBusy || !canSendUssd" @click="triggerQuickUssd('*185#')">*185# DITO</button>
              <button class="pill-btn" type="button" :disabled="ussdBusy || !canSendUssd" @click="triggerQuickUssd('*111#')">*111# 服务菜单</button>
              <button class="pill-btn" type="button" :disabled="ussdBusy || !canSendUssd" @click="triggerQuickUssd('#123#')">#123# 账单</button>
            </div>

            <form class="ussd-input-row" @submit.prevent="submitUssd">
              <input
                v-model="ussdInput"
                class="field mono"
                :placeholder="ussdResponse?.waitingReply ? '输入菜单序号回复（例如 1）...' : '输入 USSD 代码，如 *100#'"
              />
              <button class="btn primary small" type="submit" :disabled="ussdBusy || !ussdInput.trim() || !canSendUssd">
                {{ ussdBusy ? '查询中...' : ussdResponse?.waitingReply ? '发送回复' : '发送' }}
              </button>
              <button
                v-if="ussdResponse?.waitingReply"
                class="btn small"
                type="button"
                :disabled="ussdBusy"
                @click="emit('sendUssd', '', false, true)"
              >
                结束
              </button>
            </form>

            <pre :class="['ussd-output mono tools-ussd-output', { 'is-empty': !ussdResponse }]">{{
              ussdResponse
                ? `[${ussdResponse.channel.toUpperCase()}${ussdResponse.lineLabel ? ` · ${ussdResponse.lineLabel}` : ''}] ${ussdResponse.text}`
                : '选择上方快捷指令或输入 *代码# 实时查询运营商余额、本机号或套餐菜单。'
            }}</pre>
          </div>
        </section>

        <div class="card esim-audit-link-bar">
          <div>
            <b>电源与硬件复位控制</b>
            <small>重搜网、软/硬重启与独立槽位上/断电已收归「终端与桥接」统一管理</small>
          </div>
          <button class="btn small" type="button" @click="emit('openDevices')">前往终端卡片 →</button>
        </div>
      </div>

      <!-- Right Column: Command Result + Slim Command History -->
      <div class="tools-col-right">
        <section id="tools-result-card" ref="resultCardRef" class="card tools-terminal-card">
          <div class="card-head compact-head">
            <div style="min-width: 0">
              <div class="tools-result-heading">
                <b>命令结果</b>
                <span
                  v-if="activeCommand"
                  :class="['tools-mode-pill', activeCommandModeLabel === '本次命令' ? 'is-live' : 'is-replay']"
                >
                  {{ activeCommandModeLabel }}
                </span>
              </div>
              <small v-if="activeCommand" class="mono tools-result-sub">
                {{ activeCommandDeviceLabel }} · {{ commandLabel(activeCommand.type) }} · {{ activeCommand.id }}
              </small>
              <small v-else>选择左侧快捷诊断或下方历史记录查看报文</small>
            </div>
            <span v-if="activeCommand" :class="['status', statusClass(activeCommand.status)]">
              {{ statusLabel(activeCommand.status) }}
            </span>
            <span v-else class="status gray">待命</span>
          </div>

          <div v-if="activeCommand" class="tools-result-meta-strip mono">
            <span>时间：{{ formatFullTime(activeCommand.completedAt || activeCommand.createdAt) }}</span>
            <span v-if="formatPayload(activeCommand) !== '无附加参数'">参数：{{ formatPayload(activeCommand) }}</span>
          </div>

          <div
            :class="[
              'tools-output-surface',
              {
                'is-error': activeCommandFailed,
                'is-muted': !activeCommand || (!(activeCommand.result || '').trim() && !activeCommandFailed && !activeCommandRunning)
              }
            ]"
          >
            <div v-if="activeCommandRunning" class="tools-command-waiting">
              <span class="tools-pulse"></span>
              <div>
                <b>{{ activeCommand?.status === 'pending' ? '命令已入队，等待执行...' : '命令执行中，等待回执...' }}</b>
                <small>槽位 {{ activeCommandShortSlot }} · {{ activeCommand?.id }} · 收到回执后自动更新</small>
              </div>
            </div>
            <template v-else-if="activeCommand">
              {{ (activeCommand.result || '').trim() || emptyResultMessage(activeCommand) }}
            </template>
            <template v-else>
              点击左侧「快捷诊断」或下方历史记录，返回报文将展示在此处。
            </template>
          </div>

          <div class="tools-terminal-foot">
            <div v-if="activeCommand" class="toolbar tools-result-links">
              <button
                :class="['btn small', activeCommandFailed ? 'primary' : '']"
                type="button"
                @click="emit('inspectLogs', activeCommand)"
              >
                查看相关日志
              </button>
              <button class="btn small" type="button" @click="emit('inspectAudit', activeCommand)">
                查看操作审计
              </button>
            </div>
            <small v-else class="mono">{{ currentShortSlot }}</small>

            <button v-if="activeCommand" class="btn small" type="button" @click="copyCommand(activeCommand)">
              <AppIcon :name="copiedId === activeCommand.id ? 'check' : 'copy'" :size="13" />
              <span>{{ copiedId === activeCommand.id ? '已复制' : '复制报文' }}</span>
            </button>
          </div>
        </section>

        <!-- Slim Command History -->
        <section class="card tools-history">
          <div class="card-head compact-head">
            <div style="min-width: 0">
              <b>命令历史</b>
              <small class="truncate-line">{{ currentShortSlot }} · 共 {{ deviceCommands.length }} 条</small>
            </div>
            <div class="toolbar" style="gap: 6px">
              <span v-if="failureCount" class="status danger">{{ failureCount }} 异常</span>
              <UiSelect
                v-model="commandFilter"
                :options="commandFilterOptions"
                size="sm"
                align="right"
                aria-label="筛选命令历史状态"
              />
            </div>
          </div>

          <div v-if="filteredCommands.length" class="tools-command-list">
            <div
              v-for="command in pagedCommands"
              :key="command.id"
              :class="['tools-command-row', { selected: activeCommand?.id === command.id }]"
            >
              <button
                type="button"
                class="tools-command-trigger"
                :aria-current="activeCommand?.id === command.id ? 'true' : undefined"
                @click="selectHistoryCommand(command)"
              >
                <span class="tools-command-meta">
                  <time class="mono">{{ formatTime(command.createdAt) }}</time>
                  <span :class="['status', statusClass(command.status)]">{{ statusLabel(command.status) }}</span>
                </span>
                <span class="tools-command-main">
                  <span class="tools-command-title-line">
                    <b>{{ commandLabel(command.type) }}</b>
                    <code class="mono tools-command-id-chip">{{ command.id }}</code>
                  </span>
                  <span class="tools-command-summary mono">{{ summarizeHistoryRow(command) }}</span>
                </span>
              </button>

              <div class="tools-command-row-actions">
                <button
                  v-if="['failed', 'error', 'timed_out'].includes(command.status)"
                  class="btn small"
                  type="button"
                  @click="emit('inspectLogs', command)"
                >
                  日志
                </button>
                <button class="btn small" type="button" @click="copyCommand(command)">
                  {{ copiedId === command.id ? '已复制' : '复制' }}
                </button>
              </div>
            </div>
          </div>
          <div v-else class="empty empty-compact"><b>暂无匹配的命令记录</b><small>下发诊断指令后将自动记录在此处。</small></div>

          <PaginationBar
            v-if="filteredCommands.length > commandPageSize"
            compact
            :page="commandPage"
            :page-size="commandPageSize"
            :total="filteredCommands.length"
            @change="commandPage = $event"
            @page-size-change="commandPageSize = $event"
          />
        </section>
      </div>
    </div>
  </section>
</template>
