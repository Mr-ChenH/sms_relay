<script setup lang="ts">
import { onBeforeUnmount, onMounted } from 'vue'
import AppIcon from './AppIcon.vue'
import { useConfirmState } from '../composables/useConfirm'

const { activeConfirm, resolveConfirmDialog } = useConfirmState()

function onKeyDown(ev: KeyboardEvent) {
  if (!activeConfirm.value) return
  if (ev.key === 'Escape') {
    ev.preventDefault()
    resolveConfirmDialog(false)
  }
}

onMounted(() => window.addEventListener('keydown', onKeyDown))
onBeforeUnmount(() => window.removeEventListener('keydown', onKeyDown))
</script>

<template>
  <div
    v-if="activeConfirm"
    class="modal-backdrop confirm-backdrop"
    role="dialog"
    aria-modal="true"
    @click.self="resolveConfirmDialog(false)"
  >
    <div class="card confirm-modal">
      <div class="confirm-head">
        <span :class="['confirm-badge', activeConfirm.danger ? 'is-danger' : 'is-info']">
          <AppIcon :name="activeConfirm.danger ? 'alert' : 'info'" :size="18" />
        </span>
        <div>
          <b>{{ activeConfirm.title }}</b>
          <p>{{ activeConfirm.message }}</p>
        </div>
      </div>
      <div class="confirm-actions">
        <button class="btn" type="button" @click="resolveConfirmDialog(false)">
          {{ activeConfirm.cancelText || '取消' }}
        </button>
        <button
          :class="['btn', activeConfirm.danger ? 'danger' : 'primary']"
          type="button"
          autofocus
          @click="resolveConfirmDialog(true)"
        >
          {{ activeConfirm.confirmText || '确认' }}
        </button>
      </div>
    </div>
  </div>
</template>
