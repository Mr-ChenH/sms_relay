<script setup lang="ts">
import type { Device, EsimProfile } from '../types'
import { activeSimCarrierLabel, activeSimPhone, shortDeviceName } from '../utils/ui'

defineProps<{
  device: Device
  profiles?: EsimProfile[]
  totalCount?: number
  clearLabel?: string
}>()

const emit = defineEmits<{
  clear: []
}>()
</script>

<template>
  <div class="scope-focus-bar">
    <div class="toolbar" style="min-width: 0">
      <span :class="['quiet-dot', device.status === 'online' ? 'ok' : '']"></span>
      <span>当前聚焦终端：<b>{{ shortDeviceName(device.name, 20) }}</b></span>
      <span v-if="activeSimCarrierLabel(device, profiles)" class="slot-tag">
        {{ activeSimCarrierLabel(device, profiles) }}
      </span>
      <span v-if="activeSimPhone(device, profiles)" class="muted mono" style="font-size: 12px">
        {{ activeSimPhone(device, profiles) }}
      </span>
    </div>
    <button class="btn small" type="button" @click="emit('clear')">
      {{ clearLabel || (totalCount !== undefined ? `查看全部 (${totalCount})` : '查看全部终端') }}
    </button>
  </div>
</template>
