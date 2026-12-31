import { ref } from 'vue'

export type ThemeMode = 'light' | 'dark'

const STORAGE_KEY = 'smshub.theme'

function safeReadTheme(): string | null {
  if (typeof window === 'undefined') return null
  try {
    return window.localStorage.getItem(STORAGE_KEY)
  } catch {
    return null
  }
}

function safeWriteTheme(next: ThemeMode) {
  if (typeof window === 'undefined') return
  try {
    window.localStorage.setItem(STORAGE_KEY, next)
  } catch {
    // ignore storage quota or privacy-mode restriction
  }
}

function detectInitialTheme(): ThemeMode {
  const saved = safeReadTheme()
  if (saved === 'light' || saved === 'dark') return saved
  try {
    if (typeof window !== 'undefined' && window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches) {
      return 'dark'
    }
  } catch {
    // ignore legacy matchMedia error
  }
  return 'light'
}

const theme = ref<ThemeMode>(detectInitialTheme())

function applyTheme(next: ThemeMode, persist = true) {
  theme.value = next
  if (typeof document !== 'undefined') {
    document.documentElement.setAttribute('data-theme', next)
    document.documentElement.style.colorScheme = next
  }
  if (persist) {
    safeWriteTheme(next)
  }
}

applyTheme(theme.value, false)

export function useTheme() {
  function toggleTheme() {
    applyTheme(theme.value === 'dark' ? 'light' : 'dark', true)
  }

  return {
    theme,
    setTheme: (next: ThemeMode) => applyTheme(next, true),
    toggleTheme
  }
}
