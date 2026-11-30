<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api } from '../api'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import { confirmDialog } from '../composables/useConfirm'
import { useToast } from '../composables/useToast'
import type { Device, LogEntry } from '../types'
import { copyText, formatFullTime, shortDeviceName, sortDevices } from '../utils/ui'

const props = defineProps<{
  logs: LogEntry[]
  devices: Device[]
}>()

const emit = defineEmits<{
  clear: []
}>()

const { toastSuccess, toastError } = useToast()

const query = ref('')
const deviceId = ref('')
const level = ref('all')
const paused = ref(false)
const snapshot = ref<LogEntry[]>([])
const page = ref(1)
const pageSize = ref(20)
const copiedId = ref('')
const clearing = ref(false)

const sortedDevices = computed(() => sortDevices(props.devices))
const sourceLogs = computed(() => (paused.value ? snapshot.value : props.logs))
const levels = computed(() => Array.from(new Set(props.logs.map((row) => normalizeLevel(row.level))).values()).sort())
const filteredLogs = computed(() => {
  const keyword = query.value.trim().toLowerCase()
  return sourceLogs.value.filter((row) => {
    const matchesDevice = !deviceId.value || row.deviceId === deviceId.value
    const matchesLevel = level.value === 'all' || normalizeLevel(row.level) === level.value
    const matchesQuery = !keyword || `${row.deviceName} ${row.deviceId} ${row.level} ${row.message}`.toLowerCase().includes(keyword)
    return matchesDevice && matchesLevel && matchesQuery
  })
})
const errorCount = computed(() => props.logs.filter((row) => ['error', 'fatal'].includes(normalizeLevel(row.level))).length)
const warningCount = computed(() => props.logs.filter((row) => normalizeLevel(row.level) === 'warn').length)
const totalPages = computed(() => Math.max(1, Math.ceil(filteredLogs.value.length / pageSize.value)))
const pagedLogs = computed(() => {
  const currentPage = Math.min(page.value, totalPages.value)
  const start = (currentPage - 1) * pageSize.value
  return filteredLogs.value.slice(start, start + pageSize.value)
})

watch([query, deviceId, level, pageSize], () => {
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

const formatLogTime = formatFullTime

async function copyLog(row: LogEntry) {
  if (!(await copyText(`${formatLogTime(row.createdAt)} [${row.level}] [${row.deviceName}] ${row.message}`))) return
  copiedId.value = row.id
  toastSuccess('已复制该条运行日志')
  window.setTimeout(() => {
    if (copiedId.value === row.id) copiedId.value = ''
  }, 1500)
}

function exportLogs() {
  const lines = filteredLogs.value.map(
    (row) => `${formatLogTime(row.createdAt)} [${row.level.toUpperCase()}] [${row.deviceName}] ${row.message}`
  )
  const blob = new Blob([lines.join('\n')], { type: 'text/plain;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = 'sms-hub-logs.txt'
  link.click()
  URL.revokeObjectURL(url)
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
  deviceId.value = ''
  level.value = 'all'
}
</script>

<template>
  <section class="page logs-page">
    <div class="page-head">
      <div>
        <div class="page-title-with-pills">
          <h1>实时运行日志</h1>
          <span class="status gray">共 {{ logs.length }} 条</span>
          <span v-if="warningCount > 0" class="status warn">警告 {{ warningCount }}</span>
          <span v-if="errorCount > 0" class="status danger">错误 {{ errorCount }}</span>
        </div>
        <p>基于 WebSocket 实时流追踪 USB 桥接串口握手、AT 会话、LPA 下载与 VoWiFi 事件。</p>
      </div>
      <div class="toolbar">
        <button class="btn" type="button" @click="paused = !paused">{{ paused ? '恢复实时流' : '暂停滚动' }}</button>
        <button class="btn" type="button" :disabled="filteredLogs.length === 0" @click="exportLogs">
          <AppIcon name="download" :size="14" />
          <span>导出 TXT</span>
        </button>
        <button class="btn ghost-danger" type="button" :disabled="logs.length === 0 || clearing" @click="clearLogs">
          <AppIcon name="trash" :size="14" />
          <span>{{ clearing ? '清空中...' : '清空日志' }}</span>
        </button>
      </div>
    </div>

    <div class="card logs-workspace">
      <div class="logs-toolbar">
        <input v-model="query" class="field logs-search" placeholder="搜索日志关键字、错误码或事件..." />
        <select v-model="deviceId" class="select">
          <option value="">全部终端来源</option>
          <option v-for="device in sortedDevices" :key="device.id" :value="device.id">
            {{ shortDeviceName(device.name, 20) }}
          </option>
        </select>
        <select v-model="level" class="select">
          <option value="all">全部级别</option>
          <option v-for="item in levels" :key="item" :value="item">{{ levelLabel(item) }}</option>
        </select>
        <button v-if="query || deviceId || level !== 'all'" class="btn" type="button" @click="clearFilters">重置</button>
        <span class="logs-result-count">命中 {{ filteredLogs.length }} 条</span>
      </div>

      <div v-if="paused" class="logs-paused-note">已暂停实时滚动（快照 {{ snapshot.length }} 条），新日志仍在后台持续接收。</div>

      <div v-if="filteredLogs.length" class="logs-list">
        <article v-for="row in pagedLogs" :key="row.id" :class="['log-row', `level-${normalizeLevel(row.level)}`]">
          <div class="log-row-meta">
            <time>{{ formatLogTime(row.createdAt) }}</time>
            <span :class="['log-level', `level-${normalizeLevel(row.level)}`]">{{ levelLabel(row.level) }}</span>
            <span class="log-device" :title="row.deviceId">{{ shortDeviceName(row.deviceName || row.deviceId || '服务端', 22) }}</span>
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
      <div v-else class="empty logs-empty"><b>没有匹配的运行日志</b><small>尝试放宽级别或清空搜索条件。</small></div>
      <PaginationBar
        v-if="filteredLogs.length > pageSize"
        :page="page"
        :page-size="pageSize"
        :total="filteredLogs.length"
        @change="page = $event"
        @page-size-change="pageSize = $event"
      />
    </div>
  </section>
</template>
