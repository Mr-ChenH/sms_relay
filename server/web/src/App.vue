<script setup lang="ts">
import { computed, onBeforeUnmount, onErrorCaptured, onMounted, reactive, ref, watch } from 'vue'
import { api, UnauthorizedError } from './api'
import AppIcon from './components/AppIcon.vue'
import AppShell from './components/AppShell.vue'
import ComposeSmsDrawer from './components/ComposeSmsDrawer.vue'
import ConfirmModal from './components/ConfirmModal.vue'
import SubscriptionModal, { type SubscriptionFormState } from './components/SubscriptionModal.vue'
import ToastContainer from './components/ToastContainer.vue'
import { confirmDialog, resolveConfirmDialog } from './composables/useConfirm'
import {
  parseServerDateTimeLocalInput,
  syncServerClock,
  syncServerTimestamp,
  syncedNowMs,
  toServerDateTimeLocalInput,
  useServerClock
} from './composables/useServerClock'
import { useToast } from './composables/useToast'
import { useWebSocketEvents } from './composables/useWebSocketEvents'
import AuditPage from './pages/AuditPage.vue'
import BackupPage from './pages/BackupPage.vue'
import DevicesPage from './pages/DevicesPage.vue'
import DialerPage from './pages/DialerPage.vue'
import EsimProfilesPage from './pages/EsimProfilesPage.vue'
import EsimSubscriptionsPage from './pages/EsimSubscriptionsPage.vue'
import EsimWorkspacePage from './pages/EsimWorkspacePage.vue'
import LogsPage from './pages/LogsPage.vue'
import OverviewPage from './pages/OverviewPage.vue'
import RoutesPage from './pages/RoutesPage.vue'
import SmsInboxPage from './pages/SmsInboxPage.vue'
import ToolsPage from './pages/ToolsPage.vue'
import type {
  AppriseService,
  AppriseTarget,
  AuditLog,
  AuthStatus,
  CallRecord,
  CallTranscriptLiveEvent,
  CallTranscriptSegment,
  CallTranslationConfig,
  CallTranslationTestResult,
  CommandResult,
  CreateDeviceCommandRequest,
  CreateEsimSubscriptionRequest,
  Dashboard,
  Device,
  DeviceCommand,
  EsimCapabilities,
  EsimProfile,
  EsimSubscription,
  EsimTask,
  LogEntry,
  Page,
  PublicConfig,
  RoutingRule,
  SMSList,
  SMSMessage,
  SmsDraft,
  TroubleshootingContext,
  USSDResponse,
  VoWiFiConfig,
  VoWiFiOverview,
  VoWiFiStateSnapshot,
  WsEventEnvelope
} from './types'
import { BrowserCallAudio, type AudioBridgeStatus } from './utils/callAudio'
import {
  auditMatchesDeviceScope,
  computeCallElapsedSec,
  formatCallDuration,
  formatDeviceSlotLabel,
  formatLogTime,
  getCallAnswerSupport,
  normalizeIccidKey,
  primaryNavPage,
  sanitizeCsvCell,
  shortDeviceName,
  sortDevices,
  VALID_PAGES
} from './utils/ui'

const { toastSuccess, toastError, toastInfo } = useToast()

function parseHashState(): { page: Page; compose: boolean } {
  const raw = window.location.hash.replace(/^#\/?/, '').trim() as Page
  if (raw === 'send') {
    return { page: 'sms', compose: true }
  }
  return {
    page: VALID_PAGES.includes(raw) ? raw : 'overview',
    compose: false
  }
}

const initHash = parseHashState()
const page = ref<Page>(initHash.page)
const pendingInitialCompose = ref(initHash.compose)
const showComposeDrawer = ref(false)
const loadedPages = ref<Set<Page>>(new Set())
const globalRefreshTick = ref(0)
const loading = ref(true)
const refreshing = ref(false)
const error = ref('')
const renderCrashMessage = ref('')
const shellCrashMessage = ref('')
const renderCrashKey = ref(0)

onErrorCaptured((err, instance, info) => {
  const msg = err instanceof Error ? err.message : String(err || '未知渲染异常')
  console.error('[SMSHub UI ErrorBoundary]', info, err)
  const compName = (instance?.$options as { __name?: string; name?: string } | undefined)?.__name ||
    (instance?.$options as { name?: string } | undefined)?.name || ''
  if (compName === 'AppShell') {
    shellCrashMessage.value = `控制台外壳渲染异常 (${msg})，请点击刷新恢复。`
  } else {
    renderCrashMessage.value = `当前页面渲染异常 (${msg})，可点击「重试加载」恢复。`
  }
  return false
})

const authRequired = ref(false)
const authTokenMissing = ref(false)
const authChecking = ref(false)
const showLoginModal = ref(false)
const loginToken = ref('')
const loginBusy = ref(false)
const loginError = ref('')

const dashboard = ref<Dashboard | null>(null)
const globalDeliveryFailures = ref(0)
const dashboardLoadedScope = ref<string | null>(null)
const devices = ref<Device[]>([])
const deviceSavingId = ref('')
const deviceDeletingId = ref('')
const sms = ref<SMSList | null>(null)
const smsLoadedScope = ref<string | null>(null)
const smsPendingScope = ref<string | null>(null)
const smsDeepLinkSeq = ref(0)
const smsDeletingId = ref('')
const lastDeletedSms = ref<{ id: string; seq: number }>({ id: '', seq: 0 })
const channels = ref<AppriseTarget[]>([])
const appriseServices = ref<AppriseService[]>([])
const rules = ref<RoutingRule[]>([])
const publicBaseURL = ref(window.location.origin)
const { serverClockOffsetMs, serverTimezone, serverUtcOffset } = useServerClock()

function applyAuthStatus(status?: AuthStatus | null) {
  if (!status) return
  syncServerClock(status)
  authRequired.value = status.authRequired
  authTokenMissing.value = Boolean(status.tokenMissing)
}
const profiles = ref<EsimProfile[]>([])
const profileSavingId = ref('')
const profileDeletingId = ref('')
const profileInitialQuery = ref('')
const profileCommandBusy = ref<Record<string, boolean>>({})
const esimTasks = ref<EsimTask[]>([])
const esimCapabilities = ref<EsimCapabilities>({ profileDownload: false, reason: '正在检查服务端能力' })
const esimSubscriptions = ref<EsimSubscription[]>([])
const logs = ref<LogEntry[]>([])
const audit = ref<AuditLog[]>([])
const commands = ref<DeviceCommand[]>([])
const globalSearch = ref('')
const selectedDeviceId = ref('')
const globalDeviceScope = ref('all')
let profilesBootstrapped = false

async function ensureProfilesLoaded() {
  if (profilesBootstrapped || showLoginModal.value) return
  profilesBootstrapped = true
  try {
    profiles.value = await api.get<EsimProfile[]>('/api/admin/esim/profiles')
  } catch {
    profilesBootstrapped = false
  }
}

const smsQuery = ref('')
const smsCommittedQuery = ref('')
const smsDeviceFilter = ref('all')
const smsCategoryFilter = ref('all')
const smsPage = ref(1)
const smsPageSize = ref(10)
const selectedSmsId = ref('')
// Session-scoped SMS quick-reply drafts keyed by (deviceId::normIccid::sender), surviving top-level page switches and cleared on logout
const smsDrafts = reactive<Record<string, SmsDraft>>({})
const ussdResponses = reactive<Record<string, USSDResponse>>({})

const sendForm = ref({ deviceId: '', iccid: '', phone: '', body: '' })
const sendSubmitting = ref(false)
const quickReplySubmitting = ref(false)
const sendResult = ref<CommandResult | null>(null)

const vowifiConfigs = ref<VoWiFiConfig[]>([])
const vowifiStates = ref<VoWiFiStateSnapshot[]>([])
let vowifiBootstrapped = false
const selectedVoWiFiIccid = ref('')
const calls = ref<CallRecord[]>([])
const dialNumber = ref('')
const dialChannel = ref<'auto' | 'vowifi' | 'cellular'>('auto')
const dialBusy = ref(false)
const vowifiBusyMap = reactive<Record<string, boolean>>({})
const ussdBusy = ref(false)

function vowifiBusyKey(deviceId: string, iccid?: string): string {
  return `${deviceId}::${normalizeIccidKey(iccid) || '__slot__'}`
}

const currentDialerVoWiFiBusy = computed(() => {
  const devId = selectedDeviceId.value
  if (!devId) return false
  if (vowifiBusyMap[vowifiBusyKey(devId, selectedVoWiFiIccid.value)]) return true
  const dev = devices.value.find((d) => d.id === devId)
  if (!selectedVoWiFiIccid.value && dev?.iccid && vowifiBusyMap[vowifiBusyKey(devId, dev.iccid)]) return true
  return Boolean(vowifiBusyMap[vowifiBusyKey(devId, '')])
})
const callTranslationConfig = ref<CallTranslationConfig>({
  enabled: false,
  autoStart: true,
  provider: 'openai',
  sourceLanguage: 'en',
  targetLanguage: 'zh-CN',
  openaiBaseUrl: 'https://api.openai.com/v1',
  asrModel: 'whisper-1',
  chatModel: 'gpt-4o-mini',
  geminiBaseUrl: 'https://generativelanguage.googleapis.com',
  geminiModel: 'gemini-2.5-flash'
})
const callTranslationBusy = ref(false)
const callTranslationToggling = ref(false)
const callTranslationTesting = ref(false)
const callTranslationTestResult = ref<CallTranslationTestResult | null>(null)
const toolDeviceId = ref('')
const toolATCommand = ref('AT+CSQ')
const toolUssdCode = ref('*100#')
const toolUssdIccid = ref('')
const toolResult = ref('')
const activeToolCommandId = ref('')
const lastDispatchedCommandId = ref('')
const logsFocusContext = ref<TroubleshootingContext | null>(null)
const auditQuery = ref('')
const auditFocusContext = ref<TroubleshootingContext | null>(null)

function ussdSessionKey(deviceId: string, iccid?: string): string {
  const dev = devices.value.find((d) => d.id === deviceId)
  const norm = normalizeIccidKey(iccid || dev?.iccid || '')
  return `${deviceId}::${norm || '__slot__'}`
}

const currentUssdResponse = computed<USSDResponse | null>(() => {
  const devId = selectedDeviceId.value || preferredDefaultDevice()?.id || ''
  if (!devId) return null
  const exactKey = ussdSessionKey(devId, toolUssdIccid.value)
  if (ussdResponses[exactKey]) return ussdResponses[exactKey]
  if (!normalizeIccidKey(toolUssdIccid.value)) {
    return ussdResponses[`${devId}::__slot__`] ?? null
  }
  return null
})
const audioStatus = ref<AudioBridgeStatus>({ connected: false, micActive: false, micLevel: 0, error: '' })
const callAudio = new BrowserCallAudio()
callAudio.onStatusChange((nextStatus) => {
  audioStatus.value = nextStatus
})
const activeCall = computed<CallRecord | null>(
  () => calls.value.find((item) => ['dialing', 'ringing', 'early_media', 'answering', 'active', 'ending'].includes(item.state)) ?? null
)
const callNowMs = ref(syncedNowMs())
let callClockTimer: number | null = null
let activeCallSyncTicks = 0
let pollCallsInFlight = false
watch(
  () => (activeCall.value ? `${activeCall.value.id}:${activeCall.value.state}` : ''),
  (key) => {
    callNowMs.value = syncedNowMs()
    activeCallSyncTicks = 0
    if (key) {
      if (callClockTimer === null) {
        callClockTimer = window.setInterval(() => {
          callNowMs.value = syncedNowMs()
          activeCallSyncTicks += 1
          if (activeCallSyncTicks % 4 === 0 && !document.hidden && !showLoginModal.value) {
            void pollCallsQuietly()
          }
        }, 1000)
      }
    } else if (callClockTimer !== null) {
      window.clearInterval(callClockTimer)
      callClockTimer = null
    }
  },
  { immediate: true }
)
const activeCallAnswerSupport = computed(() => getCallAnswerSupport(activeCall.value, devices.value))
const activeCallElapsedText = computed(() =>
  formatCallDuration(computeCallElapsedSec(activeCall.value, callNowMs.value))
)
const activeCallStartTimeText = computed(() => {
  const raw = activeCall.value?.startedAt
  if (!raw) return ''
  const formatted = formatLogTime(raw)
  return formatted === '-' ? '' : formatted
})
const activeCallStatusLabel = computed(() => {
  const cur = activeCall.value
  if (!cur) return ''
  switch (cur.state) {
    case 'dialing':
      return '正在呼叫'
    case 'ringing':
      return cur.direction === 'incoming' ? '来电振铃中' : '对方振铃中'
    case 'early_media':
      return '早期媒体已接通'
    case 'answering':
      return '正在接听'
    case 'active':
      return '通话中'
    case 'ending':
      return '正在挂断'
    default:
      return cur.state
  }
})

function clearSessionDrafts() {
  for (const key of Object.keys(smsDrafts)) {
    delete smsDrafts[key]
  }
  for (const key of Object.keys(ussdResponses)) {
    delete ussdResponses[key]
  }
  sendForm.value.iccid = ''
  sendForm.value.phone = ''
  sendForm.value.body = ''
  sendResult.value = null
  lastDispatchedCommandId.value = ''
  logsFocusContext.value = null
  auditFocusContext.value = null
  auditQuery.value = ''
}

const showEsimSubscriptionDialog = ref(false)
const subscriptionDialogDeviceId = ref('')
const editingEsimSubscriptionId = ref('')
const subscriptionSubmitting = ref(false)
const subscriptionError = ref('')
const deletingEsimSubscriptionId = ref('')
const togglingEsimSubscriptionId = ref('')
const esimSubscriptionForm = ref<SubscriptionFormState>({
  profileId: '',
  enabled: true,
  type: 'recharge',
  intervalDays: 30,
  startAt: toServerDateTimeLocalInput(),
  rechargeAmount: '20 CNY',
  keepaliveNumber: '',
  keepaliveMessage: 'CXLL',
  targetIds: [],
  note: ''
})

const SINGLE_SLOT_PAGES: Page[] = ['dialer', 'dialer-settings', 'esim', 'tools']
const activePrimaryWorkspace = computed(() => primaryNavPage(page.value))
const allowAllScopeOnPage = computed(() => !SINGLE_SLOT_PAGES.includes(page.value))
const showDevicePickerOnPage = computed(() => !['routes', 'mcp', 'backup'].includes(page.value))
const activeEsimSubnavScope = computed(() => {
  if (!allowAllScopeOnPage.value && selectedDeviceId.value) {
    return selectedDeviceId.value
  }
  return globalDeviceScope.value
})
const scopedProfileTabCount = computed(() =>
  activeEsimSubnavScope.value === 'all'
    ? profiles.value.length
    : profiles.value.filter((p) => p.deviceId === activeEsimSubnavScope.value && (page.value !== 'esim' || p.available !== false)).length
)
const scopedSubscriptionTabCount = computed(() =>
  activeEsimSubnavScope.value === 'all'
    ? esimSubscriptions.value.length
    : esimSubscriptions.value.filter((s) => s.deviceId === activeEsimSubnavScope.value).length
)
const scopedLogsTabCount = computed(() =>
  globalDeviceScope.value === 'all'
    ? logs.value.length
    : logs.value.filter((l) => l.deviceId === globalDeviceScope.value).length
)
const scopedAuditTabCount = computed(() =>
  globalDeviceScope.value === 'all'
    ? audit.value.length
    : audit.value.filter((row) => auditMatchesDeviceScope(row, globalDeviceScope.value, devices.value, commands.value)).length
)
const showInitialSkeleton = computed(() => loading.value && !loadedPages.value.has(page.value))

function preferredDefaultDevice(devs = devices.value): Device | undefined {
  return sortDevices(devs)[0]
}

function applyDeviceDefaults(devs = devices.value) {
  const preferred = preferredDefaultDevice(devs)
  if (!preferred) {
    selectedDeviceId.value = ''
    globalDeviceScope.value = 'all'
    sendForm.value.deviceId = ''
    toolDeviceId.value = ''
    subscriptionDialogDeviceId.value = ''
    if (smsDeviceFilter.value !== 'all') {
      smsDeviceFilter.value = 'all'
    }
    return
  }
  if (globalDeviceScope.value !== 'all' && !devs.some((d) => d.id === globalDeviceScope.value)) {
    globalDeviceScope.value = 'all'
  }
  if (!selectedDeviceId.value || !devs.some((d) => d.id === selectedDeviceId.value)) {
    selectedDeviceId.value = globalDeviceScope.value !== 'all' ? globalDeviceScope.value : preferred.id
  }
  if (!sendForm.value.deviceId || !devs.some((d) => d.id === sendForm.value.deviceId)) {
    sendForm.value.deviceId = selectedDeviceId.value
  }
  if (!toolDeviceId.value || !devs.some((d) => d.id === toolDeviceId.value)) {
    toolDeviceId.value = selectedDeviceId.value
  }
  if (!subscriptionDialogDeviceId.value || !devs.some((d) => d.id === subscriptionDialogDeviceId.value)) {
    subscriptionDialogDeviceId.value = selectedDeviceId.value
  }
  if (smsDeviceFilter.value !== 'all' && !devs.some((d) => d.id === smsDeviceFilter.value)) {
    smsDeviceFilter.value = 'all'
  }
}

function syncDashboardCountsFromDevices() {
  if (!dashboard.value) return
  dashboard.value = {
    ...dashboard.value,
    totalDevices: devices.value.length,
    onlineDevices: devices.value.filter((d) => d.status === 'online').length
  }
}

let globalMetaRefreshDebounce: number | null = null
async function bootstrapGlobalOverviewMeta() {
  if (showLoginModal.value) return
  try {
    const dash = await api.get<Dashboard>('/api/admin/dashboard')
    syncServerClock(dash)
    globalDeliveryFailures.value = dash.globalDeliveryFailures ?? dash.deliveryFailures ?? 0
    if (!dashboard.value && globalDeviceScope.value === 'all') {
      dashboard.value = dash
      dashboardLoadedScope.value = 'all'
    }
  } catch {
    // ignore background bootstrap error
  }
}

function scheduleGlobalOverviewMetaRefresh() {
  if (globalMetaRefreshDebounce !== null) return
  globalMetaRefreshDebounce = window.setTimeout(() => {
    globalMetaRefreshDebounce = null
    void bootstrapGlobalOverviewMeta()
  }, 350)
}

let smsRefreshDebounce: number | null = null
function scheduleSmsRefresh() {
  if (smsRefreshDebounce !== null) return
  smsRefreshDebounce = window.setTimeout(() => {
    smsRefreshDebounce = null
    if (page.value === 'sms') {
      void searchSms(smsPage.value, { useCommittedQuery: true, background: true }).catch(() => undefined)
    }
  }, 220)
}

let vowifiStateRefreshDebounce: number | null = null
function scheduleVoWiFiStatesRefresh(force = false) {
  if (vowifiStateRefreshDebounce !== null) return
  vowifiStateRefreshDebounce = window.setTimeout(async () => {
    vowifiStateRefreshDebounce = null
    if (!force && !['dialer', 'dialer-settings', 'esim', 'sms', 'tools'].includes(page.value)) return
    try {
      const vw = await api.get<VoWiFiOverview>('/api/admin/vowifi')
      vowifiConfigs.value = vw.configs || []
      vowifiStates.value = vw.states || []
      vowifiBootstrapped = true
    } catch {
      // ignore background refresh error
    }
  }, 250)
}

let profileRefreshDebounce: number | null = null
function scheduleProfilesRefresh() {
  if (profileRefreshDebounce !== null) return
  profileRefreshDebounce = window.setTimeout(async () => {
    profileRefreshDebounce = null
    if (showLoginModal.value) return
    try {
      profiles.value = await api.get<EsimProfile[]>('/api/admin/esim/profiles')
      profilesBootstrapped = true
    } catch {
      // ignore background refresh error
    }
  }, 250)
}

function mergeCallLiveSegments(incoming: CallRecord, prev?: CallRecord): CallRecord {
  if (!prev?.transcript?.length) return incoming
  if (!incoming.translateEnabled || ['ended', 'missed', 'failed'].includes(incoming.state)) {
    return incoming
  }
  const partials = prev.transcript.filter((seg) => seg.partial)
  if (!partials.length) return incoming
  const base = incoming.transcript ? [...incoming.transcript] : []
  const byId = new Map<string, number>()
  base.forEach((seg, i) => byId.set(seg.id, i))
  for (const draft of partials) {
    const idx = byId.get(draft.id)
    if (idx === undefined) {
      base.push(draft)
    } else if (base[idx].partial && (draft.revision || 0) > (base[idx].revision || 0)) {
      base[idx] = draft
    }
  }
  return { ...incoming, transcript: base }
}

function handleWsEvent(event: WsEventEnvelope) {
  syncServerTimestamp(event.ts)
  switch (event.type) {
    case 'device.updated': {
      const dev = event.payload as Device | undefined
      if (!dev?.id) return
      const idx = devices.value.findIndex((item) => item.id === dev.id)
      const prevVowifiStatus = idx >= 0 ? devices.value[idx].vowifiStatus : undefined
      if (idx >= 0) {
        const next = [...devices.value]
        next[idx] = dev
        devices.value = next
      } else {
        devices.value = [dev, ...devices.value]
      }
      applyDeviceDefaults()
      syncDashboardCountsFromDevices()
      if (['dialer', 'dialer-settings', 'esim', 'sms'].includes(page.value) && dev.vowifiStatus !== prevVowifiStatus) {
        scheduleVoWiFiStatesRefresh()
      }
      break
    }
    case 'device.deleted': {
      const payload = event.payload as { id?: string } | undefined
      if (!payload?.id) return
      const removedId = payload.id
      devices.value = devices.value.filter((item) => item.id !== removedId)
      vowifiStates.value = vowifiStates.value.filter((item) => item.deviceId !== removedId)
      vowifiConfigs.value = vowifiConfigs.value.filter((item) => item.deviceId !== removedId)
      profiles.value = profiles.value.filter((item) => item.deviceId !== removedId)
      esimSubscriptions.value = esimSubscriptions.value.filter((item) => item.deviceId !== removedId)
      esimTasks.value = esimTasks.value.filter((item) => item.deviceId !== removedId)
      delete ussdResponses[removedId]
      for (const k of Object.keys(ussdResponses)) {
        if (k.startsWith(`${removedId}::`)) {
          delete ussdResponses[k]
        }
      }
      applyDeviceDefaults()
      syncDashboardCountsFromDevices()
      break
    }
    case 'sms.created': {
      const msg = event.payload as SMSMessage | undefined
      if (!msg?.id) return
      if (msg.deliveryStatus === 'failed') {
        scheduleGlobalOverviewMetaRefresh()
      }
      if (dashboard.value && (globalDeviceScope.value === 'all' || msg.deviceId === globalDeviceScope.value)) {
        const exists = dashboard.value.recentSms.some((item) => item.id === msg.id)
        dashboard.value = {
          ...dashboard.value,
          todaySms: exists ? dashboard.value.todaySms : dashboard.value.todaySms + 1,
          recentSms: [msg, ...dashboard.value.recentSms.filter((item) => item.id !== msg.id)].slice(0, 8)
        }
      }
      if (page.value === 'sms') {
        scheduleSmsRefresh()
      }
      break
    }
    case 'sms.updated': {
      const updated = event.payload as SMSMessage | undefined
      if (!updated?.id) return
      scheduleGlobalOverviewMetaRefresh()
      if (dashboard.value) {
        dashboard.value = {
          ...dashboard.value,
          recentSms: dashboard.value.recentSms.map((item) => (item.id === updated.id ? updated : item))
        }
      }
      if (sms.value) {
        sms.value = {
          ...sms.value,
          items: sms.value.items.map((item) => (item.id === updated.id ? updated : item))
        }
      }
      break
    }
    case 'sms.deleted': {
      const payload = event.payload as { id?: string } | undefined
      if (!payload?.id) return
      lastDeletedSms.value = { id: payload.id, seq: lastDeletedSms.value.seq + 1 }
      scheduleGlobalOverviewMetaRefresh()
      if (dashboard.value) {
        dashboard.value = {
          ...dashboard.value,
          recentSms: dashboard.value.recentSms.filter((item) => item.id !== payload.id)
        }
      }
      if (sms.value && sms.value.items.some((item) => item.id === payload.id)) {
        const nextItems = sms.value.items.filter((item) => item.id !== payload.id)
        sms.value = {
          ...sms.value,
          items: nextItems,
          total: Math.max(nextItems.length, sms.value.total - 1)
        }
      }
      if (page.value === 'sms') {
        scheduleSmsRefresh()
      }
      break
    }
    case 'command.updated': {
      const cmd = event.payload as DeviceCommand | undefined
      if (!cmd?.id) return
      const idx = commands.value.findIndex((item) => item.id === cmd.id)
      if (idx >= 0) {
        const next = [...commands.value]
        next[idx] = cmd
        commands.value = next
      } else {
        commands.value = [cmd, ...commands.value].slice(0, 1500)
      }
      syncSendResult(commands.value)
      break
    }
    case 'esim.task_updated': {
      const task = event.payload as EsimTask | undefined
      if (!task?.id) return
      const idx = esimTasks.value.findIndex((item) => item.id === task.id)
      if (idx >= 0) {
        const next = [...esimTasks.value]
        next[idx] = task
        esimTasks.value = next
      } else {
        esimTasks.value = [task, ...esimTasks.value]
      }
      break
    }
    case 'esim.profiles_updated': {
      scheduleProfilesRefresh()
      break
    }
    case 'call.updated': {
      const rec = event.payload as CallRecord | undefined
      if (!rec?.id) return
      const idx = calls.value.findIndex((item) => item.id === rec.id)
      if (idx >= 0) {
        const next = [...calls.value]
        next[idx] = mergeCallLiveSegments(rec, calls.value[idx])
        calls.value = next
      } else {
        calls.value = [rec, ...calls.value]
      }
      break
    }
    case 'call.transcript_live': {
      const ev = event.payload as CallTranscriptLiveEvent | undefined
      if (!ev?.callId || !ev.segmentId) return
      const idx = calls.value.findIndex((item) => item.id === ev.callId)
      if (idx < 0) return
      const target = calls.value[idx]
      const list: CallTranscriptSegment[] = target.transcript ? [...target.transcript] : []
      const segIdx = list.findIndex((item) => item.id === ev.segmentId)
      if (ev.clear) {
        if (segIdx < 0 || !list[segIdx].partial) return
        list.splice(segIdx, 1)
      } else if (ev.segment) {
        if (segIdx >= 0) {
          const prev = list[segIdx]
          if (!prev.partial) return
          if ((ev.segment.revision || 0) < (prev.revision || 0)) return
          list[segIdx] = ev.segment
        } else {
          const incomingTs = Date.parse(ev.segment.timestamp || '') || 0
          let insertAt = list.length
          while (insertAt > 0 && (Date.parse(list[insertAt - 1].timestamp || '') || 0) > incomingTs) {
            insertAt -= 1
          }
          list.splice(insertAt, 0, ev.segment)
        }
      } else {
        return
      }
      const next = [...calls.value]
      next[idx] = {
        ...target,
        translateError: ev.segment ? '' : target.translateError,
        transcript: list
      }
      calls.value = next
      break
    }
    case 'call.deleted': {
      const payload = event.payload as { id?: string } | undefined
      if (!payload?.id) return
      calls.value = calls.value.filter((item) => item.id !== payload.id)
      break
    }
    case 'vowifi.state_updated': {
      const st = event.payload as VoWiFiStateSnapshot | undefined
      if (!st?.deviceId) return
      const stNorm = normalizeIccidKey(st.iccid)
      // Evict any empty-ICCID placeholder snapshot on this device once a real ICCID state arrives
      const baseList = stNorm
        ? vowifiStates.value.filter((item) => !(item.deviceId === st.deviceId && !normalizeIccidKey(item.iccid)))
        : [...vowifiStates.value]
      const idx = baseList.findIndex((item) => {
        if (st.lineKey && item.lineKey) return item.lineKey === st.lineKey
        return item.deviceId === st.deviceId && normalizeIccidKey(item.iccid) === stNorm
      })
      if (idx >= 0) {
        baseList[idx] = st
        vowifiStates.value = baseList
      } else {
        vowifiStates.value = [st, ...baseList]
      }
      if (!vowifiBootstrapped) {
        scheduleVoWiFiStatesRefresh(true)
      } else {
        const cfgMatch = vowifiConfigs.value.find(
          (c) => c.deviceId === st.deviceId && normalizeIccidKey(c.iccid) === stNorm
        )
        if (!cfgMatch || cfgMatch.enabled !== st.enabled) {
          scheduleVoWiFiStatesRefresh(false)
        }
      }
      const devStates = vowifiStates.value.filter((item) => item.deviceId === st.deviceId)
      const computeAggStatus = (): string => {
        if (devStates.some((item) => item.active || item.status === 'registered')) return 'registered'
        if (devStates.some((item) => item.authQueued || ['authenticating', 'connecting', 'reconnecting'].includes(item.status))) {
          return 'authenticating'
        }
        const errItem = devStates.find((item) => ['action_required', 'switch_limited', 'failed'].includes(item.status))
        if (errItem) return errItem.status
        return st.status
      }
      const aggStatus = computeAggStatus()
      devices.value = devices.value.map((d) => {
        if (d.id !== st.deviceId) return d
        // Never downgrade a known 'registered' device summary before vowifiStates has been bootstrapped
        if (!vowifiBootstrapped && d.vowifiStatus === 'registered' && aggStatus !== 'registered') {
          return d
        }
        return { ...d, vowifiStatus: aggStatus }
      })
      break
    }
    case 'log.appended': {
      const entry = event.payload as LogEntry | undefined
      if (!entry?.id) return
      if (!logs.value.some((item) => item.id === entry.id)) {
        logs.value = [entry, ...logs.value].slice(0, 500)
      }
      break
    }
    case 'log.cleared': {
      logs.value = []
      break
    }
    case 'backup.restored': {
      void onBackupRestored()
      break
    }
  }
}

async function probeAuthOnWsFailure() {
  if (showLoginModal.value) return
  try {
    const status = await api.authStatus()
    applyAuthStatus(status)
    if (status.authRequired && !status.authenticated) {
      endAdminSession()
    }
  } catch {
    // ignore transient network outage
  }
}

const { connected: wsConnected, connect: connectWs, disconnect: disconnectWs, restart: restartWs } = useWebSocketEvents(
  handleWsEvent,
  probeAuthOnWsFailure
)

let wsEverConnected = false
watch(wsConnected, (connected) => {
  if (connected) {
    if (wsEverConnected && !showLoginModal.value) {
      void pollCallsQuietly()
    }
    wsEverConnected = true
  }
})

function hasUnsentComposeDraft(): boolean {
  return Boolean(sendForm.value.phone.trim() || sendForm.value.body.trim())
}

function openComposeDrawer(deviceId?: string, phone?: string, iccid?: string) {
  const prevDevId = sendForm.value.deviceId
  const hadDraft = hasUnsentComposeDraft()
  if (!hadDraft) {
    sendResult.value = null
  }
  if (deviceId) {
    selectedDeviceId.value = deviceId
    sendForm.value.deviceId = deviceId
  } else {
    const activeTarget =
      (globalDeviceScope.value !== 'all' ? globalDeviceScope.value : '') ||
      selectedDeviceId.value ||
      preferredDefaultDevice()?.id ||
      ''
    const currentDeviceValid = Boolean(
      sendForm.value.deviceId && devices.value.some((d) => d.id === sendForm.value.deviceId)
    )
    if (activeTarget && (!currentDeviceValid || !hadDraft)) {
      sendForm.value.deviceId = activeTarget
    }
  }
  if (iccid !== undefined) {
    sendForm.value.iccid = iccid
  } else if (sendForm.value.deviceId !== prevDevId || !hadDraft) {
    sendForm.value.iccid = ''
  }
  if (phone !== undefined) {
    sendForm.value.phone = phone
  } else if (!sendForm.value.body.trim()) {
    sendForm.value.phone = ''
  }
  showComposeDrawer.value = true
  void ensureProfilesLoaded()
  // Ensure recent send commands and VoWiFi line states are populated
  void api
    .get<DeviceCommand[]>('/api/admin/commands')
    .then((rows) => {
      commands.value = rows
    })
    .catch(() => undefined)
  void api
    .get<VoWiFiOverview>('/api/admin/vowifi')
    .then((vw) => {
      vowifiConfigs.value = vw.configs || []
      vowifiStates.value = vw.states || []
      vowifiBootstrapped = true
    })
    .catch(() => undefined)
}

function navigateTo(target: Page, deviceId?: string) {
  if (target === 'send') {
    openComposeDrawer(deviceId)
    return
  }
  if (target === 'dialer') {
    dialChannel.value = 'auto'
    selectedVoWiFiIccid.value = ''
  }
  if (deviceId) {
    selectedDeviceId.value = deviceId
    toolDeviceId.value = deviceId
    if (!hasUnsentComposeDraft()) {
      sendForm.value.deviceId = deviceId
      sendForm.value.iccid = ''
    }
    if (!SINGLE_SLOT_PAGES.includes(target) || globalDeviceScope.value !== 'all') {
      globalDeviceScope.value = deviceId
    }
  }
  if (target !== 'esim-profiles') {
    profileInitialQuery.value = ''
  }
  page.value = target
}

function openDeviceInbox(deviceId: string) {
  selectedDeviceId.value = deviceId
  globalDeviceScope.value = deviceId
  smsDeviceFilter.value = deviceId
  smsPage.value = 1
  if (page.value === 'sms') {
    void searchSms(1)
  } else {
    page.value = 'sms'
  }
}

function openSmsDetailFromOverview(smsId: string) {
  const matched = dashboard.value?.recentSms?.find((m) => m.id === smsId)
  const keepScope =
    globalDeviceScope.value !== 'all' && matched?.deviceId === globalDeviceScope.value
      ? globalDeviceScope.value
      : 'all'
  smsQuery.value = ''
  smsCommittedQuery.value = ''
  globalDeviceScope.value = keepScope
  smsDeviceFilter.value = keepScope
  smsCategoryFilter.value = 'all'
  smsPage.value = 1
  selectedSmsId.value = smsId
  smsDeepLinkSeq.value += 1
  if (page.value === 'sms') {
    void searchSms(1)
  } else {
    page.value = 'sms'
  }
}

function openDeviceTools(deviceId: string) {
  toolDeviceId.value = deviceId
  selectedDeviceId.value = deviceId
  if (globalDeviceScope.value !== 'all') {
    globalDeviceScope.value = deviceId
  }
  page.value = 'tools'
}

function openToolsWithUssd(code: string) {
  const capturedIccid = selectedVoWiFiIccid.value
  const capturedChannel = dialChannel.value
  if (code.trim()) {
    toolUssdCode.value = code.trim()
  }
  toolUssdIccid.value = capturedIccid || ''
  page.value = 'tools'
  if (code.trim()) {
    void sendUssdAction(code.trim(), false, false, {
      iccid: capturedIccid || undefined,
      channel: capturedChannel
    })
  }
}

function jumpToEditProfile(profile: EsimProfile) {
  if (profile.deviceId) {
    selectedDeviceId.value = profile.deviceId
    globalDeviceScope.value = profile.deviceId
  }
  profileInitialQuery.value = profile.iccid
  page.value = 'esim-profiles'
}

async function loadDevices() {
  devices.value = await api.get<Device[]>('/api/admin/devices')
  applyDeviceDefaults()
}

async function renameDevice(device: Device, name: string) {
  deviceSavingId.value = device.id
  try {
    const updated = await api.put<Device>(`/api/admin/devices/${device.id}`, { name })
    devices.value = devices.value.map((item) => (item.id === updated.id ? updated : item))
    toastSuccess(`终端名称已更新为「${updated.name}」`)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '终端名称保存失败')
  } finally {
    deviceSavingId.value = ''
  }
}

async function deleteDeviceRecord(device: Device) {
  const ok = await confirmDialog({
    title: '移除离线终端记录',
    message: `确认移除离线终端「${device.name} (${device.deviceId})」吗？已归档的历史短信会完整保留，失效的旧配置将被清理。`,
    confirmText: '确认移除',
    danger: true
  })
  if (!ok) return
  deviceDeletingId.value = device.id
  try {
    await api.delete(`/api/admin/devices/${device.id}`)
    devices.value = devices.value.filter((item) => item.id !== device.id)
    vowifiStates.value = vowifiStates.value.filter((item) => item.deviceId !== device.id)
    vowifiConfigs.value = vowifiConfigs.value.filter((item) => item.deviceId !== device.id)
    profiles.value = profiles.value.filter((item) => item.deviceId !== device.id)
    esimSubscriptions.value = esimSubscriptions.value.filter((item) => item.deviceId !== device.id)
    esimTasks.value = esimTasks.value.filter((item) => item.deviceId !== device.id)
    delete ussdResponses[device.id]
    for (const k of Object.keys(ussdResponses)) {
      if (k.startsWith(`${device.id}::`)) {
        delete ussdResponses[k]
      }
    }
    applyDeviceDefaults()
    toastSuccess(`已移除离线终端「${device.name}」`)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '移除离线终端失败')
  } finally {
    deviceDeletingId.value = ''
  }
}

async function loadOverview() {
  const queriedScope =
    globalDeviceScope.value && globalDeviceScope.value !== 'all' ? globalDeviceScope.value : 'all'
  const scopeParam = queriedScope !== 'all' ? `?deviceId=${encodeURIComponent(queriedScope)}` : ''
  const [dash, devs, vw] = await Promise.all([
    api.get<Dashboard>(`/api/admin/dashboard${scopeParam}`),
    api.get<Device[]>('/api/admin/devices'),
    api.get<VoWiFiOverview>('/api/admin/vowifi').catch(() => ({ configs: vowifiConfigs.value, states: vowifiStates.value }))
  ])
  syncServerClock(dash)
  dashboard.value = dash
  dashboardLoadedScope.value = queriedScope
  globalDeliveryFailures.value = dash.globalDeliveryFailures ?? dash.deliveryFailures ?? 0
  devices.value = devs
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  vowifiBootstrapped = true
  applyDeviceDefaults(devs)
}

async function loadSmsPage() {
  const [devs, vw, esimProfiles] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<VoWiFiOverview>('/api/admin/vowifi').catch(() => ({ configs: vowifiConfigs.value, states: vowifiStates.value })),
    api.get<EsimProfile[]>('/api/admin/esim/profiles').catch(() => profiles.value)
  ])
  devices.value = devs
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  vowifiBootstrapped = true
  profiles.value = esimProfiles
  if (esimProfiles.length > 0) {
    profilesBootstrapped = true
  }
  applyDeviceDefaults(devs)
  await searchSms(smsPage.value, { useCommittedQuery: loadedPages.value.has('sms') })
}

async function loadRoutesPage() {
  const [services, pushChannels, routeRules, devs, publicConfig] = await Promise.all([
    api.get<AppriseService[]>('/api/admin/apprise-services'),
    api.get<AppriseTarget[]>('/api/admin/apprise-targets'),
    api.get<RoutingRule[]>('/api/admin/routing-rules'),
    api.get<Device[]>('/api/admin/devices'),
    api.get<PublicConfig>('/api/admin/public-config')
  ])
  syncServerClock(publicConfig)
  publicBaseURL.value = publicConfig.apiBaseUrl || window.location.origin
  devices.value = devs
  applyDeviceDefaults(devs)
  appriseServices.value = services
  channels.value = pushChannels
  rules.value = routeRules
}

async function loadEsimPage() {
  const [devs, esimProfiles, tasks, subscriptions, logRows, commandRows, capabilities, targets, vw] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<EsimProfile[]>('/api/admin/esim/profiles'),
    api.get<EsimTask[]>('/api/admin/esim/tasks'),
    api.get<EsimSubscription[]>('/api/admin/esim/subscriptions'),
    api.get<LogEntry[]>('/api/admin/logs'),
    api.get<DeviceCommand[]>('/api/admin/commands'),
    api.get<EsimCapabilities>('/api/admin/esim/capabilities'),
    api.get<AppriseTarget[]>('/api/admin/apprise-targets'),
    api.get<VoWiFiOverview>('/api/admin/vowifi').catch(() => ({ configs: vowifiConfigs.value, states: vowifiStates.value }))
  ])
  devices.value = devs
  applyDeviceDefaults(devs)
  profiles.value = esimProfiles
  esimTasks.value = tasks
  esimSubscriptions.value = subscriptions
  logs.value = logRows
  commands.value = commandRows
  esimCapabilities.value = capabilities
  channels.value = targets
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  vowifiBootstrapped = true
}

async function loadProfileManagementPage() {
  const [devs, esimProfiles, subscriptions, targets] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<EsimProfile[]>('/api/admin/esim/profiles'),
    api.get<EsimSubscription[]>('/api/admin/esim/subscriptions'),
    api.get<AppriseTarget[]>('/api/admin/apprise-targets')
  ])
  devices.value = devs
  channels.value = targets
  applyDeviceDefaults(devs)
  profiles.value = esimProfiles
  esimSubscriptions.value = subscriptions
}

async function saveProfileMetadata(profile: EsimProfile, country: string, phoneNumber: string, smsc: string) {
  profileSavingId.value = profile.id
  try {
    const updated = await api.put<EsimProfile>(`/api/admin/esim/profiles/${profile.id}`, { country, phoneNumber, smsc })
    profiles.value = profiles.value.map((item) => (item.id === updated.id ? updated : item))
    const [devs, subs] = await Promise.all([
      api.get<Device[]>('/api/admin/devices'),
      api.get<EsimSubscription[]>('/api/admin/esim/subscriptions')
    ])
    devices.value = devs
    esimSubscriptions.value = subs
    toastSuccess('已保存号码与 SMSC 配置')
  } catch (err) {
    toastError(err instanceof Error ? err.message : 'Profile 信息保存失败')
  } finally {
    profileSavingId.value = ''
  }
}

async function toggleProfileAnchor(profile: EsimProfile) {
  profileSavingId.value = profile.id
  const nextAnchor = !profile.cellularAnchor
  const label = profile.nickname || profile.profileName || profile.provider || profile.iccid
  try {
    await api.put<EsimProfile>(`/api/admin/esim/profiles/${profile.id}`, {
      country: profile.country || '',
      phoneNumber: profile.phoneNumber || '',
      smsc: profile.smsc || '',
      cellularAnchor: nextAnchor
    })
    profiles.value = await api.get<EsimProfile[]>('/api/admin/esim/profiles')
    toastSuccess(
      nextAnchor
        ? `已将「${label}」固定为蜂窝主卡（后台 VoWiFi 借卡鉴权后将自动归还此卡）`
        : `已取消「${label}」的蜂窝主卡固定标记`
    )
  } catch (err) {
    toastError(err instanceof Error ? err.message : '更新蜂窝主卡设置失败')
  } finally {
    profileSavingId.value = ''
  }
}

function openDialerForProfile(deviceId: string, iccid: string, settingsMode = false) {
  selectedDeviceId.value = deviceId
  selectedVoWiFiIccid.value = iccid
  if (!settingsMode) {
    dialChannel.value = 'vowifi'
  }
  page.value = settingsMode ? 'dialer-settings' : 'dialer'
}

async function deleteEsimProfileRecord(profile: EsimProfile) {
  const hasSub = esimSubscriptions.value.some((sub) => sub.profileId === profile.id)
  const label = profile.nickname || profile.profileName || profile.provider || profile.iccid || profile.id
  const ok = await confirmDialog({
    title: '删除不在卡内的台账记录',
    message: hasSub
      ? `确认删除「${label}」(${profile.iccid}) 的台账记录吗？其关联的保号订阅策略将一并移除，历史短信记录会保留。`
      : `确认删除「${label}」(${profile.iccid}) 的台账记录吗？此操作仅清理台账记录，历史短信会完整保留。`,
    confirmText: '确认删除',
    danger: true
  })
  if (!ok) return
  profileDeletingId.value = profile.id
  try {
    await api.delete(`/api/admin/esim/profiles/${profile.id}`)
    const removedNorm = normalizeIccidKey(profile.iccid)
    profiles.value = profiles.value.filter((item) => item.id !== profile.id)
    esimSubscriptions.value = esimSubscriptions.value.filter((sub) => sub.profileId !== profile.id)
    if (removedNorm) {
      vowifiStates.value = vowifiStates.value.filter(
        (s) => !(s.deviceId === profile.deviceId && normalizeIccidKey(s.iccid) === removedNorm)
      )
      vowifiConfigs.value = vowifiConfigs.value.filter(
        (c) => !(c.deviceId === profile.deviceId && normalizeIccidKey(c.iccid) === removedNorm)
      )
    }
    toastSuccess('已移除该 eSIM 台账记录')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '删除台账记录失败')
  } finally {
    profileDeletingId.value = ''
  }
}

async function loadSubscriptionsPage() {
  const [devs, esimProfiles, subscriptions, targets] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<EsimProfile[]>('/api/admin/esim/profiles'),
    api.get<EsimSubscription[]>('/api/admin/esim/subscriptions'),
    api.get<AppriseTarget[]>('/api/admin/apprise-targets')
  ])
  devices.value = devs
  channels.value = targets
  applyDeviceDefaults(devs)
  profiles.value = esimProfiles
  esimSubscriptions.value = subscriptions
  const firstAvailableProfile = esimProfiles.find(
    (profile) => profile.deviceId === subscriptionDialogDeviceId.value && !subscriptions.some((sub) => sub.profileId === profile.id)
  )
  if (!esimSubscriptionForm.value.profileId && firstAvailableProfile) {
    esimSubscriptionForm.value.profileId = firstAvailableProfile.id
  }
}

function syncSendResult(commandRows = commands.value) {
  if (!sendResult.value?.commandId) return
  const matched = commandRows.find((item) => item.id === sendResult.value?.commandId)
  if (!matched) return
  sendResult.value = {
    commandId: matched.id,
    status: matched.status,
    message:
      matched.result ||
      (matched.status === 'claimed' || matched.status === 'running' ? '正在通过串口发送短信...' : sendResult.value.message)
  }
}

async function loadCommandsPage() {
  const [devs, commandRows, logRows, auditRows, vw, esimProfiles] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<DeviceCommand[]>('/api/admin/commands'),
    api.get<LogEntry[]>('/api/admin/logs').catch(() => logs.value),
    api.get<AuditLog[]>('/api/admin/audit').catch(() => audit.value),
    api.get<VoWiFiOverview>('/api/admin/vowifi').catch(() => ({ configs: vowifiConfigs.value, states: vowifiStates.value })),
    api.get<EsimProfile[]>('/api/admin/esim/profiles').catch(() => profiles.value)
  ])
  devices.value = devs
  profiles.value = esimProfiles
  if (esimProfiles.length > 0) {
    profilesBootstrapped = true
  }
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  vowifiBootstrapped = true
  applyDeviceDefaults(devs)
  commands.value = commandRows
  logs.value = logRows
  audit.value = auditRows
  syncSendResult(commandRows)
}

async function loadDialerPage() {
  const [devs, vw, callRows, trCfg, esimProfiles] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<VoWiFiOverview>('/api/admin/vowifi'),
    api.get<CallRecord[]>('/api/admin/calls'),
    api.get<CallTranslationConfig>('/api/admin/call-translation').catch(() => callTranslationConfig.value),
    api.get<EsimProfile[]>('/api/admin/esim/profiles').catch(() => profiles.value)
  ])
  devices.value = devs
  profiles.value = esimProfiles
  if (esimProfiles.length > 0) {
    profilesBootstrapped = true
  }
  applyDeviceDefaults(devs)
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  vowifiBootstrapped = true
  calls.value = callRows || []
  if (trCfg) {
    callTranslationConfig.value = trCfg
  }
}

async function pollCallsQuietly() {
  if (pollCallsInFlight || showLoginModal.value) return
  pollCallsInFlight = true
  try {
    const rows = await api.get<CallRecord[]>('/api/admin/calls')
    const prevById = new Map(calls.value.map((c) => [c.id, c]))
    calls.value = rows.map((row) => mergeCallLiveSegments(row, prevById.get(row.id)))
  } catch {
    // ignore transient poll error
  } finally {
    pollCallsInFlight = false
  }
}

async function dialCallAction() {
  if (dialBusy.value || !selectedDeviceId.value || !dialNumber.value.trim()) return
  dialBusy.value = true
  try {
    const rec = await api.post<CallRecord>('/api/admin/calls/dial', {
      deviceId: selectedDeviceId.value,
      iccid: selectedVoWiFiIccid.value || undefined,
      channel: dialChannel.value,
      number: dialNumber.value.trim()
    })
    calls.value = [rec, ...calls.value.filter((item) => item.id !== rec.id)]
    if (rec.channel === 'vowifi') {
      void callAudio.attachCall(rec.id, true)
    }
  } catch (err) {
    toastError(err instanceof Error ? err.message : '发起呼叫失败')
  } finally {
    dialBusy.value = false
  }
}

async function answerCallAction(callId: string) {
  try {
    const rec = await api.post<CallRecord>(`/api/admin/calls/${callId}/answer`, {})
    calls.value = calls.value.map((item) => (item.id === rec.id ? rec : item))
    if (rec.channel === 'vowifi') {
      void callAudio.attachCall(rec.id, true)
    }
  } catch (err) {
    void pollCallsQuietly()
    toastError(err instanceof Error ? err.message : '接听来电失败')
  }
}

async function hangupCallAction(callId: string) {
  try {
    const rec = await api.post<CallRecord>(`/api/admin/calls/${callId}/hangup`, {})
    calls.value = calls.value.map((item) => (item.id === rec.id ? rec : item))
    callAudio.detachCall()
  } catch (err) {
    void pollCallsQuietly()
    toastError(err instanceof Error ? err.message : '挂断通话失败')
  }
}

async function toggleCallMuteAction(callId: string, muted: boolean) {
  callAudio.setMuted(muted)
  try {
    const rec = await api.post<CallRecord>(`/api/admin/calls/${callId}/mute`, { muted })
    calls.value = calls.value.map((item) => (item.id === rec.id ? rec : item))
  } catch (err) {
    callAudio.setMuted(!muted)
    toastError(err instanceof Error ? err.message : '静音切换失败')
  }
}

async function toggleCallTranslationAction(callId: string, enabled: boolean) {
  if (callTranslationToggling.value) return
  callTranslationToggling.value = true
  try {
    const rec = await api.post<CallRecord>(`/api/admin/calls/${callId}/translate`, { enabled })
    calls.value = calls.value.map((item) => (item.id === rec.id ? rec : item))
    toastInfo(enabled ? '已开启通话实时识别翻译' : '已暂停通话实时翻译')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '切换通话实时翻译失败')
  } finally {
    callTranslationToggling.value = false
  }
}

async function saveCallTranslationConfigAction(cfg: CallTranslationConfig) {
  callTranslationBusy.value = true
  try {
    const saved = await api.put<CallTranslationConfig>('/api/admin/call-translation', cfg)
    callTranslationConfig.value = saved
    toastSuccess('通话实时识别翻译配置已保存')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '保存翻译配置失败')
  } finally {
    callTranslationBusy.value = false
  }
}

async function testCallTranslationConfigAction(cfg: CallTranslationConfig) {
  callTranslationTesting.value = true
  callTranslationTestResult.value = null
  try {
    const res = await api.post<CallTranslationTestResult>('/api/admin/call-translation/test', cfg)
    callTranslationTestResult.value = res
    if (res.ok) {
      toastSuccess(`翻译接口连通正常 (${res.latencyMs}ms)`)
    } else {
      toastError(res.detail || '翻译接口测试失败')
    }
  } catch (err) {
    toastError(err instanceof Error ? err.message : '翻译接口测试失败')
  } finally {
    callTranslationTesting.value = false
  }
}

function keypadPressAction(key: string) {
  callAudio.playKeypadTone(key)
  if (activeCall.value && ['early_media', 'active'].includes(activeCall.value.state)) {
    void api.post(`/api/admin/calls/${activeCall.value.id}/dtmf`, { digits: key }).catch(() => undefined)
    return
  }
  dialNumber.value += key
}

async function deleteCallRecordAction(callId: string) {
  try {
    await api.delete(`/api/admin/calls/${callId}`)
    calls.value = calls.value.filter((item) => item.id !== callId)
    toastSuccess('已删除通话记录')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '删除通话记录失败')
  }
}

async function refreshVoWiFiOverview() {
  const [vw, devs] = await Promise.all([
    api.get<VoWiFiOverview>('/api/admin/vowifi'),
    api.get<Device[]>('/api/admin/devices').catch(() => devices.value)
  ])
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  vowifiBootstrapped = true
  devices.value = devs
}

async function saveVoWiFiConfigAction(cfg: VoWiFiConfig) {
  const busyKey = vowifiBusyKey(cfg.deviceId, cfg.iccid)
  vowifiBusyMap[busyKey] = true
  try {
    await api.put(`/api/admin/vowifi/${cfg.deviceId}`, cfg)
    await refreshVoWiFiOverview()
    toastSuccess('Wi-Fi Calling 配置已保存')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '保存 Wi-Fi Calling 配置失败')
  } finally {
    delete vowifiBusyMap[busyKey]
  }
}

async function connectVoWiFiAction(deviceId: string, iccid?: string) {
  const busyKey = vowifiBusyKey(deviceId, iccid)
  if (vowifiBusyMap[busyKey]) return
  vowifiBusyMap[busyKey] = true
  try {
    const dev = devices.value.find((d) => d.id === deviceId)
    const isStandbyBorrow = Boolean(
      iccid && dev?.iccid && normalizeIccidKey(iccid) !== normalizeIccidKey(dev.iccid)
    )
    await api.post(`/api/admin/vowifi/${deviceId}/connect`, iccid ? { iccid } : {})
    await refreshVoWiFiOverview()
    toastInfo(
      isStandbyBorrow
        ? '已加入分时借卡鉴权队列，IMS 注册成功后将自动释放 SIM 并切回蜂窝主卡'
        : '已发起 Wi-Fi Calling 隧道握手'
    )
  } catch (err) {
    toastError(err instanceof Error ? err.message : '启动 Wi-Fi Calling 失败')
  } finally {
    delete vowifiBusyMap[busyKey]
  }
}

async function disconnectVoWiFiAction(deviceId: string, iccid?: string) {
  const busyKey = vowifiBusyKey(deviceId, iccid)
  if (vowifiBusyMap[busyKey]) return
  vowifiBusyMap[busyKey] = true
  try {
    await api.post(`/api/admin/vowifi/${deviceId}/disconnect`, iccid ? { iccid } : {})
    await refreshVoWiFiOverview()
    toastSuccess('已停止并断开该号码的 Wi-Fi Calling 连接')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '断开 Wi-Fi Calling 失败')
  } finally {
    delete vowifiBusyMap[busyKey]
  }
}

async function sendUssdAction(
  code: string,
  reply: boolean,
  cancel: boolean,
  opts?: { iccid?: string; channel?: 'auto' | 'vowifi' | 'cellular' }
) {
  if (!selectedDeviceId.value || ussdBusy.value) return
  const targetDeviceId = selectedDeviceId.value
  const activeKey = ussdSessionKey(targetDeviceId, opts?.iccid ?? (toolUssdIccid.value || undefined))
  const prevRes = ussdResponses[activeKey]
  const lineIccid =
    opts?.iccid ??
    ((reply || cancel) && prevRes?.waitingReply && prevRes.iccid ? prevRes.iccid : undefined) ??
    (toolUssdIccid.value || undefined)
  const channel =
    opts?.channel ??
    ((reply || cancel) && prevRes?.waitingReply && (prevRes.channel === 'vowifi' || prevRes.channel === 'cellular')
      ? prevRes.channel
      : 'auto')
  ussdBusy.value = true
  try {
    const res = await api.post<USSDResponse>('/api/admin/ussd', {
      deviceId: targetDeviceId,
      iccid: lineIccid,
      channel,
      code,
      reply,
      cancel
    })
    if (res.iccid) {
      toolUssdIccid.value = res.iccid
    }
    const storeKey = ussdSessionKey(targetDeviceId, res.iccid || lineIccid)
    ussdResponses[storeKey] = { ...res, deviceId: res.deviceId || targetDeviceId }
  } catch (err) {
    toastError(err instanceof Error ? err.message : 'USSD 查询失败')
  } finally {
    ussdBusy.value = false
  }
}

watch(
  () => (activeCall.value ? `${activeCall.value.id}:${activeCall.value.state}:${activeCall.value.channel}:${activeCall.value.muted}` : ''),
  () => {
    const cur = activeCall.value
    if (!cur) {
      callAudio.detachCall()
      return
    }
    if (cur.state === 'ringing') {
      if (cur.direction === 'incoming' || !audioStatus.value.connected) {
        callAudio.startRingtone(cur.direction === 'incoming')
      }
      if (cur.channel === 'vowifi' && callAudio.activeCallId === cur.id) {
        callAudio.setMuted(Boolean(cur.muted))
      }
      return
    }
    callAudio.stopRingtone()
    if (cur.channel === 'vowifi' && ['early_media', 'active'].includes(cur.state)) {
      if (callAudio.activeCallId !== cur.id) {
        void callAudio.attachCall(cur.id, true)
      }
      callAudio.setMuted(Boolean(cur.muted))
    }
  }
)

async function loadPageData(target: Page) {
  switch (target) {
    case 'overview':
      await loadOverview()
      break
    case 'devices':
      await loadDevices()
      break
    case 'dialer':
    case 'dialer-settings':
      await loadDialerPage()
      break
    case 'send':
    case 'sms':
      await loadSmsPage()
      break
    case 'routes':
    case 'mcp':
      await loadRoutesPage()
      break
    case 'esim':
      await loadEsimPage()
      break
    case 'esim-profiles':
      await loadProfileManagementPage()
      break
    case 'esim-subscriptions':
      await loadSubscriptionsPage()
      break
    case 'tools':
      await loadCommandsPage()
      break
    case 'logs': {
      const [logRows, devs] = await Promise.all([
        api.get<LogEntry[]>('/api/admin/logs'),
        api.get<Device[]>('/api/admin/devices')
      ])
      logs.value = logRows
      devices.value = devs
      applyDeviceDefaults(devs)
      break
    }
    case 'audit': {
      const [auditRows, commandRows, devs] = await Promise.all([
        api.get<AuditLog[]>('/api/admin/audit'),
        api.get<DeviceCommand[]>('/api/admin/commands'),
        api.get<Device[]>('/api/admin/devices')
      ])
      audit.value = auditRows
      commands.value = commandRows
      devices.value = devs
      applyDeviceDefaults(devs)
      break
    }
    case 'backup': {
      await loadDevices()
      break
    }
  }
}

function resetCachedAppState() {
  dashboard.value = null
  dashboardLoadedScope.value = null
  globalDeliveryFailures.value = 0
  sms.value = null
  smsLoadedScope.value = null
  smsPendingScope.value = null
  selectedSmsId.value = ''
  devices.value = []
  profiles.value = []
  esimTasks.value = []
  esimSubscriptions.value = []
  logs.value = []
  audit.value = []
  commands.value = []
  calls.value = []
  appriseServices.value = []
  channels.value = []
  rules.value = []
  vowifiConfigs.value = []
  vowifiStates.value = []
  vowifiBootstrapped = false
  selectedVoWiFiIccid.value = ''
  toolUssdIccid.value = ''
  callTranslationTestResult.value = null
  loadedPages.value = new Set()
  profilesBootstrapped = false
  applyDeviceDefaults([])
}

let lastBackupRestoreMs = 0
async function onBackupRestored() {
  const now = Date.now()
  if (now - lastBackupRestoreMs < 1500) return
  lastBackupRestoreMs = now
  if (smsRefreshDebounce !== null) {
    window.clearTimeout(smsRefreshDebounce)
    smsRefreshDebounce = null
  }
  if (profileRefreshDebounce !== null) {
    window.clearTimeout(profileRefreshDebounce)
    profileRefreshDebounce = null
  }
  if (vowifiStateRefreshDebounce !== null) {
    window.clearTimeout(vowifiStateRefreshDebounce)
    vowifiStateRefreshDebounce = null
  }
  clearSessionDrafts()
  const stayOnBackup = page.value === 'backup'
  resetCachedAppState()
  if (stayOnBackup) {
    loadedPages.value = new Set(['backup'])
  }
  await loadAll({ background: stayOnBackup })
  await Promise.all([
    page.value === 'overview' ? Promise.resolve() : loadOverview().catch(() => undefined),
    page.value === 'dialer' ? Promise.resolve() : pollCallsQuietly()
  ])
}

watch(selectedDeviceId, (deviceId) => {
  if (deviceId) {
    toolDeviceId.value = deviceId
    const currentDeviceValid = Boolean(
      sendForm.value.deviceId && devices.value.some((d) => d.id === sendForm.value.deviceId)
    )
    if (!currentDeviceValid || !hasUnsentComposeDraft()) {
      sendForm.value.deviceId = deviceId
    }
    if (globalDeviceScope.value !== 'all' && globalDeviceScope.value !== deviceId) {
      globalDeviceScope.value = deviceId
    }
  }
})

watch(globalDeviceScope, (scope, prev) => {
  if (scope === prev) return
  const normalizedScope = scope && scope !== 'all' ? scope : 'all'
  if (normalizedScope !== 'all' && selectedDeviceId.value !== normalizedScope) {
    selectedDeviceId.value = normalizedScope
  }
  if (smsDeviceFilter.value !== normalizedScope) {
    smsDeviceFilter.value = normalizedScope
  }
  if (smsLoadedScope.value !== null && smsLoadedScope.value !== normalizedScope) {
    if (page.value === 'sms' && !showLoginModal.value) {
      if (smsPendingScope.value !== normalizedScope) {
        void searchSms(1, { useCommittedQuery: true }).catch(() => undefined)
      }
    } else {
      sms.value = null
      selectedSmsId.value = ''
      loadedPages.value.delete('sms')
      smsLoadedScope.value = null
    }
  }
  if (dashboardLoadedScope.value !== null && dashboardLoadedScope.value !== normalizedScope) {
    if (page.value === 'overview' && !showLoginModal.value) {
      void loadOverview().catch(() => undefined)
    } else {
      dashboard.value = null
      loadedPages.value.delete('overview')
      dashboardLoadedScope.value = null
    }
  }
})

watch(smsDeviceFilter, (filterVal) => {
  const targetScope = filterVal && filterVal !== 'all' ? filterVal : 'all'
  if (globalDeviceScope.value !== targetScope) {
    globalDeviceScope.value = targetScope
  }
})

let loadAllSeq = 0
async function loadAll(options: { background?: boolean } = {}) {
  const targetPage = page.value
  const isBackground = Boolean(options.background) && loadedPages.value.has(targetPage)
  const seq = ++loadAllSeq
  if (!isBackground && !loadedPages.value.has(targetPage)) {
    loading.value = true
  }
  refreshing.value = true
  if (!isBackground) {
    error.value = ''
    globalRefreshTick.value++
  }
  try {
    await loadPageData(targetPage)
    if (profiles.value.length > 0) {
      profilesBootstrapped = true
    } else {
      void ensureProfilesLoaded()
    }
    if (seq !== loadAllSeq) return
    const nextSet = new Set(loadedPages.value)
    nextSet.add(targetPage)
    loadedPages.value = nextSet
  } catch (err) {
    if (seq !== loadAllSeq) return
    if (err instanceof UnauthorizedError) {
      return
    }
    if (!isBackground) {
      error.value = err instanceof Error ? err.message : '加载失败'
    }
  } finally {
    if (seq === loadAllSeq) {
      loading.value = false
      refreshing.value = false
    }
  }
}

let smsSearchSeq = 0
let smsSearchAbort: AbortController | null = null
async function searchSms(pageNumber = 1, options: { useCommittedQuery?: boolean; background?: boolean } = {}) {
  if (!options.useCommittedQuery) {
    smsCommittedQuery.value = smsQuery.value.trim()
  }
  const seq = ++smsSearchSeq
  if (smsSearchAbort) {
    smsSearchAbort.abort()
  }
  const controller = new AbortController()
  smsSearchAbort = controller

  const targetPage = Math.max(1, pageNumber)
  const queriedScope = smsDeviceFilter.value === 'all' ? 'all' : smsDeviceFilter.value
  smsPendingScope.value = queriedScope
  smsPage.value = targetPage
  const params = new URLSearchParams({
    page: String(targetPage),
    pageSize: String(smsPageSize.value),
    q: smsCommittedQuery.value,
    deviceId: queriedScope === 'all' ? '' : queriedScope,
    category: smsCategoryFilter.value === 'all' ? '' : smsCategoryFilter.value
  })
  try {
    let res = await api.get<SMSList>(`/api/admin/sms?${params.toString()}`, controller.signal)
    if (seq !== smsSearchSeq) return
    if (res.items.length === 0 && res.total > 0 && res.page > 1) {
      const clampedPage = Math.max(1, Math.ceil(res.total / Math.max(1, res.pageSize)))
      if (clampedPage !== res.page) {
        smsPage.value = clampedPage
        params.set('page', String(clampedPage))
        res = await api.get<SMSList>(`/api/admin/sms?${params.toString()}`, controller.signal)
        if (seq !== smsSearchSeq) return
      }
    }
    smsPage.value = res.page || 1
    sms.value = res
    smsLoadedScope.value = queriedScope
    if (!selectedSmsId.value || (!options.background && !sms.value.items.some((item) => item.id === selectedSmsId.value))) {
      selectedSmsId.value = sms.value.items[0]?.id || ''
    }
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') {
      return
    }
    if (seq === smsSearchSeq) {
      throw err
    }
  } finally {
    if (smsSearchAbort === controller) {
      smsSearchAbort = null
    }
    if (seq === smsSearchSeq && smsPendingScope.value === queriedScope) {
      smsPendingScope.value = null
    }
  }
}

async function changeSmsPageSize(pageSize: number) {
  smsPageSize.value = pageSize
  await searchSms(1)
}

async function deleteSmsMessage(message: SMSMessage) {
  const ok = await confirmDialog({
    title: '删除归档短信',
    message: `确认删除来自「${message.sender}」的这条短信记录吗？此操作不可撤销。`,
    confirmText: '确认删除',
    danger: true
  })
  if (!ok) return
  smsDeletingId.value = message.id
  try {
    await api.delete(`/api/admin/sms/${message.id}`)
    lastDeletedSms.value = { id: message.id, seq: lastDeletedSms.value.seq + 1 }
    await searchSms(smsPage.value)
    toastSuccess('已删除该条短信记录')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '删除短信失败')
  } finally {
    smsDeletingId.value = ''
  }
}

async function runGlobalSearch() {
  smsQuery.value = globalSearch.value.trim()
  globalDeviceScope.value = 'all'
  smsDeviceFilter.value = 'all'
  smsCategoryFilter.value = 'all'
  smsPage.value = 1
  if (page.value !== 'sms') {
    page.value = 'sms'
    return
  }
  await searchSms(1)
}

function exportCurrentSms() {
  if (!sms.value) return
  const headers = ['id', 'timestamp', 'deviceName', 'sender', 'recipient', 'tag', 'deliveryStatus', 'body']
  const rows = sms.value.items.map((item) => [
    item.id,
    item.timestamp,
    item.deviceName,
    item.sender,
    item.recipient,
    item.tag,
    item.deliveryStatus,
    item.body
  ])
  const csv = [headers, ...rows].map((row) => row.map((cell) => sanitizeCsvCell(cell)).join(',')).join('\n')
  const blob = new Blob(['\ufeff', csv], { type: 'text/csv;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = `sms-export-page-${smsPage.value}.csv`
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
  toastSuccess('已导出当前页短信 CSV')
}

async function createSendTask() {
  if (sendSubmitting.value) return
  sendSubmitting.value = true
  let created: CommandResult
  try {
    created = await api.post<CommandResult>('/api/admin/outbound-sms', sendForm.value)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '创建外发短信任务失败')
    sendSubmitting.value = false
    return
  }

  sendResult.value = created
  sendForm.value.body = ''
  toastSuccess(`短信任务已提交（${created.commandId}）`)
  sendSubmitting.value = false

  // Refresh command history independently so a transient GET failure never reports an already-queued SMS as failed
  try {
    commands.value = await api.get<DeviceCommand[]>('/api/admin/commands')
    syncSendResult(commands.value)
  } catch {
    // WebSocket command.updated or next manual refresh will populate the row
  }
}

async function quickSendSms(deviceId: string, phone: string, body: string, iccid?: string, onSuccess?: () => void) {
  if (quickReplySubmitting.value) return
  quickReplySubmitting.value = true
  try {
    const res = await api.post<CommandResult>('/api/admin/outbound-sms', {
      deviceId,
      iccid: iccid || undefined,
      phone,
      body
    })
    sendResult.value = res
    onSuccess?.()
    toastSuccess(`快捷回复已提交发送队列（${res.commandId}）`)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '回复短信失败')
  } finally {
    quickReplySubmitting.value = false
  }
}

async function createDeviceCommand(payload: CreateDeviceCommandRequest, successMessage: string) {
  const command = await api.post<DeviceCommand>('/api/admin/commands', payload)
  commands.value = [command, ...commands.value.filter((item) => item.id !== command.id)]
  toolResult.value = `${successMessage}：${command.id}`
  toastInfo(`${successMessage} (${command.id})`)
  return command
}

function diagnosticCommandTitle(type: string): string {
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

function buildCommandContext(command: DeviceCommand): TroubleshootingContext {
  const dev = devices.value.find((d) => d.id === command.deviceId) || null
  return {
    commandId: command.id,
    deviceId: command.deviceId,
    deviceLabel: formatDeviceSlotLabel(dev, command.deviceId, command.deviceId),
    commandLabel: diagnosticCommandTitle(command.type),
    status: command.status,
    createdAt: command.createdAt
  }
}

async function runDiagnosticCommand(type: string, payload: Record<string, unknown> = {}, explicitDeviceId?: string) {
  toolResult.value = ''
  try {
    const targetDeviceId = explicitDeviceId || selectedDeviceId.value || toolDeviceId.value
    const command = await createDeviceCommand({ deviceId: targetDeviceId, type, payload }, '已下发诊断指令')
    activeToolCommandId.value = command.id
    lastDispatchedCommandId.value = command.id
  } catch (err) {
    toastError(err instanceof Error ? err.message : '创建诊断指令失败')
  }
}

function inspectCommandLogs(command: DeviceCommand) {
  const ctx = buildCommandContext(command)
  selectedDeviceId.value = command.deviceId
  globalDeviceScope.value = command.deviceId
  logsFocusContext.value = ctx
  page.value = 'logs'
}

function inspectCommandAudit(command: DeviceCommand) {
  const ctx = buildCommandContext(command)
  selectedDeviceId.value = command.deviceId
  globalDeviceScope.value = command.deviceId
  auditQuery.value = command.id
  auditFocusContext.value = ctx
  page.value = 'audit'
}

function inspectLogsFromContext(ctx: TroubleshootingContext) {
  selectedDeviceId.value = ctx.deviceId
  globalDeviceScope.value = ctx.deviceId
  logsFocusContext.value = ctx
  page.value = 'logs'
}

function inspectAuditFromContext(ctx: TroubleshootingContext) {
  selectedDeviceId.value = ctx.deviceId
  globalDeviceScope.value = ctx.deviceId
  auditQuery.value = ctx.commandId
  auditFocusContext.value = ctx
  page.value = 'audit'
}

function returnToDiagnosticCommand(ctx: TroubleshootingContext) {
  selectedDeviceId.value = ctx.deviceId
  if (globalDeviceScope.value !== 'all') {
    globalDeviceScope.value = ctx.deviceId
  }
  toolDeviceId.value = ctx.deviceId
  activeToolCommandId.value = ctx.commandId
  page.value = 'tools'
}

async function createProfileCommand(profile: EsimProfile, type: string) {
  const profileTitle = profile.nickname || profile.profileName || profile.iccid
  if (type === 'esim_delete_profile') {
    const ok = await confirmDialog({
      title: '从芯片永久删除 eSIM Profile',
      message: `确认从 eUICC 芯片删除 Profile「${profileTitle}」吗？删除后如无新激活码将无法恢复！`,
      confirmText: '确认删除',
      danger: true
    })
    if (!ok) return
  } else if (type === 'esim_disable_profile') {
    const ok = await confirmDialog({
      title: '停用当前激活的 Profile',
      message: `确认停用「${profileTitle}」吗？停用后该模组插槽将暂时脱离运营商网络。`,
      confirmText: '确认停用',
      danger: false
    })
    if (!ok) return
  }

  profileCommandBusy.value = { ...profileCommandBusy.value, [profile.id]: true }
  try {
    const command = await api.post<DeviceCommand>('/api/admin/commands', {
      deviceId: profile.deviceId,
      type,
      payload: { profileId: profile.id, iccid: profile.iccid }
    })
    commands.value = [command, ...commands.value.filter((item) => item.id !== command.id)]
    toastSuccess(`已下发 Profile 操作指令 (${command.id})`)
    if (page.value === 'esim-profiles') {
      selectedDeviceId.value = profile.deviceId
      page.value = 'esim'
    }
  } catch (err) {
    toastError(err instanceof Error ? `命令创建失败：${err.message}` : '命令创建失败')
  } finally {
    profileCommandBusy.value = { ...profileCommandBusy.value, [profile.id]: false }
  }
}

function selectSubscriptionDialogDevice(deviceId: string) {
  subscriptionDialogDeviceId.value = deviceId
  const firstAvailableProfile = profiles.value.find(
    (profile) => profile.deviceId === deviceId && !esimSubscriptions.value.some((sub) => sub.profileId === profile.id)
  )
  esimSubscriptionForm.value.profileId = firstAvailableProfile?.id || ''
}

function openEsimSubscriptionDialog() {
  editingEsimSubscriptionId.value = ''
  subscriptionError.value = ''
  let targetDevId =
    (globalDeviceScope.value !== 'all' ? globalDeviceScope.value : '') ||
    selectedDeviceId.value ||
    preferredDefaultDevice()?.id ||
    ''
  let firstAvailable = profiles.value.find(
    (p) => p.deviceId === targetDevId && !esimSubscriptions.value.some((sub) => sub.profileId === p.id)
  )
  if (!firstAvailable && globalDeviceScope.value === 'all') {
    const fallbackProfile =
      profiles.value.find(
        (p) => p.available !== false && !esimSubscriptions.value.some((sub) => sub.profileId === p.id)
      ) || profiles.value.find((p) => !esimSubscriptions.value.some((sub) => sub.profileId === p.id))
    if (fallbackProfile?.deviceId) {
      targetDevId = fallbackProfile.deviceId
      firstAvailable = fallbackProfile
    }
  }
  subscriptionDialogDeviceId.value = targetDevId
  esimSubscriptionForm.value = {
    profileId: firstAvailable?.id || '',
    enabled: true,
    type: 'recharge',
    intervalDays: 30,
    startAt: toServerDateTimeLocalInput(),
    rechargeAmount: '20 CNY',
    keepaliveNumber: '',
    keepaliveMessage: 'CXLL',
    targetIds: channels.value.filter((target) => target.enabled).map((target) => target.id),
    note: ''
  }
  showEsimSubscriptionDialog.value = true
}

function validExistingTargetIds(rawIds?: string[]): string[] {
  const existing = new Set(channels.value.map((target) => target.id))
  return (rawIds || []).filter((id) => existing.has(id))
}

function editEsimSubscription(sub: EsimSubscription) {
  editingEsimSubscriptionId.value = sub.id
  subscriptionError.value = ''
  subscriptionDialogDeviceId.value = sub.deviceId
  const prunedTargetIds = validExistingTargetIds(sub.targetIds)
  esimSubscriptionForm.value = {
    profileId: sub.profileId,
    enabled: sub.enabled,
    type: sub.type,
    intervalDays: sub.intervalDays,
    startAt: toServerDateTimeLocalInput(sub.startAt || sub.nextRunAt),
    rechargeAmount: sub.rechargeAmount || '20 CNY',
    keepaliveNumber: sub.keepaliveNumber || '',
    keepaliveMessage: sub.keepaliveMessage || 'CXLL',
    targetIds: prunedTargetIds,
    note: sub.note || ''
  }
  showEsimSubscriptionDialog.value = true
}

function deviceSupportsDataPing(device?: Device | null): boolean {
  if (!device) return false
  if (device.capabilities) {
    if (device.capabilities.dataPingState === 'unsupported') return false
    if (device.capabilities.dataPingState === 'supported') return true
    return Boolean(device.capabilities.dataPing)
  }
  const upper = (device.hardwareModel || '').toUpperCase()
  return !upper || upper.includes('ML307') || upper.includes('ML302') || upper.includes('ML305') || upper.includes('CMIOT')
}

function openSubscriptionForProfile(profile: EsimProfile) {
  const existing = esimSubscriptions.value.find((sub) => sub.profileId === profile.id)
  if (existing) {
    editEsimSubscription(existing)
    return
  }
  editingEsimSubscriptionId.value = ''
  subscriptionError.value = ''
  subscriptionDialogDeviceId.value = profile.deviceId
  const targetDevice = devices.value.find((d) => d.id === profile.deviceId) ?? null
  const isGiffgaff = `${profile.provider || ''} ${profile.profileName || ''}`.toLowerCase().includes('giffgaff')
  const useDataKeepalive = isGiffgaff && deviceSupportsDataPing(targetDevice)
  esimSubscriptionForm.value = {
    profileId: profile.id,
    enabled: true,
    type: useDataKeepalive ? 'data_keepalive' : 'sms_keepalive',
    intervalDays: isGiffgaff ? 165 : 90,
    startAt: toServerDateTimeLocalInput(),
    rechargeAmount: '20 CNY',
    keepaliveNumber: useDataKeepalive ? '1.1.1.1' : '',
    keepaliveMessage: useDataKeepalive ? '60KB' : 'Keepalive ping',
    targetIds: channels.value.filter((target) => target.enabled).map((target) => target.id),
    note: ''
  }
  showEsimSubscriptionDialog.value = true
}

async function saveEsimSubscription() {
  if (subscriptionSubmitting.value) return
  subscriptionError.value = ''
  const parsedStart = parseServerDateTimeLocalInput(esimSubscriptionForm.value.startAt)
  if (Number.isNaN(parsedStart.getTime())) {
    subscriptionError.value = '请填写有效的起算时间'
    return
  }
  subscriptionSubmitting.value = true
  const payload: CreateEsimSubscriptionRequest = {
    profileId: esimSubscriptionForm.value.profileId,
    enabled: esimSubscriptionForm.value.enabled,
    type: esimSubscriptionForm.value.type,
    intervalDays: Number(esimSubscriptionForm.value.intervalDays),
    startAt: parsedStart.toISOString(),
    rechargeAmount: esimSubscriptionForm.value.type === 'recharge' ? esimSubscriptionForm.value.rechargeAmount.trim() : '',
    keepaliveNumber: esimSubscriptionForm.value.type !== 'recharge' ? esimSubscriptionForm.value.keepaliveNumber.trim() : '',
    keepaliveMessage: esimSubscriptionForm.value.type !== 'recharge' ? esimSubscriptionForm.value.keepaliveMessage.trim() : '',
    targetIds: esimSubscriptionForm.value.targetIds,
    note: esimSubscriptionForm.value.note.trim()
  }
  try {
    if (editingEsimSubscriptionId.value) {
      const updated = await api.put<EsimSubscription>(`/api/admin/esim/subscriptions/${editingEsimSubscriptionId.value}`, payload)
      esimSubscriptions.value = esimSubscriptions.value.map((item) => (item.id === updated.id ? updated : item))
      showEsimSubscriptionDialog.value = false
      editingEsimSubscriptionId.value = ''
      toastSuccess(`已更新「${updated.profileName}」的保活策略`)
      return
    }
    const sub = await api.post<EsimSubscription>('/api/admin/esim/subscriptions', payload)
    esimSubscriptions.value = await api.get<EsimSubscription[]>('/api/admin/esim/subscriptions')
    showEsimSubscriptionDialog.value = false
    toastSuccess(`已为「${sub.profileName}」添加保活策略`)
  } catch (err) {
    subscriptionError.value = err instanceof Error ? err.message : '保存订阅保活策略失败'
  } finally {
    subscriptionSubmitting.value = false
  }
}

async function toggleSubscriptionEnabled(sub: EsimSubscription) {
  togglingEsimSubscriptionId.value = sub.id
  const nextEnabled = !sub.enabled
  const validTargets = validExistingTargetIds(sub.targetIds)
  if (nextEnabled && !validTargets.length) {
    togglingEsimSubscriptionId.value = ''
    toastError('该保活计划原通知目标已失效，请先编辑并重新选择通知目标后再启用')
    editEsimSubscription(sub)
    return
  }
  try {
    const updated = await api.put<EsimSubscription>(`/api/admin/esim/subscriptions/${sub.id}`, {
      profileId: sub.profileId,
      enabled: nextEnabled,
      type: sub.type,
      intervalDays: sub.intervalDays,
      startAt: sub.startAt || sub.nextRunAt,
      rechargeAmount: sub.rechargeAmount,
      keepaliveNumber: sub.keepaliveNumber,
      keepaliveMessage: sub.keepaliveMessage,
      targetIds: validTargets,
      note: sub.note
    })
    esimSubscriptions.value = esimSubscriptions.value.map((item) => (item.id === updated.id ? updated : item))
    toastSuccess(`${updated.profileName} 保活策略已${updated.enabled ? '启用' : '暂停'}`)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '切换保活策略状态失败')
  } finally {
    togglingEsimSubscriptionId.value = ''
  }
}

async function deleteEsimSubscription(sub: EsimSubscription) {
  const label = sub.profileName || sub.iccid
  const ok = await confirmDialog({
    title: '删除订阅保活策略',
    message: `确认删除「${label}」的订阅保活策略吗？删除后将停止后续自动排期。`,
    confirmText: '确认删除',
    danger: true
  })
  if (!ok) return
  deletingEsimSubscriptionId.value = sub.id
  try {
    await api.delete<{ status: string }>(`/api/admin/esim/subscriptions/${sub.id}`)
    esimSubscriptions.value = esimSubscriptions.value.filter((item) => item.id !== sub.id)
    if (editingEsimSubscriptionId.value === sub.id) {
      showEsimSubscriptionDialog.value = false
      editingEsimSubscriptionId.value = ''
    }
    toastSuccess(`已删除「${label}」的保活策略`)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '订阅策略删除失败')
  } finally {
    deletingEsimSubscriptionId.value = ''
  }
}

async function recheckAuthStatus() {
  if (authChecking.value) return
  authChecking.value = true
  loginError.value = ''
  try {
    const status = await api.authStatus()
    applyAuthStatus(status)
    if (!status.authRequired || status.authenticated) {
      showLoginModal.value = false
      restartWs()
      await loadAll({ background: false })
      void bootstrapGlobalOverviewMeta()
      await pollCallsQuietly()
      if (pendingInitialCompose.value) {
        pendingInitialCompose.value = false
        openComposeDrawer()
      }
    }
  } catch (err) {
    loginError.value = err instanceof Error ? err.message : '检测服务状态失败'
  } finally {
    authChecking.value = false
  }
}

async function submitAdminLogin() {
  if (loginBusy.value || !loginToken.value.trim()) return
  loginBusy.value = true
  loginError.value = ''
  try {
    await api.login(loginToken.value.trim())
    loginToken.value = ''
    showLoginModal.value = false
    void api.authStatus().then(applyAuthStatus).catch(() => undefined)
    restartWs()
    await loadAll({ background: false })
    void bootstrapGlobalOverviewMeta()
    await pollCallsQuietly()
    if (pendingInitialCompose.value) {
      pendingInitialCompose.value = false
      openComposeDrawer()
    }
    toastSuccess('已解锁管理员控制台')
  } catch (err) {
    loginError.value = err instanceof Error ? err.message : '登录失败，请检查管理访问令牌'
  } finally {
    loginBusy.value = false
  }
}

function endAdminSession() {
  loadAllSeq++
  smsSearchSeq++
  if (smsSearchAbort) {
    smsSearchAbort.abort()
    smsSearchAbort = null
  }
  if (smsRefreshDebounce !== null) {
    window.clearTimeout(smsRefreshDebounce)
    smsRefreshDebounce = null
  }
  if (profileRefreshDebounce !== null) {
    window.clearTimeout(profileRefreshDebounce)
    profileRefreshDebounce = null
  }
  if (vowifiStateRefreshDebounce !== null) {
    window.clearTimeout(vowifiStateRefreshDebounce)
    vowifiStateRefreshDebounce = null
  }
  if (globalMetaRefreshDebounce !== null) {
    window.clearTimeout(globalMetaRefreshDebounce)
    globalMetaRefreshDebounce = null
  }
  resolveConfirmDialog(false)
  callAudio.detachCall()
  clearSessionDrafts()
  showComposeDrawer.value = false
  showEsimSubscriptionDialog.value = false
  resetCachedAppState()
  disconnectWs()
  loading.value = false
  refreshing.value = false
  showLoginModal.value = true
}

async function handleLogout() {
  try {
    await api.logout()
  } catch {
    // ignore
  }
  endAdminSession()
}

function onUnauthorized() {
  authRequired.value = true
  if (showLoginModal.value) return
  endAdminSession()
}

let fromHashChange = false
function onHashChange() {
  const parsed = parseHashState()
  if (parsed.compose) {
    openComposeDrawer()
  }
  if (parsed.page !== page.value) {
    fromHashChange = true
    page.value = parsed.page
  }
}

function onVisibilityChange() {
  if (!document.hidden) {
    void api.authStatus().then(applyAuthStatus).catch(() => undefined)
    if (!showLoginModal.value) {
      if (!wsConnected.value) {
        connectWs()
      }
      void pollCallsQuietly()
      void loadAll({ background: true })
    }
  }
}

let fallbackTimer: number | undefined

function reloadBrowserPage() {
  window.location.reload()
}

function onVitePreloadError(ev: Event) {
  ev.preventDefault()
  try {
    const key = 'smshub.chunkReloadAt'
    const last = Number(window.sessionStorage.getItem(key) || '0')
    if (Date.now() - last > 15000) {
      window.sessionStorage.setItem(key, String(Date.now()))
      window.location.reload()
    }
  } catch {
    window.location.reload()
  }
}

watch(page, (target) => {
  renderCrashMessage.value = ''
  if (!fromHashChange && window.location.hash !== `#${target}`) {
    window.history.pushState(null, '', `#${target}`)
  }
  fromHashChange = false
  if (!showLoginModal.value) {
    void loadAll({ background: loadedPages.value.has(target) })
  }
})

onMounted(async () => {
  if (!window.location.hash || window.location.hash === '#send') {
    window.history.replaceState(null, '', `#${page.value}`)
  }
  window.addEventListener('hashchange', onHashChange)
  window.addEventListener('smshub:unauthorized', onUnauthorized)
  window.addEventListener('vite:preloadError', onVitePreloadError)
  document.addEventListener('visibilitychange', onVisibilityChange)

  try {
    const status = await api.authStatus()
    applyAuthStatus(status)
    if (status.authRequired && !status.authenticated) {
      loading.value = false
      showLoginModal.value = true
    } else {
      connectWs()
      void loadAll({ background: false })
      if (page.value !== 'overview') {
        void bootstrapGlobalOverviewMeta()
      }
      void pollCallsQuietly()
      if (pendingInitialCompose.value) {
        pendingInitialCompose.value = false
        openComposeDrawer()
      }
    }
  } catch {
    connectWs()
    void loadAll({ background: false })
    if (page.value !== 'overview') {
      void bootstrapGlobalOverviewMeta()
    }
    void pollCallsQuietly()
    if (pendingInitialCompose.value) {
      pendingInitialCompose.value = false
      openComposeDrawer()
    }
  }

  fallbackTimer = window.setInterval(() => {
    if (document.hidden || showLoginModal.value || loading.value || refreshing.value) return
    if (!wsConnected.value) {
      void loadAll({ background: true })
      if (page.value !== 'dialer') {
        void pollCallsQuietly()
      }
      return
    }
    if (page.value === 'overview') {
      void loadOverview().catch(() => undefined)
    }
  }, 15000)
})

onBeforeUnmount(() => {
  callAudio.dispose()
  disconnectWs()
  window.removeEventListener('hashchange', onHashChange)
  window.removeEventListener('smshub:unauthorized', onUnauthorized)
  window.removeEventListener('vite:preloadError', onVitePreloadError)
  document.removeEventListener('visibilitychange', onVisibilityChange)
  if (fallbackTimer !== undefined) window.clearInterval(fallbackTimer)
  if (callClockTimer !== null) window.clearInterval(callClockTimer)
  if (smsRefreshDebounce !== null) window.clearTimeout(smsRefreshDebounce)
  if (profileRefreshDebounce !== null) window.clearTimeout(profileRefreshDebounce)
  if (vowifiStateRefreshDebounce !== null) window.clearTimeout(vowifiStateRefreshDebounce)
  if (globalMetaRefreshDebounce !== null) window.clearTimeout(globalMetaRefreshDebounce)
  if (smsSearchAbort) smsSearchAbort.abort()
})
</script>

<template>
  <div v-if="shellCrashMessage" class="card" style="max-width: 520px; margin: 64px auto">
    <div class="alert danger" style="margin-bottom: 12px">{{ shellCrashMessage }}</div>
    <div class="toolbar" style="justify-content: flex-end">
      <button class="btn primary" type="button" @click="reloadBrowserPage">刷新恢复</button>
    </div>
  </div>
  <AppShell
    v-else
    v-model:page="page"
    v-model:global-search="globalSearch"
    v-model:selected-device-id="selectedDeviceId"
    v-model:device-scope="globalDeviceScope"
    :devices="devices"
    :profiles="profiles"
    :vowifi-states="vowifiStates"
    :allow-all-scope="allowAllScopeOnPage"
    :show-device-picker="showDevicePickerOnPage"
    :locked="showLoginModal"
    :refreshing="refreshing"
    :active-call-count="activeCall ? 1 : 0"
    :unread-failure-count="globalDeliveryFailures"
    :ws-connected="wsConnected"
    :auth-required="authRequired"
    :full-bleed="page === 'sms' && Boolean(sms) && !showInitialSkeleton && !renderCrashMessage"
    :clock-offset-ms="serverClockOffsetMs"
    :server-timezone="serverTimezone"
    :server-utc-offset="serverUtcOffset"
    @refresh="loadAll({ background: false })"
    @global-search="runGlobalSearch"
    @open-compose="openComposeDrawer()"
    @logout="handleLogout"
  >
    <template
      v-if="['dialer', 'esim', 'devices', 'routes'].includes(activePrimaryWorkspace)"
      #subnav
    >
      <div v-if="activePrimaryWorkspace === 'dialer'" class="topbar-seg" role="tablist" aria-label="通话视图切换">
        <button :class="['topbar-seg-tab', { active: page === 'dialer' }]" type="button" @click="page = 'dialer'">
          拨号与通话
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'dialer-settings' }]" type="button" @click="page = 'dialer-settings'">
          VoWiFi 与翻译
        </button>
      </div>
      <div v-else-if="activePrimaryWorkspace === 'esim'" class="topbar-seg" role="tablist" aria-label="卡与保号视图切换">
        <button
          :class="['topbar-seg-tab', { active: page === 'esim' || page === 'esim-profiles' }]"
          type="button"
          @click="page = 'esim'"
        >
          SIM / eSIM 卡池 ({{ scopedProfileTabCount }})
        </button>
        <button
          :class="['topbar-seg-tab', { active: page === 'esim-subscriptions' }]"
          type="button"
          @click="page === 'esim' && selectedDeviceId ? navigateTo('esim-subscriptions', selectedDeviceId) : (page = 'esim-subscriptions')"
        >
          保活排期月历 ({{ scopedSubscriptionTabCount }})
        </button>
      </div>
      <div v-else-if="activePrimaryWorkspace === 'devices'" class="topbar-seg" role="tablist" aria-label="硬件与运维视图切换">
        <button :class="['topbar-seg-tab', { active: page === 'devices' }]" type="button" @click="page = 'devices'">
          终端与桥接 ({{ devices.length }})
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'tools' }]" type="button" @click="page = 'tools'">
          AT 诊断与 USSD
        </button>
        <button
          :class="['topbar-seg-tab', { active: page === 'logs' || page === 'audit' }]"
          type="button"
          @click="page = page === 'audit' ? 'audit' : 'logs'"
        >
          日志与审计 ({{ page === 'audit' ? scopedAuditTabCount : scopedLogsTabCount }})
        </button>
      </div>
      <div v-else-if="activePrimaryWorkspace === 'routes'" class="topbar-seg" role="tablist" aria-label="集成与系统视图切换">
        <button :class="['topbar-seg-tab', { active: page === 'routes' }]" type="button" @click="page = 'routes'">
          消息转发与路由
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'mcp' }]" type="button" @click="page = 'mcp'">
          AI / MCP 接入
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'backup' }]" type="button" @click="page = 'backup'">
          备份与迁移
        </button>
      </div>
    </template>

    <template v-if="!showLoginModal">
    <div v-if="error" class="alert danger" style="display: flex; align-items: center; justify-content: space-between; gap: 12px">
      <span>{{ error }}</span>
      <div class="toolbar">
        <button class="btn small primary" type="button" @click="loadAll({ background: false })">重试</button>
        <button class="btn small" type="button" @click="error = ''">关闭</button>
      </div>
    </div>

    <div v-if="renderCrashMessage" class="alert danger" style="display: flex; align-items: center; justify-content: space-between; gap: 12px">
      <span>{{ renderCrashMessage }}</span>
      <div class="toolbar">
        <button
          class="btn small primary"
          type="button"
          @click="renderCrashMessage = ''; renderCrashKey += 1; void loadAll({ background: false })"
        >
          重试加载
        </button>
        <button class="btn small" type="button" @click="reloadBrowserPage">刷新页面</button>
      </div>
    </div>

    <div v-if="showInitialSkeleton" class="card empty">正在加载工作台数据...</div>
    <template v-else-if="!renderCrashMessage" :key="renderCrashKey">

    <OverviewPage
      v-if="page === 'overview' && dashboard"
      :dashboard="dashboard"
      :devices="devices"
      :profiles="profiles"
      :scope-device-id="globalDeviceScope"
      @navigate="navigateTo"
      @open-compose="(devId) => openComposeDrawer(devId)"
      @open-sms-detail="openSmsDetailFromOverview"
      @clear-scope="globalDeviceScope = 'all'"
    />
    <div v-else-if="page === 'overview'" class="card empty">
      <b>工作台概览暂未就绪</b>
      <small class="muted">网络请求未完成或连接短暂中断，请点击下方按钮重新加载。</small>
      <div style="margin-top: 8px">
        <button class="btn small primary" type="button" @click="loadAll({ background: false })">重新加载</button>
      </div>
    </div>

    <DevicesPage
      v-else-if="page === 'devices'"
      :devices="devices"
      :profiles="profiles"
      :scope-device-id="globalDeviceScope"
      :saving-id="deviceSavingId"
      :deleting-id="deviceDeletingId"
      :refresh-tick="globalRefreshTick"
      @rename="renameDevice"
      @delete-device="deleteDeviceRecord"
      @run-command="runDiagnosticCommand"
      @refresh="loadAll({ background: false })"
      @open-tools="(id?: string) => navigateTo('tools', id)"
      @open-esim="(id: string) => navigateTo('esim', id)"
      @open-dialer="(id: string) => navigateTo('dialer', id)"
      @open-send="(id: string) => openComposeDrawer(id)"
      @open-sms="openDeviceInbox"
      @clear-scope="globalDeviceScope = 'all'"
    />

    <DialerPage
      v-else-if="page === 'dialer' || page === 'dialer-settings'"
      :mode="page === 'dialer-settings' ? 'settings' : 'call'"
      v-model:selected-device-id="selectedDeviceId"
      v-model:selected-iccid="selectedVoWiFiIccid"
      v-model:dial-number="dialNumber"
      v-model:dial-channel="dialChannel"
      :devices="devices"
      :profiles="profiles"
      :vowifi-configs="vowifiConfigs"
      :vowifi-states="vowifiStates"
      :calls="calls"
      :active-call="activeCall"
      :audio-status="audioStatus"
      :dial-busy="dialBusy"
      :vowifi-busy="currentDialerVoWiFiBusy"
      :translation-config="callTranslationConfig"
      :translation-busy="callTranslationBusy"
      :translation-toggling="callTranslationToggling"
      :translation-testing="callTranslationTesting"
      :translation-test-result="callTranslationTestResult"
      @dial="dialCallAction"
      @answer="answerCallAction"
      @hangup="hangupCallAction"
      @toggle-mute="toggleCallMuteAction"
      @toggle-translation="toggleCallTranslationAction"
      @save-translation-config="saveCallTranslationConfigAction"
      @test-translation-config="testCallTranslationConfigAction"
      @keypad-press="keypadPressAction"
      @delete-call="deleteCallRecordAction"
      @save-vo-wi-fi="saveVoWiFiConfigAction"
      @connect-vo-wi-fi="connectVoWiFiAction"
      @disconnect-vo-wi-fi="disconnectVoWiFiAction"
      @jump-sms="(devId, phone, iccid) => openComposeDrawer(devId, phone, iccid)"
      @open-settings="page = 'dialer-settings'"
      @open-tools-ussd="openToolsWithUssd"
    />

    <SmsInboxPage
      v-else-if="page === 'sms' && sms"
      v-model:query="smsQuery"
      v-model:device-filter="smsDeviceFilter"
      v-model:category-filter="smsCategoryFilter"
      v-model:selected-sms-id="selectedSmsId"
      :sms="sms"
      :devices="devices"
      :profiles="profiles"
      :vowifi-states="vowifiStates"
      :drafts="smsDrafts"
      :deleting-id="smsDeletingId"
      :last-deleted-sms="lastDeletedSms"
      :quick-sending="quickReplySubmitting"
      :deep-link-seq="smsDeepLinkSeq"
      @search="searchSms"
      @page-size-change="changeSmsPageSize"
      @export-csv="exportCurrentSms"
      @open-compose="(devId, phone, iccid) => openComposeDrawer(devId, phone, iccid)"
      @quick-send="quickSendSms"
      @connect-vo-wi-fi="connectVoWiFiAction"
      @open-device-tools="openDeviceTools"
      @delete-sms="deleteSmsMessage"
    />
    <div v-else-if="page === 'sms'" class="card empty">
      <b>短信列表暂未就绪</b>
      <small class="muted">网络请求未完成或连接短暂中断，请点击下方按钮重新加载。</small>
      <div style="margin-top: 8px">
        <button class="btn small primary" type="button" @click="loadAll({ background: false })">重新加载</button>
      </div>
    </div>

    <RoutesPage
      v-else-if="page === 'routes' || page === 'mcp'"
      :mode="page === 'mcp' ? 'mcp' : 'forwarding'"
      v-model:apprise-services="appriseServices"
      v-model:channels="channels"
      v-model:rules="rules"
      :devices="devices"
      :profiles="profiles"
      :public-base-url="publicBaseURL"
      :refresh-tick="globalRefreshTick"
    />

    <EsimWorkspacePage
      v-else-if="page === 'esim'"
      v-model:selected-device-id="selectedDeviceId"
      v-model:esim-tasks="esimTasks"
      v-model:commands="commands"
      :devices="devices"
      :profiles="profiles"
      :vowifi-states="vowifiStates"
      :vowifi-configs="vowifiConfigs"
      :vowifi-busy-map="vowifiBusyMap"
      :subscriptions="esimSubscriptions"
      :logs="logs"
      :esim-capabilities="esimCapabilities"
      :profile-command-busy="profileCommandBusy"
      :saving-profile-id="profileSavingId"
      @navigate="navigateTo"
      @open-compose="(devId, phone, iccid) => openComposeDrawer(devId, phone, iccid)"
      @open-dialer="openDialerForProfile"
      @connect-vo-wi-fi="connectVoWiFiAction"
      @disconnect-vo-wi-fi="disconnectVoWiFiAction"
      @toggle-anchor="toggleProfileAnchor"
      @open-tools="openDeviceTools"
      @edit-profile-meta="jumpToEditProfile"
      @save-profile-meta="saveProfileMetadata"
      @open-subscription="openSubscriptionForProfile"
      @profile-command="createProfileCommand"
    />

    <EsimProfilesPage
      v-else-if="page === 'esim-profiles'"
      v-model:device-id="globalDeviceScope"
      :profiles="profiles"
      :devices="devices"
      :subscriptions="esimSubscriptions"
      :saving-id="profileSavingId"
      :deleting-id="profileDeletingId"
      :initial-query="profileInitialQuery"
      @refresh="loadAll({ background: false })"
      @open-cards="page = 'esim'"
      @save="saveProfileMetadata"
      @enable-profile="(profile: EsimProfile) => createProfileCommand(profile, 'esim_enable_profile')"
      @configure-subscription="openSubscriptionForProfile"
      @delete-profile="deleteEsimProfileRecord"
    />

    <EsimSubscriptionsPage
      v-else-if="page === 'esim-subscriptions'"
      v-model:device-id="globalDeviceScope"
      :subscriptions="esimSubscriptions"
      :devices="devices"
      :profiles="profiles"
      :channels="channels"
      :toggling-id="togglingEsimSubscriptionId"
      :deleting-id="deletingEsimSubscriptionId"
      @navigate="navigateTo"
      @open-create="openEsimSubscriptionDialog"
      @toggle="toggleSubscriptionEnabled"
      @edit="editEsimSubscription"
      @delete="deleteEsimSubscription"
    />

    <ToolsPage
      v-else-if="page === 'tools'"
      v-model:device-id="selectedDeviceId"
      v-model:ussd-iccid="toolUssdIccid"
      v-model:at-command="toolATCommand"
      v-model:active-command-id="activeToolCommandId"
      :devices="devices"
      :profiles="profiles"
      :vowifi-states="vowifiStates"
      :commands="commands"
      :result="toolResult"
      :last-dispatched-command-id="lastDispatchedCommandId"
      :ussd-busy="ussdBusy"
      :ussd-response="currentUssdResponse"
      :initial-ussd-code="toolUssdCode"
      @run-command="runDiagnosticCommand"
      @send-ussd="sendUssdAction"
      @refresh="loadAll({ background: false })"
      @inspect-logs="inspectCommandLogs"
      @inspect-audit="inspectCommandAudit"
      @open-devices="page = 'devices'"
    />

    <LogsPage
      v-else-if="page === 'logs'"
      v-model:device-id="globalDeviceScope"
      :logs="logs"
      :devices="devices"
      :profiles="profiles"
      :selected-device-id="selectedDeviceId"
      :focus-context="logsFocusContext"
      @clear="logs = []"
      @clear-context="logsFocusContext = null"
      @return-to-command="returnToDiagnosticCommand"
      @inspect-audit="inspectAuditFromContext"
      @switch-audit="page = 'audit'"
    />

    <AuditPage
      v-else-if="page === 'audit'"
      v-model:query="auditQuery"
      v-model:device-id="globalDeviceScope"
      :audit="audit"
      :commands="commands"
      :devices="devices"
      :profiles="profiles"
      :focus-context="auditFocusContext"
      @clear-context="auditFocusContext = null"
      @return-to-command="returnToDiagnosticCommand"
      @inspect-logs="inspectLogsFromContext"
      @switch-logs="page = 'logs'"
    />

    <BackupPage v-else-if="page === 'backup'" @restored="onBackupRestored" />
    </template>

    <!-- Global Slide-Over Compose SMS Drawer -->
    <ComposeSmsDrawer
      v-model:send-form="sendForm"
      :open="showComposeDrawer"
      :devices="devices"
      :profiles="profiles"
      :vowifi-states="vowifiStates"
      :commands="commands"
      :send-result="sendResult"
      :submitting="sendSubmitting"
      @close="showComposeDrawer = false"
      @create-send-task="createSendTask"
      @navigate="navigateTo"
      @connect-vo-wi-fi="connectVoWiFiAction"
    />

    <SubscriptionModal
      v-model:form="esimSubscriptionForm"
      :open="showEsimSubscriptionDialog"
      :editing-id="editingEsimSubscriptionId"
      :device-id="subscriptionDialogDeviceId"
      :devices="devices"
      :profiles="profiles"
      :subscriptions="esimSubscriptions"
      :channels="channels"
      :submitting="subscriptionSubmitting"
      :error-message="subscriptionError"
      @close="showEsimSubscriptionDialog = false"
      @save="saveEsimSubscription"
      @select-device="selectSubscriptionDialogDevice"
    />
    </template>

    <!-- Admin Token Unlock Modal -->
    <div v-if="showLoginModal" class="modal-backdrop">
      <form class="card form modal" style="max-width: 440px" @submit.prevent="submitAdminLogin">
        <div class="card-head">
          <div>
            <b>{{ authTokenMissing ? '请先配置管理员访问令牌' : '验证管理员访问令牌' }}</b>
            <small>
              {{
                authTokenMissing
                  ? '非本机回环或 Docker 容器监听模式下必须设置 SMS_HUB_ADMIN_TOKEN'
                  : '服务端已启用 SMS_HUB_ADMIN_TOKEN 保护'
              }}
            </small>
          </div>
        </div>
        <div v-if="authTokenMissing" class="alert warn-alert" style="margin-bottom: 0; line-height: 1.55">
          请在 <code class="mono">server/.env</code> 或 <code class="mono">docker-compose.yml</code> 中设置强随机字符串
          <code class="mono">SMS_HUB_ADMIN_TOKEN</code> 并重启服务，随后在下方输入该令牌解锁，或点击「重新检测」。
        </div>
        <div v-if="loginError" class="alert danger" style="margin-bottom: 0">{{ loginError }}</div>
        <label for="admin-token-input">管理员令牌 (Admin Token)</label>
        <input
          id="admin-token-input"
          v-model="loginToken"
          class="field mono"
          type="password"
          autocomplete="current-password"
          placeholder="请输入 SMS_HUB_ADMIN_TOKEN"
          autofocus
          required
        />
        <small>验证通过后将签发同源 HttpOnly 安全会话 Cookie。</small>
        <div class="toolbar" style="justify-content: flex-end; gap: 8px">
          <button
            v-if="authTokenMissing"
            class="btn"
            type="button"
            :disabled="authChecking || loginBusy"
            @click="recheckAuthStatus"
          >
            {{ authChecking ? '检测中...' : '重新检测' }}
          </button>
          <button class="btn primary" type="submit" :disabled="loginBusy || !loginToken.trim()">
            {{ loginBusy ? '验证中...' : '解锁控制台' }}
          </button>
        </div>
      </form>
    </div>

    <!-- Global Incoming / Active Call Floating Banner -->
    <div
      v-if="activeCall && page !== 'dialer'"
      :class="['global-call-floater', `is-${activeCall.state}`]"
      role="status"
      aria-live="polite"
    >
      <div class="global-call-head">
        <div class="global-call-title">
          <span :class="['global-call-dot', `is-${activeCall.state}`]"></span>
          <span class="global-call-direction">{{ activeCall.direction === 'incoming' ? '↙ 来电呼叫' : '↗ 呼出通话' }}</span>
          <span class="global-call-sep">·</span>
          <span class="global-call-device" :title="activeCall.lineLabel || activeCall.deviceName">
            {{ shortDeviceName(activeCall.lineLabel || activeCall.deviceName, 16) }}
          </span>
        </div>
        <span :class="['status', activeCall.channel === 'vowifi' ? 'info' : 'gray']">
          {{ activeCall.channel === 'vowifi' ? 'VoWiFi' : '蜂窝' }}
        </span>
      </div>
      <div class="global-call-main">
        <div class="global-call-num mono">{{ activeCall.remoteNumber }}</div>
        <div class="global-call-timer mono" :title="activeCallStatusLabel">
          <AppIcon name="clock" :size="13" />
          <span>{{ activeCallElapsedText }}</span>
        </div>
      </div>
      <div class="global-call-meta">
        <span>{{ activeCallStatusLabel }}</span>
        <span v-if="activeCallStartTimeText" class="mono">
          · {{ activeCall.direction === 'incoming' ? '来电' : '发起' }} {{ activeCallStartTimeText }}
        </span>
      </div>
      <div
        v-if="activeCall.direction === 'incoming' && activeCall.state === 'ringing' && !activeCallAnswerSupport.canAnswer"
        class="global-call-hint"
      >
        <AppIcon name="info" :size="13" />
        <span>{{ activeCallAnswerSupport.hint }}</span>
      </div>
      <div class="global-call-actions">
        <button
          v-if="activeCall.direction === 'incoming' && activeCall.state === 'ringing' && activeCallAnswerSupport.canAnswer"
          class="btn call-answer-btn"
          type="button"
          @click="answerCallAction(activeCall.id)"
        >
          接听
        </button>
        <button
          class="btn"
          type="button"
          @click="
            selectedDeviceId = activeCall.deviceId;
            if (activeCall.iccid) selectedVoWiFiIccid = activeCall.iccid;
            page = 'dialer'
          "
        >
          拨号台
        </button>
        <button class="btn danger" type="button" @click="hangupCallAction(activeCall.id)">
          {{ activeCall.direction === 'incoming' && activeCall.state === 'ringing' ? '拒接' : '挂断' }}
        </button>
      </div>
    </div>

    <ConfirmModal />
    <ToastContainer />
  </AppShell>
</template>
