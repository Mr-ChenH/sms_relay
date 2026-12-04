<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api } from '../api'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import UiSelect, { type UiSelectOption } from '../components/UiSelect.vue'
import { confirmDialog } from '../composables/useConfirm'
import { useToast } from '../composables/useToast'
import type { Device, LogEntry, TroubleshootingContext } from '../types'
import { copyText, formatDeviceSlotLabel, formatFullTime, shortDeviceName, shortSlotTitle, statusClass, toDeviceSelectOptions } from '../utils/ui'

const props = defineProps<{
  logs: LogEntry[]
  devices: Device[]
  selectedDeviceId: string
  focusContext?: TroubleshootingContext | null
}>()

const deviceId = defineModel<string>('deviceId', { required: true })

const emit = defineEmits<{
  clear: []
  scopeChange: [deviceId: string]
  clearContext: []
  returnToCommand: [ctx: TroubleshootingContext]
  inspectAudit: [ctx: TroubleshootingContext]
}>()

const { toastSuccess, toastError } = useToast()

const query = ref('')
const level = ref('all')
const paused = ref(false)
const snapshot = ref<LogEntry[]>([])
const page = ref(1)
const pageSize = ref(15)
const copiedId = ref('')
const clearing = ref(false)
const timeWindowOnly = ref(false)

const logDeviceOptions = computed<UiSelectOption[]>(() => [
  { value: '', label: '全部终端来源' },
  ...toDeviceSelectOptions(props.devices)
])
const deviceById = computed(() => {
  const map = new Map<string, Device>()
  for (const dev of props.devices) map.set(dev.id, dev)
  return map
})

const activeScopeLabel = computed(() => {
  if (!deviceId.value) return '全部终端'
  const dev = deviceById.value.get(deviceId.value)
  return formatDeviceSlotLabel(dev, deviceId.value, deviceId.value)
})

const selectedGlobalSlotLabel = computed(() => {
  if (!props.selectedDeviceId) return ''
  const dev = deviceById.value.get(props.selectedDeviceId)
  return shortSlotTitle(dev, props.selectedDeviceId, props.selectedDeviceId)
})

const focusTimestampMs = computed(() => {
  if (!props.focusContext?.createdAt) return null
  const ms = new Date(props.focusContext.createdAt).getTime()
  return Number.isNaN(ms) ? null : ms
})

const sourceLogs = computed(() => (paused.value ? snapshot.value : props.logs))

const baseFilteredLogs = computed(() => {
  const keyword = query.value.trim().toLowerCase()
  return sourceLogs.value.filter((row) => {
    const matchesDevice = !deviceId.value || row.deviceId === deviceId.value
    const matchesLevel = level.value === 'all' || normalizeLevel(row.level) === level.value
    const matchesQuery = !keyword || `${row.deviceName} ${row.deviceId} ${row.level} ${row.message}`.toLowerCase().includes(keyword)
    return matchesDevice && matchesLevel && matchesQuery
  })
})

const TIME_WINDOW_MS = 5 * 60 * 1000
const NEAR_WINDOW_MS = 2 * 60 * 1000

function isInTimeWindow(createdAt: string, windowMs: number): boolean {
  if (focusTimestampMs.value === null) return false
  const ms = new Date(createdAt).getTime()
  if (Number.isNaN(ms)) return false
  return Math.abs(ms - focusTimestampMs.value) <= windowMs
}

const windowMatchedCount = computed(() => {
  if (focusTimestampMs.value === null) return 0
  return baseFilteredLogs.value.filter((row) => isInTimeWindow(row.createdAt, TIME_WINDOW_MS)).length
})

const filteredLogs = computed(() => {
  if (timeWindowOnly.value && focusTimestampMs.value !== null) {
    return baseFilteredLogs.value.filter((row) => isInTimeWindow(row.createdAt, TIME_WINDOW_MS))
  }
  return baseFilteredLogs.value
})

const errorCount = computed(() => baseFilteredLogs.value.filter((row) => ['error', 'fatal'].includes(normalizeLevel(row.level))).length)
const warningCount = computed(() => baseFilteredLogs.value.filter((row) => normalizeLevel(row.level) === 'warn').length)
const totalPages = computed(() => Math.max(1, Math.ceil(filteredLogs.value.length / pageSize.value)))
const pagedLogs = computed(() => {
  const currentPage = Math.min(page.value, totalPages.value)
  const start = (currentPage - 1) * pageSize.value
  return filteredLogs.value.slice(start, start + pageSize.value)
})

const userToggledTimeWindow = ref(false)

function toggleTimeWindow() {
  userToggledTimeWindow.value = true
  timeWindowOnly.value = !timeWindowOnly.value
}

watch(
  () => props.focusContext?.commandId,
  (cmdId) => {
    userToggledTimeWindow.value = false
    if (cmdId && focusTimestampMs.value !== null) {
      // Auto-enable 5-minute window only when logs exist inside that window; otherwise keep full slot logs visible while highlighting context
      timeWindowOnly.value = windowMatchedCount.value > 0
    } else {
      timeWindowOnly.value = false
    }
  },
  { immediate: true }
)

watch(windowMatchedCount, (count) => {
  if (!userToggledTimeWindow.value && props.focusContext?.commandId && focusTimestampMs.value !== null && count > 0) {
    timeWindowOnly.value = true
  }
})

watch([query, deviceId, level, pageSize, timeWindowOnly], () => {
  page.value = 1
})

watch(totalPages, (value) => {
  if (page.value > value) page.value = value
})

watch(paused, (value) => {
  if (value) snapshot.value = [...props.logs]
})

function normalizeLevel(value: string) {
  const normalized = (value || 'info').toLowerCase()
  if (normalized === 'warning') return 'warn'
  if (normalized === 'err') return 'error'
  return normalized
}

function levelLabel(value: string) {
  const labels: Record<string, string> = { debug: '调试', info: '信息', warn: '警告', error: '错误', fatal: '严重' }
  return labels[normalizeLevel(value)] || value || '信息'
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

const formatLogTime = formatFullTime

function onManualScopeSelect(nextId: string) {
  deviceId.value = nextId
  emit('scopeChange', nextId)
}

async function copyLog(row: LogEntry) {
  if (!(await copyText(`${formatLogTime(row.createdAt)} [${row.level}] [${row.deviceName || row.deviceId}] ${row.message}`))) return
  copiedId.value = row.id
  toastSuccess('已复制该条运行日志')
  window.setTimeout(() => {
    if (copiedId.value === row.id) copiedId.value = ''
  }, 1500)
}

function exportLogs() {
  const lines = filteredLogs.value.map(
    (row) => `${formatLogTime(row.createdAt)} [${row.level.toUpperCase()}] [${row.deviceName || row.deviceId}] ${row.message}`
  )
  const blob = new Blob([lines.join('\n')], { type: 'text/plain;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = 'sms-hub-logs.txt'
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

async function clearLogs() {
  if (props.logs.length === 0 || clearing.value) return
  const ok = await confirmDialog({
    title: '清空全部运行日志',
    message: '确认清空所有终端与服务端运行日志记录吗？此操作不可撤销。',
    confirmText: '确认清空',
    danger: true
  })
  if (!ok) return
  clearing.value = true
  try {
    await api.delete('/api/admin/logs')
    snapshot.value = []
    page.value = 1
    emit('clear')
    toastSuccess('运行日志已清空')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '清空日志失败')
  } finally {
    clearing.value = false
  }
}

function clearFilters() {
  query.value = ''
  level.value = 'all'
  timeWindowOnly.value = false
  onManualScopeSelect('')
}
</script>

<template>
  <section class="page logs-page">
    <!-- Compact Troubleshooting Return Context Ribbon -->
    <div v-if="focusContext" class="card troubleshoot-context-bar">
      <div class="troubleshoot-context-info">
        <div class="troubleshoot-context-title">
          <span :class="['status', statusClass(focusContext.status)]">{{ statusLabel(focusContext.status) }}</span>
          <b>{{ focusContext.deviceLabel }} · {{ focusContext.commandLabel }}</b>
          <code class="mono tools-command-id-chip">{{ focusContext.commandId }}</code>
        </div>
        <small class="mono">
          {{ formatLogTime(focusContext.createdAt) }}
          <template v-if="windowMatchedCount > 0"> · 前后 5 分钟命中 {{ windowMatchedCount }} 条</template>
          <template v-else> · 前后 5 分钟无同槽日志，已展示该范围全部</template>
        </small>
      </div>
      <div class="toolbar troubleshoot-context-actions">
        <button
          v-if="focusTimestampMs !== null"
          :class="['btn small', timeWindowOnly ? 'is-active-filter' : '']"
          type="button"
          @click="toggleTimeWindow"
        >
          {{ timeWindowOnly ? '前后 5 分钟 ✓' : '仅看前后 5 分钟' }}
        </button>
        <button class="btn small" type="button" @click="emit('inspectAudit', focusContext)">
          查看审计
        </button>
        <button class="btn small primary" type="button" @click="emit('returnToCommand', focusContext)">
          <AppIcon name="arrow-left" :size="13" />
          <span>返回原命令</span>
        </button>
        <button class="icon-btn" type="button" title="关闭追查提示" aria-label="关闭追查提示" @click="emit('clearContext')">
          <AppIcon name="close" :size="13" />
        </button>
      </div>
    </div>

    <!-- Single Unified Card: Compact Scope/Action Bar + Filter Strip + Theme-Matched Log Stream -->
    <div :class="['card logs-workspace', { 'top-gap': Boolean(focusContext) }]">
      <div class="logs-head-bar">
        <div class="toolbar" style="gap: 6px; min-width: 0">
          <span :class="['status', deviceId ? 'info' : 'gray']">当前范围：{{ activeScopeLabel }}</span>
          <button v-if="deviceId" class="link-btn" type="button" @click="onManualScopeSelect('')">看全部终端</button>
          <button v-else-if="selectedDeviceId" class="link-btn" type="button" @click="onManualScopeSelect(selectedDeviceId)">
            仅看 {{ selectedGlobalSlotLabel }}
          </button>
          <span class="logs-stat-sep">·</span>
          <span class="logs-stat-text">命中 {{ filteredLogs.length }} / {{ logs.length }}</span>
          <span v-if="warningCount > 0" class="status warn">警告 {{ warningCount }}</span>
          <span v-if="errorCount > 0" class="status danger">错误 {{ errorCount }}</span>
        </div>
        <div class="toolbar" style="gap: 6px">
          <button class="btn small" type="button" @click="paused = !paused">{{ paused ? '恢复' : '暂停' }}</button>
          <button class="btn small" type="button" :disabled="filteredLogs.length === 0" @click="exportLogs">
            <AppIcon name="download" :size="13" />
            <span>导出</span>
          </button>
          <button class="btn small ghost-danger" type="button" :disabled="logs.length === 0 || clearing" @click="clearLogs">
            <AppIcon name="trash" :size="13" />
            <span>{{ clearing ? '清空中' : '清空' }}</span>
          </button>
        </div>
      </div>

      <div class="logs-toolbar">
        <input v-model="query" class="field logs-search" placeholder="搜索日志关键字、错误码或事件..." />
        <div class="filter-pills inbox-filter-scroll">
          <button :class="['pill-btn', { active: level === 'all' }]" type="button" @click="level = 'all'">全部</button>
          <button :class="['pill-btn', { active: level === 'info' }]" type="button" @click="level = 'info'">信息</button>
          <button :class="['pill-btn', { active: level === 'warn' }]" type="button" @click="level = 'warn'">警告</button>
          <button :class="['pill-btn', { active: level === 'error' }]" type="button" @click="level = 'error'">错误</button>
        </div>
        <UiSelect
          :model-value="deviceId"
          :options="logDeviceOptions"
          size="sm"
          align="right"
          :min-menu-width="240"
          aria-label="日志终端范围"
          trigger-class="logs-scope-select"
          @update:model-value="onManualScopeSelect(String($event))"
        />
        <button v-if="query || deviceId || level !== 'all' || timeWindowOnly" class="btn small" type="button" @click="clearFilters">重置</button>
      </div>

      <div v-if="paused" class="logs-paused-note">已暂停实时滚动（快照 {{ snapshot.length }} 条），新日志仍在后台持续接收。</div>

      <div v-if="filteredLogs.length" class="logs-list">
        <article
          v-for="row in pagedLogs"
          :key="row.id"
          :class="[
            'log-row',
            `level-${normalizeLevel(row.level)}`,
            { 'is-focus-window': Boolean(focusContext) && isInTimeWindow(row.createdAt, NEAR_WINDOW_MS) }
          ]"
        >
          <div class="log-row-meta">
            <time>{{ formatLogTime(row.createdAt) }}</time>
            <span :class="['log-level', `level-${normalizeLevel(row.level)}`]">{{ levelLabel(row.level) }}</span>
            <span v-if="focusContext && isInTimeWindow(row.createdAt, NEAR_WINDOW_MS)" class="log-focus-badge">命令附近</span>
            <span class="log-device" :title="row.deviceId">{{ shortDeviceName(row.deviceName || row.deviceId || '服务端', 20) }}</span>
          </div>
          <pre>{{ row.message }}</pre>
          <button
            class="btn small log-copy"
            type="button"
            :title="copiedId === row.id ? '已复制' : '复制该条日志'"
            @click="copyLog(row)"
          >
            {{ copiedId === row.id ? '✓' : '复制' }}
          </button>
        </article>
      </div>
      <div v-else class="empty empty-compact logs-empty">
        <b>没有匹配的运行日志</b>
        <small v-if="timeWindowOnly">
          该命令前后 5 分钟内暂无日志。
          <button class="link-btn" type="button" @click="timeWindowOnly = false">显示当前范围全部日志</button>
        </small>
        <small v-else>尝试切换为「全部终端」或放宽级别与搜索条件。</small>
      </div>
      <PaginationBar
        v-if="filteredLogs.length > pageSize"
        compact
        :page="page"
        :page-size="pageSize"
        :total="filteredLogs.length"
        @change="page = $event"
        @page-size-change="pageSize = $event"
      />
    </div>
  </section>
</template>
