<script setup lang="ts">
import { computed, ref } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import { serverCalendarDayDiff, syncedNowMs } from '../composables/useServerClock'
import { useToast } from '../composables/useToast'
import type { Dashboard, Device, EsimProfile, Page } from '../types'
import {
  activeSimCarrierLabel,
  activeSimPhone,
  copyText,
  extractModemModel,
  extractVerificationCode,
  formatTime,
  localizedDeliveryLabel,
  shortDeviceName,
  sortDevices,
  statusClass
} from '../utils/ui'

const props = defineProps<{
  dashboard: Dashboard
  devices: Device[]
  profiles?: EsimProfile[]
  scopeDeviceId?: string
}>()

const emit = defineEmits<{
  navigate: [page: Page, deviceId?: string]
  openCompose: [deviceId?: string]
  openSmsDetail: [smsId: string]
  clearScope: []
}>()

const { toastSuccess } = useToast()
const copiedSmsId = ref('')

const sortedDevices = computed(() => sortDevices(props.devices))
const scopedDevice = computed(() =>
  props.scopeDeviceId && props.scopeDeviceId !== 'all'
    ? props.devices.find((d) => d.id === props.scopeDeviceId) ?? null
    : null
)
const onlineDevices = computed(() => sortedDevices.value.filter((d) => d.status === 'online'))
const visibleSlotDevices = computed(() => (scopedDevice.value ? [scopedDevice.value] : onlineDevices.value))

const recentSmsRows = computed(() =>
  (props.dashboard.recentSms || []).slice(0, 8).map((item) => ({
    item,
    otp: extractVerificationCode(item.body, item.tag),
    shortDev: shortDeviceName(item.deviceName, 14),
    deliveryLabel: localizedDeliveryLabel(item.deliveryStatus, item.deliverySummary)
  }))
)

// Only spotlight truly fresh verification codes (< 30 min old, and not anomalously future-dated) using server-calibrated clock
const freshOtp = computed(() => {
  const nowMs = syncedNowMs()
  const cutoff = nowMs - 30 * 60_000
  const maxFuture = nowMs + 5 * 60_000
  return recentSmsRows.value.find((row) => {
    if (!row.otp) return false
    const ts = new Date(row.item.timestamp).getTime()
    return !Number.isNaN(ts) && ts >= cutoff && ts <= maxFuture
  }) ?? null
})

const upcomingSubscriptions = computed(() =>
  (props.dashboard.esimSubscriptions || [])
    .filter((sub) => sub.enabled)
    .sort((a, b) => new Date(a.nextRunAt).getTime() - new Date(b.nextRunAt).getTime())
    .slice(0, 5)
    .map((sub) => {
      const daysLeft = serverCalendarDayDiff(sub.nextRunAt)
      const interval = Math.max(1, sub.intervalDays || 30)
      const pct = daysLeft === null ? 50 : Math.min(100, Math.max(6, Math.round(((interval - Math.max(0, daysLeft)) / interval) * 100)))
      const urgency = daysLeft !== null && daysLeft <= 0 ? 'is-overdue' : (daysLeft !== null && daysLeft <= 7 ? 'is-soon' : '')
      const countdownText = daysLeft === null
        ? formatTime(sub.nextRunAt)
        : daysLeft < 0
          ? `已逾期 ${Math.abs(daysLeft)} 天`
          : daysLeft === 0
            ? '今日到期'
            : `剩 ${daysLeft} 天`
      return { sub, pct, urgency, countdownText }
    })
)

interface GroupedAlert {
  key: string
  title: string
  message: string
  time: string
  count: number
  targetPage: Page
}

const groupedAlerts = computed<GroupedAlert[]>(() => {
  const map = new Map<string, GroupedAlert>()
  for (const item of props.dashboard.alerts || []) {
    const rawMsg = (item.message || '').trim()
    let targetPage: Page = 'audit'
    let title = item.title || '系统告警'
    if (/esim|lpac|profile|eid/i.test(`${title} ${rawMsg}`)) {
      targetPage = 'esim'
    } else if (/apprise|webhook|推送|路由|通知|hermes/i.test(`${title} ${rawMsg}`)) {
      targetPage = 'routes'
    } else if (/串口|离线|模组|sim|usb|at/i.test(`${title} ${rawMsg}`)) {
      targetPage = 'devices'
    }
    const key = `${title}::${rawMsg.slice(0, 72)}`
    const existing = map.get(key)
    if (existing) {
      existing.count += 1
    } else {
      map.set(key, {
        key,
        title,
        message: rawMsg,
        time: formatTime(item.time),
        count: 1,
        targetPage
      })
    }
  }
  return Array.from(map.values()).slice(0, 4)
})

function signalBars(rssi?: number): number {
  if (!rssi || rssi >= 0) return 0
  if (rssi >= -70) return 4
  if (rssi >= -85) return 3
  if (rssi >= -100) return 2
  return 1
}

function signalTone(rssi?: number): string {
  const bars = signalBars(rssi)
  if (bars >= 3) return 'is-strong'
  if (bars === 2) return 'is-mid'
  return 'is-weak'
}

async function copyCode(smsId: string, code: string) {
  if (!(await copyText(code))) return
  copiedSmsId.value = smsId
  toastSuccess(`已复制验证码 ${code}`)
  window.setTimeout(() => {
    if (copiedSmsId.value === smsId) copiedSmsId.value = ''
  }, 1500)
}
</script>

<template>
  <section class="page overview-page">
    <div v-if="scopedDevice" class="scope-focus-bar">
      <div class="toolbar" style="min-width: 0">
        <span :class="['quiet-dot', scopedDevice.status === 'online' ? 'ok' : '']"></span>
        <span>当前仅显示终端：<b>{{ shortDeviceName(scopedDevice.name, 20) }}</b></span>
        <span v-if="activeSimCarrierLabel(scopedDevice, profiles)" class="slot-tag">
          {{ activeSimCarrierLabel(scopedDevice, profiles) }}
        </span>
        <span v-if="activeSimPhone(scopedDevice, profiles)" class="muted mono" style="font-size: 12px">
          {{ activeSimPhone(scopedDevice, profiles) }}
        </span>
      </div>
      <button class="btn small" type="button" @click="emit('clearScope')">查看全部终端 ({{ devices.length }})</button>
    </div>

    <!-- Compact Single-Row Stat Strip (No bloated empty squares) -->
    <div :class="['card bento-stat-strip', { 'top-gap': Boolean(scopedDevice) }]">
      <button class="bento-stat-cell" type="button" @click="emit('navigate', 'devices', scopedDevice?.id)">
        <div v-if="scopedDevice">
          <span class="bento-stat-label">当前终端状态</span>
          <b class="bento-stat-val" style="font-size: 18px">
            {{ scopedDevice.status === 'online' ? '在线' : '离线' }}
            <span v-if="scopedDevice.vowifiStatus === 'registered'" class="bento-stat-sub">· VoWiFi</span>
          </b>
        </div>
        <div v-else>
          <span class="bento-stat-label">在线模组</span>
          <b class="bento-stat-val">
            {{ dashboard.onlineDevices }}
            <span class="bento-stat-sub">/ {{ dashboard.totalDevices }}</span>
          </b>
        </div>
        <span :class="['quiet-dot', (scopedDevice ? scopedDevice.status === 'online' : onlineDevices.length > 0) ? 'ok' : '']"></span>
      </button>

      <button class="bento-stat-cell" type="button" @click="emit('navigate', 'sms')">
        <div>
          <span class="bento-stat-label">今日短信</span>
          <b class="bento-stat-val">{{ dashboard.todaySms }}</b>
        </div>
        <AppIcon name="inbox" :size="16" class="muted" />
      </button>

      <button class="bento-stat-cell" type="button" @click="emit('navigate', 'routes')">
        <div>
          <span class="bento-stat-label">推送异常</span>
          <b :class="['bento-stat-val', { 'text-danger': dashboard.deliveryFailures > 0 }]">
            {{ dashboard.deliveryFailures }}
          </b>
        </div>
        <span :class="['quiet-dot', dashboard.deliveryFailures > 0 ? 'danger' : 'ok']"></span>
      </button>

      <button class="bento-stat-cell" type="button" @click="emit('navigate', 'esim')">
        <div>
          <span class="bento-stat-label">eSIM 任务</span>
          <b class="bento-stat-val">{{ dashboard.runningEsimTasks }}</b>
        </div>
        <AppIcon name="sim" :size="16" class="muted" />
      </button>
    </div>

    <!-- Fresh OTP Spotlight (Only appears for codes received within last 30 min) -->
    <div v-if="freshOtp" class="fresh-otp-bar top-gap">
      <div class="fresh-otp-main">
        <span class="status info">刚刚收到验证码</span>
        <b class="mono fresh-otp-code">{{ freshOtp.otp }}</b>
        <span class="muted" style="font-size: 12.5px">
          {{ freshOtp.item.sender }} · {{ freshOtp.shortDev }} · {{ formatTime(freshOtp.item.timestamp) }}
        </span>
      </div>
      <div class="toolbar">
        <button class="btn small primary" type="button" @click="copyCode(freshOtp.item.id, freshOtp.otp)">
          <AppIcon :name="copiedSmsId === freshOtp.item.id ? 'check' : 'copy'" :size="13" />
          <span>{{ copiedSmsId === freshOtp.item.id ? '已复制' : '复制验证码' }}</span>
        </button>
        <button class="btn small" type="button" @click="emit('openSmsDetail', freshOtp.item.id)">查看原文</button>
      </div>
    </div>

    <!-- Asymmetric 8:4 Bento Workspace -->
    <div class="bento-main-grid top-gap">
      <!-- Left Primary Column: Live Hardware Strip + Recent SMS Stream -->
      <div class="bento-col-main">
        <section class="card">
          <div class="card-head">
            <b>{{ scopedDevice ? '当前聚焦插槽' : `在线蜂窝插槽 (${onlineDevices.length})` }}</b>
            <button class="link-btn" type="button" @click="scopedDevice ? emit('clearScope') : emit('navigate', 'devices')">
              {{ scopedDevice ? '显示全部终端 →' : '全部终端 →' }}
            </button>
          </div>

          <div v-if="visibleSlotDevices.length > 0" class="modem-compact-list">
            <div v-for="dev in visibleSlotDevices" :key="dev.id" class="modem-compact-row">
              <div class="modem-compact-info">
                <span :class="['quiet-dot', dev.status === 'online' ? 'ok' : '']"></span>
                <span v-if="extractModemModel(dev.hardwareModel)" class="slot-tag mono">{{ extractModemModel(dev.hardwareModel) }}</span>
                <span class="slot-tag mono">{{ dev.serialPort || 'USB' }}{{ dev.slot ? `#${dev.slot}` : '' }}</span>
                <span class="modem-compact-title">{{ shortDeviceName(dev.name, 18) }}</span>
                <span class="modem-compact-meta mono">{{ activeSimPhone(dev, profiles) || '未设号码' }}</span>
                <span class="modem-compact-meta">{{ activeSimCarrierLabel(dev, profiles) || '未知运营商' }}</span>
                <span class="slot-chip mono">
                  <span v-if="signalBars(dev.cellularRssi) > 0" :class="['signal-meter', signalTone(dev.cellularRssi)]" aria-hidden="true">
                    <i v-for="n in 4" :key="n" :class="{ lit: n <= signalBars(dev.cellularRssi) }"></i>
                  </span>
                  {{ dev.status !== 'online' ? '已离线' : (dev.cellularRssi && dev.cellularRssi < 0 ? `${dev.cellularRssi} dBm` : (dev.vowifiStatus === 'registered' ? 'VoWiFi 在线' : '无信号')) }}
                </span>
              </div>
              <div class="modem-compact-actions">
                <button class="btn small" type="button" @click="emit('openCompose', dev.id)">发信</button>
                <button class="btn small" type="button" @click="emit('navigate', 'esim', dev.id)">切卡</button>
                <button class="btn small" type="button" @click="emit('navigate', 'dialer', dev.id)">拨号</button>
                <button class="btn small" type="button" @click="emit('navigate', 'tools', dev.id)">AT</button>
              </div>
            </div>
          </div>

          <div v-else class="empty">
            <small>暂无在线模组插槽</small>
            <div style="margin-top: 6px">
              <button class="btn small" type="button" @click="emit('navigate', 'devices')">前往扫描 USB 串口</button>
            </div>
          </div>
        </section>

        <section class="card" style="overflow: hidden">
          <div class="card-head">
            <b>最近短信</b>
            <button class="link-btn" type="button" @click="emit('navigate', 'sms')">打开会话收件箱 →</button>
          </div>

          <div v-if="recentSmsRows.length > 0" class="feed-list">
            <article
              v-for="{ item, otp, shortDev, deliveryLabel } in recentSmsRows"
              :key="item.id"
              class="feed-row"
              @click="emit('openSmsDetail', item.id)"
            >
              <div class="feed-row-top">
                <div class="feed-sender-group">
                  <b class="mono feed-sender">{{ item.sender }}</b>
                  <span class="muted" style="font-size: 11.5px">{{ shortDev }}</span>
                </div>
                <time class="feed-time">{{ formatTime(item.timestamp) }}</time>
              </div>

              <div class="feed-row-bottom">
                <p class="feed-snippet">{{ item.body }}</p>
                <div class="feed-badges" @click.stop>
                  <button
                    v-if="otp"
                    class="btn small otp-pill"
                    type="button"
                    @click="copyCode(item.id, otp)"
                  >
                    <AppIcon :name="copiedSmsId === item.id ? 'check' : 'copy'" :size="12" />
                    <span>{{ copiedSmsId === item.id ? '已复制' : otp }}</span>
                  </button>
                  <span
                    :class="['quiet-status-text', statusClass(item.deliveryStatus)]"
                    :title="item.deliverySummary || deliveryLabel"
                  >
                    <i :class="['quiet-dot', statusClass(item.deliveryStatus)]"></i>
                    <span>{{ item.deliveryStatus === 'failed' ? '推送异常' : (item.deliveryStatus === 'success' || item.deliveryStatus === 'succeeded' ? '已推送' : '已入库') }}</span>
                  </span>
                </div>
              </div>
            </article>
          </div>
          <div v-else class="empty muted">暂无最近入站短信。</div>
        </section>
      </div>

      <!-- Right Secondary Column: Keepalive Schedule + Alerts -->
      <div class="bento-col-side">
        <section class="card" style="overflow: hidden">
          <div class="card-head">
            <b>保号排期</b>
            <button class="link-btn" type="button" @click="emit('navigate', 'esim-subscriptions')">月历 →</button>
          </div>

          <div v-if="upcomingSubscriptions.length > 0" class="upcoming-compact-list">
            <div v-for="{ sub, pct, urgency, countdownText } in upcomingSubscriptions" :key="sub.id" class="upcoming-compact-item">
              <span :class="['upcoming-marker', sub.type]"></span>
              <div class="upcoming-compact-main">
                <b>{{ sub.profileName }}</b>
                <small>每 {{ sub.intervalDays }} 天 · {{ sub.type === 'recharge' ? (sub.rechargeAmount || '充值提醒') : (sub.type === 'data_keepalive' ? `流量 (${sub.keepaliveMessage || '60KB'})` : sub.keepaliveNumber) }}</small>
                <div :class="['keepalive-bar', urgency]" aria-hidden="true">
                  <span :style="{ width: `${pct}%` }"></span>
                </div>
              </div>
              <span :class="['quiet-status-text', urgency === 'is-overdue' ? 'danger' : '']">{{ countdownText }}</span>
            </div>
          </div>
          <div v-else class="empty muted">
            <small>暂无启用中的保号排期</small>
          </div>
        </section>

        <section class="card" style="overflow: hidden">
          <div class="card-head">
            <b>待处理提醒</b>
            <button v-if="groupedAlerts.length > 0" class="link-btn" type="button" @click="emit('navigate', 'audit')">审计 →</button>
          </div>

          <div v-if="groupedAlerts.length > 0" class="alert-feed-list">
            <button
              v-for="alert in groupedAlerts"
              :key="alert.key"
              type="button"
              class="alert-feed-item"
              @click="emit('navigate', alert.targetPage)"
            >
              <div class="alert-feed-top">
                <b>{{ alert.title }}</b>
                <div class="toolbar" style="gap: 5px">
                  <span v-if="alert.count > 1" class="status warn">×{{ alert.count }}</span>
                  <time class="feed-time">{{ alert.time }}</time>
                </div>
              </div>
              <small>{{ alert.message }}</small>
            </button>
          </div>
          <div v-else class="empty muted">
            <small>系统运行正常</small>
          </div>
        </section>
      </div>
    </div>
  </section>
</template>
