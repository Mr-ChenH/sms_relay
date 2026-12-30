<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import type { CommandResult, Device, DeviceCommand, EsimProfile, Page, VoWiFiStateSnapshot } from '../types'
import { estimateSmsSegments } from '../utils/smsEncoding'
import {
  activeSimPhone,
  formatTime,
  normalizeIccidKey,
  profileDisplayPhone,
  sortDevices,
  statusClass,
  toDeviceSelectOptions
} from '../utils/ui'
import AppIcon from './AppIcon.vue'
import UiSelect, { type UiSelectOption } from './UiSelect.vue'

const props = defineProps<{
  open: boolean
  devices: Device[]
  profiles?: EsimProfile[]
  vowifiStates?: VoWiFiStateSnapshot[]
  commands: DeviceCommand[]
  sendResult: CommandResult | null
  submitting?: boolean
}>()

const sendForm = defineModel<{ deviceId: string; iccid: string; phone: string; body: string }>('sendForm', { required: true })

const emit = defineEmits<{
  close: []
  createSendTask: []
  navigate: [page: Page, deviceId?: string]
  connectVoWiFi: [deviceId: string, iccid: string]
}>()

const sortedDevices = computed(() => sortDevices(props.devices))
const deviceOptions = computed(() => toDeviceSelectOptions(props.devices, props.profiles))
const selectedDevice = computed(() => props.devices.find((device) => device.id === sendForm.value.deviceId))

const deviceAllProfiles = computed(() =>
  (props.profiles || []).filter((p) => p.deviceId === sendForm.value.deviceId)
)

const deviceProfiles = computed(() =>
  deviceAllProfiles.value.filter((p) => p.available !== false)
)

const unavailableProfileNorms = computed(() => {
  const set = new Set<string>()
  for (const p of deviceAllProfiles.value) {
    if (p.available === false) {
      const n = normalizeIccidKey(p.iccid)
      if (n) set.add(n)
    }
  }
  return set
})

function findLineVoWiFi(devId: string, iccid?: string): VoWiFiStateSnapshot | null {
  const norm = normalizeIccidKey(iccid)
  if (!norm || !props.vowifiStates?.length) return null
  return props.vowifiStates.find((s) => s.deviceId === devId && normalizeIccidKey(s.iccid) === norm) ?? null
}

const slotCandidateLines = computed(() => {
  const dev = selectedDevice.value
  if (!dev) return []
  const devNorm = normalizeIccidKey(dev.iccid)
  const seen = new Set<string>()
  const out: Array<{ iccid: string; norm: string; label: string; sub: string; dot: 'ok' | 'off'; isCardActive: boolean; vwActive: boolean }> = []

  const add = (iccidRaw: string, p?: EsimProfile | null, st?: VoWiFiStateSnapshot | null) => {
    const norm = normalizeIccidKey(iccidRaw)
    if (!norm || seen.has(norm) || unavailableProfileNorms.value.has(norm)) return
    seen.add(norm)
    const isCardActive = Boolean(devNorm && norm === devNorm)
    const vw = st ?? findLineVoWiFi(dev.id, iccidRaw)
    const title = p?.nickname || p?.profileName || p?.provider || vw?.profileName || (isCardActive ? dev.operator || '当前激活卡' : `卡号 …${iccidRaw.slice(-4)}`)
    const phone = (p ? profileDisplayPhone(p) : '') || vw?.phoneNumber || (isCardActive ? dev.phoneNumber || '' : '')
    const channelBadge =
      vw?.active && isCardActive
        ? '蜂窝 + VoWiFi 双在线'
        : vw?.active
          ? 'VoWiFi 常驻在线 · 免切卡直发'
          : isCardActive
            ? '4G 蜂窝当前驻网'
            : '待机（需先连 VoWiFi 或切卡）'
    out.push({
      iccid: iccidRaw,
      norm,
      label: phone ? `${title} (${phone})` : title,
      sub: channelBadge,
      dot: vw?.active || isCardActive ? 'ok' : 'off',
      isCardActive,
      vwActive: Boolean(vw?.active)
    })
  }

  for (const p of deviceProfiles.value) {
    if (p.iccid) add(p.iccid, p, null)
  }
  for (const st of props.vowifiStates || []) {
    if (st.deviceId === dev.id && st.iccid) add(st.iccid, null, st)
  }
  if (dev.iccid) add(dev.iccid, null, null)
  return out
})

const lineOptions = computed<UiSelectOption[]>(() => {
  if (slotCandidateLines.value.length <= 1) return []
  return slotCandidateLines.value.map((l) => ({
    value: l.iccid,
    label: l.label,
    sub: l.sub,
    dot: l.dot
  }))
})

const lastWatchedDeviceId = ref(sendForm.value.deviceId)

watch(
  [() => sendForm.value.deviceId, slotCandidateLines],
  ([devId, lines]) => {
    if (!devId) return
    const devSwitched = devId !== lastWatchedDeviceId.value
    lastWatchedDeviceId.value = devId
    const curNorm = normalizeIccidKey(sendForm.value.iccid)

    // Never wipe an explicitly requested iccid while profile/VoWiFi data is still loading!
    if (lines.length === 0) {
      if (devSwitched && curNorm && selectedDevice.value?.iccid && curNorm !== normalizeIccidKey(selectedDevice.value.iccid)) {
        // Keep explicit iccid if passed simultaneously with deviceId; only clear if profiles already loaded empty for non-eSIM slot.
        if ((props.profiles || []).length > 0 && deviceAllProfiles.value.length === 0) {
          sendForm.value.iccid = selectedDevice.value.iccid
        }
      }
      return
    }
    // If explicit iccid points to an unavailable/deleted profile on this device, keep it visible so the warning blocks accidental wrong-SIM sending.
    if (curNorm && unavailableProfileNorms.value.has(curNorm)) {
      return
    }
    if (curNorm && lines.some((l) => l.norm === curNorm)) {
      return
    }
    // Preserve explicit iccid while deviceProfiles haven't populated yet on same device
    if (!devSwitched && curNorm && deviceAllProfiles.value.length === 0) {
      return
    }
    const activeLine = lines.find((l) => l.isCardActive)
    if (activeLine) {
      sendForm.value.iccid = activeLine.iccid
      return
    }
    const onlineVw = lines.find((l) => l.vwActive)
    sendForm.value.iccid = onlineVw?.iccid || lines[0]?.iccid || ''
  },
  { immediate: true }
)

const selectedProfile = computed(() => {
  const norm = normalizeIccidKey(sendForm.value.iccid)
  if (!norm) return null
  return deviceAllProfiles.value.find((p) => normalizeIccidKey(p.iccid) === norm) ?? null
})

const isRemovedProfileLine = computed(() => {
  const norm = normalizeIccidKey(sendForm.value.iccid)
  return Boolean(norm && unavailableProfileNorms.value.has(norm))
})

const isStandbySelectedLine = computed(() => {
  const dev = selectedDevice.value
  if (!dev || !sendForm.value.iccid) return false
  const wantNorm = normalizeIccidKey(sendForm.value.iccid)
  const slotNorm = normalizeIccidKey(dev.iccid)
  return Boolean(wantNorm && wantNorm !== slotNorm)
})

const selectedLineVoWiFi = computed(() => {
  const dev = selectedDevice.value
  if (!dev) return null
  const targetIccid = sendForm.value.iccid || dev.iccid
  return findLineVoWiFi(dev.id, targetIccid)
})

const standbyLineUnreachable = computed(() =>
  Boolean(isRemovedProfileLine.value || (isStandbySelectedLine.value && !selectedLineVoWiFi.value?.active))
)

const cellularSmsNotReady = computed(() =>
  Boolean(
    !isStandbySelectedLine.value &&
      selectedDevice.value?.status === 'online' &&
      selectedDevice.value?.capabilities &&
      !selectedDevice.value.capabilities.smsSend
  )
)
const vowifiSmsAvailable = computed(() =>
  Boolean(
    selectedLineVoWiFi.value?.active ||
      (!isStandbySelectedLine.value &&
        selectedDevice.value?.vowifiStatus &&
        ['registered', 'connected', 'active'].includes(selectedDevice.value.vowifiStatus.toLowerCase()))
  )
)
const smsEstimate = computed(() => estimateSmsSegments(sendForm.value.body))
const normalizedPhone = computed(() => sendForm.value.phone.trim())
const canSubmit = computed(() =>
  Boolean(
    !props.submitting &&
      selectedDevice.value &&
      !standbyLineUnreachable.value &&
      normalizedPhone.value &&
      sendForm.value.body.trim()
  )
)

const selectedLinePhoneDisplay = computed(() => {
  if (selectedProfile.value) {
    return profileDisplayPhone(selectedProfile.value) || '未设号码'
  }
  return activeSimPhone(selectedDevice.value, props.profiles) || '未设号码'
})

const selectedLineSmscDisplay = computed(() => {
  if (isStandbySelectedLine.value) {
    return 'IMS SIP MESSAGE 直发'
  }
  return selectedProfile.value?.smsc || selectedDevice.value?.smsc || '自动按 IMSI 兜底'
})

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
  const iccid = String(cmd.payload?.iccid || '')
  if (phone) sendForm.value.phone = phone
  if (body) sendForm.value.body = body
  if (iccid) sendForm.value.iccid = iccid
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

          <div v-if="lineOptions.length > 0" class="send-field-group">
            <label>发送号码 / 线路（支持同卡后台常驻 VoWiFi 免切卡直发）</label>
            <UiSelect
              v-model="sendForm.iccid"
              :options="lineOptions"
              placeholder="请选择卡内发送号码"
              block
              aria-label="选择卡内发送号码"
            />
          </div>

          <div v-if="selectedDevice" class="compose-slot-card">
            <div class="compose-slot-top">
              <span v-if="isRemovedProfileLine" class="status danger">
                ● 该 eSIM 号码已不在当前卡内
              </span>
              <span v-else-if="isStandbySelectedLine && selectedLineVoWiFi?.active" class="status ok">
                ● VoWiFi 常驻在线（免切卡直发）
              </span>
              <span v-else-if="standbyLineUnreachable" class="status warn">
                ● 该待机号码尚未连接 VoWiFi
              </span>
              <span v-else :class="['status', statusClass(selectedDevice.status)]">
                {{ selectedDevice.status === 'online' ? '● 在线可立即发信' : '○ 离线（提交后排队待上线发送）' }}
              </span>
              <div class="compose-slot-links">
                <button
                  v-if="standbyLineUnreachable && !isRemovedProfileLine && sendForm.iccid"
                  class="link-btn"
                  type="button"
                  @click="emit('connectVoWiFi', selectedDevice.id, sendForm.iccid)"
                >
                  一键连 VoWiFi
                </button>
                <span v-if="standbyLineUnreachable && !isRemovedProfileLine && sendForm.iccid">·</span>
                <button class="link-btn" type="button" @click="jumpAndClose('esim-profiles', selectedDevice.id)">改 SMSC</button>
                <span>·</span>
                <button class="link-btn" type="button" @click="jumpAndClose('esim', selectedDevice.id)">切卡</button>
              </div>
            </div>
            <div class="compose-slot-meta mono">
              <span>本机 {{ selectedLinePhoneDisplay }}</span>
              <span>{{ isStandbySelectedLine ? '通道' : 'SMSC' }} {{ selectedLineSmscDisplay }}</span>
            </div>
            <div v-if="standbyLineUnreachable" class="compose-slot-meta" style="color: var(--warn); margin-top: 6px">
              <span>
                为防止误用当前蜂窝驻网卡扣费，后台待机号码需先连接「Wi-Fi Calling」或切为蜂窝启用后才可发信。
              </span>
            </div>
            <div v-else-if="cellularSmsNotReady" class="compose-slot-meta" style="color: var(--warn); margin-top: 6px">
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
