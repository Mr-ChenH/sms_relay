<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import PaginationBar from '../components/PaginationBar.vue'
import { useToast } from '../composables/useToast'
import type { AuditLog, DeviceCommand } from '../types'
import { copyText, displayDeviceName, formatFullTime, sanitizeCsvCell, shortDeviceName, statusClass } from '../utils/ui'

const props = defineProps<{ audit: AuditLog[]; commands?: DeviceCommand[] }>()

const { toastSuccess } = useToast()

const query = ref('')
const deviceFilter = ref('all')
const result = ref('all')
const actionGroup = ref('all')
const selectedId = ref('')
const page = ref(1)
const pageSize = ref(10)
const copied = ref(false)

const deviceNames = computed(() =>
  Array.from(
    new Set(
      props.audit
        .map((row) => (row.deviceName || '').trim())
        .filter((n) => n && n !== '-' && !/^dev-\d+$/i.test(n))
    )
  ).sort((a, b) => a.localeCompare(b, 'zh-CN'))
)

function cleanParameterSummary(raw?: string): string {
  if (!raw) return '无附加参数'
  const cleaned = raw
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line && line !== '-')
    .join('\n')
  return cleaned || '无附加参数'
}

const filteredAudit = computed(() => {
  const keyword = query.value.trim().toLowerCase()
  return props.audit.filter((row) => {
    const matchesQuery =
      !keyword ||
      `${row.actor} ${row.deviceName} ${row.action} ${actionLabel(row.action)} ${row.parameterSummary} ${row.result}`
        .toLowerCase()
        .includes(keyword)
    const matchesDevice = deviceFilter.value === 'all' || row.deviceName === deviceFilter.value
    const matchesResult = result.value === 'all' || resultGroup(row.result) === result.value
    const matchesGroup = actionGroup.value === 'all' || classifyAction(row.action) === actionGroup.value
    return matchesQuery && matchesDevice && matchesResult && matchesGroup
  })
})

const totalPages = computed(() => Math.max(1, Math.ceil(filteredAudit.value.length / pageSize.value)))
const pagedAudit = computed(() => {
  const currentPage = Math.min(page.value, totalPages.value)
  const start = (currentPage - 1) * pageSize.value
  return filteredAudit.value.slice(start, start + pageSize.value)
})

const selectedAudit = computed(() => pagedAudit.value.find((row) => row.id === selectedId.value) || pagedAudit.value[0] || null)
const selectedCommandResult = computed(() => {
  if (!selectedAudit.value?.commandId || !props.commands) return ''
  return props.commands.find((cmd) => cmd.id === selectedAudit.value?.commandId)?.result || ''
})
const pendingCount = computed(() => props.audit.filter((row) => ['pending', 'running', 'claimed'].includes(row.result)).length)
const failureCount = computed(() => props.audit.filter((row) => ['failed', 'error', 'timed_out'].includes(row.result)).length)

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
    send_ussd: '发送 USSD 指令'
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
    error: '错误',
    timed_out: '超时'
  }
  return labels[value] || value
}

const formatAuditTime = formatFullTime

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
    `时间: ${formatAuditTime(row.createdAt)}\n操作者: ${row.actor}\n终端: ${row.deviceName}\n动作: ${actionLabel(row.action)} (${row.action})\n参数: ${row.parameterSummary}\n结果: ${resultLabel(row.result)}\n审计 ID: ${row.id}`
  )
  if (!ok) return
  copied.value = true
  toastSuccess('已复制审计记录详情')
  window.setTimeout(() => {
    copied.value = false
  }, 1500)
}

function exportAudit() {
  const headers = ['id', 'createdAt', 'actor', 'deviceName', 'action', 'parameterSummary', 'result']
  const rows = filteredAudit.value.map((row) => [
    row.id,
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
  URL.revokeObjectURL(url)
}
</script>

<template>
  <section class="page audit-page">
    <div class="page-head">
      <div>
        <div class="page-title-with-pills">
          <h1>安全操作审计</h1>
          <span class="status gray">共 {{ audit.length }} 条</span>
          <span v-if="pendingCount > 0" class="status warn">执行中 {{ pendingCount }}</span>
          <span v-if="failureCount > 0" class="status danger">失败或超时 {{ failureCount }}</span>
        </div>
        <p>完整追溯短信外发、eSIM 切卡、消息路由变更及底层硬件控制记录（敏感凭据自动脱敏）。</p>
      </div>
      <button class="btn primary" type="button" :disabled="filteredAudit.length === 0" @click="exportAudit">
        <AppIcon name="download" :size="14" />
        <span>导出 CSV</span>
      </button>
    </div>

    <div class="card audit-filter-bar">
      <input v-model="query" class="field audit-search" placeholder="搜索动作、终端、参数或结果..." />
      <select v-model="actionGroup" class="select">
        <option value="all">全部模块分类</option>
        <option value="sms">短信收发</option>
        <option value="esim">eSIM 与保号</option>
        <option value="distribution">消息分发</option>
        <option value="device">终端与通信</option>
        <option value="system">系统运维</option>
      </select>
      <select v-model="deviceFilter" class="select">
        <option value="all">全部终端</option>
        <option v-for="name in deviceNames" :key="name" :value="name">{{ shortDeviceName(name, 20) }}</option>
      </select>
      <select v-model="result" class="select">
        <option value="all">全部执行结果</option>
        <option value="success">成功</option>
        <option value="pending">排队 / 执行中</option>
        <option value="failed">失败或超时</option>
      </select>
      <button v-if="query || deviceFilter !== 'all' || result !== 'all' || actionGroup !== 'all'" class="btn" type="button" @click="clearFilters">
        重置
      </button>
      <span class="audit-result-count">命中 {{ filteredAudit.length }} 条</span>
    </div>

    <div class="grid audit-workspace top-gap">
      <div class="card audit-list-panel">
        <div class="audit-table-wrap">
          <table>
            <thead>
              <tr><th>时间</th><th>终端</th><th>动作与分类</th><th>操作来源</th><th>结果</th></tr>
            </thead>
            <tbody>
              <tr
                v-for="row in pagedAudit"
                :key="row.id"
                :class="{ selected: selectedAudit?.id === row.id }"
                @click="selectedId = row.id"
              >
                <td class="nowrap"><time>{{ formatAuditTime(row.createdAt) }}</time></td>
                <td>{{ shortDeviceName(row.deviceName || '系统全局', 18) }}</td>
                <td>
                  <b>{{ actionLabel(row.action) }}</b>
                  <small>{{ actionGroupLabel(classifyAction(row.action)) }}</small>
                </td>
                <td>{{ row.actor === 'admin' ? '管理控制台' : row.actor }}</td>
                <td><span :class="['status', statusClass(row.result)]">{{ resultLabel(row.result) }}</span></td>
              </tr>
              <tr v-if="filteredAudit.length === 0">
                <td colspan="5"><div class="empty audit-empty"><b>没有匹配的审计记录</b><small>尝试调整筛选条件。</small></div></td>
              </tr>
            </tbody>
          </table>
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
          <div><b>审计记录详情</b><small class="mono">{{ selectedAudit?.id || '未选择记录' }}</small></div>
          <button class="btn small" type="button" :disabled="!selectedAudit" @click="copySelected">
            {{ copied ? '✓ 已复制' : '复制详情' }}
          </button>
        </div>
        <template v-if="selectedAudit">
          <dl>
            <dt>执行时间</dt><dd>{{ formatAuditTime(selectedAudit.createdAt) }}</dd>
            <dt>操作来源</dt><dd>{{ selectedAudit.actor === 'admin' ? '管理控制台 (admin)' : selectedAudit.actor }}</dd>
            <dt>目标终端</dt><dd>{{ selectedAudit.deviceName && selectedAudit.deviceName !== '-' ? displayDeviceName(selectedAudit.deviceName) : '系统全局' }}</dd>
            <dt>所属模块</dt><dd><span class="audit-action-group">{{ actionGroupLabel(classifyAction(selectedAudit.action)) }}</span></dd>
            <dt>执行动作</dt>
            <dd>
              <b>{{ actionLabel(selectedAudit.action) }}</b>
              <code class="audit-code-tag">{{ selectedAudit.action }}</code>
            </dd>
            <dt>执行状态</dt><dd><span :class="['status', statusClass(selectedAudit.result)]">{{ resultLabel(selectedAudit.result) }}</span></dd>
            <template v-if="selectedCommandResult"><dt>串口报文</dt><dd><pre>{{ selectedCommandResult }}</pre></dd></template>
            <dt>参数摘要</dt><dd><pre>{{ cleanParameterSummary(selectedAudit.parameterSummary) }}</pre></dd>
          </dl>
        </template>
        <div v-else class="empty audit-empty"><b>未选择记录</b><small>点击左侧审计行查看完整报文与参数。</small></div>
      </aside>
    </div>
  </section>
</template>
