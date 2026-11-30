<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import { useToast } from '../composables/useToast'
import type { Device, SMSList, SMSMessage } from '../types'
import {
  copyText,
  displayDeviceName,
  extractVerificationCode,
  formatFullTime,
  formatTime,
  localizedDeliveryLabel,
  shortDeviceName,
  sortDevices,
  statusClass
} from '../utils/ui'

const props = defineProps<{
  sms: SMSList
  devices: Device[]
  deletingId?: string
  quickSending?: boolean
}>()

const query = defineModel<string>('query', { required: true })
const deviceFilter = defineModel<string>('deviceFilter', { required: true })
const categoryFilter = defineModel<string>('categoryFilter', { required: true })
const selectedSmsId = defineModel<string>('selectedSmsId', { required: true })

const emit = defineEmits<{
  search: [pageNumber?: number]
  pageSizeChange: [pageSize: number]
  exportCsv: []
  openCompose: [deviceId?: string, phone?: string]
  quickSend: [deviceId: string, phone: string, body: string]
  openDeviceTools: [deviceId: string]
  deleteSms: [message: SMSMessage]
}>()

const { toastSuccess } = useToast()
const copiedKey = ref('')
const mobileReaderOpen = ref(false)
const quickReplyPhone = ref('')
const quickReplyBody = ref('')

const sortedDevices = computed(() => sortDevices(props.devices))

const selectedSms = computed<SMSMessage | null>(
  () => props.sms.items.find((item) => item.id === selectedSmsId.value) ?? props.sms.items[0] ?? null
)

const otpById = computed<Record<string, string>>(() => {
  const map: Record<string, string> = {}
  for (const item of props.sms.items) {
    const code = extractVerificationCode(item.body, item.tag)
    if (code) map[item.id] = code
  }
  return map
})

const selectedOtp = computed(() =>
  selectedSms.value ? (otpById.value[selectedSms.value.id] ?? extractVerificationCode(selectedSms.value.body, selectedSms.value.tag)) : ''
)

const selectedSmsDevice = computed(() =>
  selectedSms.value ? props.devices.find((d) => d.id === selectedSms.value?.deviceId) ?? null : null
)

const hasActiveFilter = computed(() =>
  Boolean(query.value.trim() || (deviceFilter.value && deviceFilter.value !== 'all') || (categoryFilter.value && categoryFilter.value !== 'all'))
)

const pageFailureCount = computed(
  () => props.sms.items.filter((item) => ['failed', 'retrying'].includes(item.deliveryStatus)).length
)

watch(
  () => selectedSms.value?.id,
  () => {
    const sender = (selectedSms.value?.sender || '').trim()
    quickReplyPhone.value = isDialableSender(sender) ? sender : ''
    quickReplyBody.value = ''
  },
  { immediate: true }
)

function isDialableSender(sender: string) {
  return /^\+?[0-9]{3,20}$/.test((sender || '').trim())
}

function selectMessage(item: SMSMessage) {
  selectedSmsId.value = item.id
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

async function copyValue(value: string, key: string, toastLabel: string) {
  if (!value || !(await copyText(value))) return
  copiedKey.value = key
  toastSuccess(toastLabel)
  window.setTimeout(() => {
    if (copiedKey.value === key) copiedKey.value = ''
  }, 1600)
}

function submitQuickReply() {
  if (!selectedSms.value || !quickReplyPhone.value.trim() || !quickReplyBody.value.trim()) return
  emit('quickSend', selectedSms.value.deviceId, quickReplyPhone.value.trim(), quickReplyBody.value.trim())
  quickReplyBody.value = ''
}
</script>

<template>
  <section class="page sms-inbox-page">
    <div class="page-head">
      <div>
        <div class="page-title-with-pills">
          <h1>短信中心</h1>
          <span class="status gray">总归档 {{ sms.totalAll.toLocaleString() }} 条</span>
          <span v-if="hasActiveFilter" class="status info">筛选命中 {{ sms.total.toLocaleString() }} 条</span>
          <span v-if="pageFailureCount > 0" class="status danger">当页推送异常 {{ pageFailureCount }}</span>
        </div>
        <p>左侧快速浏览与复制验证码，右侧阅读完整内容并支持同卡直接回复。</p>
      </div>
      <div class="toolbar">
        <button class="btn" type="button" :disabled="sms.items.length === 0" @click="emit('exportCsv')">
          <AppIcon name="download" :size="15" />
          <span>导出 CSV</span>
        </button>
        <button class="btn primary" type="button" @click="emit('openCompose')">
          <AppIcon name="send" :size="15" />
          <span>写新短信</span>
        </button>
      </div>
    </div>

    <!-- Filter Toolbar Card -->
    <div class="card inbox-toolbar-card">
      <div class="filter-pills">
        <button :class="['pill-btn', { active: categoryFilter === 'all' }]" type="button" @click="selectCategory('all')">全部</button>
        <button :class="['pill-btn', { active: categoryFilter === 'verification' }]" type="button" @click="selectCategory('verification')">验证码</button>
        <button :class="['pill-btn', { active: categoryFilter === 'other' }]" type="button" @click="selectCategory('other')">常规通知</button>
        <button :class="['pill-btn', { active: categoryFilter === 'failed' }]" type="button" @click="selectCategory('failed')">推送异常</button>
      </div>

      <div class="inbox-search-row">
        <select v-model="deviceFilter" class="select inbox-device-select" @change="emit('search', 1)">
          <option value="all">全部接收终端</option>
          <option v-for="dev in sortedDevices" :key="dev.id" :value="dev.id">
            {{ shortDeviceName(dev.name, 20) }} · {{ dev.phoneNumber || dev.serialPort || dev.deviceId }}
          </option>
        </select>

        <div class="inbox-input-wrap">
          <AppIcon name="search" :size="15" class="topbar-search-icon" />
          <input
            v-model="query"
            class="field inbox-search-input"
            placeholder="搜索发送方、验证码或正文内容..."
            @keydown.enter="emit('search', 1)"
          />
        </div>

        <button class="btn primary" type="button" @click="emit('search', 1)">筛选</button>
        <button v-if="hasActiveFilter" class="btn" type="button" @click="resetFilters">重置</button>
      </div>
    </div>

    <!-- Master-Detail Stream Layout (Zero Horizontal Scroll) -->
    <div :class="['sms-master-detail top-gap', { 'mobile-reader-active': mobileReaderOpen }]">
      <!-- Left: Message Stream List -->
      <div class="card sms-stream-pane">
        <div v-if="sms.items.length > 0" class="sms-stream-list">
          <article
            v-for="item in sms.items"
            :key="item.id"
            :class="['sms-stream-card', { selected: selectedSms?.id === item.id }]"
            @click="selectMessage(item)"
          >
            <div class="sms-stream-top">
              <b class="mono sms-stream-sender">{{ item.sender }}</b>
              <time class="feed-time">{{ formatTime(item.timestamp) }}</time>
            </div>

            <p class="sms-stream-body">{{ item.body }}</p>

            <div class="sms-stream-foot">
              <div class="sms-stream-tags">
                <span class="slot-tag">{{ shortDeviceName(item.deviceName, 16) }}</span>
                <span :class="['status', statusClass(item.deliveryStatus)]">
                  {{ localizedDeliveryLabel(item.deliveryStatus, item.deliverySummary) }}
                </span>
              </div>

              <button
                v-if="otpById[item.id]"
                class="btn small otp-pill"
                type="button"
                @click.stop="copyValue(otpById[item.id], `row-${item.id}`, `已复制验证码 ${otpById[item.id]}`)"
              >
                <AppIcon :name="copiedKey === `row-${item.id}` ? 'check' : 'copy'" :size="13" />
                <span>{{ copiedKey === `row-${item.id}` ? '已复制' : otpById[item.id] }}</span>
              </button>
            </div>
          </article>
        </div>

        <div v-else class="empty sms-stream-empty">
          <b>没有匹配的短信记录</b>
          <p>尝试切换分类筛选或清空搜索关键词。</p>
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

      <!-- Right: Full Message Reader & Inline Quick Reply -->
      <aside class="card sms-reader-pane">
        <template v-if="selectedSms">
          <div class="card-head sms-reader-head">
            <div class="sms-reader-title">
              <button class="btn small mobile-back-btn" type="button" @click="mobileReaderOpen = false">
                <AppIcon name="arrow-left" :size="14" />
                <span>返回列表</span>
              </button>
              <div class="sms-sender-mark" aria-hidden="true">{{ selectedSms.sender.slice(0, 2).toUpperCase() || 'SM' }}</div>
              <div>
                <b class="mono sms-reader-sender">{{ selectedSms.sender }}</b>
                <small>{{ formatFullTime(selectedSms.timestamp) }}</small>
              </div>
            </div>

            <div class="toolbar">
              <button
                class="btn small"
                type="button"
                @click="copyValue(selectedSms.body, 'body', '已复制短信全文')"
              >
                <AppIcon :name="copiedKey === 'body' ? 'check' : 'copy'" :size="13" />
                <span>{{ copiedKey === 'body' ? '已复制' : '复制全文' }}</span>
              </button>
              <button
                class="btn small"
                type="button"
                title="查看终端 AT 诊断"
                @click="emit('openDeviceTools', selectedSms.deviceId)"
              >
                诊断
              </button>
              <button
                class="btn small ghost-danger"
                type="button"
                :disabled="deletingId === selectedSms.id"
                @click="emit('deleteSms', selectedSms)"
              >
                <AppIcon name="trash" :size="13" />
                <span>{{ deletingId === selectedSms.id ? '删除中' : '删除' }}</span>
              </button>
            </div>
          </div>

          <!-- OTP Highlight Hero -->
          <div v-if="selectedOtp" class="otp-highlight-box">
            <div>
              <span>智能提取验证码</span>
              <b class="mono">{{ selectedOtp }}</b>
            </div>
            <button
              class="btn primary"
              type="button"
              @click="copyValue(selectedOtp, 'otp', `已复制验证码 ${selectedOtp}`)"
            >
              <AppIcon :name="copiedKey === 'otp' ? 'check' : 'copy'" :size="15" />
              <span>{{ copiedKey === 'otp' ? '已复制验证码' : '一键复制验证码' }}</span>
            </button>
          </div>

          <!-- Clean Non-Breaking Metadata Chips -->
          <div class="sms-reader-meta-bar">
            <div class="sms-meta-chip">
              <span>接收终端</span>
              <b :title="selectedSms.deviceName">{{ displayDeviceName(selectedSms.deviceName) }}</b>
            </div>
            <div class="sms-meta-chip">
              <span>本机号码</span>
              <b class="mono">{{ selectedSms.recipient || '未设置号码' }}</b>
            </div>
            <div class="sms-meta-chip">
              <span>长短信分片</span>
              <b>{{ selectedSms.concatInfo || '单条 (1/1)' }}</b>
            </div>
            <div class="sms-meta-chip">
              <span>外部路由分发</span>
              <b>
                <span :class="['status', statusClass(selectedSms.deliveryStatus)]">
                  {{ localizedDeliveryLabel(selectedSms.deliveryStatus, selectedSms.deliverySummary) }}
                </span>
              </b>
            </div>
          </div>

          <!-- Full Message Content -->
          <div class="sms-reader-content">
            <div class="sms-message-body">{{ selectedSms.body }}</div>
            <small
              v-if="selectedSms.deliverySummary && !['none'].includes(selectedSms.deliveryStatus) && selectedSms.deliverySummary !== '已入库'"
              class="muted"
            >
              推送回执：{{ selectedSms.deliverySummary }}
            </small>
          </div>

          <!-- Inline Quick Reply Composer -->
          <form class="sms-quick-reply" @submit.prevent="submitQuickReply">
            <div class="sms-quick-reply-head">
              <b>使用「{{ shortDeviceName(selectedSms.deviceName, 18) }}」直接回信</b>
              <span :class="['status', statusClass(selectedSmsDevice?.status || 'offline')]">
                {{ selectedSmsDevice?.status === 'online' ? '模组在线' : '离线（入队等待）' }}
              </span>
            </div>
            <div class="sms-quick-reply-fields">
              <input
                v-model="quickReplyPhone"
                class="field mono sms-reply-phone"
                type="tel"
                placeholder="接收号码（如 +4479... 或 10086）"
                required
              />
              <div class="sms-quick-reply-row">
                <input
                  v-model="quickReplyBody"
                  class="field"
                  placeholder="输入快捷回复内容，回车发送..."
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
            </div>
          </form>
        </template>

        <div v-else class="sms-detail-empty">
          <b>未选择短信</b>
          <p>点击左侧列表中的任意短信阅读全文或直接回复。</p>
        </div>
      </aside>
    </div>
  </section>
</template>
