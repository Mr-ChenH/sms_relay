<script setup lang="ts">
import { computed, ref } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import ScopeFocusBar from '../components/ScopeFocusBar.vue'
import TerminalSetupGuide from '../components/TerminalSetupGuide.vue'
import { confirmDialog } from '../composables/useConfirm'
import type { Device, EsimProfile } from '../types'
import {
  activeSimCarrierLabel,
  activeSimPhone,
  displayDeviceName,
  extractModemModel,
  formatDeviceSlotLabel,
  formatTime,
  getDeviceCapabilityBadges,
  shortSlotTitle,
  sortDevices,
  statusClass
} from '../utils/ui'

const props = defineProps<{
  devices: Device[]
  profiles?: EsimProfile[]
  scopeDeviceId?: string
  savingId: string
  deletingId?: string
  refreshTick?: number
}>()

const emit = defineEmits<{
  openTools: [deviceId?: string]
  openEsim: [deviceId: string]
  openDialer: [deviceId: string]
  openSend: [deviceId: string]
  openSms: [deviceId: string]
  runCommand: [type: string, payload?: Record<string, unknown>, targetDeviceId?: string]
  rename: [device: Device, name: string]
  deleteDevice: [device: Device]
  refresh: []
  clearScope: []
}>()

const filter = ref<'all' | 'online' | 'offline'>('all')
const editingId = ref('')
const nameDraft = ref('')

const sortedDevices = computed(() => sortDevices(props.devices))
const scopedDevice = computed(() =>
  props.scopeDeviceId && props.scopeDeviceId !== 'all'
    ? sortedDevices.value.find((d) => d.id === props.scopeDeviceId) ?? null
    : null
)
const onlineDevices = computed(() => sortedDevices.value.filter((d) => d.status === 'online'))
const offlineDevices = computed(() => sortedDevices.value.filter((d) => d.status !== 'online'))
const onlineCount = computed(() => onlineDevices.value.length)
const offlineCount = computed(() => offlineDevices.value.length)
const primaryDevices = computed(() => {
  if (scopedDevice.value) return [scopedDevice.value]
  if (filter.value === 'online') return onlineDevices.value
  if (filter.value === 'offline') return offlineDevices.value
  return onlineDevices.value.length > 0 ? onlineDevices.value : sortedDevices.value
})
const archivedOfflineDevices = computed(() =>
  !scopedDevice.value && filter.value === 'all' && onlineDevices.value.length > 0 ? offlineDevices.value : []
)

function startRename(device: Device) {
  editingId.value = device.id
  nameDraft.value = device.name
}

function cancelRename() {
  editingId.value = ''
  nameDraft.value = ''
}

function saveRename(device: Device) {
  const name = nameDraft.value.trim()
  if (!name) return
  emit('rename', device, name)
  cancelRename()
}

function isDirectUSBDevice(device: Device): boolean {
  if (device.capabilities?.transport) return device.capabilities.transport === 'direct_usb'
  return device.firmwareVersion === 'direct-usb-at' || (device.hardwareModel || '').includes('USB直连')
}

function supportsHardwarePower(device: Device): boolean {
  return device.capabilities ? device.capabilities.hardwarePower : !isDirectUSBDevice(device)
}

function supportsHardwareReset(device: Device): boolean {
  return device.capabilities ? device.capabilities.hardwareReset : !isDirectUSBDevice(device)
}

async function triggerDevicePowerAction(device: Device, type: string, actionName: string, effectDetail: string) {
  const ok = await confirmDialog({
    title: `${actionName} ${shortSlotTitle(device)}`,
    message: `目标终端：${formatDeviceSlotLabel(device)}。${effectDetail}`,
    confirmText: '确认执行',
    danger: type !== 'modem_poweron'
  })
  if (ok) {
    emit('runCommand', type, {}, device.id)
  }
}

function signalBars(rssi?: number): number {
  if (!rssi || rssi >= 0) return 0
  if (rssi >= -70) return 4
  if (rssi >= -85) return 3
  if (rssi >= -100) return 2
  return 1
}

function signalTone(rssi?: number): string {
  const bars = signalBars(rssi)
  if (bars >= 3) return 'is-strong'
  if (bars === 2) return 'is-mid'
  return 'is-weak'
}
</script>

<template>
  <section class="page devices-page">
    <TerminalSetupGuide :refresh-tick="refreshTick" @rescan="emit('refresh')" />

    <ScopeFocusBar
      v-if="scopedDevice"
      class="top-gap"
      :device="scopedDevice"
      :profiles="profiles"
      :total-count="devices.length"
      clear-label="查看全部终端"
      @clear="emit('clearScope')"
    />

    <div v-else class="devices-filter-strip top-gap">
      <div class="filter-pills">
        <button :class="['pill-btn', { active: filter === 'all' }]" type="button" @click="filter = 'all'">
          全部记录 ({{ devices.length }})
        </button>
        <button :class="['pill-btn', { active: filter === 'online' }]" type="button" @click="filter = 'online'">
          在线插槽 ({{ onlineCount }})
        </button>
        <button v-if="offlineCount > 0" :class="['pill-btn', { active: filter === 'offline' }]" type="button" @click="filter = 'offline'">
          离线记录 ({{ offlineCount }})
        </button>
      </div>
      <small v-if="offlineCount > 0" class="muted">不再使用的旧离线记录可安全移除（已归档的历史短信会完整保留）</small>
    </div>

    <div v-if="primaryDevices.length > 0" class="device-slot-cards top-gap">
      <article
        v-for="device in primaryDevices"
        :key="device.id"
        :class="['card slot-card', { 'is-offline': device.status !== 'online' }]"
      >
        <div class="slot-card-head">
          <div class="slot-card-identity">
            <div v-if="editingId === device.id" class="device-name-editor">
              <input
                v-model="nameDraft"
                class="field"
                maxlength="80"
                autofocus
                @keydown.enter="saveRename(device)"
                @keydown.esc="cancelRename"
              />
              <button class="btn small primary" type="button" :disabled="savingId === device.id || !nameDraft.trim()" @click="saveRename(device)">
                保存
              </button>
              <button class="btn small" type="button" @click="cancelRename">取消</button>
            </div>
            <template v-else>
              <div class="slot-card-title-row">
                <span :class="['picker-status-dot', device.status === 'online' ? 'is-online' : 'is-offline']"></span>
                <b :title="device.name">{{ displayDeviceName(device.name) }}</b>
                <button class="icon-inline-btn" type="button" title="修改终端备注名" @click="startRename(device)">
                  <AppIcon name="edit" :size="13" />
                  <span>改名</span>
                </button>
              </div>
              <small class="mono">{{ device.deviceId }} · 最后活跃 {{ formatTime(device.lastSeenAt) }}</small>
            </template>
          </div>

          <div class="toolbar">
            <span v-if="extractModemModel(device.hardwareModel)" class="slot-tag mono" title="模组硬件型号">
              {{ extractModemModel(device.hardwareModel) }}
            </span>
            <span v-if="device.serialPort" class="slot-tag mono">
              {{ device.serialPort }}{{ device.slot ? ` #${device.slot}` : '' }}
            </span>
            <span :class="['status', statusClass(device.status)]">
              {{ device.status === 'online' ? '在线' : '离线' }}
            </span>
          </div>
        </div>

        <dl class="slot-card-grid">
          <div>
            <dt>本机号码</dt>
            <dd class="mono">{{ activeSimPhone(device, profiles) || '未设置号码' }}</dd>
          </div>
          <div>
            <dt>运营商与信号</dt>
            <dd>
              {{ activeSimCarrierLabel(device, profiles) || '未知运营商' }}
              <span class="muted">
                ·
                <span v-if="signalBars(device.cellularRssi) > 0" :class="['signal-meter', signalTone(device.cellularRssi)]" aria-hidden="true">
                  <i v-for="n in 4" :key="n" :class="{ lit: n <= signalBars(device.cellularRssi) }"></i>
                </span>
                {{ device.cellularRssi && device.cellularRssi < 0 ? `${device.cellularRssi} dBm` : '无实时信号' }}
              </span>
            </dd>
          </div>
          <div>
            <dt>当前 ICCID</dt>
            <dd class="mono">{{ device.iccid || '-' }}</dd>
          </div>
          <div>
            <dt>当前驻网 SMSC / VoWiFi</dt>
            <dd class="mono">
              {{ device.smsc ? `${device.smsc} (已匹配)` : '自动按运营商/IMSI 兜底' }}
              <span v-if="device.vowifiStatus && device.vowifiStatus !== 'idle'" :class="['status', statusClass(device.vowifiStatus)]" style="margin-left: 6px">
                VoWiFi: {{ device.vowifiStatus === 'registered' ? '已注册' : device.vowifiStatus }}
              </span>
              <span
                v-if="device.capabilities?.smsReadyNote"
                class="status warn"
                style="margin-left: 6px"
                :title="device.capabilities.smsReadyNote"
              >
                短信初始化告警
              </span>
            </dd>
          </div>
        </dl>

        <!-- Module Capability Matrix Badges -->
        <div class="capability-badge-row">
          <span
            v-for="cap in getDeviceCapabilityBadges(device)"
            :key="cap.key"
            :class="['cap-badge', `is-${cap.state}`]"
            :title="cap.detail"
          >
            <i class="cap-dot"></i>
            <span>{{ cap.label }}</span>
          </span>
        </div>

        <div class="slot-card-foot">
          <div class="slot-card-actions">
            <button class="btn small primary" type="button" @click="emit('openSend', device.id)">
              <AppIcon name="send" :size="13" />
              <span>发短信</span>
            </button>
            <button class="btn small" type="button" :disabled="device.status !== 'online'" @click="emit('openDialer', device.id)">
              <AppIcon name="phone" :size="13" />
              <span>通话</span>
            </button>
            <button class="btn small" type="button" @click="emit('openSms', device.id)">收件箱</button>
            <button class="btn small" type="button" @click="emit('openEsim', device.id)">卡池</button>
            <button class="btn small" type="button" @click="emit('openTools', device.id)">诊断</button>
          </div>

          <div class="device-power-row">
            <button
              v-if="device.status === 'online'"
              class="btn small"
              type="button"
              title="切换飞行模式 (CFUN 0/1) 重新搜网"
              @click="triggerDevicePowerAction(device, 'modem_airplane_toggle', '切换飞行模式', '正在进行的蜂窝连接将短暂中断并重新搜网。')"
            >
              重搜网
            </button>
            <button
              v-if="device.status === 'online'"
              class="btn small ghost-danger"
              type="button"
              :title="supportsHardwareReset(device) ? '拉低 EN 引脚断电硬重启' : '发送 AT 软重启指令'"
              @click="triggerDevicePowerAction(device, 'modem_hardreset', supportsHardwareReset(device) ? '硬重启模组' : '软重启模组', supportsHardwareReset(device) ? '确认拉低 EN 引脚断电重启该模组吗？' : '确认向该 USB 直连模组发送 AT 软重启指令吗？模组将短暂断开重连。')"
            >
              {{ supportsHardwareReset(device) ? '硬重启' : '软重启' }}
            </button>
            <button
              v-if="supportsHardwarePower(device) && !device.adminDisabled && device.status === 'online'"
              class="btn small ghost-danger"
              type="button"
              @click="triggerDevicePowerAction(device, 'modem_poweroff', '槽位关机断电', '关闭后该槽位不会自动恢复，可随时点击「上电开机」唤醒。')"
            >
              断电
            </button>
            <button
              v-else-if="supportsHardwarePower(device) && (device.adminDisabled || device.status !== 'online')"
              class="btn small primary"
              type="button"
              @click="triggerDevicePowerAction(device, 'modem_poweron', '槽位上电开机', '将重新拉高该槽位 EN 引脚并恢复模组供电。')"
            >
              上电
            </button>
            <button
              v-if="device.status !== 'online'"
              class="btn small ghost-danger"
              type="button"
              :disabled="deletingId === device.id"
              @click="emit('deleteDevice', device)"
            >
              <AppIcon name="trash" :size="13" />
              <span>{{ deletingId === device.id ? '移除中...' : '移除' }}</span>
            </button>
          </div>
        </div>
      </article>
    </div>

    <div v-else class="card empty top-gap">
      <b>当前筛选条件下暂无终端</b>
      <p>插入 ESP32-C3 USB 透明桥并点击上方“重新扫描串口”即可发现模组。</p>
    </div>

    <details v-if="archivedOfflineDevices.length > 0" class="card collapsible-card top-gap">
      <summary class="card-head collapsible-summary">
        <div>
          <b>历史离线终端归档（{{ archivedOfflineDevices.length }}）</b>
          <small>已断开的旧插槽记录，点击展开查看历史收件箱或安全移除</small>
        </div>
        <span class="status gray">点击展开 ▾</span>
      </summary>
      <div class="device-slot-cards" style="padding: 16px">
        <article
          v-for="device in archivedOfflineDevices"
          :key="`off-${device.id}`"
          class="card slot-card is-offline"
        >
          <div class="slot-card-head">
            <div class="slot-card-identity">
              <div class="slot-card-title-row">
                <span class="picker-status-dot is-offline"></span>
                <b :title="device.name">{{ displayDeviceName(device.name) }}</b>
              </div>
              <small class="mono">{{ device.deviceId }} · 最后活跃 {{ formatTime(device.lastSeenAt) }}</small>
            </div>
            <div class="toolbar">
              <span v-if="extractModemModel(device.hardwareModel)" class="slot-tag mono">
                {{ extractModemModel(device.hardwareModel) }}
              </span>
              <span class="status gray">离线</span>
            </div>
          </div>
          <div class="slot-card-foot">
            <div class="slot-card-actions">
              <button class="btn small" type="button" @click="emit('openSms', device.id)">历史短信</button>
              <button class="btn small" type="button" @click="emit('openEsim', device.id)">eSIM 快照</button>
            </div>
            <button
              class="btn small ghost-danger"
              type="button"
              :disabled="deletingId === device.id"
              @click="emit('deleteDevice', device)"
            >
              <AppIcon name="trash" :size="13" />
              <span>{{ deletingId === device.id ? '移除中...' : '移除记录' }}</span>
            </button>
          </div>
        </article>
      </div>
    </details>
  </section>
</template>
