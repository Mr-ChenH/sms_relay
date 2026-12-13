<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { api } from '../api'
import { useToast } from '../composables/useToast'
import type { BridgeSlotStatus, BridgeStatus, PublicConfig } from '../types'
import AppIcon from './AppIcon.vue'

const props = defineProps<{
  refreshTick?: number
}>()

const emit = defineEmits<{
  rescan: []
}>()

const { toastSuccess, toastWarn, toastError } = useToast()

const publicConfig = ref<PublicConfig | null>(null)
const bridges = ref<BridgeStatus[]>([])
const rescanBusy = ref(false)
const slotPowerBusyKey = ref('')
const showWiring = ref(false)
const showBridgeDetails = ref(false)

const hasInactiveBridgeSlot = computed(() =>
  bridges.value.some((b) => (b.slotStates || []).some((s) => !s.active))
)

function isDirectBridge(b: BridgeStatus): boolean {
  return b.firmware === 'direct-usb-at'
}

function formatUptime(sec: number) {
  if (!sec || sec <= 0) return '-'
  if (sec < 60) return `${sec} 秒`
  if (sec < 3600) return `${Math.floor(sec / 60)} 分钟`
  const h = Math.floor(sec / 3600)
  const m = Math.floor((sec % 3600) / 60)
  return `${h} 小时 ${m} 分`
}

async function loadBridgeInfo() {
  try {
    const [cfg, list] = await Promise.all([
      api.get<PublicConfig>('/api/admin/public-config'),
      api.get<BridgeStatus[]>('/api/admin/bridges')
    ])
    publicConfig.value = cfg
    bridges.value = list || []
  } catch {
    // non-fatal on initial load
  }
}

async function rescanPorts() {
  if (rescanBusy.value) return
  rescanBusy.value = true
  try {
    bridges.value = await api.post<BridgeStatus[]>('/api/admin/bridges/rescan', {})
    if (bridges.value.length > 0) {
      toastSuccess(`串口扫描完成：发现 ${bridges.value.length} 台在线 USB 桥接器`)
    } else {
      toastWarn('未探测到 ESP32-C3 USB 透明桥，请检查数据线与端口占用')
    }
    emit('rescan')
  } catch (err) {
    toastError(err instanceof Error ? err.message : '串口扫描失败')
  } finally {
    rescanBusy.value = false
  }
}

async function toggleBridgeSlotPower(bridge: BridgeStatus, slot: BridgeSlotStatus, powerOn: boolean) {
  const key = `${bridge.bridgeId}:${slot.slot}`
  if (slotPowerBusyKey.value) return
  slotPowerBusyKey.value = key
  try {
    const res = await api.post<{ slot: BridgeSlotStatus; bridges?: BridgeStatus[] }>(
      `/api/admin/bridges/${encodeURIComponent(bridge.bridgeId)}/slots/${slot.slot}/power`,
      { powerOn }
    )
    if (res.bridges) {
      bridges.value = res.bridges
    } else {
      await loadBridgeInfo()
    }
    toastSuccess(powerOn ? `已开启 ${bridge.bridgeId} 插槽 ${slot.slot} 并上线模组` : `已关闭 ${bridge.bridgeId} 插槽 ${slot.slot}`)
    emit('rescan')
  } catch (err) {
    toastError(err instanceof Error ? err.message : powerOn ? '开启插槽失败' : '关闭插槽失败')
    await loadBridgeInfo()
  } finally {
    slotPowerBusyKey.value = ''
  }
}

onMounted(() => {
  void loadBridgeInfo()
})

watch(
  () => props.refreshTick,
  (tick, prev) => {
    if (tick !== undefined && prev !== undefined && tick !== prev) {
      void loadBridgeInfo()
    }
  }
)
</script>

<template>
  <div class="card setup-guide">
    <div class="setup-compact-bar">
      <div class="setup-compact-info">
        <span :class="['metric-icon', bridges.length > 0 ? 'is-ok' : 'is-muted']">
          <AppIcon name="cpu" :size="16" />
        </span>
        <div>
          <div class="toolbar">
            <b>ESP32-C3 透明桥 / USB 直连模组</b>
            <span :class="['status', bridges.length > 0 ? 'ok' : 'gray']">
              {{ bridges.length > 0 ? `已连接 ${bridges.length} 台` : '未检测到硬件设备' }}
            </span>
            <span class="slot-tag mono">策略 {{ publicConfig?.serialPorts || 'auto' }}</span>
          </div>
          <small v-if="bridges.length === 0">
            支持接入刷入 <code>usb-bridge</code> 固件的 ESP32-C3 透明桥，或直接将 ML307 / CLM920 等 4G 模组通过 USB 插入宿主机自动识别。
          </small>
        </div>
      </div>

      <div class="toolbar">
        <button v-if="bridges.length > 0" class="btn small" type="button" @click="showBridgeDetails = !showBridgeDetails">
          {{ showBridgeDetails ? '收起桥接详情' : `桥接详情 (${bridges.map((b) => b.port).join(', ')})` }}
        </button>
        <button class="btn small" type="button" @click="showWiring = !showWiring">
          {{ showWiring ? '收起接线图' : '双槽接线图' }}
        </button>
        <button class="btn small primary" type="button" :disabled="rescanBusy" @click="rescanPorts">
          <AppIcon name="refresh" :size="13" :class="{ 'is-spinning': rescanBusy }" />
          <span>{{ rescanBusy ? '扫描中...' : '重新扫描串口' }}</span>
        </button>
      </div>
    </div>

    <div v-if="bridges.length > 0 && (showBridgeDetails || hasInactiveBridgeSlot)" class="bridge-topo-strip">
      <div v-for="b in bridges" :key="b.port" class="bridge-card">
        <div class="bridge-card-head">
          <div>
            <span class="status ok">{{ b.port }}</span>
            <b class="mono">{{ b.bridgeId }}</b>
          </div>
          <small class="mono">{{ b.firmware }}</small>
        </div>
        <div class="bridge-card-stats">
          <div><span>活跃模组插槽</span><b>{{ b.activeSlots }} / {{ b.slots }} 路</b></div>
          <div v-if="!isDirectBridge(b)"><span>桥接空闲内存</span><b>{{ b.freeHeapKb }} KB</b></div>
          <div v-else><span>连接模式</span><b>USB 原生直连</b></div>
          <div><span>运行时长</span><b>{{ formatUptime(b.uptimeSec) }}</b></div>
        </div>
        <div v-if="b.slotStates && b.slotStates.length > 0" class="toolbar top-gap" style="flex-wrap: wrap; gap: 8px">
          <div
            v-for="st in b.slotStates"
            :key="st.deviceId"
            class="toolbar"
            style="gap: 6px; padding: 4px 8px; border: 1px solid var(--border); border-radius: 8px"
          >
            <span class="mono" style="font-size: 12px">{{ isDirectBridge(b) ? 'USB 直连' : `插槽 ${st.slot}` }}</span>
            <span v-if="b.identityProvisional" class="status warn" title="尚未读到唯一 IMEI 或物理序列号，已暂停复用历史设备记录">
              待确认 IMEI
            </span>
            <span v-else :class="['status', st.active ? 'ok' : st.powerOn ? 'warn' : 'gray']">
              {{ st.active ? '在线' : st.powerOn ? '已供电/未响应' : '已关机' }}
            </span>
            <template v-if="!isDirectBridge(b)">
              <button
                v-if="!st.active"
                class="btn small primary"
                type="button"
                :disabled="Boolean(slotPowerBusyKey)"
                @click="toggleBridgeSlotPower(b, st, true)"
              >
                {{ slotPowerBusyKey === `${b.bridgeId}:${st.slot}` ? '开机中...' : '显式开机' }}
              </button>
              <button
                v-else
                class="btn small"
                type="button"
                :disabled="Boolean(slotPowerBusyKey)"
                @click="toggleBridgeSlotPower(b, st, false)"
              >
                {{ slotPowerBusyKey === `${b.bridgeId}:${st.slot}` ? '关机中...' : '关机' }}
              </button>
            </template>
          </div>
        </div>
      </div>
    </div>

    <div v-if="showWiring" class="setup-wiring-drawer">
      <b>双硬件 UART 接线速查（115200 8N1，ESP32-C3 与模组必须共地）</b>
      <ol class="setup-steps">
        <li><b>插槽 1（UART1，兼容旧接线）</b>：<code class="mono">GPIO3 → RX</code>，<code class="mono">GPIO4 ← TX</code>，<code class="mono">GPIO5 → EN</code></li>
        <li><b>插槽 2（UART0，扩展第 2 块模组）</b>：<code class="mono">GPIO6 → RX</code>，<code class="mono">GPIO7 ← TX</code>，<code class="mono">GPIO10 → EN</code></li>
        <li><b>多路供电提示</b>：空插槽自动忽略；双模组或多块桥接板请配合带独立 5V 供电的 USB Hub。</li>
      </ol>
    </div>
  </div>
</template>
