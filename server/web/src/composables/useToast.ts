import { ref } from 'vue'

export type ToastTone = 'success' | 'error' | 'warn' | 'info'

export interface ToastItem {
  id: number
  tone: ToastTone
  message: string
}

const toasts = ref<ToastItem[]>([])
let nextToastId = 1

export function pushToast(message: string, tone: ToastTone = 'info', durationMs = 3200) {
  if (!message) return
  const id = nextToastId++
  toasts.value = [...toasts.value.slice(-3), { id, tone, message }]
  if (durationMs > 0) {
    window.setTimeout(() => {
      dismissToast(id)
    }, durationMs)
  }
}

export function dismissToast(id: number) {
  toasts.value = toasts.value.filter((item) => item.id !== id)
}

export function useToast() {
  return {
    toasts,
    toastSuccess: (msg: string) => pushToast(msg, 'success', 2800),
    toastError: (msg: string) => pushToast(msg, 'error', 4800),
    toastWarn: (msg: string) => pushToast(msg, 'warn', 3800),
    toastInfo: (msg: string) => pushToast(msg, 'info', 2800),
    dismissToast
  }
}
