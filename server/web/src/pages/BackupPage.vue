<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api } from '../api'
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
    throw new Error('需要验证管理员访问令牌')
  }
  if (!res.ok) {
    const text = await res.text()
    try {
      const parsed = JSON.parse(text) as { error?: string }
      throw new Error(parsed.error || `下载失败 (${res.status})`)
    } catch {
      throw new Error(text.slice(0, 160) || `下载失败 (${res.status})`)
    }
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
  URL.revokeObjectURL(objectUrl)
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
    const text = await file.text()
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
  const modeLabel = importMode.value === 'full' ? '完整迁移（覆盖本机全部短信、配置与日志）' : '仅恢复配置（保留本机已有短信与日志）'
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
    <div class="page-head">
      <div>
        <h1>数据备份与跨机迁移</h1>
        <p>一键导出完整 JSON 迁移包或无 WAL 残留的 SQLite 单文件快照；在新电脑网页上传 JSON 即可原子热恢复，无需停机或重启。</p>
      </div>
      <div class="toolbar">
        <button class="btn small" type="button" :disabled="loadingSummary" @click="loadSummary">
          {{ loadingSummary ? '刷新中...' : '刷新统计' }}
        </button>
      </div>
    </div>

    <!-- Live Inventory Strip -->
    <div v-if="summary" class="grid cols-4 backup-metrics">
      <div class="card metric">
        <span>短信与通话</span>
        <b>{{ summary.sms }} <small class="metric-denom">条短信</small></b>
        <small>通话记录 {{ summary.callRecords }} 条</small>
      </div>
      <div class="card metric">
        <span>终端与 eSIM 台账</span>
        <b>{{ summary.devices }} <small class="metric-denom">终端</small></b>
        <small>{{ summary.esimProfiles }} 个 Profile · {{ summary.esimSubscriptions }} 条保活计划</small>
      </div>
      <div class="card metric">
        <span>通知与 MCP 联动</span>
        <b>{{ summary.notifyServices }} / {{ summary.notifyTargets }}</b>
        <small>{{ summary.routingRules }} 条路由规则 · MCP {{ summary.mcpEnabled ? (summary.mcpAllowWrite ? '读写开启' : '只读开启') : '未开启' }}</small>
      </div>
      <div class="card metric">
        <span>数据库体积</span>
        <b>{{ formatBytes(summary.dbSizeBytes) }}</b>
        <small>日志 {{ summary.logs }} · 审计 {{ summary.audit }} · 命令 {{ summary.commands }}</small>
      </div>
    </div>

    <div class="grid backup-grid top-gap">
      <!-- Export Panel -->
      <section class="card backup-panel">
        <div class="card-head">
          <div>
            <b>导出备份（在旧电脑操作）</b>
            <small>包含短信、终端名称、eSIM/保活、VoWiFi、Hermes 密钥与 MCP Token</small>
          </div>
          <span class="status info">Schema v{{ summary?.schemaVersion ?? 2 }}</span>
        </div>

        <div class="backup-panel-body">
          <label class="checkbox-row">
            <input v-model="includeLogs" type="checkbox">
            <span>导出 JSON 时包含运行日志、命令历史与审计记录</span>
          </label>

          <div class="backup-actions-col">
            <button class="btn primary" type="button" :disabled="exportingJSON" @click="exportJSON">
              {{ exportingJSON ? '正在打包导出...' : '下载 JSON 迁移包（推荐一键导入）' }}
            </button>
            <button class="btn" type="button" :disabled="exportingSQLite" @click="exportSQLite">
              {{ exportingSQLite ? '正在生成快照...' : '下载 SQLite 单文件快照（.db）' }}
            </button>
          </div>

          <div class="backup-note-box">
            <b>两种方式怎么选？</b>
            <ul>
              <li><b>JSON 迁移包</b>：跨 Windows / Linux / Docker 通用，在新电脑网页右侧上传即可立即生效，支持选择“完整迁移”或“仅恢复配置”。</li>
              <li><b>SQLite 单文件（.db）</b>：通过 <code>VACUUM INTO</code> 生成无 WAL 残留的完整数据库文件，可直接覆盖放到新电脑的 <code>server/data/smshub.db</code> 后启动服务。</li>
            </ul>
          </div>

          <div class="alert warn">
            安全提醒：导出的备份文件包含明文通知密钥（如 Hermes Secret）与 MCP 访问令牌，请勿上传至公开网盘，迁移完成后建议删除临时传输副本。
          </div>
        </div>
      </section>

      <!-- Import Panel -->
      <section class="card backup-panel">
        <div class="card-head">
          <div>
            <b>导入恢复（在新电脑操作）</b>
            <small>单事务原子写入 SQLite 与内存，导入完成后自动热生效</small>
          </div>
          <span class="status ok">免重启热恢复</span>
        </div>

        <div class="backup-panel-body">
          <input ref="fileInputRef" type="file" accept=".json,application/json" style="display: none" @change="onFileInputChange">
          <div
            :class="['backup-dropzone', { 'is-drag': dragActive, 'has-file': Boolean(parsedBundle) }]"
            role="button"
            tabindex="0"
            @click="triggerFilePick"
            @keydown.enter="triggerFilePick"
            @dragover.prevent="dragActive = true"
            @dragleave.prevent="dragActive = false"
            @drop.prevent="onDropFile"
          >
            <template v-if="selectedFileName">
              <b>{{ selectedFileName }}</b>
              <small>{{ formatBytes(selectedFileSize) }} · 点击可重新选择文件</small>
            </template>
            <template v-else>
              <b>点击选择或将 smshub-backup-*.json 拖拽到此处</b>
              <small>最大支持 32 MB，选定后先在本地预览内容清单，确认后才执行写入</small>
            </template>
          </div>

          <div v-if="parseError" class="alert danger">{{ parseError }}</div>

          <div v-if="importPreview" class="backup-preview-box">
            <div class="backup-preview-head">
              <b>备份包预检通过（v{{ importPreview.version }}）</b>
              <small>导出于 {{ formatFullTime(importPreview.exportedAt) }}</small>
            </div>
            <div class="backup-preview-grid">
              <div><span>短信</span><b>{{ importPreview.sms }}</b></div>
              <div><span>终端</span><b>{{ importPreview.devices }}</b></div>
              <div><span>eSIM Profile</span><b>{{ importPreview.esimProfiles }}</b></div>
              <div><span>保活计划</span><b>{{ importPreview.esimSubscriptions }}</b></div>
              <div><span>通知服务/渠道</span><b>{{ importPreview.notifyServices }} / {{ importPreview.notifyTargets }}</b></div>
              <div><span>MCP 控制</span><b>{{ importPreview.mcpEnabled ? '已启用（含 Token）' : '未启用' }}</b></div>
            </div>
          </div>

          <div class="backup-mode-group">
            <label class="backup-mode-option">
              <input v-model="importMode" type="radio" value="full">
              <div>
                <b>完整迁移（推荐）</b>
                <small>恢复全部短信、终端、eSIM、保活、通知、VoWiFi、MCP、通话与日志（覆盖本机现有数据）</small>
              </div>
            </label>
            <label class="backup-mode-option">
              <input v-model="importMode" type="radio" value="config_only">
              <div>
                <b>仅恢复配置与台账</b>
                <small>仅恢复终端、eSIM、保活、通知、VoWiFi 与 MCP 配置，保留本机已有历史短信与日志</small>
              </div>
            </label>
          </div>

          <div class="toolbar" style="justify-content: flex-end">
            <button v-if="selectedFileName" class="btn" type="button" :disabled="importing" @click="clearSelectedFile">清空</button>
            <button class="btn primary" type="button" :disabled="!parsedBundle || importing" @click="executeImport">
              {{ importing ? '正在原子写入...' : '确认导入并立即生效' }}
            </button>
          </div>
        </div>
      </section>
    </div>

    <!-- 3-Step Migration Guide -->
    <section class="card top-gap">
      <div class="card-head">
        <div><b>迁移到另一台电脑的 3 步检查清单</b><small>确保硬件串口、短信历史与 Hermes 双向控制无缝衔接</small></div>
      </div>
      <div class="backup-steps-grid">
        <div class="backup-step">
          <span class="status info">第 1 步</span>
          <b>在当前旧电脑导出</b>
          <small>点击上方「下载 JSON 迁移包」（或在停止旧服务后直接下载 <code>.db</code> 快照）。如需同时迁移 eSIM 下载能力，记得一并拷贝 <code>server/tools/lpac/</code>。</small>
        </div>
        <div class="backup-step">
          <span class="status info">第 2 步</span>
          <b>在新电脑启动并一键导入</b>
          <small>在新电脑启动 SMS Hub 后，进入本页上传 JSON 并选择「完整迁移」；原有设备会先显示离线，属于正常保护机制。</small>
        </div>
        <div class="backup-step">
          <span class="status info">第 3 步</span>
          <b>接入 USB 桥并核对 Hermes IP</b>
          <small>插上 ESP32-C3 USB 线后原有卡槽自动按 <code>DeviceID</code> 认领上线；若使用 Hermes MCP 反向控制，把 Hermes 电脑 <code>config.yaml</code> 中的 <code>mcp_servers.smshub.url</code> 改为新电脑局域网 IP（Token 已原样迁移，无需重换）。</small>
        </div>
      </div>
    </section>
  </section>
</template>
