<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { getServerDateParts, useServerClock } from '../composables/useServerClock'
import { useTheme } from '../composables/useTheme'
import type { Device, EsimProfile, Page, VoWiFiStateSnapshot } from '../types'
import {
  activeSimCarrierLabel,
  activeSimPhone,
  mobileBottomNavItems,
  navItems,
  primaryNavPage,
  shortDeviceName,
  sortDevices,
  toDeviceSelectOptions,
  type DeviceSelectOptionItem
} from '../utils/ui'
import AppIcon from './AppIcon.vue'
import UiSelect from './UiSelect.vue'

const page = defineModel<Page>('page', { required: true })
const globalSearch = defineModel<string>('globalSearch', { required: true })
const selectedDeviceId = defineModel<string>('selectedDeviceId', { required: true })
const deviceScope = defineModel<string>('deviceScope', { default: 'all' })

const props = defineProps<{
  devices: Device[]
  profiles?: EsimProfile[]
  vowifiStates?: VoWiFiStateSnapshot[]
  allowAllScope?: boolean
  showDevicePicker?: boolean
  locked?: boolean
  refreshing?: boolean
  activeCallCount?: number
  unreadFailureCount?: number
  wsConnected?: boolean
  authRequired?: boolean
  fullBleed?: boolean
  clockOffsetMs?: number
  serverTimezone?: string
  serverUtcOffset?: string
}>()

const emit = defineEmits<{
  refresh: []
  globalSearch: []
  openCompose: []
  logout: []
}>()

const { theme, toggleTheme } = useTheme()
const {
  serverClockOffsetMs,
  serverTimezone: sharedServerTimezone,
  serverUtcOffset: sharedServerUtcOffset,
  browserTimezone
} = useServerClock()

function safeStorageGet(key: string): string | null {
  if (typeof window === 'undefined') return null
  try {
    return window.localStorage.getItem(key)
  } catch {
    return null
  }
}

function safeStorageSet(key: string, val: string) {
  if (typeof window === 'undefined') return
  try {
    window.localStorage.setItem(key, val)
  } catch {
    // ignore storage restriction
  }
}

const mobileDrawerOpen = ref(false)
const sidebarCollapsed = ref(safeStorageGet('smshub.sidebar') === 'collapsed')
const clockExpanded = ref(safeStorageGet('smshub.clockExpanded') === '1')
const nowMs = ref(Date.now())
let clockTimer: number | null = null

function scheduleNextClockTick() {
  if (typeof window === 'undefined') return
  if (clockTimer !== null) {
    window.clearTimeout(clockTimer)
    clockTimer = null
  }
  nowMs.value = Date.now()
  const delay = 1000 - (nowMs.value % 1000) + 6
  clockTimer = window.setTimeout(scheduleNextClockTick, delay)
}

function onClockVisibilityChange() {
  if (typeof document !== 'undefined' && !document.hidden) {
    scheduleNextClockTick()
  }
}

function toggleClockExpanded() {
  clockExpanded.value = !clockExpanded.value
  safeStorageSet('smshub.clockExpanded', clockExpanded.value ? '1' : '0')
}

const liveClock = computed(() => {
  const effectiveOffset = props.clockOffsetMs ?? serverClockOffsetMs.value
  const effectiveTz = (props.serverTimezone ?? sharedServerTimezone.value).trim()
  const effectiveUtc = (props.serverUtcOffset ?? sharedServerUtcOffset.value).trim()
  const syncedMs = nowMs.value + effectiveOffset
  const p = getServerDateParts(syncedMs)

  const hms = `${p.hour}:${p.minute}:${p.second}`
  const compact = `${p.month}-${p.day} ${hms}`
  const full = `${p.year}-${p.month}-${p.day} ${p.weekday} ${hms}`
  const tzName = (effectiveTz || browserTimezone || '本地时区').trim()
  const utcTag = effectiveUtc
  const tzDisplay = clockExpanded.value && utcTag && tzName !== utcTag ? `${tzName} (${utcTag})` : tzName
  const tooltip = effectiveTz
    ? `服务端实时时间：${full} · 时区 ${tzName}${utcTag && tzName !== utcTag ? ` (${utcTag})` : ''}（点击切换完整/精简显示）`
    : `当前实时时间：${full} · 时区 ${tzName}（点击切换完整/精简显示）`

  return { hms, compact, full, tzName, utcTag, tzDisplay, tooltip }
})
const searchDialogRef = ref<HTMLDialogElement | null>(null)
const searchInputRef = ref<HTMLInputElement | null>(null)
let previousFocusEl: HTMLElement | null = null

const sortedDevices = computed(() => sortDevices(props.devices))
const onlineCount = computed(() => props.devices.filter((d) => d.status === 'online').length)
const vowifiReadyCount = computed(() => {
  const activeLines = props.vowifiStates?.filter((s) => s.active).length ?? 0
  if (activeLines > 0) return activeLines
  return props.devices.filter((d) => d.vowifiStatus === 'registered').length
})
const concreteDeviceOptions = computed(() => toDeviceSelectOptions(props.devices, props.profiles))
const pickerOptions = computed<DeviceSelectOptionItem[]>(() => {
  if (!props.allowAllScope || props.devices.length <= 1) {
    return concreteDeviceOptions.value
  }
  return [
    {
      value: 'all',
      label: `全部终端 / SIM 卡 (${props.devices.length})`,
      sub: `在线 ${onlineCount.value} · 离线 ${Math.max(0, props.devices.length - onlineCount.value)}`,
      meta: '全局视图',
      dot: onlineCount.value > 0 ? 'ok' : 'off'
    },
    ...concreteDeviceOptions.value
  ]
})

const devicePickerVisible = computed(() => props.showDevicePicker !== false && sortedDevices.value.length > 0)

const pickerValue = computed<string>({
  get: () => {
    if (props.allowAllScope && props.devices.length > 1) {
      return deviceScope.value || 'all'
    }
    return selectedDeviceId.value
  },
  set: (val: string) => {
    if (val === 'all') {
      deviceScope.value = 'all'
      return
    }
    selectedDeviceId.value = val
    if (props.allowAllScope || deviceScope.value !== 'all') {
      deviceScope.value = val
    }
  }
})

const isAllScopeActive = computed(() => Boolean(props.allowAllScope && props.devices.length > 1 && pickerValue.value === 'all'))
const activePrimaryPage = computed(() => primaryNavPage(page.value))
const selectedDevice = computed(() => {
  if (isAllScopeActive.value) return null
  const targetId = pickerValue.value && pickerValue.value !== 'all' ? pickerValue.value : selectedDeviceId.value
  return props.devices.find((d) => d.id === targetId) ?? null
})
const selectedDeviceSimTag = computed(() => {
  const dev = selectedDevice.value
  if (!dev) return ''
  const carrier = activeSimCarrierLabel(dev, props.profiles)
  const devTitle = shortDeviceName(dev.name, 14)
  if (carrier && !devTitle.toLowerCase().includes(carrier.toLowerCase())) {
    return carrier.length <= 12 ? carrier : `${carrier.slice(0, 11)}…`
  }
  const phone = activeSimPhone(dev, props.profiles)
  if (phone) {
    return phone.length <= 12 ? phone : `…${phone.slice(-6)}`
  }
  return ''
})
const currentNav = computed(() => navItems.find((item) => item.page === activePrimaryPage.value))

watch(page, () => {
  mobileDrawerOpen.value = false
  closeSearchDialog(false)
})

watch(
  () => props.locked,
  (isLocked) => {
    if (isLocked) {
      mobileDrawerOpen.value = false
      closeSearchDialog(false)
    }
  }
)

function triggerDrawerRefresh() {
  emit('refresh')
  mobileDrawerOpen.value = false
}

function toggleSidebarCollapse() {
  sidebarCollapsed.value = !sidebarCollapsed.value
  safeStorageSet('smshub.sidebar', sidebarCollapsed.value ? 'collapsed' : 'expanded')
}

function openSearchDialog(toggle = false) {
  if (props.locked) return
  const dlg = searchDialogRef.value
  if (!dlg) return
  if (dlg.open || dlg.hasAttribute('open')) {
    if (toggle) {
      closeSearchDialog(true)
    } else {
      searchInputRef.value?.focus()
      searchInputRef.value?.select()
    }
    return
  }
  previousFocusEl = document.activeElement instanceof HTMLElement ? document.activeElement : null
  if (typeof dlg.showModal === 'function') {
    dlg.classList.remove('is-fallback-open')
    dlg.showModal()
  } else {
    dlg.classList.add('is-fallback-open')
    dlg.setAttribute('open', '')
  }
  void nextTick(() => {
    searchInputRef.value?.focus()
    searchInputRef.value?.select()
  })
}

function closeSearchDialog(restoreFocus = true) {
  const dlg = searchDialogRef.value
  if (dlg?.open || dlg?.hasAttribute('open')) {
    dlg.classList.remove('is-fallback-open')
    if (typeof dlg.close === 'function' && dlg.open) {
      dlg.close()
    } else {
      dlg.removeAttribute('open')
    }
  }
  const target = previousFocusEl
  previousFocusEl = null
  if (restoreFocus && target && target.isConnected) {
    void nextTick(() => {
      target.focus()
    })
  }
}

function onSearchDialogKeyDown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    ev.preventDefault()
    closeSearchDialog(true)
    return
  }
  if (ev.key !== 'Tab') return
  const dlg = searchDialogRef.value
  if (!dlg) return
  const focusables = Array.from(
    dlg.querySelectorAll<HTMLElement>('input:not([disabled]), button:not([disabled]), [tabindex]:not([tabindex="-1"])')
  )
  if (focusables.length === 0) return
  const first = focusables[0]
  const last = focusables[focusables.length - 1]
  if (ev.shiftKey && document.activeElement === first) {
    ev.preventDefault()
    last.focus()
  } else if (!ev.shiftKey && document.activeElement === last) {
    ev.preventDefault()
    first.focus()
  }
}

function submitGlobalSearch() {
  closeSearchDialog(false)
  emit('globalSearch')
}

function selectNav(target: Page) {
  page.value = target
  mobileDrawerOpen.value = false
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

function navBadge(target: Page): { text: string; tone: 'ok' | 'warn' | 'neutral' } | null {
  if (target === 'devices' && props.devices.length > 0) {
    return {
      text: `${onlineCount.value}/${props.devices.length}`,
      tone: onlineCount.value > 0 ? 'ok' : 'neutral'
    }
  }
  if (target === 'dialer') {
    if (props.activeCallCount && props.activeCallCount > 0) {
      return { text: '通话中', tone: 'warn' }
    }
    if (vowifiReadyCount.value > 0) {
      return {
        text: vowifiReadyCount.value > 1 ? `VoWiFi ×${vowifiReadyCount.value}` : 'VoWiFi',
        tone: 'ok'
      }
    }
  }
  if (target === 'routes' && props.unreadFailureCount && props.unreadFailureCount > 0) {
    return { text: String(props.unreadFailureCount), tone: 'warn' }
  }
  return null
}

function onGlobalKeyDown(ev: KeyboardEvent) {
  if (props.locked) return
  if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === 'k') {
    ev.preventDefault()
    openSearchDialog(false)
  }
}

onMounted(() => {
  window.addEventListener('keydown', onGlobalKeyDown)
  document.addEventListener('visibilitychange', onClockVisibilityChange)
  scheduleNextClockTick()
})
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onGlobalKeyDown)
  document.removeEventListener('visibilitychange', onClockVisibilityChange)
  if (clockTimer !== null) {
    window.clearTimeout(clockTimer)
    clockTimer = null
  }
})
</script>

<template>
  <div :class="['app', { 'is-sidebar-collapsed': sidebarCollapsed }]">
    <div v-if="mobileDrawerOpen" class="mobile-nav-backdrop" @click="mobileDrawerOpen = false"></div>

    <!-- Clean Linear/Tailscale Sidebar -->
    <aside
      :class="['sidebar', { 'is-open': mobileDrawerOpen, 'is-collapsed': sidebarCollapsed }]"
      :inert="locked || undefined"
    >
      <div class="brand-row">
        <div
          class="brand"
          role="button"
          tabindex="0"
          title="SMS Hub"
          @click="selectNav('overview')"
          @keydown.enter="selectNav('overview')"
        >
          <span class="brand-mark">
            <AppIcon name="inbox" :size="15" />
          </span>
          <div class="brand-copy">
            <b>SMS Hub</b>
          </div>
        </div>
        <button
          class="icon-btn sidebar-collapse-btn"
          type="button"
          :title="sidebarCollapsed ? '展开侧栏' : '折叠侧栏'"
          :aria-label="sidebarCollapsed ? '展开侧栏' : '折叠侧栏'"
          @click="toggleSidebarCollapse"
        >
          <AppIcon name="sidebar" :size="16" />
        </button>
        <button class="mobile-drawer-close" type="button" aria-label="关闭菜单" @click="mobileDrawerOpen = false">
          <AppIcon name="close" :size="18" />
        </button>
      </div>

      <nav class="nav" aria-label="主导航">
        <template v-for="item in navItems" :key="item.page">
          <div v-if="item.section" class="nav-label">{{ item.section }}</div>
          <button
            :class="['nav-item', { active: activePrimaryPage === item.page }]"
            type="button"
            :title="sidebarCollapsed ? item.label : undefined"
            :aria-label="sidebarCollapsed ? item.label : undefined"
            @click="selectNav(item.page)"
          >
            <AppIcon :name="item.icon" :size="16" />
            <span class="nav-item-text">{{ item.label }}</span>
            <span v-if="navBadge(item.page)" :class="['nav-badge', `is-${navBadge(item.page)?.tone}`]">
              {{ navBadge(item.page)?.text }}
            </span>
          </button>
        </template>
      </nav>

      <!-- Mobile-only live server clock & terminal switcher inside drawer -->
      <div class="drawer-clock-box">
        <div class="drawer-clock-head">
          <AppIcon name="clock" :size="13" />
          <span>实时时间</span>
          <span class="drawer-clock-actions">
            <span v-if="liveClock.utcTag" class="drawer-clock-offset mono">{{ liveClock.utcTag }}</span>
            <button
              class="drawer-refresh-btn"
              type="button"
              :disabled="refreshing"
              @click="triggerDrawerRefresh"
            >
              <AppIcon name="refresh" :size="11" :class="{ 'is-spinning': refreshing }" />
              <span>{{ refreshing ? '同步中' : '刷新' }}</span>
            </button>
          </span>
        </div>
        <b class="mono tabular-nums drawer-clock-time">{{ liveClock.full }}</b>
        <small class="mono drawer-clock-tz">{{ liveClock.tzName }}</small>
      </div>

      <div v-if="devicePickerVisible" class="drawer-device-box">
        <label>{{ allowAllScope && sortedDevices.length > 1 ? '当前视图终端 / SIM 范围' : '当前操作终端 / SIM' }}</label>
        <UiSelect
          v-model="pickerValue"
          :options="pickerOptions"
          size="sm"
          block
          :menu-header="allowAllScope && sortedDevices.length > 1 ? '切换页面显示范围或指定 SIM 卡' : '切换当前操作 SIM 终端'"
          aria-label="切换全局终端或 SIM 卡范围"
        />
      </div>

      <div
        class="sidebar-footer"
        role="button"
        tabindex="0"
        :title="`${onlineCount > 0 ? `${onlineCount} 路模组在线` : '暂无在线模组'} · ${liveClock.tooltip}`"
        @click="toggleClockExpanded"
        @keydown.enter="toggleClockExpanded"
      >
        <span :class="['sidebar-dot', onlineCount > 0 ? 'is-online' : 'is-offline']"></span>
        <div class="sidebar-footer-copy">
          <b>{{ onlineCount > 0 ? `${onlineCount} 路模组在线` : '离线待机' }}</b>
          <small>
            {{ wsConnected ? '实时同步' : '轮询同步' }} · <span class="mono tabular-nums">{{ clockExpanded ? liveClock.compact : liveClock.hms }}</span>
          </small>
        </div>
      </div>
    </aside>

    <div class="main">
      <!-- Lean Single-Row 52px Header (Integrated Sub-Nav + Live Telemetry Picker) -->
      <header class="topbar" :inert="locked || undefined">
        <button class="icon-btn mobile-menu-btn" type="button" aria-label="打开菜单" @click="mobileDrawerOpen = true">
          <AppIcon name="menu" :size="18" />
        </button>

        <div class="topbar-title-group">
          <b class="topbar-page-title">{{ currentNav?.label || 'SMS Hub' }}</b>
          <div v-if="$slots.subnav" class="topbar-subnav-desktop">
            <slot name="subnav" />
          </div>
        </div>

        <b class="topbar-mobile-title">{{ currentNav?.shortLabel || 'SMS Hub' }}</b>

        <div class="topbar-right">
          <UiSelect
            v-if="devicePickerVisible"
            v-model="pickerValue"
            :options="pickerOptions"
            align="right"
            :min-menu-width="310"
            :menu-header="allowAllScope && sortedDevices.length > 1 ? '切换显示范围（支持查看全部或聚焦单张 SIM 卡）' : '切换当前操作 SIM 终端'"
            aria-label="切换全局终端或 SIM 卡"
            trigger-class="topbar-device-picker"
          >
            <template #trigger="{ open: pickerOpen }">
              <template v-if="isAllScopeActive">
                <span :class="['picker-status-dot', onlineCount > 0 ? 'is-online' : 'is-offline']"></span>
                <span class="topbar-picker-value">全部终端 ({{ onlineCount }}/{{ sortedDevices.length }})</span>
              </template>
              <template v-else>
                <span :class="['picker-status-dot', selectedDevice?.status === 'online' ? 'is-online' : 'is-offline']"></span>
                <span class="topbar-picker-value">
                  {{ selectedDevice ? shortDeviceName(selectedDevice.name, 13) : '选择终端' }}
                  <span v-if="selectedDeviceSimTag" class="topbar-picker-sim hide-xs">· {{ selectedDeviceSimTag }}</span>
                </span>
                <span
                  v-if="selectedDevice?.status === 'online' && signalBars(selectedDevice.cellularRssi) > 0"
                  class="topbar-picker-telemetry hide-tablet"
                >
                  <span :class="['signal-meter', signalTone(selectedDevice.cellularRssi)]" aria-hidden="true">
                    <i v-for="n in 4" :key="n" :class="{ lit: n <= signalBars(selectedDevice.cellularRssi) }"></i>
                  </span>
                  <span class="mono">{{ selectedDevice.cellularRssi }}dBm</span>
                </span>
              </template>
              <AppIcon name="chevron-down" :size="13" :class="['topbar-picker-chevron', { 'is-open': pickerOpen }]" />
            </template>
          </UiSelect>

          <button
            class="icon-btn topbar-cmd-btn"
            type="button"
            title="全局搜索短信 (Ctrl+K)"
            aria-label="全局搜索"
            @click="openSearchDialog(true)"
          >
            <AppIcon name="search" :size="15" />
            <kbd class="topbar-cmd-kbd hide-tablet">Ctrl K</kbd>
          </button>

          <button
            class="icon-btn"
            type="button"
            :title="theme === 'dark' ? '切换浅色外观' : '切换深色外观'"
            :aria-label="theme === 'dark' ? '切换浅色外观' : '切换深色外观'"
            @click="toggleTheme"
          >
            <AppIcon :name="theme === 'dark' ? 'sun' : 'moon'" :size="15" />
          </button>

          <button
            class="icon-btn hide-xs"
            type="button"
            :disabled="refreshing"
            :title="refreshing ? '同步中' : '刷新数据'"
            @click="emit('refresh')"
          >
            <AppIcon name="refresh" :size="14" :class="{ 'is-spinning': refreshing }" />
          </button>

          <button
            class="btn primary small topbar-compose-btn"
            type="button"
            :disabled="devices.length === 0"
            title="发送短信"
            @click="emit('openCompose')"
          >
            <AppIcon name="send" :size="13" />
            <span class="hide-xs">发短信</span>
          </button>

          <button
            v-if="authRequired"
            class="icon-btn"
            type="button"
            title="锁定会话"
            @click="emit('logout')"
          >
            <AppIcon name="lock" :size="14" />
          </button>
        </div>
      </header>

      <!-- Mobile/Tablet Sub-Nav Ribbon (only shown when desktop topbar hides subnav) -->
      <div v-if="$slots.subnav" class="mobile-subnav-bar" :inert="locked || undefined">
        <slot name="subnav" />
      </div>

      <!-- Command-Palette Global Search Native Modal Dialog (built-in focus trap + Escape restore) -->
      <dialog
        ref="searchDialogRef"
        class="cmd-search-dialog"
        aria-label="全局搜索短信"
        @cancel.prevent="closeSearchDialog(true)"
        @click.self="closeSearchDialog(true)"
        @keydown="onSearchDialogKeyDown"
      >
        <form class="card cmd-search-box" @submit.prevent="submitGlobalSearch">
          <AppIcon name="search" :size="16" class="muted" />
          <input
            ref="searchInputRef"
            v-model="globalSearch"
            class="cmd-search-input"
            type="search"
            placeholder="搜索发送方、验证码或短信正文，回车跳转短信中心..."
          />
          <button class="btn small primary" type="submit">搜索</button>
          <button class="icon-btn" type="button" aria-label="关闭搜索" @click="closeSearchDialog(true)">
            <AppIcon name="close" :size="14" />
          </button>
        </form>
      </dialog>

      <main :class="['content', { 'is-fullbleed': fullBleed }]">
        <slot />
      </main>
    </div>

    <!-- Mobile Bottom Tab Bar (<768px) -->
    <nav class="mobile-tabbar" aria-label="底部快捷导航" :inert="locked || undefined">
      <button
        v-for="item in mobileBottomNavItems"
        :key="item.page"
        :class="['mobile-tab-item', { active: activePrimaryPage === item.page }]"
        type="button"
        @click="selectNav(item.page)"
      >
        <span class="mobile-tab-icon-wrap">
          <AppIcon :name="item.icon" :size="19" />
          <i v-if="item.page === 'dialer' && activeCallCount && activeCallCount > 0" class="mobile-tab-dot is-warn"></i>
        </span>
        <span>{{ item.shortLabel }}</span>
      </button>
      <button
        :class="['mobile-tab-item', { active: activePrimaryPage === 'devices' || activePrimaryPage === 'routes' || mobileDrawerOpen }]"
        type="button"
        @click="mobileDrawerOpen = true"
      >
        <span class="mobile-tab-icon-wrap">
          <AppIcon name="menu" :size="19" />
          <i v-if="unreadFailureCount && unreadFailureCount > 0" class="mobile-tab-dot is-warn"></i>
        </span>
        <span>更多</span>
      </button>
    </nav>
  </div>
</template>
