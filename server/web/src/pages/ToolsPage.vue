<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import DeviceSlotBar from '../components/DeviceSlotBar.vue'
import PaginationBar from '../components/PaginationBar.vue'
import { confirmDialog } from '../composables/useConfirm'
import { useToast } from '../composables/useToast'
import type { Device, DeviceCommand } from '../types'
import { copyText, formatShortSecTime, statusClass } from '../utils/ui'

const props = defineProps<{
  devices: Device[]
  commands: DeviceCommand[]
  result: string
}>()

const deviceId = defineModel<string>('deviceId', { required: true })
const atCommand = defineModel<string>('atCommand', { required: true })
const activeCommandId = defineModel<string>('activeCommandId', { required: true })

const emit = defineEmits<{
  runCommand: [type: string, payload?: Record<string, unknown>]
  refresh: []
}>()

const { toastSuccess } = useToast()

const pingHost = ref('8.8.8.8')
const allowOfflineQueue = ref(false)
const commandFilter = ref('all')
const commandPage = ref(1)
const commandPageSize = ref(10)
const copiedId = ref('')

const selectedDevice = computed(() => props.devices.find((device) => device.id === deviceId.value) || null)
const offline = computed(() => selectedDevice.value?.status !== 'online')
const canDispatch = computed(() => Boolean(selectedDevice.value && (!offline.value || allowOfflineQueue.value)))

const deviceCommands = computed(() =>
  props.commands
    .filter((command) => command.deviceId === deviceId.value)
    .sort((a, b) => new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime())
)
const filteredCommands = computed(() =>
  commandFilter.value === 'all'
    ? deviceCommands.value
    : deviceCommands.value.filter((command) => statusGroup(command.status) === commandFilter.value)
)
const commandTotalPages = computed(() => Math.max(1, Math.ceil(filteredCommands.value.length / commandPageSize.value)))
const pagedCommands = computed(() => {
  const page = Math.min(commandPage.value, commandTotalPages.value)
  const start = (page - 1) * commandPageSize.value
  return filteredCommands.value.slice(start, start + commandPageSize.value)
})
const runningCount = computed(() => deviceCommands.value.filter((command) => ['pending', 'claimed', 'running'].includes(command.status)).length)
const failureCount = computed(() => deviceCommands.value.filter((command) => ['failed', 'error', 'timed_out'].includes(command.status)).length)
const activeCommand = computed(() => deviceCommands.value.find((command) => command.id === activeCommandId.value) || deviceCommands.value[0] || null)
const activeCommandRunning = computed(() => activeCommand.value && ['pending', 'claimed', 'running'].includes(activeCommand.value.status))

watch(deviceId, () => {
  activeCommandId.value = deviceCommands.value[0]?.id || ''
  commandPage.value = 1
})

watch([commandFilter, commandPageSize], () => {
  commandPage.value = 1
})

watch(commandTotalPages, (totalPages) => {
  if (commandPage.value > totalPages) commandPage.value = totalPages
})

function statusGroup(status: string) {
  if (['succeeded', 'success'].includes(status)) return 'success'
  if (['failed', 'error', 'timed_out'].includes(status)) return 'failed'
  return 'pending'
}

function statusLabel(status: string) {
  const labels: Record<string, string> = {
    pending: '等待执行',
    claimed: '执行中',
    running: '执行中',
    succeeded: '成功',
    success: '成功',
    failed: '失败',
    error: '错误',
    timed_out: '超时'
  }
  return labels[status] || status
}

function commandLabel(type: string) {
  const labels: Record<string, string> = {
    send_sms: '发送短信',
    at_command: 'AT 指令',
    query_signal: '查询信号',
    query_sim: '查询 SIM / SMSC',
    query_network: '查询网络',
    query_status: '全量状态刷新',
    ping: '网络 Ping',
    data_keepalive: '流量 Ping 保活',
    modem_airplane_toggle: '切换飞行模式',
    modem_hardreset: '模组硬重启',
    modem_poweroff: '槽位关机断电',
    modem_poweron: '槽位上电开机',
    esim_enable_profile: '启用 eSIM Profile',
    esim_disable_profile: '停用 eSIM Profile',
    esim_delete_profile: '删除 eSIM Profile',
    esim_refresh_profiles: '刷新 eSIM Profile'
  }
  return labels[type] || type.replaceAll('_', ' ')
}

const formatTime = formatShortSecTime

function formatPayload(command: DeviceCommand) {
  if (command.type === 'at_command') return String(command.payload.command || '-')
  if (command.type === 'ping') return String(command.payload.host || '-')
  const entries = Object.entries(command.payload || {})
  return entries.length ? entries.map(([key, value]) => `${key}=${String(value)}`).join(' · ') : '无附加参数'
}

function run(type: string, payload: Record<string, unknown> = {}) {
  if (!deviceId.value || !canDispatch.value) return
  emit('runCommand', type, payload)
}

function runAT() {
  const command = atCommand.value.trim()
  if (!command || !canDispatch.value) return
  run('at_command', { command })
}

function runPing() {
  const host = pingHost.value.trim()
  if (!host || !canDispatch.value) return
  run('ping', { host })
}

async function confirmDanger(type: string, title: string, message: string) {
  if (!canDispatch.value) return
  const ok = await confirmDialog({
    title,
    message,
    confirmText: '确认执行',
    danger: true
  })
  if (ok) run(type)
}

async function copyCommand(command: DeviceCommand) {
  const content = `${formatTime(command.createdAt)} [${command.status}] ${command.type}\n参数: ${formatPayload(command)}\n结果: ${command.result || '-'}`
  if (!(await copyText(content))) return
  copiedId.value = command.id
  toastSuccess('已复制命令执行结果')
  window.setTimeout(() => {
    if (copiedId.value === command.id) copiedId.value = ''
  }, 1500)
}
</script>

<template>
  <section class="page tools-page">
    <div class="page-head">
      <div>
        <h1>AT 与硬件诊断</h1>
        <p>通过 USB 透明桥直接向目标插槽下发状态查询、受控 AT 指令与独立 EN 电源控制。</p>
      </div>
    </div>

    <DeviceSlotBar v-model:selected-device-id="deviceId" :devices="devices">
      <template #extra>
        <span v-if="runningCount > 0" class="status warn">{{ runningCount }} 条执行中</span>
      </template>
    </DeviceSlotBar>

    <div v-if="offline" class="card offline-guard-bar top-gap">
      <div>
        <b>当前所选终端处于离线状态</b>
        <small>为避免误压入离线指令，实时诊断按钮已默认锁定；如需预先排队待上线后执行，可勾选右侧开关。</small>
      </div>
      <label class="checkbox-row">
        <input v-model="allowOfflineQueue" type="checkbox" />
        允许离线预入队
      </label>
    </div>

    <section v-if="activeCommand" :class="['card', 'tools-active-result', `result-${statusGroup(activeCommand.status)}`]">
      <div class="tools-active-result-head">
        <div>
          <span>{{ activeCommandRunning ? '正在执行命令' : '最近一次命令结果' }}</span>
          <h2>{{ commandLabel(activeCommand.type) }}</h2>
          <small class="mono">{{ formatPayload(activeCommand) }} · {{ activeCommand.id }}</small>
        </div>
        <span :class="['status', statusClass(activeCommand.status)]">{{ statusLabel(activeCommand.status) }}</span>
      </div>
      <div class="tools-active-result-body">
        <div v-if="activeCommandRunning" class="tools-command-waiting">
          <span class="tools-pulse"></span>
          <div>
            <b>{{ activeCommand.status === 'pending' ? '等待串口调度' : '模组正在执行命令' }}</b>
            <small>执行结果将通过 WebSocket 实时回显至此处。</small>
          </div>
        </div>
        <pre v-else-if="activeCommand.result">{{ activeCommand.result }}</pre>
        <p v-else>命令已完成，无附加返回报文。</p>
        <div class="tools-active-result-foot">
          <time>{{ formatTime(activeCommand.completedAt || activeCommand.createdAt) }}</time>
          <button class="btn small" type="button" @click="copyCommand(activeCommand)">
            {{ copiedId === activeCommand.id ? '✓ 已复制' : '复制结果' }}
          </button>
        </div>
      </div>
    </section>

    <div class="grid tools-control-grid top-gap">
      <section class="card tools-panel">
        <div class="card-head"><div><b>快捷只读诊断</b><small>信号、SIM 与蜂窝数据连通性检查</small></div></div>
        <div class="tools-actions-grid">
          <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('at_command', { command: 'ATI' })">
            <b>模组固件信息</b><span>执行 ATI 读取厂商与型号</span>
          </button>
          <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('query_signal')">
            <b>蜂窝信号质量</b><span>通过 AT+CSQ 查询实时 RSSI</span>
          </button>
          <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('query_sim')">
            <b>SIM / SMSC 信息</b><span>读取 CPIN、IMSI、ICCID 与 CSCA</span>
          </button>
          <button class="tools-action" type="button" :disabled="!canDispatch" @click="run('query_network')">
            <b>网络附着状态</b><span>查询运营商与漫游注册状态</span>
          </button>
        </div>
        <div class="tools-ping">
          <div>
            <label>模组网络 Ping</label>
            <input v-model="pingHost" class="field mono" placeholder="8.8.8.8" :disabled="!canDispatch" @keydown.enter="runPing" />
          </div>
          <button class="btn primary" type="button" :disabled="!canDispatch || !pingHost.trim()" @click="runPing">开始 Ping</button>
        </div>
      </section>

      <section class="card tools-panel">
        <div class="card-head"><div><b>交互式 AT 控制台</b><small>50ms 级低延迟串口透传</small></div></div>
        <div class="tools-at-body">
          <label>AT 指令</label>
          <div class="tools-at-input">
            <input v-model="atCommand" class="field mono" placeholder="AT+CSQ" :disabled="!canDispatch" @keydown.enter="runAT" />
            <button class="btn primary" type="button" :disabled="!canDispatch || !atCommand.trim()" @click="runAT">发送</button>
          </div>
          <div class="tools-at-presets">
            <button class="pill-btn" type="button" @click="atCommand = 'AT+CSQ'">AT+CSQ</button>
            <button class="pill-btn" type="button" @click="atCommand = 'AT+CSCA?'">AT+CSCA?</button>
            <button class="pill-btn" type="button" @click="atCommand = 'AT+CNUM'">AT+CNUM</button>
            <button class="pill-btn" type="button" @click="atCommand = 'AT+MCCID'">AT+MCCID</button>
            <button class="pill-btn" type="button" @click="atCommand = 'AT+CIMI'">AT+CIMI</button>
            <button class="pill-btn" type="button" @click="atCommand = 'AT+COPS?'">AT+COPS?</button>
            <button class="pill-btn" type="button" @click="atCommand = 'AT+CEREG?'">AT+CEREG?</button>
          </div>
          <p class="tools-safety-note">AT 指令直接透传至目标蜂窝模组，请确认指令语义后再发送。</p>
        </div>
      </section>
    </div>

    <section class="card tools-danger-panel top-gap">
      <div class="card-head">
        <div><b>插槽硬件复位控制</b><small>由 ESP32-C3 独立控制单槽电源，不影响同桥另一路模组</small></div>
        <span class="status danger">高风险操作</span>
      </div>
      <div class="tools-danger-actions">
        <div>
          <b>切换飞行模式（CFUN 0/1）</b>
          <span>强制断开并重新搜索注册蜂窝基站。</span>
          <button
            class="btn"
            type="button"
            :disabled="!canDispatch"
            @click="confirmDanger('modem_airplane_toggle', '切换模组飞行模式', '确认切换当前插槽飞行模式吗？正在进行的网络连接将短暂中断。')"
          >
            切换飞行模式
          </button>
        </div>
        <div>
          <b>模组硬重启（EN 引脚断电）</b>
          <span>物理拉低当前插槽 EN 引脚断电重启模组。</span>
          <button
            class="btn ghost-danger"
            type="button"
            :disabled="!canDispatch"
            @click="confirmDanger('modem_hardreset', '硬重启蜂窝模组', '确认拉低 EN 引脚断电重启当前插槽模组吗？')"
          >
            硬重启模组
          </button>
        </div>
        <div>
          <b>槽位独立电源开关（保持关机意图）</b>
          <span>手动关断后 EN/TX 归零，服务重连、后台自愈或 J1 断复电均不会自动拉起，直至手动点击上电开机。</span>
          <div class="toolbar">
            <button
              v-if="!selectedDevice?.adminDisabled && !offline"
              class="btn ghost-danger"
              type="button"
              :disabled="!selectedDevice"
              @click="confirmDanger('modem_poweroff', '手动关闭当前槽位', '确认将该槽位 EN 与 TX 拉低关机吗？关闭后不会自动恢复，可随时点击「上电开机」唤醒。')"
            >
              槽位关机断电
            </button>
            <button
              v-else
              class="btn primary"
              type="button"
              :disabled="!selectedDevice"
              @click="emit('runCommand', 'modem_poweron')"
            >
              槽位上电开机
            </button>
          </div>
        </div>
      </div>
    </section>

    <section class="card tools-history top-gap">
      <div class="card-head">
        <div><b>该插槽命令历史</b><small>共 {{ deviceCommands.length }} 条记录</small></div>
        <div class="toolbar">
          <span v-if="failureCount" class="status danger">{{ failureCount }} 条失败</span>
          <select v-model="commandFilter" class="select">
            <option value="all">全部状态</option>
            <option value="pending">执行中</option>
            <option value="success">成功</option>
            <option value="failed">失败</option>
          </select>
        </div>
      </div>
      <div v-if="filteredCommands.length" class="tools-command-list">
        <article
          v-for="command in pagedCommands"
          :key="command.id"
          :class="['tools-command-row', { selected: activeCommand?.id === command.id }]"
          @click="activeCommandId = command.id"
        >
          <div class="tools-command-meta">
            <time>{{ formatTime(command.createdAt) }}</time>
            <span :class="['status', statusClass(command.status)]">{{ statusLabel(command.status) }}</span>
          </div>
          <div class="tools-command-main">
            <b>{{ commandLabel(command.type) }}</b>
            <small class="mono">{{ formatPayload(command) }}</small>
            <pre v-if="command.result">{{ command.result }}</pre>
          </div>
          <button class="btn small" type="button" @click.stop="copyCommand(command)">
            {{ copiedId === command.id ? '已复制' : '复制' }}
          </button>
        </article>
      </div>
      <div v-else class="empty"><b>暂无匹配的命令记录</b><small>下发诊断指令后将自动记录在此处。</small></div>
      <PaginationBar
        v-if="filteredCommands.length > commandPageSize"
        :page="commandPage"
        :page-size="commandPageSize"
        :total="filteredCommands.length"
        @change="commandPage = $event"
        @page-size-change="commandPageSize = $event"
      />
    </section>
  </section>
</template>
