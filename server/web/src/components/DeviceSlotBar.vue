<script setup lang="ts">
import { computed } from 'vue'
import type { Device } from '../types'
import { formatDeviceOption, shortDeviceName, sortDevices, statusClass } from '../utils/ui'

const selectedDeviceId = defineModel<string>('selectedDeviceId', { required: true })

const props = defineProps<{
  devices: Device[]
}>()

const sortedDevices = computed(() => sortDevices(props.devices))
const currentDevice = computed(() => props.devices.find((d) => d.id === selectedDeviceId.value) ?? sortedDevices.value[0] ?? null)

function signalText(dev: Device): string {
  if (!dev.cellularRssi || dev.cellularRssi > 0) return '信号未知'
  return `${dev.cellularRssi} dBm`
}
</script>

<template>
  <div v-if="sortedDevices.length > 0" class="card slot-context-bar">
    <div class="slot-context-pills">
      <span class="slot-context-label">当前目标插槽</span>
      <template v-if="sortedDevices.length <= 4">
        <button
          v-for="dev in sortedDevices"
          :key="dev.id"
          type="button"
          :class="['slot-pill', { active: dev.id === selectedDeviceId, offline: dev.status !== 'online' }]"
          @click="selectedDeviceId = dev.id"
        >
          <span :class="['picker-status-dot', dev.status === 'online' ? 'is-online' : 'is-offline']"></span>
          <b>{{ shortDeviceName(dev.name, 20) }}</b>
          <small v-if="dev.serialPort" class="mono">{{ dev.serialPort }}{{ dev.slot ? `#${dev.slot}` : '' }}</small>
          <small v-else>离线记录</small>
        </button>
      </template>
      <select v-else v-model="selectedDeviceId" class="field slot-select">
        <option v-for="dev in sortedDevices" :key="dev.id" :value="dev.id">
          {{ formatDeviceOption(dev) }}
        </option>
      </select>
    </div>

    <div v-if="currentDevice" class="slot-context-telemetry">
      <span :class="['status', statusClass(currentDevice.status)]">
        {{ currentDevice.status === 'online' ? '在线' : '离线' }}
      </span>
      <span class="slot-chip mono">{{ currentDevice.phoneNumber || '未设号码' }}</span>
      <span class="slot-chip">{{ currentDevice.operator || '未知运营商' }}</span>
      <span class="slot-chip">{{ signalText(currentDevice) }}</span>
      <slot name="extra" :device="currentDevice" />
    </div>
  </div>
</template>
