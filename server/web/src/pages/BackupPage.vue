<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api, UnauthorizedError } from '../api'
import AppIcon from '../components/AppIcon.vue'
import { confirmDialog } from '../composables/useConfirm'
import { useToast } from '../composables/useToast'
import type { BackupSummary } from '../types'
import { formatFullTime } from '../utils/ui'

const emit = defineEmits<{
  restored: []
}>()

const { toastSuccess, toastError } = useToast()

const summary = ref<BackupSummary | null>(null)
const loadingSummary = ref(false)
const exportingJSON = ref(false)
const exportingSQLite = ref(false)
const includeLogs = ref(true)

// Import state
const dragActive = ref(false)
const fileInputRef = ref<HTMLInputElement | null>(null)
const selectedFileName = ref('')
const selectedFileSize = ref(0)
const parsedBundle = ref<Record<string, unknown> | null>(null)
const parseError = ref('')
const importMode = ref<'full' | 'config_only'>('full')
const importing = ref(false)

interface PreviewInfo {
  format: string
  version: number
  exportedAt: string
  includesLogs: boolean
  devices: number
  sms: number
  notifyServices: number
  notifyTargets: number
  routingRules: number
  esimProfiles: number
  esimSubscriptions: number
  vowifiConfigs: number
  logs: number
  audit: number
  mcpEnabled: boolean
}

const importPreview = computed<PreviewInfo | null>(() => {
  const b = parsedBundle.value
  if (!b) return null
  const data = (b.data as Record<string, unknown>) || {}
  const arrLen = (key: string) => (Array.isArray(data[key]) ? (data[key] as unknown[]).length : 0)
  const mcp = (data.mcpSettings as Record<string, unknown>) || {}
  return {
    format: String(b.format || ''),
    version: Number(b.version || 0),
    exportedAt: String(b.exportedAt || ''),
    includesLogs: Boolean(b.includesLogs),
    devices: arrLen('devices'),
    sms: arrLen('sms'),
    notifyServices: arrLen('appriseServices'),
    notifyTargets: arrLen('appriseTargets'),
    routingRules: arrLen('rules'),
    esimProfiles: arrLen('esimProfiles'),
    esimSubscriptions: arrLen('esimSubscriptions'),
    vowifiConfigs: arrLen('vowifiConfigs'),
    logs: arrLen('logs'),
    audit: arrLen('audit'),
    mcpEnabled: Boolean(mcp.enabled)
  }
})

function formatBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return '0 B'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
}

async function loadSummary() {
  loadingSummary.value = true
  try {
    summary.value = await api.get<BackupSummary>('/api/admin/backup/summary')
  } catch (err) {
    if (err instanceof UnauthorizedError) return
    toastError(err instanceof Error ? `读取数据库概览失败：${err.message}` : '读取数据库概览失败')
  } finally {
    loadingSummary.value = false
  }
}

onMounted(() => {
  void loadSummary()
})

function parseFilenameFromHeader(headerValue: string | null, fallback: string): string {
  if (!headerValue) return fallback
  const match = /filename="?([^";]+)"?/i.exec(headerValue)
  return match?.[1] || fallback
}

async function downloadBinary(url: string, fallbackName: string): Promise<string> {
  const res = await fetch(url, { credentials: 'same-origin' })
  if (res.status === 401) {
    window.dispatchEvent(new CustomEvent('smshub:unauthorized'))
    throw new UnauthorizedError('需要验证管理员访问令牌')
  }
  if (!res.ok) {
    const text = await res.text()
    let message = ''
    try {
      const parsed = JSON.parse(text) as { error?: string }
      message = (parsed.error || '').trim()
    } catch {
      message = text.slice(0, 160).trim()
    }
    throw new Error(message || `下载失败 (${res.status})`)
  }
  const blob = await res.blob()
  const filename = parseFilenameFromHeader(res.headers.get('Content-Disposition'), fallbackName)
  const objectUrl = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = objectUrl
  link.download = filename
  document.body.appendChild(link)
  link.click()
  document.body.removeChild(link)
  window.setTimeout(() => URL.revokeObjectURL(objectUrl), 1000)
  return filename
}

async function exportJSON() {
  if (exportingJSON.value) return
  exportingJSON.value = true
  try {
    const url = `/api/admin/backup/export?includeLogs=${includeLogs.value ? 'true' : 'false'}&download=1`
    const filename = await downloadBinary(url, 'smshub-backup.json')
    toastSuccess(`已导出迁移包 ${filename}`)
    await loadSummary()
  } catch (err) {
    if (err instanceof UnauthorizedError) return
    toastError(err instanceof Error ? `导出 JSON 备份失败：${err.message}` : '导出 JSON 备份失败')
  } finally {
    exportingJSON.value = false
  }
}

async function exportSQLite() {
  if (exportingSQLite.value) return
  exportingSQLite.value = true
  try {
    const filename = await downloadBinary('/api/admin/backup/sqlite', 'smshub.db')
    toastSuccess(`已导出单文件数据库快照 ${filename}`)
    await loadSummary()
  } catch (err) {
    if (err instanceof UnauthorizedError) return
    toastError(err instanceof Error ? `导出 SQLite 快照失败：${err.message}` : '导出 SQLite 快照失败')
  } finally {
    exportingSQLite.value = false
  }
}

function triggerFilePick() {
  fileInputRef.value?.click()
}

function clearSelectedFile() {
  selectedFileName.value = ''
  selectedFileSize.value = 0
  parsedBundle.value = null
  parseError.value = ''
  if (fileInputRef.value) fileInputRef.value.value = ''
}

function readFileAsText(file: File): Promise<string> {
  if (typeof file.text === 'function') {
    return file.text()
  }
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '')
    reader.onerror = () => reject(reader.error || new Error('读取文件失败'))
    reader.readAsText(file)
  })
}

async function inspectSelectedFile(file: File) {
  parseError.value = ''
  parsedBundle.value = null
  selectedFileName.value = file.name
  selectedFileSize.value = file.size
  if (file.size > 32 * 1024 * 1024) {
    parseError.value = '备份文件超过 32 MB 限制，请取消勾选日志后重新导出。'
    return
  }
  try {
    const text = await readFileAsText(file)
    const raw = JSON.parse(text) as Record<string, unknown>
    if (raw.format !== 'sms-hub-backup' || !raw.data || typeof raw.data !== 'object') {
      parseError.value = '文件格式不匹配：请选择由 SMS Hub 导出的 smshub-backup-*.json 文件。'
      return
    }
    parsedBundle.value = raw
  } catch (err) {
    parseError.value = err instanceof Error ? `无法解析 JSON 文件：${err.message}` : '无法解析 JSON 文件'
  }
}

function onFileInputChange(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  if (file) void inspectSelectedFile(file)
}

function onDropFile(event: DragEvent) {
  dragActive.value = false
  const file = event.dataTransfer?.files?.[0]
  if (file) void inspectSelectedFile(file)
}

async function executeImport() {
  if (!parsedBundle.value || importing.value) return
  const preview = importPreview.value
  const modeLabel =
    importMode.value === 'full'
      ? '完整迁移（覆盖本机全部短信、配置与日志）'
      : '仅恢复配置（保留本机已有短信与日志）'
  const ok = await confirmDialog({
    title: '确认导入备份并覆盖当前数据',
    message: `即将以「${modeLabel}」方式导入 ${selectedFileName.value}（含 ${preview?.sms ?? 0} 条短信、${preview?.devices ?? 0} 台终端、${preview?.esimProfiles ?? 0} 张 eSIM、${preview?.notifyServices ?? 0} 个通知服务）。确认继续吗？`,
    confirmText: '确认导入',
    danger: true
  })
  if (!ok) return

  importing.value = true
  try {
    const nextSummary = await api.post<BackupSummary>('/api/admin/backup/import', {
      mode: importMode.value,
      bundle: parsedBundle.value
    })
    summary.value = nextSummary
    clearSelectedFile()
    toastSuccess('数据导入成功并已热生效，正在同步最新页面数据')
    emit('restored')
  } catch (err) {
    toastError(err instanceof Error ? `导入备份失败：${err.message}` : '导入备份失败')
  } finally {
    importing.value = false
  }
}
</script>

<template>
  <section class="page backup-page">
    <!-- 1. Compact Current Data Inventory Strip -->
    <div v-if="summary" class="card bento-stat-strip backup-stat-strip">
      <div class="bento-stat-cell" style="cursor: default">
        <div>
          <span class="bento-stat-label">短信与通话</span>
          <b class="bento-stat-val">{{ summary.sms }} <span class="bento-stat-sub">短信 · {{ summary.callRecords }} 通话</span></b>
        </div>
      </div>
      <div class="bento-stat-cell" style="cursor: default">
        <div>
          <span class="bento-stat-label">终端与 eSIM</span>
          <b class="bento-stat-val">{{ summary.devices }} <span class="bento-stat-sub">终端 · {{ summary.esimProfiles }} 卡 · {{ summary.esimSubscriptions }} 保活</span></b>
        </div>
      </div>
      <div class="bento-stat-cell" style="cursor: default">
        <div>
          <span class="bento-stat-label">通知与联动</span>
          <b class="bento-stat-val">{{ summary.notifyServices }}/{{ summary.notifyTargets }} <span class="bento-stat-sub">服务/渠道 · {{ summary.routingRules }} 规则</span></b>
        </div>
      </div>
      <div class="bento-stat-cell" style="cursor: default">
        <div>
          <span class="bento-stat-label">数据库体积</span>
          <b class="bento-stat-val">{{ formatBytes(summary.dbSizeBytes) }} <span class="bento-stat-sub">v{{ summary.schemaVersion ?? 2 }}</span></b>
        </div>
        <button class="icon-btn" type="button" :disabled="loadingSummary" title="刷新统计" aria-label="刷新统计" @click="loadSummary">
          <AppIcon name="refresh" :size="14" :class="{ 'is-spinning': loadingSummary }" />
        </button>
      </div>
    </div>

    <!-- 2. Balanced Two-Column Action Cards: Export vs Import -->
    <div class="grid backup-grid top-gap">
      <!-- Left: Export Backup -->
      <section class="card backup-panel">
        <div class="card-head">
          <div class="backup-card-title">
            <span class="backup-step-tag">导出</span>
            <div>
              <b>导出当前备份</b>
              <small>包含短信、终端、eSIM/保活、VoWiFi、Hermes 与 MCP 凭据</small>
            </div>
          </div>
        </div>

        <div class="backup-panel-body">
          <!-- Export Option 1: JSON Bundle -->
          <div class="backup-export-item is-primary">
            <div class="backup-export-main">
              <div class="backup-export-head">
                <b>JSON 迁移包</b>
                <span class="status info">推荐</span>
              </div>
              <small>跨 Windows / Linux / Docker 通用，可在新电脑网页右侧直接热导入。</small>
              <label class="backup-inline-toggle">
                <input v-model="includeLogs" type="checkbox" />
                <span>包含运行日志与操作审计（取消可减小体积）</span>
              </label>
            </div>
            <button class="btn primary small backup-export-btn" type="button" :disabled="exportingJSON" @click="exportJSON">
              <AppIcon name="download" :size="14" />
              <span>{{ exportingJSON ? '导出中...' : '导出 JSON' }}</span>
            </button>
          </div>

          <!-- Export Option 2: SQLite Snapshot -->
          <div class="backup-export-item">
            <div class="backup-export-main">
              <div class="backup-export-head">
                <b>SQLite 单文件快照（.db）</b>
              </div>
              <small>通过 <code>VACUUM INTO</code> 生成完整单库文件，可直接替换 <code>server/data/smshub.db</code>。</small>
            </div>
            <button class="btn small backup-export-btn" type="button" :disabled="exportingSQLite" @click="exportSQLite">
              <AppIcon name="database" :size="14" />
              <span>{{ exportingSQLite ? '生成中...' : '导出 .db' }}</span>
            </button>
          </div>
        </div>

        <div class="backup-card-foot">
          <span class="backup-security-note">
            <AppIcon name="shield" :size="13" />
            <span>备份含明文通知密钥与 MCP Token，请勿上传公开网盘，迁移后建议删除临时文件。</span>
          </span>
        </div>
      </section>

      <!-- Right: Import & Restore -->
      <section class="card backup-panel">
        <div class="card-head">
          <div class="backup-card-title">
            <span class="backup-step-tag is-restore">导入</span>
            <div>
              <b>导入恢复（热生效）</b>
              <small>本地预检清单后再以单事务原子写入，无需重启服务</small>
            </div>
          </div>
        </div>

        <div class="backup-panel-body">
          <input ref="fileInputRef" type="file" accept=".json,application/json" style="display: none" @change="onFileInputChange">

          <!-- Step 1: File Picker / Selected File Pill -->
          <div
            v-if="!selectedFileName"
            :class="['backup-dropzone', { 'is-drag': dragActive }]"
            role="button"
            tabindex="0"
            @click="triggerFilePick"
            @keydown.enter="triggerFilePick"
            @dragover.prevent="dragActive = true"
            @dragleave.prevent="dragActive = false"
            @drop.prevent="onDropFile"
          >
            <AppIcon name="download" :size="18" class="muted" />
            <div>
              <b>选择或拖拽 smshub-backup-*.json</b>
              <small>最大 32 MB · 先在本地预检内容清单，确认后才写入</small>
            </div>
          </div>

          <div v-else :class="['backup-file-chip', { 'is-valid': Boolean(parsedBundle), 'is-error': Boolean(parseError) }]">
            <div style="min-width: 0">
              <b class="truncate-line">{{ selectedFileName }}</b>
              <small>
                {{ formatBytes(selectedFileSize) }}
                <template v-if="importPreview"> · v{{ importPreview.version }} · 导出于 {{ formatFullTime(importPreview.exportedAt) }}</template>
              </small>
            </div>
            <div class="toolbar" style="gap: 6px">
              <button class="btn small" type="button" :disabled="importing" @click="triggerFilePick">换文件</button>
              <button class="btn small" type="button" :disabled="importing" @click="clearSelectedFile">移除</button>
            </div>
          </div>

          <div v-if="parseError" class="alert danger" style="margin: 0">{{ parseError }}</div>

          <!-- Step 2: Local Inspection Preview (only when valid file loaded) -->
          <div v-if="importPreview" class="backup-preview-grid">
            <div><span>短信</span><b>{{ importPreview.sms }}</b></div>
            <div><span>终端</span><b>{{ importPreview.devices }}</b></div>
            <div><span>eSIM 卡</span><b>{{ importPreview.esimProfiles }}</b></div>
            <div><span>保活策略</span><b>{{ importPreview.esimSubscriptions }}</b></div>
            <div><span>通知服务/渠道</span><b>{{ importPreview.notifyServices }} / {{ importPreview.notifyTargets }}</b></div>
            <div><span>MCP 凭据</span><b>{{ importPreview.mcpEnabled ? '已启用' : '未启用' }}</b></div>
          </div>

          <!-- Step 3: Recovery Mode Selector (Compact 2-Col Radio Cards) -->
          <div class="backup-mode-block">
            <span class="backup-section-label">恢复模式</span>
            <div class="backup-mode-grid">
              <label :class="['backup-mode-card', { active: importMode === 'full' }]">
                <input v-model="importMode" type="radio" value="full">
                <div>
                  <b>完整迁移（推荐）</b>
                  <small>覆盖恢复全部短信、配置、终端与日志</small>
                </div>
              </label>
              <label :class="['backup-mode-card', { active: importMode === 'config_only' }]">
                <input v-model="importMode" type="radio" value="config_only">
                <div>
                  <b>仅恢复配置与台账</b>
                  <small>保留本机短信与日志，仅同步配置</small>
                </div>
              </label>
            </div>
          </div>
        </div>

        <div class="backup-card-foot backup-import-foot">
          <small class="muted">{{ parsedBundle ? '预检通过，确认后将覆盖写入当前实例' : '请先在上方选择有效的 JSON 迁移包' }}</small>
          <button class="btn primary small" type="button" :disabled="!parsedBundle || importing" @click="executeImport">
            {{ importing ? '正在写入...' : '确认导入并生效' }}
          </button>
        </div>
      </section>
    </div>

    <!-- 3. Collapsible 3-Step Migration Checklist (Out of the way until needed) -->
    <details class="card collapsible-card top-gap">
      <summary class="card-head compact-head collapsible-summary">
        <div>
          <b>跨机迁移 3 步检查清单</b>
          <small>旧机导出 → 新机热导入 → 接入 USB 桥并核对 Hermes IP（点击展开）</small>
        </div>
        <span class="status gray">迁移指南 ▾</span>
      </summary>
      <div class="backup-steps-grid">
        <div class="backup-step">
          <span class="backup-step-num">1</span>
          <div>
            <b>在旧电脑导出</b>
            <small>下载 JSON 迁移包（或停服后下载 <code>.db</code>）。如需迁移 eSIM 下载能力，一并拷贝 <code>server/tools/lpac/</code>。</small>
          </div>
        </div>
        <div class="backup-step">
          <span class="backup-step-num">2</span>
          <div>
            <b>在新电脑热导入</b>
            <small>启动新机 SMS Hub 后上传 JSON 并选「完整迁移」；原有终端先显示离线属正常保护机制。</small>
          </div>
        </div>
        <div class="backup-step">
          <span class="backup-step-num">3</span>
          <div>
            <b>接桥与核对 Hermes IP</b>
            <small>插上 ESP32-C3 USB 线后原卡槽按 <code>DeviceID</code> 自动认领上线；如启用 MCP，仅需更新 Hermes 的 <code>url</code> IP（Token 无需重换）。</small>
          </div>
        </div>
      </div>
    </details>
  </section>
</template>
