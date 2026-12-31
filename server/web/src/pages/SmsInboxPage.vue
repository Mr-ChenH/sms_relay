<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { api } from '../api'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import { useToast } from '../composables/useToast'
import type { Device, EsimProfile, SMSList, SMSMessage, SmsDraft, VoWiFiStateSnapshot } from '../types'
import { estimateSmsSegments } from '../utils/smsEncoding'
import {
  activeSimCarrierLabel,
  activeSimPhone,
  copyText,
  extractVerificationCode,
  findEsimProfileByIccid,
  formatFullTime,
  formatTime,
  localizedDeliveryLabel,
  normalizeIccidKey,
  profileDisplayPhone,
  shortDeviceName,
  statusClass
} from '../utils/ui'

const query = defineModel<string>('query', { required: true })
const deviceFilter = defineModel<string>('deviceFilter', { required: true })
const categoryFilter = defineModel<string>('categoryFilter', { required: true })
const selectedSmsId = defineModel<string>('selectedSmsId', { required: true })

const props = defineProps<{
  sms: SMSList
  devices: Device[]
  profiles?: EsimProfile[]
  vowifiStates?: VoWiFiStateSnapshot[]
  drafts: Record<string, SmsDraft>
  deletingId: string
  lastDeletedSms?: { id: string; seq: number }
  quickSending?: boolean
  deepLinkSeq?: number
}>()

const emit = defineEmits<{
  search: [page: number]
  pageSizeChange: [size: number]
  exportCsv: []
  openCompose: [deviceId?: string, phone?: string, iccid?: string]
  quickSend: [deviceId: string, phone: string, body: string, iccid?: string, onSuccess?: () => void]
  connectVoWiFi: [deviceId: string, iccid: string]
  openDeviceTools: [deviceId: string]
  deleteSms: [item: SMSMessage]
}>()

const { toastSuccess } = useToast()

const viewMode = ref<'threads' | 'flat'>('threads')
const copiedKey = ref('')
const mobileReaderOpen = ref(false)

const deviceById = computed(() => {
  const map = new Map<string, Device>()
  for (const dev of props.devices) {
    map.set(dev.id, dev)
  }
  return map
})
const scopedDevice = computed(() =>
  deviceFilter.value && deviceFilter.value !== 'all' ? deviceById.value.get(deviceFilter.value) ?? null : null
)
const hasActiveFilter = computed(() => Boolean(query.value.trim() || deviceFilter.value !== 'all' || categoryFilter.value !== 'all'))

const fullThreadKey = ref('')
const fullThreadMessages = ref<SMSMessage[]>([])
const fullThreadTotal = ref(0)
const fullThreadPage = ref(1)
const fullThreadVersion = ref<string | null>(null)
const fullThreadStatus = ref<'idle' | 'loading' | 'loaded' | 'error'>('idle')
const fullThreadLoadingMore = ref(false)
const fullThreadLoadMoreError = ref(false)
const THREAD_PAGE_SIZE = 200
const MAX_SNAPSHOT_RETRIES = 3
let threadFetchSeq = 0
let threadFetchAbort: AbortController | null = null
let threadMoreAbort: AbortController | null = null

const isPaginated = computed(() => props.sms.total > props.sms.items.length)

const otpById = computed(() => {
  const map: Record<string, string> = {}
  for (const item of props.sms.items) {
    map[item.id] = extractVerificationCode(item.body, item.tag)
  }
  for (const item of fullThreadMessages.value) {
    if (!map[item.id]) {
      map[item.id] = extractVerificationCode(item.body, item.tag)
    }
  }
  return map
})

function makeThreadKey(item: SMSMessage): string {
  const sender = (item.sender || '未知发件人').trim()
  const normIccid = normalizeIccidKey(item.iccid)
  return `${item.deviceId || 'unknown'}::${normIccid || '__none__'}::${sender}`
}

function defaultReplyPhone(senderRaw: string): string {
  const sender = (senderRaw || '').trim()
  return /^\+?\d[\d\s-]{2,}$/.test(sender) ? sender.replace(/[\s-]/g, '') : ''
}

function slotDisplayLabel(item: SMSMessage): string {
  const dev = deviceById.value.get(item.deviceId)
  const name = shortDeviceName(dev?.name || item.deviceName, 14)
  const port = dev?.serialPort ? `${dev.serialPort}${dev.slot ? `#${dev.slot}` : ''}` : ''
  const matchedProfile = findEsimProfileByIccid(item.deviceId, item.iccid, props.profiles)
  const sameCard = Boolean(
    item.iccid &&
      dev?.iccid &&
      normalizeIccidKey(item.iccid) === normalizeIccidKey(dev.iccid)
  )
  const profCarrier = matchedProfile
    ? (matchedProfile.nickname || matchedProfile.profileName || matchedProfile.provider || '').trim()
    : ''
  const phone = item.recipient || profileDisplayPhone(matchedProfile) || (sameCard ? activeSimPhone(dev, props.profiles) : '') || ''
  const carrier = profCarrier || (sameCard ? activeSimCarrierLabel(dev, props.profiles) : '')
  const channelSuffix = item.concatInfo === 'VoWiFi' ? ' [VoWiFi]' : ''
  if (carrier && phone) return `${name} · ${carrier} (${phone})${channelSuffix}`
  if (phone) return `${name} · ${phone}${channelSuffix}`
  if (carrier) return `${name} · ${carrier}${channelSuffix}`
  if (port) return `${name} (${port})${channelSuffix}`
  return `${name}${channelSuffix}`
}

function replyChannelStatusText(item: SMSMessage | null): string {
  if (!item) return ''
  const dev = deviceById.value.get(item.deviceId)
  const norm = normalizeIccidKey(item.iccid)
  const slotNorm = normalizeIccidKey(dev?.iccid)
  const vw = norm
    ? props.vowifiStates?.find((s) => s.deviceId === item.deviceId && normalizeIccidKey(s.iccid) === norm)
    : null
  if (norm && slotNorm && norm !== slotNorm) {
    return vw?.active ? 'VoWiFi 常驻在线（免切卡直发）' : '后台待机（需先连该号 VoWiFi）'
  }
  if (vw?.active) return 'VoWiFi 在线'
  return dev?.status === 'online' ? '模组在线' : '离线入队'
}

interface SmsThread {
  key: string
  deviceId: string
  iccid: string
  sender: string
  latest: SMSMessage
  messages: SMSMessage[]
  hasFailure: boolean
  latestOtp: string
}

// Group strictly by (deviceId + iccid + sender) so multi-resident eSIM numbers on the same slot never cross-wire reply lines
const threads = computed<SmsThread[]>(() => {
  const map = new Map<string, SMSMessage[]>()
  for (const item of props.sms.items) {
    const key = makeThreadKey(item)
    const bucket = map.get(key)
    if (bucket) bucket.push(item)
    else map.set(key, [item])
  }
  const result: SmsThread[] = []
  for (const [key, items] of map.entries()) {
    const newestFirst = [...items].sort((a, b) => new Date(b.timestamp).getTime() - new Date(a.timestamp).getTime())
    const latest = newestFirst[0]
    result.push({
      key,
      deviceId: latest.deviceId,
      iccid: (latest.iccid || '').trim(),
      sender: (latest.sender || '未知发件人').trim(),
      latest,
      messages: [...newestFirst].reverse(),
      hasFailure: newestFirst.some((m) => m.deliveryStatus === 'failed'),
      latestOtp: otpById.value[latest.id] || ''
    })
  }
  return result.sort((a, b) => new Date(b.latest.timestamp).getTime() - new Date(a.latest.timestamp).getTime())
})

function isAnchorStandbyWithoutVoWiFi(item: SMSMessage | null): boolean {
  if (!item) return false
  const dev = deviceById.value.get(item.deviceId)
  const norm = normalizeIccidKey(item.iccid)
  const slotNorm = normalizeIccidKey(dev?.iccid)
  if (!norm || !slotNorm || norm === slotNorm) return false
  const vw = props.vowifiStates?.find((s) => s.deviceId === item.deviceId && normalizeIccidKey(s.iccid) === norm)
  return !vw?.active
}

// Keep a pinned anchor snapshot of the actively open conversation so incoming background SMS on page 1
// pushing the selected item to page 2 NEVER hijacks the open conversation or quick-reply input mid-typing!
const pinnedAnchorSms = ref<SMSMessage | null>(null)

watch(
  [() => selectedSmsId.value, () => props.sms.items],
  ([id, items]) => {
    if (!id) {
      pinnedAnchorSms.value = null
      return
    }
    const found = items.find((item) => item.id === id)
    if (found) {
      pinnedAnchorSms.value = found
    }
  },
  { immediate: true }
)

const selectedSms = computed<SMSMessage | null>(() => {
  const onPage = props.sms.items.find((item) => item.id === selectedSmsId.value)
  if (onPage) return onPage
  if (selectedSmsId.value && pinnedAnchorSms.value && pinnedAnchorSms.value.id === selectedSmsId.value) {
    return pinnedAnchorSms.value
  }
  return props.sms.items[0] ?? null
})

const selectedThread = computed<SmsThread | null>(() => {
  const cur = selectedSms.value
  if (!cur) return threads.value[0] ?? null
  const key = makeThreadKey(cur)
  const onPageThread = threads.value.find((t) => t.key === key)
  if (onPageThread) return onPageThread
  // Selected conversation scrolled off page 1 due to incoming background SMS: synthesize stable thread from pinned anchor
  return {
    key,
    deviceId: cur.deviceId,
    iccid: (cur.iccid || '').trim(),
    sender: (cur.sender || '未知发件人').trim(),
    latest: cur,
    messages: [cur],
    hasFailure: cur.deliveryStatus === 'failed',
    latestOtp: otpById.value[cur.id] || ''
  }
})

const activeMessages = computed<SMSMessage[]>(() => {
  if (viewMode.value === 'threads' && selectedThread.value) {
    if (fullThreadKey.value === selectedThread.value.key && fullThreadMessages.value.length > 0) {
      return fullThreadMessages.value
    }
    return selectedThread.value.messages
  }
  return selectedSms.value ? [selectedSms.value] : []
})

function mergeMessagesAsc(base: SMSMessage[], incoming: SMSMessage[]): SMSMessage[] {
  const byId = new Map<string, SMSMessage>()
  for (const item of base) {
    byId.set(item.id, item)
  }
  for (const item of incoming) {
    byId.set(item.id, item)
  }
  return Array.from(byId.values()).sort((a, b) => {
    const diff = new Date(a.timestamp).getTime() - new Date(b.timestamp).getTime()
    if (diff !== 0) return diff
    return a.id.localeCompare(b.id)
  })
}

async function fetchConversationPage(thread: SmsThread, page: number, signal: AbortSignal): Promise<SMSList> {
  const params = new URLSearchParams({
    deviceId: thread.deviceId,
    iccid: normalizeIccidKey(thread.iccid) ? thread.iccid : '__none__',
    sender: thread.sender,
    page: String(page),
    pageSize: String(THREAD_PAGE_SIZE)
  })
  return api.get<SMSList>(`/api/admin/sms?${params.toString()}`, signal)
}

function normalizeListVersion(raw: string | number | undefined): string | null {
  if (raw === undefined || raw === null || raw === '') return null
  return String(raw)
}

interface ConsistentConversationSnapshot {
  items: SMSMessage[]
  total: number
  loadedPages: number
  version: string | null
}

// Fetch pages 1..pagesToFetch under a single consistent SMS dataset snapshot (instance epoch + revision AND total).
// If a concurrent mutation or service restart changes either the version token or total between pages,
// discard the mixed snapshot and restart from page 1 so no deleted IDs persist or boundary items disappear.
async function fetchConsistentPages(
  thread: SmsThread,
  pagesToFetch: number,
  signal: AbortSignal
): Promise<ConsistentConversationSnapshot> {
  let lastPage1: SMSList | null = null
  for (let attempt = 0; attempt < MAX_SNAPSHOT_RETRIES; attempt++) {
    const page1 = await fetchConversationPage(thread, 1, signal)
    lastPage1 = page1
    const baseVersion = normalizeListVersion(page1.version)
    const baseTotal = page1.total
    const maxServerPages = Math.max(1, Math.ceil(page1.total / THREAD_PAGE_SIZE))
    const targetPages = Math.min(Math.max(1, pagesToFetch), maxServerPages)

    const collected: SMSMessage[] = [...page1.items]
    let loadedPages = 1
    let drifted = false

    for (let p = 2; p <= targetPages; p++) {
      const nextRes = await fetchConversationPage(thread, p, signal)
      const nextVersion = normalizeListVersion(nextRes.version)
      const versionChanged =
        (baseVersion !== null && nextVersion !== null && nextVersion !== baseVersion) ||
        nextRes.total !== baseTotal
      if (versionChanged) {
        drifted = true
        break
      }
      if (nextRes.page < p || nextRes.items.length === 0) {
        break
      }
      collected.push(...nextRes.items)
      loadedPages = p
      if (nextRes.items.length < THREAD_PAGE_SIZE) {
        break
      }
    }

    if (!drifted) {
      return {
        items: mergeMessagesAsc([], collected),
        total: baseTotal,
        loadedPages,
        version: baseVersion
      }
    }
  }

  const fallback = lastPage1 ?? (await fetchConversationPage(thread, 1, signal))
  return {
    items: mergeMessagesAsc([], fallback.items),
    total: fallback.total,
    loadedPages: 1,
    version: normalizeListVersion(fallback.version)
  }
}

async function loadFullConversation(thread: SmsThread | null) {
  if (threadFetchAbort) {
    threadFetchAbort.abort()
    threadFetchAbort = null
  }
  if (threadMoreAbort) {
    threadMoreAbort.abort()
    threadMoreAbort = null
  }
  fullThreadLoadingMore.value = false
  fullThreadLoadMoreError.value = false

  if (!thread || viewMode.value !== 'threads') {
    fullThreadKey.value = ''
    fullThreadMessages.value = []
    fullThreadTotal.value = 0
    fullThreadPage.value = 1
    fullThreadVersion.value = null
    fullThreadStatus.value = 'idle'
    return
  }

  const sameThreadRefresh = fullThreadKey.value === thread.key && fullThreadStatus.value === 'loaded'
  const pagesToRefresh = sameThreadRefresh ? Math.max(1, fullThreadPage.value) : 1
  const seq = ++threadFetchSeq
  const controller = new AbortController()
  threadFetchAbort = controller
  if (!sameThreadRefresh) {
    fullThreadStatus.value = 'loading'
    fullThreadPage.value = 1
    fullThreadVersion.value = null
  }
  try {
    const snap = await fetchConsistentPages(thread, pagesToRefresh, controller.signal)
    if (seq !== threadFetchSeq) return
    fullThreadMessages.value = snap.items
    fullThreadPage.value = snap.loadedPages
    fullThreadKey.value = thread.key
    fullThreadTotal.value = snap.total
    fullThreadVersion.value = snap.version
    fullThreadStatus.value = 'loaded'
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') return
    if (seq === threadFetchSeq && !sameThreadRefresh) {
      fullThreadKey.value = ''
      fullThreadMessages.value = []
      fullThreadTotal.value = 0
      fullThreadPage.value = 1
      fullThreadVersion.value = null
      fullThreadStatus.value = 'error'
    }
  } finally {
    if (threadFetchAbort === controller) {
      threadFetchAbort = null
    }
  }
}

async function loadEarlierMessages() {
  const thread = selectedThread.value
  if (
    !thread ||
    viewMode.value !== 'threads' ||
    fullThreadKey.value !== thread.key ||
    fullThreadStatus.value !== 'loaded' ||
    fullThreadLoadingMore.value ||
    fullThreadMessages.value.length >= fullThreadTotal.value
  ) {
    return
  }
  if (threadMoreAbort) {
    threadMoreAbort.abort()
    threadMoreAbort = null
  }
  const seq = threadFetchSeq
  const nextPage = fullThreadPage.value + 1
  const controller = new AbortController()
  threadMoreAbort = controller
  fullThreadLoadingMore.value = true
  fullThreadLoadMoreError.value = false
  try {
    const res = await fetchConversationPage(thread, nextPage, controller.signal)
    if (seq !== threadFetchSeq || fullThreadKey.value !== thread.key) return
    const resVersion = normalizeListVersion(res.version)
    const drifted =
      (fullThreadVersion.value !== null && resVersion !== null && resVersion !== fullThreadVersion.value) ||
      res.total !== fullThreadTotal.value
    if (drifted) {
      const snap = await fetchConsistentPages(thread, nextPage, controller.signal)
      if (seq !== threadFetchSeq || fullThreadKey.value !== thread.key) return
      fullThreadMessages.value = snap.items
      fullThreadTotal.value = snap.total
      fullThreadPage.value = snap.loadedPages
      fullThreadVersion.value = snap.version
    } else {
      fullThreadMessages.value = mergeMessagesAsc(fullThreadMessages.value, res.items)
      fullThreadTotal.value = res.total
      fullThreadPage.value = nextPage
      fullThreadVersion.value = resVersion
    }
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') return
    if (seq === threadFetchSeq) {
      fullThreadLoadMoreError.value = true
    }
  } finally {
    if (seq === threadFetchSeq) {
      fullThreadLoadingMore.value = false
    }
    if (threadMoreAbort === controller) {
      threadMoreAbort = null
    }
  }
}

function retryFullConversation() {
  void loadFullConversation(selectedThread.value)
}

watch(
  () => props.lastDeletedSms?.seq,
  () => {
    const deletedId = props.lastDeletedSms?.id
    if (!deletedId) return
    if (pinnedAnchorSms.value?.id === deletedId) {
      pinnedAnchorSms.value = null
    }
    if (fullThreadMessages.value.some((item) => item.id === deletedId)) {
      const next = fullThreadMessages.value.filter((item) => item.id !== deletedId)
      fullThreadMessages.value = next
      fullThreadTotal.value = Math.max(next.length, fullThreadTotal.value - 1)
    }
  }
)

watch(
  [() => viewMode.value, () => selectedThread.value?.key, () => props.sms.items],
  () => {
    void loadFullConversation(selectedThread.value)
  },
  { immediate: true }
)

onBeforeUnmount(() => {
  if (threadFetchAbort) {
    threadFetchAbort.abort()
    threadFetchAbort = null
  }
  if (threadMoreAbort) {
    threadMoreAbort.abort()
    threadMoreAbort = null
  }
})

const activeAnchorSms = computed<SMSMessage | null>(() => {
  if (viewMode.value === 'threads' && selectedThread.value) {
    return selectedThread.value.latest
  }
  return selectedSms.value
})

const activeConversationKey = computed<string>(() => {
  const anchor = activeAnchorSms.value
  if (!anchor) return ''
  return makeThreadKey(anchor)
})

const selectedSmsDevice = computed(() =>
  activeAnchorSms.value ? deviceById.value.get(activeAnchorSms.value.deviceId) ?? null : null
)

const pendingMobileDeepLink = ref(false)

// Prevent mobile (<960px) dead-end trap when switching to an empty SIM inbox or deleting the last message
watch(activeAnchorSms, (anchor) => {
  if (!anchor) {
    mobileReaderOpen.value = false
  } else if (pendingMobileDeepLink.value) {
    pendingMobileDeepLink.value = false
    mobileReaderOpen.value = true
  }
})

watch(deviceFilter, () => {
  pinnedAnchorSms.value = null
  pendingMobileDeepLink.value = false
  mobileReaderOpen.value = false
})

watch(
  () => props.deepLinkSeq,
  (seq) => {
    if (seq && seq > 0) {
      if (activeAnchorSms.value) {
        pendingMobileDeepLink.value = false
        mobileReaderOpen.value = true
      } else {
        pendingMobileDeepLink.value = true
      }
    }
  },
  { immediate: true }
)

function clearDeviceScope() {
  deviceFilter.value = 'all'
  emit('search', 1)
}

function ensureDraft(key: string, anchor: SMSMessage | null): SmsDraft {
  if (!key) return { phone: '', body: '' }
  if (!props.drafts[key]) {
    props.drafts[key] = {
      phone: anchor ? defaultReplyPhone(anchor.sender) : '',
      body: ''
    }
  }
  return props.drafts[key]
}

// Only initialize draft when switching to a brand-new conversation key; never overwrite on list refresh!
watch(
  activeConversationKey,
  (key) => {
    if (key) {
      ensureDraft(key, activeAnchorSms.value)
    }
  },
  { immediate: true }
)

const quickReplyPhone = computed({
  get: () => {
    const key = activeConversationKey.value
    if (!key) return ''
    return ensureDraft(key, activeAnchorSms.value).phone
  },
  set: (value: string) => {
    const key = activeConversationKey.value
    if (!key) return
    ensureDraft(key, activeAnchorSms.value).phone = value
  }
})

const quickReplyBody = computed({
  get: () => {
    const key = activeConversationKey.value
    if (!key) return ''
    return ensureDraft(key, activeAnchorSms.value).body
  },
  set: (value: string) => {
    const key = activeConversationKey.value
    if (!key) return
    ensureDraft(key, activeAnchorSms.value).body = value
  }
})

const replyEstimate = computed(() => estimateSmsSegments(quickReplyBody.value))
const isReplyStandbyUnreachable = computed(() => isAnchorStandbyWithoutVoWiFi(activeAnchorSms.value))

function avatarTone(sender: string): string {
  let hash = 0
  for (let i = 0; i < sender.length; i++) {
    hash = (hash * 31 + sender.charCodeAt(i)) % 6
  }
  return `tone-${Math.abs(hash) % 6}`
}

function avatarLabel(sender: string): string {
  const cleaned = (sender || 'SM').replace(/^\+/, '').trim()
  return cleaned.slice(0, 2).toUpperCase() || 'SM'
}

function selectMessage(item: SMSMessage) {
  pinnedAnchorSms.value = item
  selectedSmsId.value = item.id
  mobileReaderOpen.value = true
}

function selectThread(thread: SmsThread) {
  pinnedAnchorSms.value = thread.latest
  selectedSmsId.value = thread.latest.id
  mobileReaderOpen.value = true
}

function selectCategory(cat: string) {
  pinnedAnchorSms.value = null
  categoryFilter.value = cat
  emit('search', 1)
}

function resetFilters() {
  pinnedAnchorSms.value = null
  query.value = ''
  deviceFilter.value = 'all'
  categoryFilter.value = 'all'
  emit('search', 1)
}

async function copyValue(value: string, key: string, message: string) {
  if (!value || !(await copyText(value))) return
  copiedKey.value = key
  toastSuccess(message)
  window.setTimeout(() => {
    if (copiedKey.value === key) copiedKey.value = ''
  }, 1600)
}

function submitQuickReply() {
  const anchor = activeAnchorSms.value
  const key = activeConversationKey.value
  const phone = quickReplyPhone.value.trim()
  const rawBody = quickReplyBody.value
  if (!anchor || !key || !phone || !rawBody.trim() || isReplyStandbyUnreachable.value) return

  emit('quickSend', anchor.deviceId, phone, rawBody, anchor.iccid || '', () => {
    // Only clear draft AFTER server confirms 2xx and only if user hasn't typed something new in the meantime
    if (props.drafts[key] && props.drafts[key].body === rawBody) {
      props.drafts[key].body = ''
    }
  })
}
</script>

<template>
  <!-- Full-Viewport Locked Conversation Frame (Sigmo / Apple Messages Pattern) -->
  <section :class="['sms-app-frame', { 'mobile-reader-active': mobileReaderOpen }]">
    <!-- Left Pane: Thread / Stream List -->
    <div class="sms-stream-pane">
      <div class="sms-stream-header">
        <div class="sms-stream-top-bar">
          <div class="topbar-seg" role="tablist" aria-label="短信视图模式">
            <button :class="['topbar-seg-tab', { active: viewMode === 'threads' }]" type="button" @click="viewMode = 'threads'">
              {{ isPaginated ? `当前页会话 (${threads.length})` : `会话 (${threads.length})` }}
            </button>
            <button :class="['topbar-seg-tab', { active: viewMode === 'flat' }]" type="button" @click="viewMode = 'flat'">
              全部 ({{ sms.total }})
            </button>
          </div>
          <div class="toolbar" style="gap: 4px">
            <button
              v-if="hasActiveFilter"
              class="btn small"
              type="button"
              @click="resetFilters"
            >
              重置
            </button>
            <button
              class="icon-btn"
              type="button"
              :disabled="sms.items.length === 0"
              title="导出当前结果 CSV"
              @click="emit('exportCsv')"
            >
              <AppIcon name="download" :size="14" />
            </button>
          </div>
        </div>

        <div class="sms-stream-search-row">
          <div class="inbox-input-wrap">
            <AppIcon name="search" :size="14" class="topbar-search-icon" />
            <input
              v-model="query"
              class="field inbox-search-input"
              placeholder="搜索发件人、验证码或正文..."
              @keydown.enter="emit('search', 1)"
            />
          </div>
        </div>

        <div class="filter-pills inbox-filter-scroll">
          <button :class="['pill-btn', { active: categoryFilter === 'all' }]" type="button" @click="selectCategory('all')">全部</button>
          <button :class="['pill-btn', { active: categoryFilter === 'verification' }]" type="button" @click="selectCategory('verification')">验证码</button>
          <button :class="['pill-btn', { active: categoryFilter === 'other' }]" type="button" @click="selectCategory('other')">通知</button>
          <button :class="['pill-btn', { active: categoryFilter === 'failed' }]" type="button" @click="selectCategory('failed')">推送异常</button>
        </div>

        <div v-if="scopedDevice" class="inbox-scope-chip">
          <span class="inbox-scope-chip-text">
            当前仅看：<b>{{ shortDeviceName(scopedDevice.name, 15) }}</b>
            <template v-if="activeSimCarrierLabel(scopedDevice, profiles)"> · {{ activeSimCarrierLabel(scopedDevice, profiles) }}</template>
          </span>
          <button class="link-btn" type="button" @click="clearDeviceScope">全部终端</button>
        </div>
      </div>

      <!-- Mode A: Conversation Threads Strictly Grouped by (deviceId + sender) -->
      <div v-if="viewMode === 'threads' && threads.length > 0" class="sms-stream-list" role="list" aria-label="短信会话列表">
        <div
          v-for="thread in threads"
          :key="thread.key"
          role="listitem"
          :class="['sms-stream-card', { selected: selectedThread?.key === thread.key }]"
        >
          <button
            type="button"
            class="sms-stream-trigger"
            :aria-current="selectedThread?.key === thread.key ? 'true' : undefined"
            @click="selectThread(thread)"
          >
            <span :class="['sender-avatar', avatarTone(thread.sender)]" aria-hidden="true">
              {{ avatarLabel(thread.sender) }}
            </span>
            <span class="sms-stream-main">
              <span class="sms-stream-top">
                <span class="sms-stream-sender-wrap">
                  <b class="mono sms-stream-sender">{{ thread.sender }}</b>
                  <span v-if="thread.messages.length > 1" class="sms-count-pill">{{ thread.messages.length }}</span>
                </span>
                <time class="feed-time">{{ formatTime(thread.latest.timestamp) }}</time>
              </span>
              <span class="sms-stream-body">{{ thread.latest.body }}</span>
              <span class="sms-stream-tags">
                <span class="sms-slot-meta">{{ slotDisplayLabel(thread.latest) }}</span>
                <span v-if="thread.hasFailure" class="quiet-status-text danger">
                  <i class="quiet-dot danger"></i>推送异常
                </span>
              </span>
            </span>
          </button>

          <button
            v-if="thread.latestOtp"
            class="btn small otp-pill sms-stream-otp-btn"
            type="button"
            @click="copyValue(thread.latestOtp, `row-${thread.latest.id}`, `已复制验证码 ${thread.latestOtp}`)"
          >
            <AppIcon :name="copiedKey === `row-${thread.latest.id}` ? 'check' : 'copy'" :size="11" />
            <span>{{ copiedKey === `row-${thread.latest.id}` ? '已复制' : thread.latestOtp }}</span>
          </button>
        </div>
      </div>

      <!-- Mode B: Flat Chronological Stream -->
      <div v-else-if="viewMode === 'flat' && sms.items.length > 0" class="sms-stream-list" role="list" aria-label="全部短信列表">
        <div
          v-for="item in sms.items"
          :key="item.id"
          role="listitem"
          :class="['sms-stream-card', { selected: selectedSms?.id === item.id }]"
        >
          <button
            type="button"
            class="sms-stream-trigger"
            :aria-current="selectedSms?.id === item.id ? 'true' : undefined"
            @click="selectMessage(item)"
          >
            <span :class="['sender-avatar', avatarTone(item.sender)]" aria-hidden="true">
              {{ avatarLabel(item.sender) }}
            </span>
            <span class="sms-stream-main">
              <span class="sms-stream-top">
                <b class="mono sms-stream-sender">{{ item.sender }}</b>
                <time class="feed-time">{{ formatTime(item.timestamp) }}</time>
              </span>
              <span class="sms-stream-body">{{ item.body }}</span>
              <span class="sms-stream-tags">
                <span class="sms-slot-meta">{{ slotDisplayLabel(item) }}</span>
                <span v-if="item.deliveryStatus === 'failed'" class="quiet-status-text danger">
                  <i class="quiet-dot danger"></i>异常
                </span>
              </span>
            </span>
          </button>

          <button
            v-if="otpById[item.id]"
            class="btn small otp-pill sms-stream-otp-btn"
            type="button"
            @click="copyValue(otpById[item.id], `row-${item.id}`, `已复制验证码 ${otpById[item.id]}`)"
          >
            <AppIcon :name="copiedKey === `row-${item.id}` ? 'check' : 'copy'" :size="11" />
            <span>{{ copiedKey === `row-${item.id}` ? '已复制' : otpById[item.id] }}</span>
          </button>
        </div>
      </div>

      <div v-else class="sms-stream-empty">
        <b>没有匹配的短信</b>
        <small>尝试切换分类或清空搜索条件</small>
      </div>

      <PaginationBar
        compact
        :page="sms.page"
        :page-size="sms.pageSize"
        :total="sms.total"
        @change="emit('search', $event)"
        @page-size-change="emit('pageSizeChange', $event)"
      />
    </div>

    <!-- Right Pane: Full Conversation Canvas + Always-Visible Docked Reply Bar -->
    <aside class="sms-reader-pane">
      <template v-if="activeAnchorSms">
        <div class="sms-reader-head">
          <div class="sms-reader-title">
            <button class="btn small mobile-back-btn" type="button" @click="mobileReaderOpen = false">
              <AppIcon name="arrow-left" :size="14" />
              <span>返回</span>
            </button>
            <span :class="['sender-avatar', avatarTone(activeAnchorSms.sender)]" aria-hidden="true">
              {{ avatarLabel(activeAnchorSms.sender) }}
            </span>
            <div style="min-width: 0">
              <b class="mono sms-reader-sender">{{ activeAnchorSms.sender }}</b>
              <small>
                {{ slotDisplayLabel(activeAnchorSms) }}
                <template v-if="viewMode === 'threads'">
                  <template v-if="fullThreadStatus === 'loading' && fullThreadKey !== activeConversationKey"> · 正在加载完整对话...</template>
                  <template v-else-if="fullThreadStatus === 'error'"> · 仅显示当前页，可重试</template>
                  <template v-else-if="fullThreadStatus === 'loaded' && fullThreadKey === activeConversationKey && fullThreadTotal > activeMessages.length"> · 已加载最近 {{ activeMessages.length }} / 共 {{ fullThreadTotal }} 条对话</template>
                  <template v-else-if="fullThreadStatus === 'loaded' && fullThreadKey === activeConversationKey && activeMessages.length > 1"> · 完整对话共 {{ activeMessages.length }} 条消息</template>
                </template>
              </small>
            </div>
          </div>

          <div class="toolbar">
            <button class="btn small" type="button" @click="emit('openDeviceTools', activeAnchorSms.deviceId)">
              AT 诊断
            </button>
          </div>
        </div>

        <!-- Scrollable Chronological Conversation Bubbles -->
        <div class="sms-reader-canvas">
          <div
            v-if="viewMode === 'threads' && fullThreadStatus === 'error'"
            class="toolbar"
            style="justify-content: center; gap: 8px; padding: 6px 10px; font-size: 12px; color: var(--muted)"
          >
            <span>完整对话加载失败，当前仅显示当前页中的 {{ activeMessages.length }} 条消息</span>
            <button class="btn small" type="button" @click="retryFullConversation">重试</button>
          </div>
          <div
            v-else-if="viewMode === 'threads' && fullThreadStatus === 'loaded' && fullThreadKey === activeConversationKey && fullThreadTotal > fullThreadMessages.length"
            class="toolbar"
            style="justify-content: center; gap: 8px; padding: 6px 10px"
          >
            <button
              class="btn small"
              type="button"
              :disabled="fullThreadLoadingMore"
              @click="loadEarlierMessages"
            >
              {{
                fullThreadLoadingMore
                  ? '正在加载更早消息...'
                  : fullThreadLoadMoreError
                    ? '加载失败，点击重试更早消息'
                    : `加载更早消息（还有 ${fullThreadTotal - fullThreadMessages.length} 条）`
              }}
            </button>
          </div>
          <div v-for="msg in activeMessages" :key="msg.id" class="sms-bubble-group">
            <div class="sms-bubble-meta">
              <time>{{ formatFullTime(msg.timestamp) }}</time>
              <span v-if="msg.concatInfo">· {{ msg.concatInfo }}</span>
              <span :class="['quiet-status-text', statusClass(msg.deliveryStatus)]">
                <i :class="['quiet-dot', statusClass(msg.deliveryStatus)]"></i>
                {{ localizedDeliveryLabel(msg.deliveryStatus, msg.deliverySummary) }}
              </span>
            </div>

            <div class="sms-chat-bubble">{{ msg.body }}</div>

            <div class="sms-bubble-foot">
              <div class="sms-bubble-actions">
                <button
                  v-if="otpById[msg.id]"
                  class="btn small otp-pill"
                  type="button"
                  @click="copyValue(otpById[msg.id], `otp-${msg.id}`, `已复制验证码 ${otpById[msg.id]}`)"
                >
                  <AppIcon :name="copiedKey === `otp-${msg.id}` ? 'check' : 'copy'" :size="12" />
                  <span>{{ copiedKey === `otp-${msg.id}` ? '已复制验证码' : `复制验证码 ${otpById[msg.id]}` }}</span>
                </button>
                <button
                  class="link-btn"
                  type="button"
                  @click="copyValue(msg.body, `body-${msg.id}`, '已复制全文')"
                >
                  {{ copiedKey === `body-${msg.id}` ? '已复制' : '复制全文' }}
                </button>
                <button
                  class="link-btn text-danger"
                  type="button"
                  :disabled="deletingId === msg.id"
                  @click="emit('deleteSms', msg)"
                >
                  {{ deletingId === msg.id ? '删除中...' : '删除' }}
                </button>
              </div>
            </div>

            <details
              v-if="msg.deliverySummary && msg.deliveryStatus !== 'none' && msg.deliverySummary !== '已入库'"
              class="sms-receipt-details"
            >
              <summary>查看推送回执详情</summary>
              <p class="mono">{{ msg.deliverySummary }}</p>
            </details>
          </div>
        </div>

        <!-- Always-Visible Docked Reply Composer (Explicit Slot Identity + Persistent Draft) -->
        <form class="sms-quick-reply" @submit.prevent="submitQuickReply">
          <div class="sms-quick-reply-head">
            <span>
              回复线路：<b>{{ slotDisplayLabel(activeAnchorSms) }}</b>
              · {{ replyChannelStatusText(activeAnchorSms) }}
              <button
                v-if="isReplyStandbyUnreachable && activeAnchorSms?.iccid"
                class="link-btn"
                type="button"
                style="margin-left: 6px"
                @click="emit('connectVoWiFi', activeAnchorSms.deviceId, activeAnchorSms.iccid)"
              >
                一键连该号 VoWiFi
              </button>
            </span>
            <span v-if="replyEstimate.chars > 0" class="send-step">
              {{ replyEstimate.chars }} 字<template v-if="replyEstimate.units !== replyEstimate.chars"> ({{ replyEstimate.units }} 单元)</template> · {{ replyEstimate.segments }} 条 · {{ replyEstimate.encoding }}
            </span>
          </div>
          <div class="sms-quick-reply-row">
            <input
              v-model="quickReplyPhone"
              class="field mono sms-reply-phone-inline"
              type="tel"
              placeholder="接收号码"
              required
            />
            <input
              v-model="quickReplyBody"
              class="field"
              :placeholder="isReplyStandbyUnreachable ? '该待机号码尚未连接 VoWiFi，请先点击上方连接...' : '输入回复内容，回车立即发送...'"
              required
            />
            <button
              class="btn primary"
              type="submit"
              :disabled="quickSending || isReplyStandbyUnreachable || !quickReplyPhone.trim() || !quickReplyBody.trim()"
              :title="isReplyStandbyUnreachable ? '该号码当前为后台待机且未连 VoWiFi，为防误用主卡发信已锁定' : undefined"
            >
              <AppIcon name="send" :size="14" />
              <span>{{ quickSending ? '发送中' : '发送' }}</span>
            </button>
          </div>
        </form>
      </template>

      <div v-else class="sms-detail-empty">
        <span class="metric-icon"><AppIcon name="inbox" :size="18" /></span>
        <b>选择左侧会话</b>
        <small>按终端与发件人归组浏览完整短信历史并直接回复</small>
      </div>
    </aside>
  </section>
</template>
