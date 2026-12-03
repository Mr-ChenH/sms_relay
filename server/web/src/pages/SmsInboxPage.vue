<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import UiSelect, { type UiSelectOption } from '../components/UiSelect.vue'
import { useToast } from '../composables/useToast'
import type { Device, SMSList, SMSMessage, SmsDraft } from '../types'
import { estimateSmsSegments } from '../utils/smsEncoding'
import {
  copyText,
  extractVerificationCode,
  formatFullTime,
  formatTime,
  localizedDeliveryLabel,
  shortDeviceName,
  sortDevices,
  statusClass,
  toDeviceSelectOptions
} from '../utils/ui'

const query = defineModel<string>('query', { required: true })
const deviceFilter = defineModel<string>('deviceFilter', { required: true })
const categoryFilter = defineModel<string>('categoryFilter', { required: true })
const selectedSmsId = defineModel<string>('selectedSmsId', { required: true })

const props = defineProps<{
  sms: SMSList
  devices: Device[]
  drafts: Record<string, SmsDraft>
  deletingId: string
  quickSending?: boolean
}>()

const emit = defineEmits<{
  search: [page: number]
  pageSizeChange: [size: number]
  exportCsv: []
  openCompose: [deviceId?: string, phone?: string]
  quickSend: [deviceId: string, phone: string, body: string, onSuccess?: () => void]
  openDeviceTools: [deviceId: string]
  deleteSms: [item: SMSMessage]
}>()

const { toastSuccess } = useToast()

const viewMode = ref<'threads' | 'flat'>('threads')
const copiedKey = ref('')
const mobileReaderOpen = ref(false)

const sortedDevices = computed(() => sortDevices(props.devices))
const deviceFilterOptions = computed<UiSelectOption[]>(() => [
  { value: 'all', label: `全部终端 (${sortedDevices.value.length})` },
  ...toDeviceSelectOptions(props.devices)
])
const deviceById = computed(() => {
  const map = new Map<string, Device>()
  for (const dev of props.devices) {
    map.set(dev.id, dev)
  }
  return map
})
const hasActiveFilter = computed(() => Boolean(query.value.trim() || deviceFilter.value !== 'all' || categoryFilter.value !== 'all'))

const otpById = computed(() => {
  const map: Record<string, string> = {}
  for (const item of props.sms.items) {
    map[item.id] = extractVerificationCode(item.body, item.tag)
  }
  return map
})

function makeThreadKey(item: SMSMessage): string {
  const sender = (item.sender || '未知发件人').trim()
  return `${item.deviceId || 'unknown'}::${sender}`
}

function defaultReplyPhone(senderRaw: string): string {
  const sender = (senderRaw || '').trim()
  return /^\+?\d[\d\s-]{2,}$/.test(sender) ? sender.replace(/[\s-]/g, '') : ''
}

function slotDisplayLabel(item: SMSMessage): string {
  const dev = deviceById.value.get(item.deviceId)
  const name = shortDeviceName(dev?.name || item.deviceName, 14)
  const port = dev?.serialPort ? `${dev.serialPort}${dev.slot ? `#${dev.slot}` : ''}` : ''
  const phone = item.recipient || dev?.phoneNumber || ''
  if (phone) return `${name} · ${phone}`
  if (port) return `${name} (${port})`
  return name
}

interface SmsThread {
  key: string
  deviceId: string
  sender: string
  latest: SMSMessage
  messages: SMSMessage[]
  hasFailure: boolean
  latestOtp: string
}

// Group strictly by (deviceId + sender) so dual-slot SMS from the same sender (e.g. 10086) never cross-wire reply slots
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
      sender: (latest.sender || '未知发件人').trim(),
      latest,
      messages: [...newestFirst].reverse(),
      hasFailure: newestFirst.some((m) => m.deliveryStatus === 'failed'),
      latestOtp: otpById.value[latest.id] || ''
    })
  }
  return result.sort((a, b) => new Date(b.latest.timestamp).getTime() - new Date(a.latest.timestamp).getTime())
})

const selectedSms = computed(
  () => props.sms.items.find((item) => item.id === selectedSmsId.value) ?? props.sms.items[0] ?? null
)

const selectedThread = computed<SmsThread | null>(() => {
  if (!selectedSms.value) return threads.value[0] ?? null
  const key = makeThreadKey(selectedSms.value)
  return threads.value.find((t) => t.key === key) ?? threads.value[0] ?? null
})

const activeMessages = computed<SMSMessage[]>(() => {
  if (viewMode.value === 'threads' && selectedThread.value) {
    return selectedThread.value.messages
  }
  return selectedSms.value ? [selectedSms.value] : []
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
  selectedSmsId.value = item.id
  mobileReaderOpen.value = true
}

function selectThread(thread: SmsThread) {
  selectedSmsId.value = thread.latest.id
  mobileReaderOpen.value = true
}

function selectCategory(cat: string) {
  categoryFilter.value = cat
  emit('search', 1)
}

function resetFilters() {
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
  if (!anchor || !key || !phone || !rawBody.trim()) return

  emit('quickSend', anchor.deviceId, phone, rawBody, () => {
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
              会话 ({{ threads.length }})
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

        <UiSelect
          v-if="sortedDevices.length > 1"
          v-model="deviceFilter"
          :options="deviceFilterOptions"
          size="sm"
          block
          aria-label="按终端筛选短信"
          @change="emit('search', 1)"
        />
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
                <template v-if="activeMessages.length > 1"> · 当前页 {{ activeMessages.length }} 条消息</template>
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
              回复终端：<b>{{ slotDisplayLabel(activeAnchorSms) }}</b>
              · {{ selectedSmsDevice?.status === 'online' ? '模组在线' : '离线入队' }}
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
              placeholder="输入回复内容，回车立即发送..."
              required
            />
            <button
              class="btn primary"
              type="submit"
              :disabled="quickSending || !quickReplyPhone.trim() || !quickReplyBody.trim()"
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
