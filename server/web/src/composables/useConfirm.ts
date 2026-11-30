import { ref } from 'vue'

export interface ConfirmOptions {
  title: string
  message: string
  confirmText?: string
  cancelText?: string
  danger?: boolean
}

interface ActiveConfirm extends ConfirmOptions {
  resolve: (accepted: boolean) => void
}

const activeConfirm = ref<ActiveConfirm | null>(null)

export function confirmDialog(options: ConfirmOptions): Promise<boolean> {
  if (activeConfirm.value) {
    activeConfirm.value.resolve(false)
  }
  return new Promise<boolean>((resolve) => {
    activeConfirm.value = {
      confirmText: '确认执行',
      cancelText: '取消',
      danger: false,
      ...options,
      resolve
    }
  })
}

export function resolveConfirmDialog(accepted: boolean) {
  const current = activeConfirm.value
  activeConfirm.value = null
  if (current) {
    current.resolve(accepted)
  }
}

export function useConfirmState() {
  return {
    activeConfirm,
    resolveConfirmDialog
  }
}
