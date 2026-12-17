<script setup lang="ts">
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { api, UnauthorizedError } from './api'
import AppShell from './components/AppShell.vue'
import ComposeSmsDrawer from './components/ComposeSmsDrawer.vue'
import ConfirmModal from './components/ConfirmModal.vue'
import SubscriptionModal, { type SubscriptionFormState } from './components/SubscriptionModal.vue'
import ToastContainer from './components/ToastContainer.vue'
import { confirmDialog } from './composables/useConfirm'
import { useToast } from './composables/useToast'
import { useWebSocketEvents } from './composables/useWebSocketEvents'
import OverviewPage from './pages/OverviewPage.vue'
import type {
  AppriseService,
  AppriseTarget,
  AuditLog,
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
import { formatDeviceSlotLabel, primaryNavPage, sanitizeCsvCell, sortDevices, VALID_PAGES } from './utils/ui'

const DevicesPage = defineAsyncComponent(() => import('./pages/DevicesPage.vue'))
const DialerPage = defineAsyncComponent(() => import('./pages/DialerPage.vue'))
const SmsInboxPage = defineAsyncComponent(() => import('./pages/SmsInboxPage.vue'))
const RoutesPage = defineAsyncComponent(() => import('./pages/RoutesPage.vue'))
const EsimWorkspacePage = defineAsyncComponent(() => import('./pages/EsimWorkspacePage.vue'))
const EsimProfilesPage = defineAsyncComponent(() => import('./pages/EsimProfilesPage.vue'))
const EsimSubscriptionsPage = defineAsyncComponent(() => import('./pages/EsimSubscriptionsPage.vue'))
const ToolsPage = defineAsyncComponent(() => import('./pages/ToolsPage.vue'))
const LogsPage = defineAsyncComponent(() => import('./pages/LogsPage.vue'))
const AuditPage = defineAsyncComponent(() => import('./pages/AuditPage.vue'))
const BackupPage = defineAsyncComponent(() => import('./pages/BackupPage.vue'))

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

function toLocalDateTimeInput(value?: string): string {
  const date = value ? new Date(value) : new Date()
  const target = Number.isNaN(date.getTime()) ? new Date() : date
  const offsetMs = target.getTimezoneOffset() * 60_000
  return new Date(target.getTime() - offsetMs).toISOString().slice(0, 16)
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

const authRequired = ref(false)
const showLoginModal = ref(false)
const loginToken = ref('')
const loginBusy = ref(false)
const loginError = ref('')

const dashboard = ref<Dashboard | null>(null)
const devices = ref<Device[]>([])
const deviceSavingId = ref('')
const deviceDeletingId = ref('')
const sms = ref<SMSList | null>(null)
const smsDeletingId = ref('')
const lastDeletedSms = ref<{ id: string; seq: number }>({ id: '', seq: 0 })
const channels = ref<AppriseTarget[]>([])
const appriseServices = ref<AppriseService[]>([])
const rules = ref<RoutingRule[]>([])
const publicBaseURL = ref(window.location.origin)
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

const smsQuery = ref('')
const smsCommittedQuery = ref('')
const smsDeviceFilter = ref('all')
const smsCategoryFilter = ref('all')
const smsPage = ref(1)
const smsPageSize = ref(10)
const selectedSmsId = ref('')
// Session-scoped SMS quick-reply drafts keyed by (deviceId::sender), surviving top-level page switches and cleared on logout
const smsDrafts = reactive<Record<string, SmsDraft>>({})
const ussdResponses = reactive<Record<string, USSDResponse>>({})

function clearSessionDrafts() {
  for (const key of Object.keys(smsDrafts)) {
    delete smsDrafts[key]
  }
  for (const key of Object.keys(ussdResponses)) {
    delete ussdResponses[key]
  }
  sendForm.value.phone = ''
  sendForm.value.body = ''
  sendResult.value = null
  lastDispatchedCommandId.value = ''
  logsFocusContext.value = null
  auditFocusContext.value = null
  auditQuery.value = ''
}

const sendForm = ref({ deviceId: '', phone: '', body: '' })
const sendSubmitting = ref(false)
const quickReplySubmitting = ref(false)
const sendResult = ref<CommandResult | null>(null)

const vowifiConfigs = ref<VoWiFiConfig[]>([])
const vowifiStates = ref<VoWiFiStateSnapshot[]>([])
const calls = ref<CallRecord[]>([])
const dialNumber = ref('')
const dialChannel = ref<'auto' | 'vowifi' | 'cellular'>('auto')
const dialBusy = ref(false)
const vowifiBusy = ref(false)
const ussdBusy = ref(false)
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
const currentUssdResponse = computed<USSDResponse | null>(() => {
  const devId = selectedDeviceId.value || preferredDefaultDevice()?.id || ''
  return devId ? (ussdResponses[devId] ?? null) : null
})
const audioStatus = ref<AudioBridgeStatus>({ connected: false, micActive: false, micLevel: 0, error: '' })
const callAudio = new BrowserCallAudio()
callAudio.onStatusChange((nextStatus) => {
  audioStatus.value = nextStatus
})
const activeCall = computed<CallRecord | null>(
  () => calls.value.find((item) => ['dialing', 'ringing', 'early_media', 'answering', 'active', 'ending'].includes(item.state)) ?? null
)

const toolDeviceId = ref('')
const toolATCommand = ref('AT+CSQ')
const toolResult = ref('')
const activeToolCommandId = ref('')
const lastDispatchedCommandId = ref('')
const logsDeviceId = ref('')
const logsFollowGlobalSlot = ref(true)
const logsFocusContext = ref<TroubleshootingContext | null>(null)
const auditQuery = ref('')
const auditFocusContext = ref<TroubleshootingContext | null>(null)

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
  startAt: toLocalDateTimeInput(),
  rechargeAmount: '20 CNY',
  keepaliveNumber: '',
  keepaliveMessage: 'CXLL',
  targetIds: [],
  note: ''
})

const activePrimaryWorkspace = computed(() => primaryNavPage(page.value))
const showInitialSkeleton = computed(() => loading.value && !loadedPages.value.has(page.value))

function preferredDefaultDevice(devs = devices.value): Device | undefined {
  return sortDevices(devs)[0]
}

function applyDeviceDefaults(devs = devices.value) {
  const preferred = preferredDefaultDevice(devs)
  if (!preferred) {
    selectedDeviceId.value = ''
    sendForm.value.deviceId = ''
    toolDeviceId.value = ''
    subscriptionDialogDeviceId.value = ''
    if (smsDeviceFilter.value !== 'all') {
      smsDeviceFilter.value = 'all'
    }
    return
  }
  if (!selectedDeviceId.value || !devs.some((d) => d.id === selectedDeviceId.value)) {
    selectedDeviceId.value = preferred.id
  }
  if (!sendForm.value.deviceId || !devs.some((d) => d.id === sendForm.value.deviceId)) {
    sendForm.value.deviceId = preferred.id
  }
  if (!toolDeviceId.value || !devs.some((d) => d.id === toolDeviceId.value)) {
    toolDeviceId.value = preferred.id
  }
  if (!subscriptionDialogDeviceId.value || !devs.some((d) => d.id === subscriptionDialogDeviceId.value)) {
    subscriptionDialogDeviceId.value = preferred.id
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

let smsRefreshDebounce: number | null = null
function scheduleSmsRefresh() {
  if (smsRefreshDebounce !== null) return
  smsRefreshDebounce = window.setTimeout(() => {
    smsRefreshDebounce = null
    if (page.value === 'sms') {
      void searchSms(smsPage.value, { useCommittedQuery: true }).catch(() => undefined)
    }
  }, 220)
}

let vowifiStateRefreshDebounce: number | null = null
function scheduleVoWiFiStatesRefresh() {
  if (vowifiStateRefreshDebounce !== null) return
  vowifiStateRefreshDebounce = window.setTimeout(async () => {
    vowifiStateRefreshDebounce = null
    if (page.value !== 'dialer') return
    try {
      const vw = await api.get<VoWiFiOverview>('/api/admin/vowifi')
      vowifiStates.value = vw.states || []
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
    if (!['esim', 'esim-profiles', 'esim-subscriptions'].includes(page.value)) return
    try {
      profiles.value = await api.get<EsimProfile[]>('/api/admin/esim/profiles')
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
      if (page.value === 'dialer' && dev.vowifiStatus !== prevVowifiStatus) {
        scheduleVoWiFiStatesRefresh()
      }
      break
    }
    case 'device.deleted': {
      const payload = event.payload as { id?: string } | undefined
      if (!payload?.id) return
      devices.value = devices.value.filter((item) => item.id !== payload.id)
      applyDeviceDefaults()
      syncDashboardCountsFromDevices()
      break
    }
    case 'sms.created': {
      const msg = event.payload as SMSMessage | undefined
      if (!msg?.id) return
      if (dashboard.value) {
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
      const idx = vowifiStates.value.findIndex((item) => item.deviceId === st.deviceId)
      if (idx >= 0) {
        const next = [...vowifiStates.value]
        next[idx] = st
        vowifiStates.value = next
      } else {
        vowifiStates.value = [st, ...vowifiStates.value]
      }
      devices.value = devices.value.map((d) => (d.id === st.deviceId ? { ...d, vowifiStatus: st.status } : d))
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
    authRequired.value = status.authRequired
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

function openComposeDrawer(deviceId?: string, phone?: string) {
  if (deviceId) {
    selectedDeviceId.value = deviceId
    sendForm.value.deviceId = deviceId
  } else if (!sendForm.value.deviceId) {
    sendForm.value.deviceId = selectedDeviceId.value || preferredDefaultDevice()?.id || ''
  }
  if (phone !== undefined) {
    sendForm.value.phone = phone
  }
  showComposeDrawer.value = true
  // Ensure recent send commands are populated
  void api
    .get<DeviceCommand[]>('/api/admin/commands')
    .then((rows) => {
      commands.value = rows
    })
    .catch(() => undefined)
}

function navigateTo(target: Page, deviceId?: string) {
  if (deviceId) {
    selectedDeviceId.value = deviceId
    sendForm.value.deviceId = deviceId
    toolDeviceId.value = deviceId
  }
  if (target === 'send') {
    openComposeDrawer(deviceId)
    return
  }
  if (target !== 'esim-profiles') {
    profileInitialQuery.value = ''
  }
  page.value = target
}

function openDeviceInbox(deviceId: string) {
  smsDeviceFilter.value = deviceId
  smsPage.value = 1
  if (page.value === 'sms') {
    void searchSms(1)
  } else {
    page.value = 'sms'
  }
}

function openSmsDetailFromOverview(smsId: string) {
  smsQuery.value = ''
  smsDeviceFilter.value = 'all'
  smsCategoryFilter.value = 'all'
  smsPage.value = 1
  selectedSmsId.value = smsId
  if (page.value === 'sms') {
    void searchSms(1)
  } else {
    page.value = 'sms'
  }
}

function openDeviceTools(deviceId: string) {
  toolDeviceId.value = deviceId
  selectedDeviceId.value = deviceId
  page.value = 'tools'
}

function jumpToEditProfile(profile: EsimProfile) {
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
    applyDeviceDefaults()
    toastSuccess(`已移除离线终端「${device.name}」`)
  } catch (err) {
    toastError(err instanceof Error ? err.message : '移除离线终端失败')
  } finally {
    deviceDeletingId.value = ''
  }
}

async function loadOverview() {
  const [dash, devs] = await Promise.all([
    api.get<Dashboard>('/api/admin/dashboard'),
    api.get<Device[]>('/api/admin/devices')
  ])
  dashboard.value = dash
  devices.value = devs
  applyDeviceDefaults(devs)
}

async function loadSmsPage() {
  const devs = await api.get<Device[]>('/api/admin/devices')
  devices.value = devs
  applyDeviceDefaults(devs)
  await searchSms(smsPage.value)
}

async function loadRoutesPage() {
  const [services, pushChannels, routeRules, devs, publicConfig] = await Promise.all([
    api.get<AppriseService[]>('/api/admin/apprise-services'),
    api.get<AppriseTarget[]>('/api/admin/apprise-targets'),
    api.get<RoutingRule[]>('/api/admin/routing-rules'),
    api.get<Device[]>('/api/admin/devices'),
    api.get<PublicConfig>('/api/admin/public-config')
  ])
  publicBaseURL.value = publicConfig.apiBaseUrl || window.location.origin
  devices.value = devs
  applyDeviceDefaults(devs)
  appriseServices.value = services
  channels.value = pushChannels
  rules.value = routeRules
}

async function loadEsimPage() {
  const [devs, esimProfiles, tasks, subscriptions, logRows, commandRows, capabilities, targets] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<EsimProfile[]>('/api/admin/esim/profiles'),
    api.get<EsimTask[]>('/api/admin/esim/tasks'),
    api.get<EsimSubscription[]>('/api/admin/esim/subscriptions'),
    api.get<LogEntry[]>('/api/admin/logs'),
    api.get<DeviceCommand[]>('/api/admin/commands'),
    api.get<EsimCapabilities>('/api/admin/esim/capabilities'),
    api.get<AppriseTarget[]>('/api/admin/apprise-targets')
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
    profiles.value = profiles.value.filter((item) => item.id !== profile.id)
    esimSubscriptions.value = esimSubscriptions.value.filter((sub) => sub.profileId !== profile.id)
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
  const [devs, commandRows] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<DeviceCommand[]>('/api/admin/commands')
  ])
  devices.value = devs
  applyDeviceDefaults(devs)
  commands.value = commandRows
  syncSendResult(commandRows)
}

async function loadDialerPage() {
  const [devs, vw, callRows, trCfg] = await Promise.all([
    api.get<Device[]>('/api/admin/devices'),
    api.get<VoWiFiOverview>('/api/admin/vowifi'),
    api.get<CallRecord[]>('/api/admin/calls'),
    api.get<CallTranslationConfig>('/api/admin/call-translation').catch(() => callTranslationConfig.value)
  ])
  devices.value = devs
  applyDeviceDefaults(devs)
  vowifiConfigs.value = vw.configs || []
  vowifiStates.value = vw.states || []
  calls.value = callRows || []
  if (trCfg) {
    callTranslationConfig.value = trCfg
  }
}

async function pollCallsQuietly() {
  try {
    const rows = await api.get<CallRecord[]>('/api/admin/calls')
    const prevById = new Map(calls.value.map((c) => [c.id, c]))
    calls.value = rows.map((row) => mergeCallLiveSegments(row, prevById.get(row.id)))
  } catch {
    // ignore transient poll error
  }
}

async function dialCallAction() {
  if (dialBusy.value || !selectedDeviceId.value || !dialNumber.value.trim()) return
  dialBusy.value = true
  try {
    const rec = await api.post<CallRecord>('/api/admin/calls/dial', {
      deviceId: selectedDeviceId.value,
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
    toastError(err instanceof Error ? err.message : '接听来电失败')
  }
}

async function hangupCallAction(callId: string) {
  try {
    const rec = await api.post<CallRecord>(`/api/admin/calls/${callId}/hangup`, {})
    calls.value = calls.value.map((item) => (item.id === rec.id ? rec : item))
    callAudio.detachCall()
  } catch (err) {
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

async function saveVoWiFiConfigAction(cfg: VoWiFiConfig) {
  vowifiBusy.value = true
  try {
    await api.put(`/api/admin/vowifi/${cfg.deviceId}`, cfg)
    await loadDialerPage()
    toastSuccess('Wi-Fi Calling 配置已保存')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '保存 Wi-Fi Calling 配置失败')
  } finally {
    vowifiBusy.value = false
  }
}

async function connectVoWiFiAction(deviceId: string) {
  vowifiBusy.value = true
  try {
    await api.post(`/api/admin/vowifi/${deviceId}/connect`, {})
    await loadDialerPage()
    toastInfo('已发起 Wi-Fi Calling 隧道握手')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '启动 Wi-Fi Calling 失败')
  } finally {
    vowifiBusy.value = false
  }
}

async function disconnectVoWiFiAction(deviceId: string) {
  vowifiBusy.value = true
  try {
    await api.post(`/api/admin/vowifi/${deviceId}/disconnect`, {})
    await loadDialerPage()
    toastSuccess('已断开 Wi-Fi Calling 隧道')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '断开 Wi-Fi Calling 失败')
  } finally {
    vowifiBusy.value = false
  }
}

async function sendUssdAction(code: string, reply: boolean, cancel: boolean) {
  if (!selectedDeviceId.value || ussdBusy.value) return
  const targetDeviceId = selectedDeviceId.value
  ussdBusy.value = true
  try {
    const res = await api.post<USSDResponse>('/api/admin/ussd', {
      deviceId: targetDeviceId,
      channel: dialChannel.value,
      code,
      reply,
      cancel
    })
    ussdResponses[targetDeviceId] = { ...res, deviceId: res.deviceId || targetDeviceId }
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
      await loadDialerPage()
      break
    case 'send':
    case 'sms':
      await loadSmsPage()
      break
    case 'routes':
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
  sms.value = null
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
  loadedPages.value = new Set()
  applyDeviceDefaults([])
}

async function onBackupRestored() {
  clearSessionDrafts()
  resetCachedAppState()
  await loadAll({ background: false })
  await Promise.all([
    page.value === 'overview' ? Promise.resolve() : loadOverview().catch(() => undefined),
    page.value === 'dialer' ? Promise.resolve() : pollCallsQuietly()
  ])
}

watch(selectedDeviceId, (deviceId) => {
  if (deviceId) {
    toolDeviceId.value = deviceId
    sendForm.value.deviceId = deviceId
    if (logsFollowGlobalSlot.value) {
      logsDeviceId.value = deviceId
    }
  }
})

let loadAllSeq = 0
async function loadAll(options: { background?: boolean } = {}) {
  const isBackground = Boolean(options.background)
  const seq = ++loadAllSeq
  if (!isBackground && !loadedPages.value.has(page.value)) {
    loading.value = true
  }
  refreshing.value = true
  if (!isBackground) {
    error.value = ''
    globalRefreshTick.value++
  }
  const targetPage = page.value
  try {
    await loadPageData(targetPage)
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
async function searchSms(pageNumber = 1, options: { useCommittedQuery?: boolean } = {}) {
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
  smsPage.value = targetPage
  const params = new URLSearchParams({
    page: String(targetPage),
    pageSize: String(smsPageSize.value),
    q: smsCommittedQuery.value,
    deviceId: smsDeviceFilter.value === 'all' ? '' : smsDeviceFilter.value,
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
    if (!selectedSmsId.value || !sms.value.items.some((item) => item.id === selectedSmsId.value)) {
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

async function quickSendSms(deviceId: string, phone: string, body: string, onSuccess?: () => void) {
  if (quickReplySubmitting.value) return
  quickReplySubmitting.value = true
  try {
    const res = await api.post<CommandResult>('/api/admin/outbound-sms', { deviceId, phone, body })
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
  return labels[type] || type.replaceAll('_', ' ')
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
  logsFollowGlobalSlot.value = true
  logsDeviceId.value = command.deviceId
  logsFocusContext.value = ctx
  page.value = 'logs'
}

function inspectCommandAudit(command: DeviceCommand) {
  const ctx = buildCommandContext(command)
  selectedDeviceId.value = command.deviceId
  auditQuery.value = command.id
  auditFocusContext.value = ctx
  page.value = 'audit'
}

function inspectLogsFromContext(ctx: TroubleshootingContext) {
  selectedDeviceId.value = ctx.deviceId
  logsFollowGlobalSlot.value = true
  logsDeviceId.value = ctx.deviceId
  logsFocusContext.value = ctx
  page.value = 'logs'
}

function inspectAuditFromContext(ctx: TroubleshootingContext) {
  selectedDeviceId.value = ctx.deviceId
  auditQuery.value = ctx.commandId
  auditFocusContext.value = ctx
  page.value = 'audit'
}

function returnToDiagnosticCommand(ctx: TroubleshootingContext) {
  selectedDeviceId.value = ctx.deviceId
  toolDeviceId.value = ctx.deviceId
  activeToolCommandId.value = ctx.commandId
  page.value = 'tools'
}

function onLogsManualScopeChange(nextDeviceId: string) {
  logsDeviceId.value = nextDeviceId
  logsFollowGlobalSlot.value = Boolean(nextDeviceId && nextDeviceId === selectedDeviceId.value)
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
  const targetDevId = selectedDeviceId.value || preferredDefaultDevice()?.id || ''
  subscriptionDialogDeviceId.value = targetDevId
  const firstAvailable = profiles.value.find(
    (p) => p.deviceId === targetDevId && !esimSubscriptions.value.some((sub) => sub.profileId === p.id)
  )
  esimSubscriptionForm.value = {
    profileId: firstAvailable?.id || '',
    enabled: true,
    type: 'recharge',
    intervalDays: 30,
    startAt: toLocalDateTimeInput(),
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
    startAt: toLocalDateTimeInput(sub.startAt || sub.nextRunAt),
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
    startAt: toLocalDateTimeInput(),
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
  const parsedStart = new Date(esimSubscriptionForm.value.startAt)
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

async function submitAdminLogin() {
  if (loginBusy.value || !loginToken.value.trim()) return
  loginBusy.value = true
  loginError.value = ''
  try {
    await api.login(loginToken.value.trim())
    loginToken.value = ''
    showLoginModal.value = false
    restartWs()
    await loadAll({ background: false })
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
  callAudio.detachCall()
  clearSessionDrafts()
  showComposeDrawer.value = false
  showEsimSubscriptionDialog.value = false
  resetCachedAppState()
  disconnectWs()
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
  if (!document.hidden && !showLoginModal.value) {
    if (!wsConnected.value) {
      connectWs()
    }
    void loadAll({ background: true })
  }
}

let fallbackTimer: number | undefined

watch(page, (target) => {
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
  document.addEventListener('visibilitychange', onVisibilityChange)

  try {
    const status = await api.authStatus()
    authRequired.value = status.authRequired
    if (status.authRequired && !status.authenticated) {
      loading.value = false
      showLoginModal.value = true
    } else {
      connectWs()
      void loadAll({ background: false })
      void pollCallsQuietly()
      if (pendingInitialCompose.value) {
        pendingInitialCompose.value = false
        openComposeDrawer()
      }
    }
  } catch {
    connectWs()
    void loadAll({ background: false })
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
  document.removeEventListener('visibilitychange', onVisibilityChange)
  if (fallbackTimer !== undefined) window.clearInterval(fallbackTimer)
  if (smsRefreshDebounce !== null) window.clearTimeout(smsRefreshDebounce)
  if (profileRefreshDebounce !== null) window.clearTimeout(profileRefreshDebounce)
  if (vowifiStateRefreshDebounce !== null) window.clearTimeout(vowifiStateRefreshDebounce)
  if (smsSearchAbort) smsSearchAbort.abort()
})
</script>

<template>
  <AppShell
    v-model:page="page"
    v-model:global-search="globalSearch"
    v-model:selected-device-id="selectedDeviceId"
    :devices="devices"
    :refreshing="refreshing"
    :active-call-count="activeCall ? 1 : 0"
    :unread-failure-count="dashboard?.deliveryFailures || 0"
    :ws-connected="wsConnected"
    :auth-required="authRequired"
    :full-bleed="page === 'sms'"
    @refresh="loadAll({ background: false })"
    @global-search="runGlobalSearch"
    @open-compose="openComposeDrawer()"
    @logout="handleLogout"
  >
    <template v-if="activePrimaryWorkspace === 'esim' || activePrimaryWorkspace === 'tools'" #subnav>
      <div v-if="activePrimaryWorkspace === 'esim'" class="topbar-seg" role="tablist" aria-label="eSIM 与保号视图切换">
        <button :class="['topbar-seg-tab', { active: page === 'esim' }]" type="button" @click="page = 'esim'">
          切卡与下载
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'esim-profiles' }]" type="button" @click="page = 'esim-profiles'">
          号码台账 ({{ profiles.length }})
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'esim-subscriptions' }]" type="button" @click="page = 'esim-subscriptions'">
          保活月历 ({{ esimSubscriptions.length }})
        </button>
      </div>
      <div v-else-if="activePrimaryWorkspace === 'tools'" class="topbar-seg" role="tablist" aria-label="诊断与审计视图切换">
        <button :class="['topbar-seg-tab', { active: page === 'tools' }]" type="button" @click="page = 'tools'">
          设备诊断
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'logs' }]" type="button" @click="page = 'logs'">
          运行日志 ({{ logs.length }})
        </button>
        <button :class="['topbar-seg-tab', { active: page === 'audit' }]" type="button" @click="page = 'audit'">
          操作审计 ({{ audit.length }})
        </button>
      </div>
    </template>

    <template v-if="!showLoginModal">
    <div v-if="error" class="alert danger" style="display: flex; align-items: center; justify-content: space-between; gap: 12px">
      <span>{{ error }}</span>
      <button class="btn small" type="button" @click="error = ''">关闭</button>
    </div>

    <div v-if="showInitialSkeleton" class="card empty">正在加载工作台数据...</div>

    <OverviewPage
      v-else-if="page === 'overview' && dashboard"
      :dashboard="dashboard"
      :devices="devices"
      @navigate="navigateTo"
      @open-compose="(devId) => openComposeDrawer(devId)"
      @open-sms-detail="openSmsDetailFromOverview"
    />

    <DevicesPage
      v-else-if="page === 'devices'"
      :devices="devices"
      :saving-id="deviceSavingId"
      :deleting-id="deviceDeletingId"
      :refresh-tick="globalRefreshTick"
      @rename="renameDevice"
      @delete-device="deleteDeviceRecord"
      @refresh="loadAll({ background: false })"
      @open-tools="(id?: string) => navigateTo('tools', id)"
      @open-esim="(id: string) => navigateTo('esim', id)"
      @open-dialer="(id: string) => navigateTo('dialer', id)"
      @open-send="(id: string) => openComposeDrawer(id)"
      @open-sms="openDeviceInbox"
    />

    <DialerPage
      v-else-if="page === 'dialer'"
      v-model:selected-device-id="selectedDeviceId"
      v-model:dial-number="dialNumber"
      v-model:dial-channel="dialChannel"
      :devices="devices"
      :vowifi-configs="vowifiConfigs"
      :vowifi-states="vowifiStates"
      :calls="calls"
      :active-call="activeCall"
      :audio-status="audioStatus"
      :dial-busy="dialBusy"
      :vowifi-busy="vowifiBusy"
      :ussd-busy="ussdBusy"
      :ussd-response="currentUssdResponse"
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
      @send-ussd="sendUssdAction"
      @jump-sms="(devId, phone) => openComposeDrawer(devId, phone)"
    />

    <SmsInboxPage
      v-else-if="page === 'sms' && sms"
      v-model:query="smsQuery"
      v-model:device-filter="smsDeviceFilter"
      v-model:category-filter="smsCategoryFilter"
      v-model:selected-sms-id="selectedSmsId"
      :sms="sms"
      :devices="devices"
      :drafts="smsDrafts"
      :deleting-id="smsDeletingId"
      :last-deleted-sms="lastDeletedSms"
      :quick-sending="quickReplySubmitting"
      @search="searchSms"
      @page-size-change="changeSmsPageSize"
      @export-csv="exportCurrentSms"
      @open-compose="(devId, phone) => openComposeDrawer(devId, phone)"
      @quick-send="quickSendSms"
      @open-device-tools="openDeviceTools"
      @delete-sms="deleteSmsMessage"
    />

    <RoutesPage
      v-else-if="page === 'routes'"
      v-model:apprise-services="appriseServices"
      v-model:channels="channels"
      v-model:rules="rules"
      :devices="devices"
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
      :subscriptions="esimSubscriptions"
      :logs="logs"
      :esim-capabilities="esimCapabilities"
      :profile-command-busy="profileCommandBusy"
      :saving-profile-id="profileSavingId"
      @navigate="navigateTo"
      @open-compose="(devId) => openComposeDrawer(devId)"
      @open-tools="openDeviceTools"
      @edit-profile-meta="jumpToEditProfile"
      @save-profile-meta="saveProfileMetadata"
      @open-subscription="openSubscriptionForProfile"
      @profile-command="createProfileCommand"
    />

    <EsimProfilesPage
      v-else-if="page === 'esim-profiles'"
      :profiles="profiles"
      :devices="devices"
      :subscriptions="esimSubscriptions"
      :saving-id="profileSavingId"
      :deleting-id="profileDeletingId"
      :initial-query="profileInitialQuery"
      @refresh="loadAll({ background: false })"
      @save="saveProfileMetadata"
      @enable-profile="(profile: EsimProfile) => createProfileCommand(profile, 'esim_enable_profile')"
      @configure-subscription="openSubscriptionForProfile"
      @delete-profile="deleteEsimProfileRecord"
    />

    <EsimSubscriptionsPage
      v-else-if="page === 'esim-subscriptions'"
      :subscriptions="esimSubscriptions"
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
      v-model:at-command="toolATCommand"
      v-model:active-command-id="activeToolCommandId"
      :devices="devices"
      :commands="commands"
      :result="toolResult"
      :last-dispatched-command-id="lastDispatchedCommandId"
      @run-command="runDiagnosticCommand"
      @refresh="loadAll({ background: false })"
      @inspect-logs="inspectCommandLogs"
      @inspect-audit="inspectCommandAudit"
    />

    <LogsPage
      v-else-if="page === 'logs'"
      v-model:device-id="logsDeviceId"
      :logs="logs"
      :devices="devices"
      :selected-device-id="selectedDeviceId"
      :focus-context="logsFocusContext"
      @clear="logs = []"
      @scope-change="onLogsManualScopeChange"
      @clear-context="logsFocusContext = null"
      @return-to-command="returnToDiagnosticCommand"
      @inspect-audit="inspectAuditFromContext"
    />

    <AuditPage
      v-else-if="page === 'audit'"
      v-model:query="auditQuery"
      :audit="audit"
      :commands="commands"
      :devices="devices"
      :focus-context="auditFocusContext"
      @clear-context="auditFocusContext = null"
      @return-to-command="returnToDiagnosticCommand"
      @inspect-logs="inspectLogsFromContext"
    />

    <BackupPage v-else-if="page === 'backup'" @restored="onBackupRestored" />

    <!-- Global Slide-Over Compose SMS Drawer -->
    <ComposeSmsDrawer
      v-model:send-form="sendForm"
      :open="showComposeDrawer"
      :devices="devices"
      :commands="commands"
      :send-result="sendResult"
      :submitting="sendSubmitting"
      @close="showComposeDrawer = false"
      @create-send-task="createSendTask"
      @navigate="navigateTo"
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
      <form class="card form modal" style="max-width: 420px" @submit.prevent="submitAdminLogin">
        <div class="card-head">
          <div>
            <b>验证管理员访问令牌</b>
            <small>服务端已启用 SMS_HUB_ADMIN_TOKEN 保护</small>
          </div>
        </div>
        <div v-if="loginError" class="alert danger">{{ loginError }}</div>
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
        <div class="toolbar" style="justify-content: flex-end">
          <button class="btn primary" type="submit" :disabled="loginBusy || !loginToken.trim()">
            {{ loginBusy ? '验证中...' : '解锁控制台' }}
          </button>
        </div>
      </form>
    </div>

    <!-- Global Incoming / Active Call Floating Banner -->
    <div v-if="activeCall && page !== 'dialer'" :class="['global-call-floater', { 'is-ringing': activeCall.state === 'ringing' }]">
      <div class="global-call-head">
        <span>{{ activeCall.direction === 'incoming' ? '↙ 来电呼叫' : '↗ 正在通话' }} · {{ activeCall.deviceName }}</span>
        <span class="status info">{{ activeCall.channel === 'vowifi' ? 'VoWiFi' : '蜂窝' }}</span>
      </div>
      <div class="global-call-num mono">{{ activeCall.remoteNumber }}</div>
      <div class="global-call-actions">
        <button
          v-if="activeCall.direction === 'incoming' && activeCall.state === 'ringing'"
          class="btn call-answer-btn"
          type="button"
          @click="answerCallAction(activeCall.id)"
        >
          接听
        </button>
        <button class="btn" type="button" @click="page = 'dialer'">拨号台</button>
        <button class="btn danger" type="button" @click="hangupCallAction(activeCall.id)">
          {{ activeCall.direction === 'incoming' && activeCall.state === 'ringing' ? '拒接' : '挂断' }}
        </button>
      </div>
    </div>

    <ConfirmModal />
    <ToastContainer />
  </AppShell>
</template>
