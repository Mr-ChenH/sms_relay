<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted } from 'vue'
import type { CommandResult, Device, DeviceCommand, EsimProfile, Page } from '../types'
import { estimateSmsSegments } from '../utils/smsEncoding'
import { activeSimPhone, formatTime, sortDevices, statusClass, toDeviceSelectOptions } from '../utils/ui'
import AppIcon from './AppIcon.vue'
import UiSelect from './UiSelect.vue'

const props = defineProps<{
  open: boolean
  devices: Device[]
  profiles?: EsimProfile[]
  commands: DeviceCommand[]
  sendResult: CommandResult | null
  submitting?: boolean
}>()

const sendForm = defineModel<{ deviceId: string; phone: string; body: string }>('sendForm', { required: true })

const emit = defineEmits<{
  close: []
  createSendTask: []
  navigate: [page: Page, deviceId?: string]
}>()

const sortedDevices = computed(() => sortDevices(props.devices))
const deviceOptions = computed(() => toDeviceSelectOptions(props.devices, props.profiles))
const selectedDevice = computed(() => props.devices.find((device) => device.id === sendForm.value.deviceId))
const cellularSmsNotReady = computed(() =>
  Boolean(selectedDevice.value?.status === 'online' && selectedDevice.value?.capabilities && !selectedDevice.value.capabilities.smsSend)
)
const vowifiSmsAvailable = computed(() =>
  Boolean(selectedDevice.value?.vowifiStatus && ['registered', 'connected', 'active'].includes(selectedDevice.value.vowifiStatus.toLowerCase()))
)
const smsEstimate = computed(() => estimateSmsSegments(sendForm.value.body))
const normalizedPhone = computed(() => sendForm.value.phone.trim())
const canSubmit = computed(() =>
  Boolean(!props.submitting && selectedDevice.value && normalizedPhone.value && sendForm.value.body.trim())
)

const resultStatusLabel = computed(() => {
  if (!props.sendResult) return ''
  const labels: Record<string, string> = {
    pending: '等待串口调度',
    claimed: '正在通过串口发送',
    running: '正在发送',
    succeeded: '发送成功',
    submitted_unconfirmed: '已提交未确认（请勿立即重发）',
    failed: '发送失败',
    timed_out: '发送超时'
  }
  return labels[props.sendResult.status] || props.sendResult.status
})

const recentSendCommands = computed(() =>
  props.commands
    .filter((cmd) => cmd.type === 'send_sms' && (!sendForm.value.deviceId || cmd.deviceId === sendForm.value.deviceId))
    .sort((a, b) => new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime())
    .slice(0, 5)
)

function refillFromHistory(cmd: DeviceCommand) {
  const phone = String(cmd.payload?.phone || '')
  const body = String(cmd.payload?.body || '')
  if (phone) sendForm.value.phone = phone
  if (body) sendForm.value.body = body
}

function jumpAndClose(target: Page, deviceId?: string) {
  emit('close')
  emit('navigate', target, deviceId)
}

function onKeyDown(ev: KeyboardEvent) {
  if (props.open && ev.key === 'Escape') {
    emit('close')
  }
}

onMounted(() => window.addEventListener('keydown', onKeyDown))
onBeforeUnmount(() => window.removeEventListener('keydown', onKeyDown))
</script>

<template>
  <Transition name="drawer-fade">
    <div v-if="open" class="drawer-backdrop" role="dialog" aria-modal="true" aria-label="发送短信">
      <aside class="drawer-panel">
        <header class="drawer-head">
          <div>
            <b>撰写外发短信</b>
            <small>纯 Go PDU 编码 · 自动匹配三层 SMSC 短信中心</small>
          </div>
          <button class="icon-btn" type="button" aria-label="关闭抽屉" @click="emit('close')">
            <AppIcon name="close" :size="18" />
          </button>
        </header>

        <form class="drawer-body" @submit.prevent="emit('createSendTask')">
          <div class="send-field-group">
            <label>发送模组插槽</label>
            <UiSelect
              v-model="sendForm.deviceId"
              :options="deviceOptions"
              placeholder="请选择发送终端"
              block
              aria-label="选择发送模组插槽"
            />
          </div>

          <div v-if="selectedDevice" class="compose-slot-card">
            <div class="compose-slot-top">
              <span :class="['status', statusClass(selectedDevice.status)]">
                {{ selectedDevice.status === 'online' ? '● 在线可立即发信' : '○ 离线（提交后排队待上线发送）' }}
              </span>
              <div class="compose-slot-links">
                <button class="link-btn" type="button" @click="jumpAndClose('esim-profiles', selectedDevice.id)">改 SMSC</button>
                <span>·</span>
                <button class="link-btn" type="button" @click="jumpAndClose('esim', selectedDevice.id)">切卡</button>
              </div>
            </div>
            <div class="compose-slot-meta mono">
              <span>本机 {{ activeSimPhone(selectedDevice, props.profiles) || '未设号码' }}</span>
              <span>SMSC {{ selectedDevice.smsc || '自动按 IMSI 兜底' }}</span>
            </div>
            <div v-if="cellularSmsNotReady" class="compose-slot-meta" style="color: var(--warn-text, #b45309); margin-top: 6px;">
              <span>
                {{
                  vowifiSmsAvailable
                    ? '蜂窝短信 PDU 模式未就绪，但当前 VoWiFi/IMS 已连接，发送将优先走 IMS 通道。'
                    : `蜂窝短信未就绪（${selectedDevice.capabilities?.smsReadyNote || 'AT+CMGF=0 初始化失败'}），蜂窝提交会被安全拦截。`
                }}
              </span>
            </div>
          </div>

          <div class="send-field-group">
            <label for="drawer-send-phone">接收方号码</label>
            <input
              id="drawer-send-phone"
              v-model="sendForm.phone"
              class="field mono"
              type="tel"
              inputmode="tel"
              autocomplete="off"
              placeholder="请输入接收方号码"
              required
            />
            <small>海外漫游请携带国际区号。</small>
          </div>

          <div class="send-field-group">
            <div class="send-field-label">
              <label for="drawer-send-body">短信正文</label>
              <span class="send-step">
                {{ smsEstimate.chars }} 字<template v-if="smsEstimate.units !== smsEstimate.chars"> ({{ smsEstimate.units }} 单元)</template> · {{ smsEstimate.segments }} 条 · {{ smsEstimate.encoding }} ({{ smsEstimate.singleLimit }}/{{ smsEstimate.multipartLimit }})
              </span>
            </div>
            <div class="tools-at-presets">
              <button class="pill-btn" type="button" @click="sendForm.body = 'Keepalive ping'">Keepalive ping</button>
              <button class="pill-btn" type="button" @click="sendForm.body = '保号短信'">保号短信</button>
              <button class="pill-btn" type="button" @click="sendForm.body = 'CXLL'">CXLL</button>
              <button v-if="sendForm.body" class="pill-btn" type="button" @click="sendForm.body = ''">清空</button>
            </div>
            <textarea
              id="drawer-send-body"
              v-model="sendForm.body"
              placeholder="输入短信内容（Ctrl/Cmd + Enter 快速发送）..."
              required
              @keydown.ctrl.enter.prevent="canSubmit && emit('createSendTask')"
              @keydown.meta.enter.prevent="canSubmit && emit('createSendTask')"
            ></textarea>
          </div>

          <div v-if="sendResult" :class="['compose-result-box', `is-${statusClass(sendResult.status)}`]">
            <div class="compose-result-head">
              <b>{{ resultStatusLabel }}</b>
              <span class="mono">{{ sendResult.commandId }}</span>
            </div>
            <p class="mono">{{ sendResult.message || '已提交队列，等待串口调度...' }}</p>
          </div>

          <div class="drawer-submit-row">
            <button class="btn" type="button" @click="emit('close')">收起</button>
            <button class="btn primary" type="submit" :disabled="!canSubmit">
              <AppIcon name="send" :size="15" />
              <span>{{ submitting ? '正在提交...' : '立即发送短信' }}</span>
            </button>
          </div>

          <section class="compose-history-section">
            <div class="compose-history-head">
              <b>当前插槽最近外发</b>
              <button class="link-btn" type="button" @click="jumpAndClose('tools', sendForm.deviceId)">查看指令队列 →</button>
            </div>
            <div v-if="recentSendCommands.length > 0" class="compose-history-list">
              <div v-for="cmd in recentSendCommands" :key="cmd.id" class="compose-history-item">
                <div class="send-history-top">
                  <b class="mono">{{ cmd.payload?.phone || '-' }}</b>
                  <span :class="['status', statusClass(cmd.status)]">
                    {{
                      cmd.status === 'succeeded'
                        ? '发送成功'
                        : cmd.status === 'submitted_unconfirmed'
                          ? '已提交未确认'
                          : cmd.status === 'failed'
                            ? '发送失败'
                            : '排队/发送中'
                    }}
                  </span>
                </div>
                <p class="truncate">{{ cmd.payload?.body || '-' }}</p>
                <small v-if="cmd.result" class="mono muted">{{ cmd.result }}</small>
                <div class="send-history-foot">
                  <time>{{ formatTime(cmd.createdAt) }}</time>
                  <button class="link-btn" type="button" @click="refillFromHistory(cmd)">重填内容</button>
                </div>
              </div>
            </div>
            <small v-else class="muted">
              当前插槽暂无历史外发记录；若插槽处于离线态，提交的任务将安全暂存并在模组上线后自动发送。
            </small>
          </section>
        </form>
      </aside>
    </div>
  </Transition>
</template>
