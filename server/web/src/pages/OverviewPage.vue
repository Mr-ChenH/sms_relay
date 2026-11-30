<script setup lang="ts">
import { computed, ref } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import { useToast } from '../composables/useToast'
import type { Dashboard, Device, Page } from '../types'
import {
  copyText,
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
}>()

const emit = defineEmits<{
  navigate: [page: Page, deviceId?: string]
  openCompose: [deviceId?: string]
  openSmsDetail: [smsId: string]
}>()

const { toastSuccess } = useToast()
const copiedSmsId = ref('')

const onlineDevices = computed(() => sortDevices(props.devices).filter((d) => d.status === 'online'))

const upcomingSubscriptions = computed(() =>
  (props.dashboard.esimSubscriptions || [])
    .filter((sub) => sub.enabled && sub.nextRunAt)
    .sort((left, right) => new Date(left.nextRunAt).getTime() - new Date(right.nextRunAt).getTime())
    .slice(0, 4)
)

const recentSmsRows = computed(() =>
  (props.dashboard.recentSms || []).slice(0, 6).map((item) => ({
    item,
    otp: extractVerificationCode(item.body, item.tag),
    shortDev: shortDeviceName(item.deviceName, 18),
    deliveryLabel: localizedDeliveryLabel(item.deliveryStatus, item.deliverySummary)
  }))
)

const commandNameMap: Record<string, string> = {
  at_command: 'AT 指令',
  query_sim: '查询 SIM',
  query_signal: '查询信号',
  query_network: '查询网络',
  query_status: '状态刷新',
  send_sms: '发送短信',
  ping: '网络 Ping',
  esim_enable_profile: '启用 eSIM',
  esim_disable_profile: '停用 eSIM',
  esim_delete_profile: '删除 eSIM',
  esim_refresh_profiles: '同步 eSIM'
}

function humanizeAlertTitle(rawTitle: string): string {
  let out = rawTitle
  for (const [k, v] of Object.entries(commandNameMap)) {
    out = out.replace(k, v)
  }
  return out
}

const groupedAlerts = computed(() => {
  const map = new Map<string, { key: string; time: string; title: string; message: string; count: number; targetPage: Page }>()
  for (const alert of props.dashboard.alerts || []) {
    const cleanTitle = humanizeAlertTitle(alert.title)
      .replace(/c3-[0-9a-f]{6}([0-9a-f]{6})-(.+)/gi, (_, tail: string, slot: string) => `C3-${tail.toUpperCase()} · ${slot}`)
    const sig = `${cleanTitle}::${alert.message}`
    const targetPage: Page = alert.title.includes('离线')
      ? 'devices'
      : alert.title.includes('号码')
        ? 'esim-profiles'
        : 'audit'
    const existing = map.get(sig)
    if (existing) {
      existing.count += 1
    } else {
      map.set(sig, {
        key: sig,
        time: alert.time,
        title: cleanTitle,
        message: alert.message,
        count: 1,
        targetPage
      })
    }
  }
  return Array.from(map.values()).slice(0, 4)
})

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
    <div class="page-head">
      <div>
        <h1>运行总览</h1>
        <p>实时总览 USB 桥接插槽健康度、最近入站短信与验证码、系统告警及保号排期。</p>
      </div>
      <div class="toolbar">
        <button
          v-if="onlineDevices.length === 0"
          class="btn"
          type="button"
          @click="emit('navigate', 'devices')"
        >
          <AppIcon name="cpu" :size="15" />
          <span>连接 / 扫描 USB 桥接器</span>
        </button>
      </div>
    </div>

    <!-- 4 KPI Cards -->
    <div class="grid cols-4 overview-metrics">
      <button class="card metric metric-clickable" type="button" @click="emit('navigate', 'devices')">
        <div class="metric-top">
          <span>在线终端插槽</span>
          <span :class="['metric-icon', onlineDevices.length > 0 ? 'is-ok' : 'is-muted']">
            <AppIcon name="cpu" :size="16" />
          </span>
        </div>
        <b>{{ dashboard.onlineDevices }} <small class="metric-denom">/ {{ dashboard.totalDevices }}</small></b>
        <small>管理 USB 透明桥与插槽 →</small>
      </button>

      <button class="card metric metric-clickable" type="button" @click="emit('navigate', 'sms')">
        <div class="metric-top">
          <span>今日新收短信</span>
          <span class="metric-icon is-brand">
            <AppIcon name="inbox" :size="16" />
          </span>
        </div>
        <b>{{ dashboard.todaySms }}</b>
        <small>打开短信收发中心 →</small>
      </button>

      <button class="card metric metric-clickable" type="button" @click="emit('navigate', 'routes')">
        <div class="metric-top">
          <span>外部推送异常</span>
          <span :class="['metric-icon', dashboard.deliveryFailures > 0 ? 'is-danger' : 'is-ok']">
            <AppIcon name="route" :size="16" />
          </span>
        </div>
        <b :class="{ 'text-danger': dashboard.deliveryFailures > 0 }">{{ dashboard.deliveryFailures }}</b>
        <small>配置通知服务与路由 →</small>
      </button>

      <button class="card metric metric-clickable" type="button" @click="emit('navigate', 'esim')">
        <div class="metric-top">
          <span>进行中 eSIM 任务</span>
          <span class="metric-icon is-info">
            <AppIcon name="sim" :size="16" />
          </span>
        </div>
        <b>{{ dashboard.runningEsimTasks }}</b>
        <small>管理切卡、SMSC 与保号 →</small>
      </button>
    </div>

    <!-- Active Online Modems Strip -->
    <div v-if="onlineDevices.length > 0" class="card online-strip top-gap">
      <div class="online-strip-head">
        <b>在线蜂窝插槽（{{ onlineDevices.length }}）</b>
        <small>一键针对指定插槽发起通话、短信或切卡</small>
      </div>
      <div class="online-strip-list">
        <div v-for="dev in onlineDevices" :key="dev.id" class="online-strip-item">
          <span class="status ok">{{ dev.serialPort || 'USB' }}{{ dev.slot ? ` #${dev.slot}` : '' }}</span>
          <div class="online-strip-meta">
            <b>{{ dev.name }}</b>
            <span class="mono">{{ dev.phoneNumber || dev.iccid || '-' }}</span>
            <small>{{ dev.operator || '未知运营商' }} · {{ dev.cellularRssi && dev.cellularRssi < 0 ? `${dev.cellularRssi} dBm` : '信号未知' }}</small>
          </div>
          <div class="toolbar">
            <button class="btn small primary" type="button" @click="emit('navigate', 'dialer', dev.id)">拨号 / VoWiFi</button>
            <button class="btn small" type="button" @click="emit('openCompose', dev.id)">发信</button>
            <button class="btn small" type="button" @click="emit('navigate', 'esim', dev.id)">切卡</button>
            <button class="btn small" type="button" @click="emit('navigate', 'tools', dev.id)">诊断</button>
          </div>
        </div>
      </div>
    </div>

    <!-- Main Cockpit Two-Column Workspace -->
    <div class="overview-cockpit-grid top-gap">
      <!-- Left: Recent SMS Stream (Zero horizontal scroll, zero vertical badge wrapping) -->
      <section class="card overview-sms-card">
        <div class="card-head">
          <div>
            <b>最近收到短信</b>
            <small>点击查看详情与快速回复，验证码支持一键复制</small>
          </div>
          <button class="btn small" type="button" @click="emit('navigate', 'sms')">打开短信中心 →</button>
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
                <span class="slot-tag">{{ shortDev }}</span>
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
                  <AppIcon :name="copiedSmsId === item.id ? 'check' : 'copy'" :size="13" />
                  <span>{{ copiedSmsId === item.id ? '已复制' : otp }}</span>
                </button>
                <span :class="['status', statusClass(item.deliveryStatus)]">{{ deliveryLabel }}</span>
              </div>
            </div>
          </article>
        </div>
        <div v-else class="empty muted">暂无最近入站短信记录。</div>
      </section>

      <!-- Right: Alerts + Upcoming Keepalive Schedule -->
      <div class="overview-side-stack">
        <section class="card">
          <div class="card-head">
            <div>
              <b>待处理提醒</b>
              <small>离线终端、异常命令与待补全信息</small>
            </div>
            <button v-if="groupedAlerts.length > 0" class="link-btn" type="button" @click="emit('navigate', 'audit')">
              全部审计 →
            </button>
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
                <div class="toolbar">
                  <span v-if="alert.count > 1" class="status warn">×{{ alert.count }}</span>
                  <time class="feed-time">{{ alert.time }}</time>
                </div>
              </div>
              <small>{{ alert.message }}</small>
            </button>
          </div>
          <div v-else class="empty muted">系统运行正常，暂无待处理告警。</div>
        </section>

        <section class="card overview-upcoming-card">
          <div class="card-head">
            <div>
              <b>近期保号与提醒排期</b>
              <small>自动切卡发信保活与充值计划</small>
            </div>
            <button class="btn small" type="button" @click="emit('navigate', 'esim-subscriptions')">
              <AppIcon name="calendar" :size="14" />
              <span>月历与策略</span>
            </button>
          </div>

          <div v-if="upcomingSubscriptions.length > 0" class="upcoming-compact-list">
            <div v-for="sub in upcomingSubscriptions" :key="sub.id" class="upcoming-compact-item">
              <span :class="['upcoming-marker', sub.type]"></span>
              <div class="upcoming-compact-main">
                <b>{{ sub.profileName }}</b>
                <small>{{ shortDeviceName(sub.deviceName, 16) }} · 每 {{ sub.intervalDays }} 天 · {{ sub.type === 'recharge' ? (sub.rechargeAmount || '充值提醒') : (sub.type === 'data_keepalive' ? `流量保活 (${sub.keepaliveMessage || '60KB'})` : sub.keepaliveNumber) }}</small>
              </div>
              <time class="feed-time">{{ formatTime(sub.nextRunAt) }}</time>
            </div>
          </div>
          <div v-else class="empty muted overview-upcoming-empty">
            <span>暂无启用中的自动保号排期</span>
            <small>可在「eSIM 与保号」按卡设置周期充值提醒或自动切卡发信保活</small>
          </div>
        </section>
      </div>
    </div>
  </section>
</template>
