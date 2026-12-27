<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import TranscriptList from '../components/TranscriptList.vue'
import UiSelect, { type UiSelectOption } from '../components/UiSelect.vue'
import type {
  CallRecord,
  CallTranslationConfig,
  CallTranslationTestResult,
  Device,
  EsimProfile,
  USSDResponse,
  VoWiFiConfig,
  VoWiFiStateSnapshot
} from '../types'
import { syncedNowMs } from '../composables/useServerClock'
import type { AudioBridgeStatus } from '../utils/callAudio'
import {
  activeSimCarrierLabel,
  activeSimPhone,
  computeCallElapsedSec,
  copyText,
  formatCallDuration,
  formatLogTime,
  formatTime,
  getCallAnswerSupport,
  getDeviceCellularVoiceState,
  shortDeviceName,
  statusClass
} from '../utils/ui'

const selectedDeviceId = defineModel<string>('selectedDeviceId', { required: true })
const dialNumber = defineModel<string>('dialNumber', { required: true })
const dialChannel = defineModel<'auto' | 'vowifi' | 'cellular'>('dialChannel', { required: true })

const ikePortOptions: UiSelectOption[] = [
  { value: 0, label: '标准 UDP 500 → 4500' },
  { value: 4500, label: '直走 UDP 4500 (NAT-T 穿透)' }
]

const sipTransportOptions: UiSelectOption[] = [
  { value: '', label: '自动（推荐 TCP）' },
  { value: 'tcp', label: 'TCP' },
  { value: 'udp', label: 'UDP' }
]

const translationProviderOptions: UiSelectOption[] = [
  { value: 'openai', label: 'OpenAI 兼容 API（Whisper + Chat / Groq / 硅基流动）' },
  { value: 'gemini', label: 'Google Gemini 原生音频（单次直出原文+译文）' }
]

const sourceLanguageOptions: UiSelectOption[] = [
  { value: 'en', label: '英语 (en)' },
  { value: 'auto', label: '自动检测 (auto)' },
  { value: 'ja', label: '日语 (ja)' },
  { value: 'ko', label: '韩语 (ko)' },
  { value: 'zh', label: '中文 (zh)' }
]

const targetLanguageOptions: UiSelectOption[] = [
  { value: 'zh-CN', label: '简体中文 (zh-CN)' },
  { value: 'zh-TW', label: '繁体中文 (zh-TW)' },
  { value: 'en', label: 'English (en)' }
]

const props = defineProps<{
  mode?: 'call' | 'settings'
  devices: Device[]
  profiles?: EsimProfile[]
  vowifiConfigs: VoWiFiConfig[]
  vowifiStates: VoWiFiStateSnapshot[]
  calls: CallRecord[]
  activeCall: CallRecord | null
  audioStatus: AudioBridgeStatus
  dialBusy: boolean
  vowifiBusy: boolean
  ussdBusy: boolean
  ussdResponse: USSDResponse | null
  translationConfig: CallTranslationConfig
  translationBusy: boolean
  translationToggling: boolean
  translationTesting: boolean
  translationTestResult: CallTranslationTestResult | null
}>()

const emit = defineEmits<{
  dial: []
  answer: [callId: string]
  hangup: [callId: string]
  toggleMute: [callId: string, muted: boolean]
  toggleTranslation: [callId: string, enabled: boolean]
  saveTranslationConfig: [config: CallTranslationConfig]
  testTranslationConfig: [config: CallTranslationConfig]
  keypadPress: [key: string]
  deleteCall: [callId: string]
  saveVoWiFi: [config: VoWiFiConfig]
  connectVoWiFi: [deviceId: string]
  disconnectVoWiFi: [deviceId: string]
  sendUssd: [code: string, reply: boolean, cancel: boolean]
  jumpSms: [deviceId: string, phone: string]
  openSettings: []
  openToolsUssd: [code: string]
}>()

const keypadRows = [
  [
    { digit: '1', sub: 'VOICEMAIL' },
    { digit: '2', sub: 'ABC' },
    { digit: '3', sub: 'DEF' }
  ],
  [
    { digit: '4', sub: 'GHI' },
    { digit: '5', sub: 'JKL' },
    { digit: '6', sub: 'MNO' }
  ],
  [
    { digit: '7', sub: 'PQRS' },
    { digit: '8', sub: 'TUV' },
    { digit: '9', sub: 'WXYZ' }
  ],
  [
    { digit: '*', sub: '' },
    { digit: '0', sub: '+' },
    { digit: '#', sub: '' }
  ]
]

const rightTab = ref<'history' | 'live'>('history')
const mobileView = ref<'keypad' | 'history' | 'live'>('keypad')
const callFilterDevice = ref<'current' | 'all'>('current')
const liveTranscriptEl = ref<HTMLElement | null>(null)
const liveStageEl = ref<HTMLElement | null>(null)
const subtitleLargeFont = ref(false)
const copiedTranscriptCallId = ref('')
const inCallDtmfHistory = ref('')
const forceOpenSeparateChat = ref(false)
const isSettingsMode = computed(() => props.mode === 'settings')
const isUssdPattern = computed(() => {
  const raw = dialNumber.value.trim()
  return raw.length >= 3 && (raw.startsWith('*') || raw.startsWith('#')) && raw.endsWith('#')
})

function buildTranslationForm(src: CallTranslationConfig): CallTranslationConfig {
  return {
    ...src,
    openaiApiKey: '',
    chatApiKey: '',
    geminiApiKey: ''
  }
}

const translationForm = ref<CallTranslationConfig>(buildTranslationForm(props.translationConfig))
const lastSyncedTranslationJson = ref('')
const forceSyncTranslationForm = ref(true)

watch(
  () => props.translationConfig,
  (next) => {
    const candidate = buildTranslationForm(next)
    const candidateJson = JSON.stringify(candidate)
    const isDirty = lastSyncedTranslationJson.value !== '' && JSON.stringify(translationForm.value) !== lastSyncedTranslationJson.value
    if (forceSyncTranslationForm.value || !isDirty) {
      translationForm.value = candidate
      lastSyncedTranslationJson.value = candidateJson
      forceSyncTranslationForm.value = false
    }
  },
  { immediate: true, deep: true }
)

watch(
  () => props.translationBusy,
  (busy, prev) => {
    if (prev && !busy) {
      void nextTick(() => {
        forceSyncTranslationForm.value = false
      })
    }
  }
)

const liveConsoleCall = computed<CallRecord | null>(() => {
  if (props.activeCall && props.activeCall.channel === 'vowifi') {
    return props.activeCall
  }
  const curId = currentDevice.value?.id
  if (curId) {
    return props.calls.find((c) => c.deviceId === curId && (c.transcript?.length || 0) > 0) ?? null
  }
  return props.calls.find((c) => (c.transcript?.length || 0) > 0) ?? null
})

const isLikelyReasoningChatModel = computed(() => {
  const m = (translationForm.value.chatModel || '').trim().toLowerCase()
  if (!m) return false
  return /^(gpt-[56]|o[134](-|$)|deepseek-r1|qwq)/.test(m) || m.includes('reasoner') || m.includes('thinking')
})

const transcriptPinnedToBottom = ref(true)
const stagePinnedToBottom = ref(true)

function onLiveTranscriptScroll() {
  const el = liveTranscriptEl.value
  if (!el) return
  transcriptPinnedToBottom.value = el.scrollHeight - el.scrollTop - el.clientHeight <= 48
}

function onLiveStageScroll() {
  const el = liveStageEl.value
  if (!el) return
  stagePinnedToBottom.value = el.scrollHeight - el.scrollTop - el.clientHeight <= 60
}

watch(
  () => props.activeCall?.id,
  () => {
    transcriptPinnedToBottom.value = true
    stagePinnedToBottom.value = true
    inCallDtmfHistory.value = ''
  }
)

watch(
  () => (props.activeCall?.channel === 'vowifi' && (props.activeCall.translateEnabled || (props.activeCall.transcript?.length || 0) > 0) ? props.activeCall.id : ''),
  (callId, prevId) => {
    if (callId && callId !== prevId) {
      rightTab.value = 'live'
    }
  },
  { immediate: true }
)

watch(
  () => {
    const list = liveConsoleCall.value?.transcript
    if (!list?.length) return '0'
    const last = list[list.length - 1]
    return `${liveConsoleCall.value?.id}:${list.length}:${last.id}:${last.revision || 0}:${last.translated?.length || 0}:${last.original?.length || 0}`
  },
  () => {
    void nextTick(() => {
      const inlineEl = liveTranscriptEl.value
      if (inlineEl && transcriptPinnedToBottom.value) {
        inlineEl.scrollTop = inlineEl.scrollHeight
      }
      const stageEl = liveStageEl.value
      if (stageEl && stagePinnedToBottom.value) {
        stageEl.scrollTop = stageEl.scrollHeight
      }
    })
  }
)

function selectMobileTab(tab: 'keypad' | 'history' | 'live') {
  mobileView.value = tab
  if (tab !== 'keypad') {
    rightTab.value = tab
  }
}

function openLiveStageTab() {
  rightTab.value = 'live'
  mobileView.value = 'live'
}

function applyTranslationPreset(preset: 'gemini' | 'groq' | 'siliconflow' | 'openai' | 'nas') {
  translationForm.value.enabled = true
  translationForm.value.autoStart = true
  if (preset === 'gemini') {
    translationForm.value.provider = 'gemini'
    translationForm.value.geminiBaseUrl = 'https://generativelanguage.googleapis.com'
    translationForm.value.geminiModel = 'gemini-2.5-flash'
  } else if (preset === 'groq') {
    translationForm.value.provider = 'openai'
    translationForm.value.openaiBaseUrl = 'https://api.groq.com/openai/v1'
    translationForm.value.asrModel = 'whisper-large-v3-turbo'
    translationForm.value.chatBaseUrl = ''
    translationForm.value.chatModel = 'llama-3.3-70b-versatile'
  } else if (preset === 'siliconflow') {
    translationForm.value.provider = 'openai'
    translationForm.value.openaiBaseUrl = 'https://api.siliconflow.cn/v1'
    translationForm.value.asrModel = 'FunAudioLLM/SenseVoiceSmall'
    translationForm.value.chatBaseUrl = ''
    translationForm.value.chatModel = 'Qwen/Qwen2.5-7B-Instruct'
  } else if (preset === 'nas') {
    translationForm.value.provider = 'openai'
    if (!translationForm.value.openaiBaseUrl || translationForm.value.openaiBaseUrl.includes('api.openai.com')) {
      translationForm.value.openaiBaseUrl = 'http://192.168.1.100:8000/v1'
    }
    if (!translationForm.value.openaiApiKey && !props.translationConfig.hasOpenaiApiKey) {
      translationForm.value.openaiApiKey = 'local'
    }
    translationForm.value.asrModel = 'deepdml/faster-whisper-large-v3-turbo-ct2'
    if (!translationForm.value.chatModel) {
      translationForm.value.chatModel = 'gpt-4o-mini'
    }
    forceOpenSeparateChat.value = true
  } else {
    translationForm.value.provider = 'openai'
    translationForm.value.openaiBaseUrl = 'https://api.openai.com/v1'
    translationForm.value.asrModel = 'whisper-1'
    translationForm.value.chatBaseUrl = ''
    translationForm.value.chatModel = 'gpt-4o-mini'
  }
}

function submitTranslationConfig() {
  forceSyncTranslationForm.value = true
  emit('saveTranslationConfig', {
    ...translationForm.value,
    enabled: true
  })
}

function toggleQuickAutoTranslate(ev: Event) {
  const checked = (ev.target as HTMLInputElement).checked
  translationForm.value.autoStart = checked
  translationForm.value.enabled = true
  forceSyncTranslationForm.value = true
  emit('saveTranslationConfig', {
    ...translationForm.value,
    enabled: true,
    autoStart: checked
  })
}

function onDialerKeypadPress(digit: string) {
  if (props.activeCall && ['early_media', 'active'].includes(props.activeCall.state)) {
    inCallDtmfHistory.value = `${inCallDtmfHistory.value}${digit}`.slice(-18)
  }
  emit('keypadPress', digit)
}

function triggerTestTranslationConfig() {
  emit('testTranslationConfig', { ...translationForm.value })
}

function openTranslationSettingsTab() {
  emit('openSettings')
}

async function copyCallTranscript(call: CallRecord) {
  const lines = (call.transcript || []).map((seg) => {
    const time = formatTime(seg.timestamp)
    const zh = seg.translated ? `\n  译文: ${seg.translated}` : ''
    return `[${time}] ${seg.original}${zh}`
  })
  if (!lines.length) return
  if (await copyText(lines.join('\n'))) {
    copiedTranscriptCallId.value = call.id
    window.setTimeout(() => {
      if (copiedTranscriptCallId.value === call.id) copiedTranscriptCallId.value = ''
    }, 1800)
  }
}

const currentDevice = computed(() => props.devices.find((d) => d.id === selectedDeviceId.value) ?? props.devices[0] ?? null)
const currentState = computed<VoWiFiStateSnapshot | null>(
  () => props.vowifiStates.find((s) => s.deviceId === currentDevice.value?.id) ?? null
)
const safeActionUrl = computed(() => {
  const raw = (currentState.value?.actionUrl || '').trim()
  if (!raw) return ''
  try {
    const parsed = new URL(raw)
    return parsed.protocol === 'https:' || parsed.protocol === 'http:' ? parsed.toString() : ''
  } catch {
    return ''
  }
})
const cellularVoiceState = computed<'supported' | 'unsupported' | 'unknown'>(() => getDeviceCellularVoiceState(currentDevice.value))
const isDataOnlyCellularModem = computed(() => cellularVoiceState.value === 'unsupported')
const isCellularVoiceUnknown = computed(() => cellularVoiceState.value === 'unknown')
const activeCallAnswerSupport = computed(() => getCallAnswerSupport(props.activeCall, props.devices))
const dialBlockedByDataOnly = computed(() => {
  if (isUssdPattern.value) return false
  if (dialChannel.value === 'vowifi') return !currentState.value?.active
  if (dialChannel.value === 'cellular') return isDataOnlyCellularModem.value
  return isDataOnlyCellularModem.value && !currentState.value?.active
})
const dialBlockedReason = computed(() => {
  if (dialChannel.value === 'vowifi' && !currentState.value?.active) {
    return '当前插槽尚未连接 Wi-Fi Calling，请先连接或前往配置'
  }
  if (isDataOnlyCellularModem.value && !currentState.value?.active) {
    return '当前插槽为数传模组，不支持蜂窝语音，请先连接 Wi-Fi Calling'
  }
  if (dialChannel.value === 'cellular' && isDataOnlyCellularModem.value) {
    return '当前插槽为数传模组，不支持蜂窝直拨，请切换为 Wi-Fi Calling'
  }
  return ''
})

function openWebsheetAction() {
  const url = safeActionUrl.value
  if (!url) return
  const postData = (currentState.value?.actionPostData || '').trim()
  if (!postData) {
    window.open(url, '_blank', 'noopener,noreferrer')
    return
  }
  const form = document.createElement('form')
  form.method = 'POST'
  form.action = url
  form.target = '_blank'
  form.rel = 'noopener noreferrer'
  const params = new URLSearchParams(postData)
  if ([...params.keys()].length > 0) {
    for (const [key, val] of params.entries()) {
      const input = document.createElement('input')
      input.type = 'hidden'
      input.name = key
      input.value = val
      form.appendChild(input)
    }
  } else {
    const input = document.createElement('input')
    input.type = 'hidden'
    input.name = 'data'
    input.value = postData
    form.appendChild(input)
  }
  document.body.appendChild(form)
  form.submit()
  form.remove()
}

const configForm = ref<VoWiFiConfig>({
  deviceId: '',
  enabled: false,
  autoSmsOverIms: true,
  imei: '',
  epdg: '',
  proxyUrl: '',
  ikePort: 0,
  transport: '',
  sipPort: 0,
  homeDomain: '',
  privateIdentity: '',
  publicIdentity: '',
  userAgent: '',
  geolocationCountry: ''
})

const lastSyncedDeviceId = ref('')
const lastSyncedConfigJson = ref('')

function buildConfigForm(devId: string, existing?: VoWiFiConfig): VoWiFiConfig {
  if (existing) {
    return {
      deviceId: devId,
      enabled: existing.enabled,
      autoSmsOverIms: existing.autoSmsOverIms,
      imei: existing.imei || '',
      epdg: existing.epdg || '',
      proxyUrl: existing.proxyUrl || '',
      ikePort: existing.ikePort || 0,
      transport: existing.transport || '',
      sipPort: existing.sipPort || 0,
      homeDomain: existing.homeDomain || '',
      privateIdentity: existing.privateIdentity || '',
      publicIdentity: existing.publicIdentity || '',
      userAgent: existing.userAgent || '',
      geolocationCountry: existing.geolocationCountry || ''
    }
  }
  return {
    deviceId: devId,
    enabled: false,
    autoSmsOverIms: true,
    imei: '',
    epdg: '',
    proxyUrl: '',
    ikePort: 0,
    transport: '',
    sipPort: 0,
    homeDomain: '',
    privateIdentity: '',
    publicIdentity: '',
    userAgent: '',
    geolocationCountry: ''
  }
}

watch(
  [() => currentDevice.value?.id, () => props.vowifiConfigs],
  ([devId]) => {
    if (!devId) return
    const existing = props.vowifiConfigs.find((c) => c.deviceId === devId)
    const next = buildConfigForm(devId, existing)
    const nextJson = JSON.stringify(next)
    const deviceSwitched = devId !== lastSyncedDeviceId.value
    const isDirty = lastSyncedDeviceId.value === devId && JSON.stringify(configForm.value) !== lastSyncedConfigJson.value
    if (deviceSwitched || !isDirty) {
      configForm.value = next
      lastSyncedDeviceId.value = devId
      lastSyncedConfigJson.value = nextJson
    }
  },
  { immediate: true, deep: true }
)

const filteredCalls = computed(() => {
  if (callFilterDevice.value === 'all' || !currentDevice.value) return props.calls
  return props.calls.filter((c) => c.deviceId === currentDevice.value?.id)
})

function vowifiStatusLabel(status?: string): string {
  const map: Record<string, string> = {
    idle: '未连接',
    connecting: '正在建立隧道',
    authenticating: 'SIM 鉴权中',
    registered: 'IMS 已注册',
    reconnecting: '断线重连中',
    action_required: '需登记 E911 地址',
    failed: '连接失败',
    offline: '终端离线',
    closed: '已关闭'
  }
  return map[status || 'idle'] || status || '未连接'
}

const callClockNowMs = ref(syncedNowMs())
let callTicker: number | null = null

watch(
  () => (props.activeCall ? `${props.activeCall.id}:${props.activeCall.state}:${props.activeCall.durationSec}` : ''),
  (key) => {
    callClockNowMs.value = syncedNowMs()
    if (key) {
      if (callTicker === null) {
        callTicker = window.setInterval(() => {
          callClockNowMs.value = syncedNowMs()
        }, 1000)
      }
    } else if (callTicker !== null) {
      window.clearInterval(callTicker)
      callTicker = null
    }
  },
  { immediate: true }
)

onBeforeUnmount(() => {
  if (callTicker !== null) {
    window.clearInterval(callTicker)
    callTicker = null
  }
})

function callStateLabel(call: CallRecord): string {
  const isLive = props.activeCall?.id === call.id
  const elapsed = isLive ? computeCallElapsedSec(call, callClockNowMs.value) : call.durationSec
  const map: Record<string, string> = {
    dialing: isLive ? `正在呼叫 · ${formatCallDuration(elapsed)}` : '正在发起呼叫...',
    ringing: `${call.direction === 'incoming' ? '来电振铃' : '对方振铃'} · ${formatCallDuration(elapsed)}`,
    early_media: `早期媒体 · ${formatCallDuration(elapsed)}`,
    answering: '正在接听...',
    active: `通话中 · ${formatCallDuration(elapsed)}`,
    ending: '正在挂断...',
    ended: call.durationSec > 0 ? `已通话 ${formatCallDuration(call.durationSec)}` : '已挂断',
    missed: '未接来电',
    failed: '呼叫失败'
  }
  return map[call.state] || call.state
}

function formatDuration(sec: number): string {
  return formatCallDuration(sec)
}

function backspaceDial() {
  dialNumber.value = dialNumber.value.slice(0, -1)
}

function appendPlus() {
  if (!dialNumber.value.startsWith('+')) {
    dialNumber.value = `+${dialNumber.value}`
  }
}

function redial(call: CallRecord) {
  selectedDeviceId.value = call.deviceId
  dialNumber.value = call.remoteNumber
  if (call.channel === 'vowifi' || call.channel === 'cellular') {
    dialChannel.value = call.channel
  }
  mobileView.value = 'keypad'
}

watch(
  () => props.activeCall?.id,
  (id) => {
    if (id) {
      mobileView.value = 'keypad'
    }
  }
)

function generatePhoneImei() {
  const seed = currentDevice.value?.deviceId || 'smshub'
  let hash = 2166136261
  for (let i = 0; i < seed.length; i++) {
    hash ^= seed.charCodeAt(i)
    hash = Math.imul(hash, 16777619) >>> 0
  }
  let base = '35391811' // Samsung Galaxy S23 VoWiFi-certified TAC
  while (base.length < 14) {
    hash = (Math.imul(hash, 1664525) + 1013904223) >>> 0
    base += String(hash % 10)
  }
  let sum = 0
  for (let i = 0; i < 14; i++) {
    let d = Number(base[i])
    if (i % 2 === 1) {
      d *= 2
      if (d > 9) d -= 9
    }
    sum += d
  }
  configForm.value.imei = `${base}${(10 - (sum % 10)) % 10}`
}

function submitSaveConfig() {
  if (!currentDevice.value) return
  const payload: VoWiFiConfig = {
    ...configForm.value,
    deviceId: currentDevice.value.id,
    ikePort: Number(configForm.value.ikePort || 0),
    sipPort: Number(configForm.value.sipPort || 0)
  }
  lastSyncedDeviceId.value = currentDevice.value.id
  lastSyncedConfigJson.value = JSON.stringify(payload)
  emit('saveVoWiFi', payload)
}

function submitDialOrUssd() {
  if (isUssdPattern.value) {
    emit('openToolsUssd', dialNumber.value.trim())
    return
  }
  if (dialBlockedByDataOnly.value) return
  emit('dial')
}
</script>

<template>
  <section class="page dialer-page">
    <div v-if="devices.length === 0" class="card empty">
      <b>暂无已识别模组终端</b>
      <small>请先连接 ESP32-C3 USB 透明桥，识别到 SIM/eSIM 后即可启用 Wi-Fi Calling 与拨号。</small>
    </div>

    <template v-else>
      <div v-if="currentDevice" class="v2-compact-bar">
        <div class="toolbar">
          <span :class="['quiet-dot', currentDevice.status === 'online' ? 'ok' : '']"></span>
          <b>{{ shortDeviceName(currentDevice.name, 18) }}</b>
          <span v-if="activeSimCarrierLabel(currentDevice, profiles)" class="slot-tag">
            {{ activeSimCarrierLabel(currentDevice, profiles) }}
          </span>
          <span class="muted mono" style="font-size: 12px">{{ activeSimPhone(currentDevice, profiles) || '' }}</span>
          <span :class="['status', statusClass(currentState?.status || 'idle')]">
            VoWiFi · {{ vowifiStatusLabel(currentState?.status) }}
          </span>
        </div>
        <div class="toolbar">
          <button
            v-if="!currentState?.active"
            class="btn small primary"
            type="button"
            :disabled="vowifiBusy || currentDevice.status !== 'online'"
            :title="currentDevice.status !== 'online' ? '需模组在线以读取 SIM 卡 EAP-AKA 鉴权参数' : '建立 IPSec 隧道并注册 IMS'"
            @click="emit('connectVoWiFi', currentDevice.id)"
          >
            <AppIcon name="wifi" :size="14" />
            <span>{{ vowifiBusy ? '握手中...' : '连接 Wi-Fi Calling' }}</span>
          </button>
          <button
            v-else
            class="btn small"
            type="button"
            :disabled="vowifiBusy"
            @click="emit('disconnectVoWiFi', currentDevice.id)"
          >
            断开 Wi-Fi Calling
          </button>
          <button v-if="!isSettingsMode" class="btn small" type="button" @click="emit('openSettings')">
            VoWiFi 与翻译设置
          </button>
        </div>
      </div>

      <!-- SETTINGS MODE: Dedicated VoWiFi + Live Call Translation Config -->
      <div v-if="isSettingsMode" class="dialer-settings-grid top-gap">
        <section class="card">
          <div class="card-head">
            <div>
              <b>Wi-Fi Calling (IMS) 隧道配置</b>
              <small>针对当前插槽 {{ currentDevice ? shortDeviceName(currentDevice.name, 16) : '' }} 配置 IPSec ePDG 鉴权与 IMS 参数</small>
            </div>
            <span :class="['status', statusClass(currentState?.status || 'idle')]">
              {{ vowifiStatusLabel(currentState?.status) }}
            </span>
          </div>
          <div class="vowifi-body">
            <div class="vowifi-pipeline">
              <div :class="['vowifi-stage', { 'is-done': currentState?.active || ['authenticating', 'registered'].includes(currentState?.status || '') }]">
                <span>1</span>
                <div><b>SIM EAP-AKA</b><small>串口 APDU 双向鉴权</small></div>
              </div>
              <div :class="['vowifi-stage', { 'is-done': Boolean(currentState?.innerIp) }]">
                <span>2</span>
                <div><b>IPSec ePDG</b><small>加密内网隧道建立</small></div>
              </div>
              <div :class="['vowifi-stage', { 'is-done': currentState?.status === 'registered' }]">
                <span>3</span>
                <div><b>IMS SIP 注册</b><small>语音与短信就绪</small></div>
              </div>
            </div>

            <details v-if="currentState?.active || currentState?.innerIp || currentState?.imsi" open class="vowifi-advanced">
              <summary>IMS 链路与隧道实时遥测</summary>
              <div class="vowifi-telemetry top-gap">
                <div>
                  <span>SIM PLMN / IMSI</span>
                  <b class="mono">{{ currentState?.mccMnc || '-' }} · {{ currentState?.imsi || currentDevice?.imsi || '-' }}</b>
                </div>
                <div>
                  <span>终端 IMEI</span>
                  <b class="mono">{{ currentState?.imei || currentDevice?.imei || '自动读取' }}</b>
                </div>
                <div>
                  <span>ePDG 网关</span>
                  <b class="mono">{{ currentState?.epdg || '按 MCC/MNC 自动推导' }}</b>
                </div>
                <div>
                  <span>隧道内网 IP / P-CSCF</span>
                  <b class="mono">{{ currentState?.innerIp ? `${currentState.innerIp} → ${currentState.pcscfIp || '-'}` : '未建立隧道' }}</b>
                </div>
              </div>
            </details>

            <div v-if="safeActionUrl" class="alert warn-alert">
              <b>运营商要求先登记紧急联络地址 (E911 Websheet)</b>
              <div class="top-gap">
                <button
                  v-if="currentState?.actionPostData"
                  class="btn small primary"
                  type="button"
                  @click="openWebsheetAction"
                >
                  提交并打开运营商地址登记页面 ↗
                </button>
                <a
                  v-else
                  class="btn small primary"
                  :href="safeActionUrl"
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  打开运营商地址登记页面 ↗
                </a>
              </div>
            </div>

            <div v-if="currentState?.lastError" class="alert danger vowifi-err-box">
              {{ currentState.lastError }}
            </div>

            <form class="vowifi-form" @submit.prevent="submitSaveConfig">
              <div class="hermes-switch-list">
                <label class="hermes-switch-row">
                  <div>
                    <b>启用当前插槽 Wi-Fi Calling</b>
                    <small>服务启动或切卡后自动建立 IPSec 隧道并注册 IMS</small>
                  </div>
                  <span class="ui-switch">
                    <input v-model="configForm.enabled" type="checkbox" />
                    <span class="ui-switch-track"></span>
                  </span>
                </label>

                <label class="hermes-switch-row">
                  <div>
                    <b>优先走 Wi-Fi Calling 发送短信</b>
                    <small>关闭时仅在蜂窝发信失败时自动回退到 IMS</small>
                  </div>
                  <span class="ui-switch">
                    <input v-model="configForm.autoSmsOverIms" type="checkbox" />
                    <span class="ui-switch-track"></span>
                  </span>
                </label>
              </div>

              <div class="form-grid-2">
                <div class="form-section">
                  <label>外层 SOCKS5 UDP 代理（跨区卡推荐）</label>
                  <input
                    v-model="configForm.proxyUrl"
                    class="field mono"
                    placeholder="如 socks5://127.0.0.1:7890 (支持 UDP)"
                  />
                </div>
                <div class="form-section">
                  <label>IKEv2 握手端口</label>
                  <UiSelect
                    :model-value="configForm.ikePort ?? 0"
                    :options="ikePortOptions"
                    block
                    aria-label="选择 IKEv2 握手端口"
                    @update:model-value="configForm.ikePort = Number($event)"
                  />
                </div>
              </div>

              <details class="vowifi-advanced">
                <summary>高级网络与 IMS 参数覆盖（自定义 ePDG / 手机 IMEI / 国家码）</summary>
                <div class="form-grid-2 top-gap">
                  <div class="form-section">
                    <label>自定义 ePDG 域名或 IP</label>
                    <input v-model="configForm.epdg" class="field mono" placeholder="留空按 MCC/MNC 自动推导" />
                  </div>
                  <div class="form-section">
                    <div class="toolbar" style="justify-content: space-between; min-height: 20px">
                      <label style="margin: 0">覆盖终端 IMEI（15 位）</label>
                      <button class="btn-link" type="button" @click="generatePhoneImei">生成手机认证 IMEI</button>
                    </div>
                    <input v-model="configForm.imei" class="field mono" :placeholder="currentDevice?.imei || '留空默认使用模组真实 IMEI'" />
                  </div>
                  <div class="form-section">
                    <label>SIP 传输协议</label>
                    <UiSelect
                      :model-value="configForm.transport ?? ''"
                      :options="sipTransportOptions"
                      block
                      aria-label="选择 SIP 传输协议"
                      @update:model-value="configForm.transport = String($event)"
                    />
                  </div>
                  <div class="form-section">
                    <label>地理位置国家码（2 字母）</label>
                    <input v-model="configForm.geolocationCountry" class="field mono" maxlength="2" placeholder="如 GB / US / HK" />
                  </div>
                  <div class="form-section">
                    <label>IMS Home Domain（可选）</label>
                    <input v-model="configForm.homeDomain" class="field mono" placeholder="留空自动生成 ims.mncXXX..." />
                  </div>
                  <div class="form-section">
                    <label>SIP User-Agent（可选）</label>
                    <input v-model="configForm.userAgent" class="field mono" placeholder="留空使用默认认证 UA" />
                  </div>
                </div>
              </details>

              <div class="toolbar vowifi-submit-bar">
                <button class="btn primary" type="submit" :disabled="vowifiBusy">保存配置</button>
                <button
                  class="btn"
                  type="button"
                  :disabled="vowifiBusy || currentDevice?.status !== 'online'"
                  :title="currentDevice?.status !== 'online' ? '需模组在线后才可发起握手' : ''"
                  @click="currentDevice && emit('connectVoWiFi', currentDevice.id)"
                >
                  {{ currentState?.active ? '重新握手注册' : '立即连接测试' }}
                </button>
                <small v-if="currentDevice?.status !== 'online'" class="muted">插槽上线后可发起隧道测试</small>
              </div>
            </form>
          </div>
        </section>

        <section class="card">
          <div class="card-head">
            <div>
              <b>通话实时翻译引擎（全局）</b>
              <small>Wi-Fi Calling 通话语音识别与双语同传设置，对所有终端生效</small>
            </div>
            <span :class="['status', translationForm.autoStart ? 'ok' : 'gray']">
              {{ translationForm.autoStart ? '通话自动开启' : '手动开启' }}
            </span>
          </div>
          <div class="vowifi-body">
            <div class="filter-pills">
              <button class="pill-btn" type="button" @click="applyTranslationPreset('nas')">预设：NAS 识别 + 云端翻译</button>
              <button class="pill-btn" type="button" @click="applyTranslationPreset('gemini')">预设：Gemini 2.5 Flash</button>
              <button class="pill-btn" type="button" @click="applyTranslationPreset('groq')">预设：Groq 极速免费</button>
              <button class="pill-btn" type="button" @click="applyTranslationPreset('siliconflow')">预设：硅基流动</button>
              <button class="pill-btn" type="button" @click="applyTranslationPreset('openai')">预设：OpenAI</button>
            </div>

            <form class="vowifi-form" @submit.prevent="submitTranslationConfig">
              <div class="hermes-switch-list">
                <label class="hermes-switch-row">
                  <div>
                    <b>Wi-Fi Calling 通话接通后自动开启实时翻译</b>
                    <small>开启后拨出或接听即自动展开双语字幕，无需手动点击</small>
                  </div>
                  <span class="ui-switch">
                    <input
                      type="checkbox"
                      :checked="translationForm.autoStart"
                      :disabled="translationBusy"
                      @change="toggleQuickAutoTranslate"
                    />
                    <span class="ui-switch-track"></span>
                  </span>
                </label>
              </div>

              <div class="form-section">
                <label>识别与翻译引擎</label>
                <UiSelect
                  :model-value="translationForm.provider"
                  :options="translationProviderOptions"
                  block
                  aria-label="选择识别与翻译引擎"
                  @update:model-value="translationForm.provider = String($event)"
                />
              </div>

              <div class="form-grid-2">
                <div class="form-section">
                  <label>对方语音语种</label>
                  <UiSelect
                    :model-value="translationForm.sourceLanguage || 'en'"
                    :options="sourceLanguageOptions"
                    block
                    aria-label="选择对方语音语种"
                    @update:model-value="translationForm.sourceLanguage = String($event)"
                  />
                </div>
                <div class="form-section">
                  <label>字幕目标语言</label>
                  <UiSelect
                    :model-value="translationForm.targetLanguage || 'zh-CN'"
                    :options="targetLanguageOptions"
                    block
                    aria-label="选择字幕目标语言"
                    @update:model-value="translationForm.targetLanguage = String($event)"
                  />
                </div>
              </div>

              <template v-if="translationForm.provider === 'gemini'">
                <div class="form-grid-2">
                  <div class="form-section">
                    <label>Gemini Base URL</label>
                    <input
                      v-model="translationForm.geminiBaseUrl"
                      class="field mono"
                      placeholder="https://generativelanguage.googleapis.com"
                    />
                  </div>
                  <div class="form-section">
                    <label>Gemini 模型</label>
                    <input v-model="translationForm.geminiModel" class="field mono" placeholder="gemini-2.5-flash" />
                  </div>
                </div>
                <div class="form-section">
                  <label>
                    Gemini API Key
                    <span v-if="translationConfig.hasGeminiApiKey" class="status ok" style="margin-left: 6px">已保存</span>
                  </label>
                  <input
                    v-model="translationForm.geminiApiKey"
                    class="field mono"
                    type="password"
                    autocomplete="off"
                    :placeholder="translationConfig.hasGeminiApiKey ? '已配置，留空保持原 Key 不变' : 'AIza...'"
                  />
                </div>
              </template>

              <template v-else>
                <div class="form-grid-2">
                  <div class="form-section">
                    <label>OpenAI 兼容 Base URL</label>
                    <input
                      v-model="translationForm.openaiBaseUrl"
                      class="field mono"
                      placeholder="https://api.openai.com/v1"
                    />
                  </div>
                  <div class="form-section">
                    <label>
                      API Key
                      <span v-if="translationConfig.hasOpenaiApiKey" class="status ok" style="margin-left: 6px">已保存</span>
                    </label>
                    <input
                      v-model="translationForm.openaiApiKey"
                      class="field mono"
                      type="password"
                      autocomplete="off"
                      :placeholder="translationConfig.hasOpenaiApiKey ? '已配置，留空保持原 Key 不变' : 'sk-... / gsk_...'"
                    />
                  </div>
                  <div class="form-section">
                    <label>语音识别模型（ASR）</label>
                    <input v-model="translationForm.asrModel" class="field mono" placeholder="whisper-1 / whisper-large-v3-turbo" />
                  </div>
                  <div class="form-section">
                    <label>文本翻译模型（Chat，留空仅原文）</label>
                    <input v-model="translationForm.chatModel" class="field mono" placeholder="gpt-4o-mini / deepseek-chat / Qwen2.5-7B" />
                    <small v-if="isLikelyReasoningChatModel" class="dialer-ml307-hint">
                      提示：<b>{{ translationForm.chatModel }}</b> 疑似推理模型，实时通话建议改用 <b>gpt-4o-mini</b>、<b>deepseek-chat</b> 或 <b>Qwen/Qwen2.5-7B-Instruct</b>。
                    </small>
                  </div>
                </div>

                <details :open="Boolean(translationForm.chatBaseUrl) || forceOpenSeparateChat" class="vowifi-advanced">
                  <summary>高级：单独指定翻译 Chat 接口（例如 NAS 离线识别 + 云端翻译）</summary>
                  <div class="form-grid-2 top-gap">
                    <div class="form-section">
                      <label>独立 Chat Base URL（可选）</label>
                      <input v-model="translationForm.chatBaseUrl" class="field mono" placeholder="留空复用上方 Base URL" />
                    </div>
                    <div class="form-section">
                      <label>
                        独立 Chat API Key（可选）
                        <span v-if="translationConfig.hasChatApiKey" class="status ok" style="margin-left: 6px">已保存</span>
                      </label>
                      <input
                        v-model="translationForm.chatApiKey"
                        class="field mono"
                        type="password"
                        autocomplete="off"
                        :placeholder="translationConfig.hasChatApiKey ? '已配置，留空保持不变' : '留空复用上方 API Key'"
                      />
                    </div>
                  </div>
                </details>
              </template>

              <div class="form-section">
                <label>API 网络代理（可选，支持 HTTP / SOCKS5）</label>
                <input
                  v-model="translationForm.proxyUrl"
                  class="field mono"
                  placeholder="如 http://127.0.0.1:7890 或 socks5://127.0.0.1:7890"
                />
              </div>

              <div v-if="translationTestResult" :class="['alert', translationTestResult.ok ? '' : 'danger']">
                <b>{{ translationTestResult.ok ? `连通测试成功 (${translationTestResult.latencyMs}ms)` : '连通测试失败' }}</b>
                <div v-if="translationTestResult.detail">{{ translationTestResult.detail }}</div>
                <div v-if="translationTestResult.sampleTranslated" class="top-gap">
                  <small class="muted">示例原文：{{ translationTestResult.sampleOriginal }}</small>
                  <div><b>翻译结果：{{ translationTestResult.sampleTranslated }}</b></div>
                </div>
              </div>

              <div class="toolbar vowifi-submit-bar">
                <button class="btn primary" type="submit" :disabled="translationBusy">
                  {{ translationBusy ? '保存中...' : '保存翻译配置' }}
                </button>
                <button class="btn" type="button" :disabled="translationTesting" @click="triggerTestTranslationConfig">
                  {{ translationTesting ? '测试中...' : '测试连通性' }}
                </button>
              </div>
            </form>
          </div>
        </section>
      </div>

      <!-- CALL MODE: Clean Dialer + Call History / Live Subtitles -->
      <template v-else>
      <!-- Tablet / Mobile Segmented Switcher (<960px) -->
      <div class="workspace-subnav dialer-mobile-tabs top-gap" role="tablist" aria-label="通话功能切换">
        <button :class="['subnav-tab', { active: mobileView === 'keypad' }]" type="button" @click="selectMobileTab('keypad')">
          拨号盘
        </button>
        <button :class="['subnav-tab', { active: mobileView === 'history' }]" type="button" @click="selectMobileTab('history')">
          通话记录 ({{ filteredCalls.length }})
        </button>
        <button
          v-if="liveConsoleCall"
          :class="['subnav-tab', { active: mobileView === 'live' }]"
          type="button"
          @click="selectMobileTab('live')"
        >
          实时字幕 ({{ liveConsoleCall.transcript?.length || 0 }})
        </button>
      </div>

      <div :class="['dialer-workspace mobile-tab-mode top-gap', mobileView === 'keypad' ? 'show-keypad' : 'show-panel']">
        <!-- Left Column: Telephone Dialer & In-Call Control -->
        <section class="card dialer-pad-card dialer-left-card">
          <div class="card-head">
            <div>
              <b>电话拨号盘</b>
              <small>{{ activeCall ? '通话中按键将实时发送 DTMF 分机音' : '支持输入国际区号（如 +44 / +1 / +86）' }}</small>
            </div>
          </div>

          <div class="dialer-body">
            <!-- Active Call Control Box -->
            <div v-if="activeCall" :class="['incall-box', `is-${activeCall.state}`]">
              <div class="incall-top">
                <div class="toolbar">
                  <span :class="['status', activeCall.channel === 'vowifi' ? 'info' : 'gray']">
                    {{ activeCall.channel === 'vowifi' ? 'Wi-Fi Calling' : '蜂窝直拨' }}
                  </span>
                  <span v-if="activeCall.codec" class="status ok">{{ activeCall.codec }}</span>
                  <span class="status warn">{{ activeCall.direction === 'incoming' ? '↙ 来电' : '↗ 呼出' }}</span>
                </div>
                <b class="mono incall-timer">{{ callStateLabel(activeCall) }}</b>
              </div>

              <div v-if="activeCall.deviceId && currentDevice && activeCall.deviceId !== currentDevice.id" class="incall-slot-mismatch">
                <span>当前通话位于：<b>{{ shortDeviceName(activeCall.deviceName, 16) }}</b></span>
                <button class="link-btn" type="button" @click="selectedDeviceId = activeCall.deviceId">切回通话卡</button>
              </div>

              <div class="incall-number-row">
                <span class="incall-number mono">{{ activeCall.remoteNumber }}</span>
                <div class="toolbar">
                  <span v-if="activeCall.startedAt" class="status gray mono">
                    {{ activeCall.direction === 'incoming' ? '来电' : '发起' }} {{ formatLogTime(activeCall.startedAt) }}
                  </span>
                  <span v-if="inCallDtmfHistory" class="status gray mono">按键 {{ inCallDtmfHistory }}</span>
                </div>
              </div>

              <div
                v-if="activeCall.direction === 'incoming' && activeCall.state === 'ringing' && !activeCallAnswerSupport.canAnswer"
                class="incall-voice-hint"
              >
                <AppIcon name="info" :size="13" />
                <span>{{ activeCallAnswerSupport.hint }}</span>
              </div>

              <div v-if="activeCall.channel === 'vowifi'" class="incall-audio-bar">
                <span>
                  {{ audioStatus.connected ? '语音已连通' : '正在建立语音流...' }}
                  <template v-if="audioStatus.micActive"> · {{ activeCall.muted ? '已静音' : '双向通话' }}</template>
                  <template v-else-if="audioStatus.error"> · 只听模式（HTTP 未启用麦克风）</template>
                </span>
                <div v-if="audioStatus.micActive" class="mic-meter" title="麦克风实时音量">
                  <i :style="{ width: `${activeCall.muted ? 0 : audioStatus.micLevel}%` }"></i>
                </div>
              </div>

              <div
                :class="[
                  'incall-actions',
                  {
                    'has-1': activeCall.direction === 'incoming' && activeCall.state === 'ringing' && !activeCallAnswerSupport.canAttemptInDialer,
                    'has-3': activeCall.channel === 'vowifi' && !(activeCall.direction === 'incoming' && activeCall.state === 'ringing')
                  }
                ]"
              >
                <template v-if="activeCall.direction === 'incoming' && activeCall.state === 'ringing'">
                  <button
                    v-if="activeCallAnswerSupport.canAnswer"
                    class="btn call-answer-btn"
                    type="button"
                    @click="emit('answer', activeCall.id)"
                  >
                    接听来电
                  </button>
                  <button
                    v-else-if="activeCallAnswerSupport.canAttemptInDialer"
                    class="btn"
                    type="button"
                    :title="activeCallAnswerSupport.hint"
                    @click="emit('answer', activeCall.id)"
                  >
                    尝试接听
                  </button>
                  <button class="btn danger" type="button" @click="emit('hangup', activeCall.id)">拒接</button>
                </template>
                <template v-else>
                  <button
                    class="btn"
                    type="button"
                    @click="emit('toggleMute', activeCall.id, !activeCall.muted)"
                  >
                    {{ activeCall.muted ? '取消静音' : '静音' }}
                  </button>
                  <button
                    v-if="activeCall.channel === 'vowifi'"
                    :class="['btn', { primary: activeCall.translateEnabled }]"
                    type="button"
                    :disabled="translationToggling"
                    @click="emit('toggleTranslation', activeCall.id, !activeCall.translateEnabled)"
                  >
                    {{ translationToggling ? '切换中...' : activeCall.translateEnabled ? '翻译中' : '实时翻译' }}
                  </button>
                  <button class="btn danger" type="button" @click="emit('hangup', activeCall.id)">挂断</button>
                </template>
              </div>

              <!-- Compact / Mobile Live Bilingual Subtitles Panel (hidden on desktop when right-hand Big Stage is open) -->
              <div
                v-if="activeCall.channel === 'vowifi' && (activeCall.translateEnabled || (activeCall.transcript?.length || 0) > 0 || activeCall.translateError)"
                :class="['incall-transcript-panel', { 'hide-on-desktop-live': rightTab === 'live' }]"
              >
                <div class="incall-transcript-head">
                  <div class="toolbar">
                    <b>实时双语字幕</b>
                    <span :class="['status', activeCall.translateEnabled ? 'ok' : 'gray']">
                      {{ activeCall.translateEnabled ? '识别翻译中' : '已暂停' }}
                    </span>
                  </div>
                  <div class="toolbar">
                    <button class="btn-link" type="button" @click="openLiveStageTab">大屏查看</button>
                    <button class="btn-link" type="button" @click="openTranslationSettingsTab">配置引擎</button>
                  </div>
                </div>
                <div v-if="activeCall.translateError" class="incall-audio-warn">{{ activeCall.translateError }}</div>
                <div ref="liveTranscriptEl" class="incall-transcript-list" @scroll.passive="onLiveTranscriptScroll">
                  <TranscriptList
                    :segments="activeCall.transcript || []"
                    :empty-text="activeCall.translateEnabled ? '正在聆听对方语音，检测到语句后将自动流式识别并翻译...' : ''"
                  />
                </div>
              </div>
            </div>

            <!-- Channel Picker (hidden during an active call so DTMF keypad stays compact) -->
            <div v-if="!activeCall" class="dialer-channel-group">
              <label>呼叫通道</label>
              <div class="filter-pills">
                <button :class="['pill-btn', { active: dialChannel === 'auto' }]" type="button" @click="dialChannel = 'auto'">
                  智能优选
                </button>
                <button :class="['pill-btn', { active: dialChannel === 'vowifi' }]" type="button" @click="dialChannel = 'vowifi'">
                  Wi-Fi Calling (IMS)
                </button>
                <button :class="['pill-btn', { active: dialChannel === 'cellular' }]" type="button" @click="dialChannel = 'cellular'">
                  蜂窝直拨 (ATD)
                </button>
              </div>
              <small v-if="isDataOnlyCellularModem && !currentState?.active" class="dialer-ml307-hint">
                当前插槽为数传模组（无蜂窝基站语音硬件），连接右侧 <b>Wi-Fi Calling</b> 后即可正常语音通话。
              </small>
              <small v-else-if="isCellularVoiceUnknown && !currentState?.active" class="dialer-ml307-hint">
                当前模组型号的蜂窝语音能力尚未实测确认（不同子版本/固件可能仅支持数据），如蜂窝直拨失败可尝试使用右侧 <b>Wi-Fi Calling</b>。
              </small>
            </div>

            <!-- Number Screen (hidden during an active call to avoid redundant number display) -->
            <div v-if="!activeCall" class="dialer-screen">
              <input
                v-model="dialNumber"
                class="dialer-input mono"
                placeholder="输入号码或 *代码# (USSD)"
                @keydown.enter.prevent="!activeCall && submitDialOrUssd()"
              />
              <button v-if="!dialNumber" class="btn small" type="button" title="插入国际区号 +" @click="appendPlus">+</button>
              <button v-if="dialNumber" class="btn small" type="button" title="退格" @click="backspaceDial">⌫</button>
              <button v-if="dialNumber" class="btn small" type="button" title="清空" @click="dialNumber = ''">清空</button>
            </div>

            <!-- 12-Key Keypad -->
            <div class="dialer-keypad">
              <template v-for="(row, rIdx) in keypadRows" :key="rIdx">
                <button
                  v-for="item in row"
                  :key="item.digit"
                  class="keypad-btn"
                  type="button"
                  @click="onDialerKeypadPress(item.digit)"
                >
                  <b>{{ item.digit }}</b>
                  <small>{{ item.sub || '\u00A0' }}</small>
                </button>
              </template>
            </div>

            <!-- Primary Call CTA (hidden during an active call because Hangup is already on the call card) -->
            <div v-if="!activeCall" class="dialer-cta-row">
              <button
                v-if="isUssdPattern"
                class="btn primary"
                type="button"
                style="min-height: 46px; border-radius: 12px"
                :disabled="currentDevice?.status !== 'online'"
                @click="submitDialOrUssd"
              >
                <AppIcon name="terminal" :size="15" />
                <span>发送 USSD ({{ dialNumber.trim() }})</span>
              </button>
              <button
                v-else
                class="btn call-dial-btn"
                type="button"
                :disabled="dialBusy || !dialNumber.trim() || currentDevice?.status !== 'online' || dialBlockedByDataOnly"
                :title="dialBlockedReason || undefined"
                @click="submitDialOrUssd"
              >
                <AppIcon name="phone" :size="16" />
                <span>{{ dialBusy ? '正在呼叫...' : dialBlockedByDataOnly ? '需先连 VoWiFi' : '发起语音呼叫' }}</span>
              </button>
              <button
                v-if="dialBlockedByDataOnly && !isUssdPattern"
                class="btn"
                type="button"
                @click="emit('openSettings')"
              >
                配置 VoWiFi
              </button>
              <button
                v-else
                class="btn"
                type="button"
                :disabled="!dialNumber.trim() || !currentDevice"
                @click="currentDevice && emit('jumpSms', currentDevice.id, dialNumber.trim())"
              >
                <AppIcon name="send" :size="14" />
                <span>发短信</span>
              </button>
            </div>
          </div>
        </section>

        <!-- Right Column: High-Frequency Call History & Live Subtitles Only -->
        <section class="card dialer-right-card">
          <div class="card-head dialer-tabs-head">
            <div class="subnav-pills">
              <button :class="['subnav-pill', { active: rightTab === 'history' }]" type="button" @click="rightTab = 'history'">
                通话记录 ({{ filteredCalls.length }})
              </button>
              <button :class="['subnav-pill', { active: rightTab === 'live' }]" type="button" @click="rightTab = 'live'">
                <span v-if="activeCall?.translateEnabled" class="quiet-dot ok" style="margin-right: 5px"></span>
                实时字幕{{ liveConsoleCall?.transcript?.length ? ` (${liveConsoleCall.transcript.length})` : '' }}
              </button>
            </div>
          </div>

          <!-- Tab 0: Spacious Full-Height Live Bilingual Subtitles Console -->
          <div v-if="rightTab === 'live'" class="live-subtitle-console">
            <template v-if="liveConsoleCall">
              <div class="live-subtitle-bar">
                <div class="toolbar">
                  <span
                    v-if="activeCall && activeCall.id === liveConsoleCall.id"
                    :class="['status', activeCall.translateEnabled ? 'ok' : 'gray']"
                  >
                    {{ activeCall.translateEnabled ? '实时同传中' : '翻译已暂停' }}
                  </span>
                  <span v-else class="status info">
                    上次通话 ({{ liveConsoleCall.remoteNumber }}) · 共 {{ liveConsoleCall.transcript?.length || 0 }} 条
                  </span>
                </div>
                <div class="toolbar">
                  <button
                    :class="['btn small', { primary: subtitleLargeFont }]"
                    type="button"
                    @click="subtitleLargeFont = !subtitleLargeFont"
                  >
                    {{ subtitleLargeFont ? '标准字号' : '大字模式' }}
                  </button>
                  <button
                    v-if="liveConsoleCall.transcript?.length"
                    class="btn small"
                    type="button"
                    @click="copyCallTranscript(liveConsoleCall)"
                  >
                    {{ copiedTranscriptCallId === liveConsoleCall.id ? '已复制' : '复制全文' }}
                  </button>
                </div>
              </div>

              <div v-if="liveConsoleCall.translateError" class="alert danger" style="margin: 12px 18px 0">
                {{ liveConsoleCall.translateError }}
              </div>

              <div
                ref="liveStageEl"
                :class="['live-subtitle-stream', { 'is-large-font': subtitleLargeFont }]"
                @scroll.passive="onLiveStageScroll"
              >
                <TranscriptList
                  :segments="liveConsoleCall.transcript || []"
                  :empty-text="
                    activeCall && activeCall.id === liveConsoleCall.id && activeCall.translateEnabled
                      ? '正在实时监听对方语音流，识别出英文后 0.3 秒内立即上屏并流式补齐中文译文...'
                      : '当前通话暂未开启实时翻译，点击左侧「实时翻译」或前往 VoWiFi 与翻译设置即可启用。'
                  "
                />
              </div>
            </template>

            <div v-else class="call-empty-fill">
              <span class="metric-icon is-info"><AppIcon name="phone" :size="20" /></span>
              <b>实时双语字幕台就绪</b>
              <p>发起或接听 Wi-Fi Calling 语音通话后，此处将自动展开大屏双语字幕，挂断后文字稿也会保留在此便于查看与复制。</p>
              <button class="btn small" type="button" @click="openTranslationSettingsTab">前往配置翻译引擎</button>
            </div>
          </div>

          <!-- Tab 1: Call History (Default!) -->
          <div v-else class="call-history-body">
            <div class="call-history-toolbar">
              <div class="filter-pills">
                <button :class="['pill-btn', { active: callFilterDevice === 'current' }]" type="button" @click="callFilterDevice = 'current'">
                  当前插槽 ({{ calls.filter((c) => c.deviceId === currentDevice?.id).length }})
                </button>
                <button :class="['pill-btn', { active: callFilterDevice === 'all' }]" type="button" @click="callFilterDevice = 'all'">
                  全部终端 ({{ calls.length }})
                </button>
              </div>
            </div>

            <div v-if="filteredCalls.length > 0" class="feed-list">
              <article v-for="call in filteredCalls" :key="call.id" class="call-row">
                <div class="feed-row-top">
                  <div class="feed-sender-group">
                    <span :class="['status', call.direction === 'incoming' ? 'info' : 'gray']">
                      {{ call.direction === 'incoming' ? '↙ 来电' : '↗ 呼出' }}
                    </span>
                    <b class="mono">{{ call.remoteNumber }}</b>
                    <span :class="['status', statusClass(call.state)]">{{ callStateLabel(call) }}</span>
                  </div>
                  <time class="feed-time">{{ formatTime(call.startedAt) }}</time>
                </div>

                <div class="feed-row-bottom">
                  <small>
                    {{ shortDeviceName(call.deviceName, 18) }} · {{ call.channel === 'vowifi' ? 'Wi-Fi Calling' : '蜂窝直拨' }}
                    <template v-if="call.cause"> · {{ call.cause }}</template>
                    <template v-if="call.transcript?.length"> · {{ call.transcript.length }} 条双语文字稿</template>
                  </small>
                  <div class="toolbar">
                    <button
                      v-if="call.transcript?.length"
                      class="btn small"
                      type="button"
                      @click="copyCallTranscript(call)"
                    >
                      {{ copiedTranscriptCallId === call.id ? '已复制' : '复制文字稿' }}
                    </button>
                    <button class="btn small primary" type="button" @click="redial(call)">回拨</button>
                    <button class="btn small" type="button" @click="emit('jumpSms', call.deviceId, call.remoteNumber)">发信</button>
                    <button
                      v-if="['ended', 'missed', 'failed'].includes(call.state)"
                      class="btn small ghost-danger"
                      type="button"
                      @click="emit('deleteCall', call.id)"
                    >
                      删除
                    </button>
                  </div>
                </div>

                <details v-if="call.transcript && call.transcript.length > 0" class="call-transcript-details">
                  <summary>展开双语通话文字稿（{{ call.transcript.length }} 条）</summary>
                  <div class="call-transcript-body">
                    <TranscriptList :segments="call.transcript" />
                  </div>
                </details>
              </article>
            </div>
            <div v-else class="call-empty-fill">
              <span class="metric-icon is-info"><AppIcon name="phone" :size="20" /></span>
              <b>暂无通话记录</b>
              <p>连接 Wi-Fi Calling 或在支持语音的蜂窝模组上线后，即可使用左侧拨号盘呼出或接听来电。</p>
            </div>
          </div>
        </section>
      </div>
      </template>
    </template>
  </section>
</template>
