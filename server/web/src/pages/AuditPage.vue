<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import UiSelect, { type UiSelectOption } from '../components/UiSelect.vue'
import { useToast } from '../composables/useToast'
import type { AuditLog, Device, DeviceCommand, EsimProfile, TroubleshootingContext } from '../types'
import { auditMatchesDeviceScope, copyText, displayDeviceName, formatDeviceSlotLabel, formatFullTime, sanitizeCsvCell, shortDeviceName, shortSlotTitle, statusClass } from '../utils/ui'

const props = defineProps<{
  audit: AuditLog[]
  commands?: DeviceCommand[]
  devices?: Device[]
  profiles?: EsimProfile[]
  focusContext?: TroubleshootingContext | null
}>()

const query = defineModel<string>('query', { required: true })
const deviceFilter = defineModel<string>('deviceId', { default: 'all' })

const emit = defineEmits<{
  clearContext: []
  returnToCommand: [ctx: TroubleshootingContext]
  inspectLogs: [ctx: TroubleshootingContext]
  switchLogs: []
}>()

const { toastSuccess } = useToast()

const result = ref('all')
const actionGroup = ref('all')
const selectedId = ref('')
const mobileDetailOpen = ref(false)
const page = ref(1)
const pageSize = ref(10)
const copied = ref(false)

function selectAuditRow(row: AuditLog) {
  selectedId.value = row.id
  mobileDetailOpen.value = true
}

const deviceById = computed(() => {
  const map = new Map<string, Device>()
  for (const dev of props.devices || []) map.set(dev.id, dev)
  return map
})

const activeScopeLabel = computed(() => {
  if (!deviceFilter.value || deviceFilter.value === 'all') return '全部终端'
  const dev = deviceById.value.get(deviceFilter.value)
  return dev ? shortSlotTitle(dev) : shortDeviceName(deviceFilter.value, 22)
})

const actionGroupOptions: UiSelectOption[] = [
  { value: 'all', label: '全部模块' },
  { value: 'sms', label: '短信收发' },
  { value: 'esim', label: 'eSIM 与保号' },
  { value: 'distribution', label: '消息分发' },
  { value: 'device', label: '终端与通信' },
  { value: 'system', label: '系统运维' }
]

const resultFilterOptions: UiSelectOption[] = [
  { value: 'all', label: '全部状态' },
  { value: 'success', label: '成功', dot: 'ok' },
  { value: 'pending', label: '排队 / 执行中', dot: 'warn' },
  { value: 'failed', label: '失败或超时', dot: 'danger' }
]

function cleanParameterSummary(raw?: string): string {
  if (!raw) return '无附加参数'
  const cleaned = raw
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line && line !== '-')
    .join('\n')
  return cleaned || '无附加参数'
}

const scopedAudit = computed(() =>
  props.audit.filter((row) => auditMatchesDeviceScope(row, deviceFilter.value, props.devices, props.commands))
)

// P1: Include commandId & audit id in search so jumping from a diagnostic command locates the exact audit row
const filteredAudit = computed(() => {
  const keyword = query.value.trim().toLowerCase()
  return scopedAudit.value.filter((row) => {
    const matchesQuery =
      !keyword ||
      `${row.id} ${row.commandId || ''} ${row.actor} ${row.deviceName} ${row.action} ${actionLabel(row.action)} ${row.parameterSummary} ${row.result}`
        .toLowerCase()
        .includes(keyword)
    const matchesResult = result.value === 'all' || resultGroup(row.result) === result.value
    const matchesGroup = actionGroup.value === 'all' || classifyAction(row.action) === actionGroup.value
    return matchesQuery && matchesResult && matchesGroup
  })
})

const totalPages = computed(() => Math.max(1, Math.ceil(filteredAudit.value.length / pageSize.value)))
const pagedAudit = computed(() => {
  const currentPage = Math.min(page.value, totalPages.value)
  const start = (currentPage - 1) * pageSize.value
  return filteredAudit.value.slice(start, start + pageSize.value)
})

const selectedAudit = computed(() => pagedAudit.value.find((row) => row.id === selectedId.value) || pagedAudit.value[0] || null)
const selectedLinkedCommand = computed<DeviceCommand | null>(() => {
  if (!selectedAudit.value?.commandId || !props.commands) return null
  return props.commands.find((cmd) => cmd.id === selectedAudit.value?.commandId) || null
})
const selectedCommandResult = computed(() => selectedLinkedCommand.value?.result || '')
const pendingCount = computed(() => scopedAudit.value.filter((row) => ['pending', 'running', 'claimed'].includes(row.result)).length)
const failureCount = computed(() => scopedAudit.value.filter((row) => ['failed', 'error', 'timed_out'].includes(row.result)).length)

watch([query, deviceFilter, result, actionGroup, pageSize], () => {
  page.value = 1
})

watch(totalPages, (value) => {
  if (page.value > value) page.value = value
})

watch(
  [pagedAudit, page],
  ([rows]) => {
    if (!rows.some((row) => row.id === selectedId.value)) selectedId.value = rows[0]?.id || ''
  },
  { immediate: true }
)

function classifyAction(action: string) {
  const value = action.toLowerCase()
  if (value.includes('sms')) return 'sms'
  if (value.includes('esim') || value.includes('profile') || value.includes('subscription')) return 'esim'
  if (value.includes('apprise') || value.includes('routing') || value.includes('notify') || value.includes('openilink')) return 'distribution'
  if (value.includes('at_') || value.includes('modem') || value.includes('ping') || value.includes('query_') || value.includes('device') || value.includes('call') || value.includes('vowifi') || value.includes('ussd')) return 'device'
  return 'system'
}

function actionGroupLabel(group: string) {
  const labels: Record<string, string> = {
    sms: '短信收发',
    esim: 'eSIM 与保号',
    distribution: '消息分发',
    device: '终端与通信',
    system: '系统运维'
  }
  return labels[group] || group
}

function actionLabel(action: string) {
  const labels: Record<string, string> = {
    send_sms: '发送外发短信',
    delete_sms: '删除短信记录',
    esim_download_profile: '下载 eSIM Profile',
    esim_enable_profile: '启用 eSIM Profile',
    esim_disable_profile: '停用 eSIM Profile',
    esim_delete_profile: '删除 eSIM Profile',
    esim_refresh_profiles: '同步 eSIM Profile',
    update_esim_profile: '更新号码与 SMSC',
    create_esim_subscription: '新增保号策略',
    update_esim_subscription: '更新保号策略',
    delete_esim_subscription: '删除保号策略',
    create_apprise_service: '新增通知服务',
    update_apprise_service: '更新通知服务',
    delete_apprise_service: '删除通知服务',
    test_apprise_service: '测试通知服务',
    create_apprise_target: '新增通知渠道',
    update_apprise_target: '更新通知渠道',
    delete_apprise_target: '删除通知渠道',
    notify_test: '发送测试通知',
    sync_openilink_tools: '同步 OpeniLink 工具',
    create_routing_rule: '新增路由规则',
    update_routing_rule: '更新路由规则',
    delete_routing_rule: '删除路由规则',
    at_command: '执行 AT 指令',
    query_signal: '查询蜂窝信号',
    query_sim: '查询 SIM 与 SMSC',
    query_network: '查询网络状态',
    query_status: '全量状态刷新',
    modem_hardreset: '模组硬重启',
    modem_poweroff: '槽位关机断电',
    modem_poweron: '槽位上电开机',
    modem_airplane_toggle: '切换飞行模式',
    ping: '模组网络 Ping',
    data_keepalive: '蜂窝流量保活',
    rename_device: '修改终端名称',
    update_device: '修改终端信息',
    delete_device: '移除离线终端',
    rescan_bridges: '重扫 USB 串口',
    clear_logs: '清空运行日志',
    dial_call: '发起语音呼叫',
    answer_call: '接听语音来电',
    hangup_call: '挂断语音通话',
    update_vowifi_config: '更新 VoWiFi 配置',
    connect_vowifi: '连接 Wi-Fi Calling',
    disconnect_vowifi: '断开 Wi-Fi Calling',
    send_ussd: '发送 USSD 指令',
    export_backup: '导出 JSON 备份',
    import_backup: '热导入备份数据',
    export_sqlite_snapshot: '导出 SQLite 数据库快照',
    update_mcp_settings: '更新 MCP 反向控制配置',
    rotate_mcp_token: '轮换 MCP 访问密钥'
  }
  return labels[action] || action.replaceAll('_', ' ')
}

function resultGroup(value: string) {
  if (['success', 'succeeded', 'completed'].includes(value)) return 'success'
  if (['pending', 'running', 'claimed'].includes(value)) return 'pending'
  if (['failed', 'error', 'timed_out'].includes(value)) return 'failed'
  return value
}

function resultLabel(value: string) {
  const labels: Record<string, string> = {
    success: '成功',
    succeeded: '成功',
    completed: '完成',
    pending: '排队中',
    running: '执行中',
    claimed: '执行中',
    failed: '失败',
    error: '失败',
    timed_out: '超时'
  }
  return labels[value] || value
}

const formatAuditTime = formatFullTime

function buildAuditReturnContext(row: AuditLog): TroubleshootingContext | null {
  if (!row.commandId) return null
  const linked = props.commands?.find((c) => c.id === row.commandId)
  const dev = linked && props.devices ? props.devices.find((d) => d.id === linked.deviceId) : null
  const deviceId = linked?.deviceId || props.focusContext?.deviceId || ''
  if (!deviceId) return null
  return {
    commandId: row.commandId,
    deviceId,
    deviceLabel: formatDeviceSlotLabel(dev, row.deviceName, deviceId),
    commandLabel: actionLabel(row.action),
    status: linked?.status || row.result,
    createdAt: linked?.createdAt || row.createdAt
  }
}

function jumpBackFromSelectedAudit() {
  if (!selectedAudit.value) return
  const ctx = buildAuditReturnContext(selectedAudit.value) || props.focusContext
  if (ctx) emit('returnToCommand', ctx)
}

function clearFilters() {
  query.value = ''
  deviceFilter.value = 'all'
  result.value = 'all'
  actionGroup.value = 'all'
}

async function copySelected() {
  if (!selectedAudit.value) return
  const row = selectedAudit.value
  const ok = await copyText(
    [
      `时间: ${formatAuditTime(row.createdAt)}`,
      `操作者: ${row.actor}`,
      `终端: ${row.deviceName}`,
      `动作: ${actionLabel(row.action)} (${row.action})`,
      `命令 ID: ${row.commandId || '-'}`,
      `参数: ${row.parameterSummary}`,
      `结果: ${resultLabel(row.result)} (${row.result})`,
      `审计 ID: ${row.id}`
    ].join('\n')
  )
  if (!ok) return
  copied.value = true
  toastSuccess('已复制审计记录详情')
  window.setTimeout(() => {
    copied.value = false
  }, 1500)
}

function exportAudit() {
  const headers = ['id', 'commandId', 'createdAt', 'actor', 'deviceName', 'action', 'parameterSummary', 'result']
  const rows = filteredAudit.value.map((row) => [
    row.id,
    row.commandId || '',
    row.createdAt,
    row.actor,
    row.deviceName,
    row.action,
    row.parameterSummary,
    row.result
  ])
  const csv = [headers, ...rows].map((row) => row.map((cell) => sanitizeCsvCell(cell)).join(',')).join('\n')
  const blob = new Blob(['\ufeff', csv], { type: 'text/csv;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = 'sms-hub-audit.csv'
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}
</script>

<template>
  <section class="page audit-page">
    <!-- Compact Troubleshooting Return Context Ribbon -->
    <div v-if="focusContext" class="card troubleshoot-context-bar">
      <div class="troubleshoot-context-info">
        <div class="troubleshoot-context-title">
          <span :class="['status', statusClass(focusContext.status)]">{{ resultLabel(focusContext.status) }}</span>
          <b>{{ focusContext.deviceLabel }} · {{ focusContext.commandLabel }}</b>
          <code class="mono tools-command-id-chip">{{ focusContext.commandId }}</code>
        </div>
        <small class="mono">按命令 ID 定位 · {{ formatAuditTime(focusContext.createdAt) }}</small>
      </div>
      <div class="toolbar troubleshoot-context-actions">
        <button class="btn small" type="button" @click="emit('inspectLogs', focusContext)">
          查看日志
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

    <!-- Single Compact Filter & Scope Bar -->
    <div :class="['card audit-filter-bar', { 'top-gap': Boolean(focusContext) }]">
      <div class="view-mode-pills" role="group" aria-label="日志与审计切换">
        <button class="pill-btn" type="button" @click="emit('switchLogs')">运行日志</button>
        <button class="pill-btn active" type="button">操作审计</button>
      </div>
      <input v-model="query" class="field audit-search" placeholder="搜索命令 ID、动作、终端、参数或结果..." />
      <UiSelect v-model="actionGroup" :options="actionGroupOptions" size="sm" aria-label="按模块筛选审计" />
      <UiSelect v-model="result" :options="resultFilterOptions" size="sm" aria-label="按状态筛选审计" />
      <button v-if="query || deviceFilter !== 'all' || result !== 'all' || actionGroup !== 'all'" class="btn small" type="button" @click="clearFilters">
        重置
      </button>
      <div class="toolbar audit-bar-right">
        <span :class="['status', deviceFilter !== 'all' ? 'info' : 'gray']">{{ activeScopeLabel }}</span>
        <button v-if="deviceFilter !== 'all'" class="link-btn" type="button" @click="deviceFilter = 'all'">看全部</button>
        <span class="logs-stat-text">命中 {{ filteredAudit.length }}/{{ scopedAudit.length }}</span>
        <span v-if="failureCount > 0" class="status danger">{{ failureCount }} 异常</span>
        <button class="btn small" type="button" :disabled="filteredAudit.length === 0" @click="exportAudit">
          <AppIcon name="download" :size="13" />
          <span>CSV</span>
        </button>
      </div>
    </div>

    <div :class="['grid audit-workspace top-gap', { 'mobile-detail-open': mobileDetailOpen }]">
      <div class="card audit-list-panel">
        <div class="audit-table-wrap hide-tablet">
          <table>
            <thead>
              <tr><th>时间</th><th>终端</th><th>动作与命令 ID</th><th>操作来源</th><th>结果</th></tr>
            </thead>
            <tbody>
              <tr
                v-for="row in pagedAudit"
                :key="row.id"
                :class="{ selected: selectedAudit?.id === row.id }"
                @click="selectAuditRow(row)"
              >
                <td class="nowrap"><time>{{ formatAuditTime(row.createdAt) }}</time></td>
                <td class="nowrap">{{ row.deviceName && row.deviceName !== '-' ? shortDeviceName(row.deviceName, 18) : '系统全局' }}</td>
                <td>
                  <b>{{ actionLabel(row.action) }}</b>
                  <small>
                    {{ actionGroupLabel(classifyAction(row.action)) }}
                    <template v-if="row.commandId"> · <span class="mono">{{ row.commandId }}</span></template>
                  </small>
                </td>
                <td>{{ row.actor === 'admin' ? '管理控制台' : row.actor }}</td>
                <td><span :class="['status', statusClass(row.result)]">{{ resultLabel(row.result) }}</span></td>
              </tr>
              <tr v-if="filteredAudit.length === 0">
                <td colspan="5"><div class="empty audit-empty"><b>没有匹配的审计记录</b><small>尝试调整筛选条件或清空命令 ID 检索。</small></div></td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- Tablet / Mobile Card View (<1200px) -->
        <div class="ledger-mobile-cards show-tablet">
          <article
            v-for="row in pagedAudit"
            :key="`m-${row.id}`"
            :class="['ledger-mobile-card audit-mobile-card', { selected: selectedAudit?.id === row.id }]"
            @click="selectAuditRow(row)"
          >
            <div class="feed-row-top">
              <div style="min-width: 0">
                <b>{{ actionLabel(row.action) }}</b>
                <small>
                  {{ actionGroupLabel(classifyAction(row.action)) }} · {{ row.deviceName && row.deviceName !== '-' ? shortDeviceName(row.deviceName, 18) : '系统全局' }}
                </small>
              </div>
              <span :class="['status', statusClass(row.result)]">{{ resultLabel(row.result) }}</span>
            </div>
            <div class="feed-row-top">
              <small class="muted mono">{{ row.commandId || (row.actor === 'admin' ? '管理控制台' : row.actor) }}</small>
              <time class="feed-time">{{ formatAuditTime(row.createdAt) }}</time>
            </div>
          </article>
          <div v-if="filteredAudit.length === 0" class="empty audit-empty">
            <b>没有匹配的审计记录</b>
            <small>尝试调整筛选条件或清空命令 ID 检索。</small>
          </div>
        </div>

        <PaginationBar
          v-if="filteredAudit.length > pageSize"
          :page="page"
          :page-size="pageSize"
          :total="filteredAudit.length"
          @change="page = $event"
          @page-size-change="pageSize = $event"
        />
      </div>

      <aside class="card audit-detail">
        <div class="card-head">
          <div class="toolbar" style="gap: 8px">
            <button class="btn small audit-mobile-back" type="button" @click="mobileDetailOpen = false">
              <AppIcon name="arrow-left" :size="14" />
              <span>返回列表</span>
            </button>
            <div><b>审计记录详情</b><small class="mono">{{ selectedAudit?.id || '未选择记录' }}</small></div>
          </div>
          <div class="toolbar" style="gap: 6px">
            <button
              v-if="selectedAudit?.commandId && buildAuditReturnContext(selectedAudit)"
              class="btn small primary"
              type="button"
              @click="jumpBackFromSelectedAudit"
            >
              查看命令结果
            </button>
            <button class="btn small" type="button" :disabled="!selectedAudit" @click="copySelected">
              {{ copied ? '✓ 已复制' : '复制详情' }}
            </button>
          </div>
        </div>
        <template v-if="selectedAudit">
          <dl>
            <dt>执行时间</dt><dd>{{ formatAuditTime(selectedAudit.createdAt) }}</dd>
            <dt>操作来源</dt><dd>{{ selectedAudit.actor === 'admin' ? '管理控制台 (admin)' : selectedAudit.actor }}</dd>
            <dt>目标终端</dt><dd>{{ selectedAudit.deviceName && selectedAudit.deviceName !== '-' ? displayDeviceName(selectedAudit.deviceName) : '系统全局' }}</dd>
            <template v-if="selectedAudit.commandId"><dt>关联命令</dt><dd class="mono">{{ selectedAudit.commandId }}</dd></template>
            <dt>所属模块</dt><dd><span class="audit-action-group">{{ actionGroupLabel(classifyAction(selectedAudit.action)) }}</span></dd>
            <dt>执行动作</dt>
            <dd>
              <b>{{ actionLabel(selectedAudit.action) }}</b>
              <code class="audit-code-tag">{{ selectedAudit.action }}</code>
            </dd>
            <dt>执行状态</dt><dd><span :class="['status', statusClass(selectedAudit.result)]">{{ resultLabel(selectedAudit.result) }}</span></dd>
            <template v-if="selectedCommandResult"><dt>命令报文</dt><dd><pre>{{ selectedCommandResult }}</pre></dd></template>
            <dt>参数摘要</dt><dd><pre>{{ cleanParameterSummary(selectedAudit.parameterSummary) }}</pre></dd>
          </dl>
        </template>
        <div v-else class="empty audit-empty"><b>未选择记录</b><small>点击左侧审计行查看完整报文与参数。</small></div>
      </aside>
    </div>
  </section>
</template>
