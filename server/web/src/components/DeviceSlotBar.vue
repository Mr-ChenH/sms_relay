<script setup lang="ts">
import { computed } from 'vue'
import type { Device, VoWiFiStateSnapshot } from '../types'
import { shortDeviceName, sortDevices, statusClass, toDeviceSelectOptions } from '../utils/ui'
import UiSelect from './UiSelect.vue'

const selectedDeviceId = defineModel<string>('selectedDeviceId', { required: true })

const props = defineProps<{
  devices: Device[]
  vowifiStates?: VoWiFiStateSnapshot[]
}>()

const sortedDevices = computed(() => sortDevices(props.devices))
const deviceOptions = computed(() => toDeviceSelectOptions(props.devices))
const currentDevice = computed(() => props.devices.find((d) => d.id === selectedDeviceId.value) ?? sortedDevices.value[0] ?? null)
const activeVoWiFiCount = computed(() => {
  const devId = currentDevice.value?.id
  if (!devId || !props.vowifiStates?.length) return 0
  return props.vowifiStates.filter((s) => s.deviceId === devId && s.active).length
})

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
  <div v-if="sortedDevices.length > 0" class="slot-ribbon">
    <div class="slot-ribbon-tabs">
      <template v-if="sortedDevices.length <= 4">
        <button
          v-for="dev in sortedDevices"
          :key="dev.id"
          type="button"
          :class="['slot-ribbon-pill', { active: dev.id === selectedDeviceId, offline: dev.status !== 'online' }]"
          @click="selectedDeviceId = dev.id"
        >
          <span :class="['picker-status-dot', dev.status === 'online' ? 'is-online' : 'is-offline']"></span>
          <b>{{ shortDeviceName(dev.name, 18) }}</b>
          <small v-if="dev.serialPort" class="mono">{{ dev.serialPort }}{{ dev.slot ? `#${dev.slot}` : '' }}</small>
          <small v-else>离线</small>
        </button>
      </template>
      <UiSelect
        v-else
        v-model="selectedDeviceId"
        :options="deviceOptions"
        size="sm"
        :min-menu-width="260"
        trigger-class="slot-select"
        aria-label="选择槽位终端"
      />
    </div>

    <div v-if="currentDevice" class="slot-ribbon-telemetry">
      <span :class="['status', statusClass(currentDevice.status)]">
        {{ currentDevice.status === 'online' ? '在线' : '离线' }}
      </span>
      <span v-if="activeVoWiFiCount > 0" class="status ok">
        {{ activeVoWiFiCount > 1 ? `VoWiFi ×${activeVoWiFiCount} 常驻` : 'VoWiFi 在线' }}
      </span>
      <span v-if="currentDevice.phoneNumber" class="slot-chip mono">{{ currentDevice.phoneNumber }}</span>
      <span class="slot-chip">{{ currentDevice.operator || '未知运营商' }}</span>
      <span class="slot-chip mono">
        <span v-if="signalBars(currentDevice.cellularRssi) > 0" :class="['signal-meter', signalTone(currentDevice.cellularRssi)]" aria-hidden="true">
          <i v-for="n in 4" :key="n" :class="{ lit: n <= signalBars(currentDevice.cellularRssi) }"></i>
        </span>
        {{ currentDevice.cellularRssi && currentDevice.cellularRssi < 0 ? `${currentDevice.cellularRssi} dBm` : '无信号' }}
      </span>
      <slot name="extra" :device="currentDevice" />
    </div>
  </div>
</template>
