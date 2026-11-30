<script setup lang="ts">
import AppIcon from './AppIcon.vue'
import { useToast } from '../composables/useToast'

const { toasts, dismissToast } = useToast()

function iconFor(tone: string) {
  if (tone === 'success') return 'check'
  if (tone === 'error' || tone === 'warn') return 'alert'
  return 'info'
}
</script>

<template>
  <div class="toast-stack" role="status" aria-live="polite">
    <TransitionGroup name="toast-slide">
      <div v-for="item in toasts" :key="item.id" :class="['toast-card', `is-${item.tone}`]">
        <span class="toast-icon">
          <AppIcon :name="iconFor(item.tone)" :size="16" />
        </span>
        <span class="toast-text">{{ item.message }}</span>
        <button class="toast-close" type="button" aria-label="关闭通知" @click="dismissToast(item.id)">
          <AppIcon name="close" :size="14" />
        </button>
      </div>
    </TransitionGroup>
  </div>
</template>
