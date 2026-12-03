<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useTheme } from '../composables/useTheme'
import type { Device, Page } from '../types'
import { mobileBottomNavItems, navItems, primaryNavPage, shortDeviceName, sortDevices, toDeviceSelectOptions } from '../utils/ui'
import AppIcon from './AppIcon.vue'
import UiSelect from './UiSelect.vue'

const page = defineModel<Page>('page', { required: true })
const globalSearch = defineModel<string>('globalSearch', { required: true })
const selectedDeviceId = defineModel<string>('selectedDeviceId', { required: true })

const props = defineProps<{
  devices: Device[]
  refreshing?: boolean
  activeCallCount?: number
  unreadFailureCount?: number
  wsConnected?: boolean
  authRequired?: boolean
  fullBleed?: boolean
}>()

const emit = defineEmits<{
  refresh: []
  globalSearch: []
  openCompose: []
  logout: []
}>()

const { theme, toggleTheme } = useTheme()

const mobileDrawerOpen = ref(false)
const sidebarCollapsed = ref(
  typeof window !== 'undefined' && window.localStorage.getItem('smshub.sidebar') === 'collapsed'
)
const searchDialogRef = ref<HTMLDialogElement | null>(null)
const searchInputRef = ref<HTMLInputElement | null>(null)
let previousFocusEl: HTMLElement | null = null

const sortedDevices = computed(() => sortDevices(props.devices))
const deviceSelectOptions = computed(() => toDeviceSelectOptions(props.devices))
const activePrimaryPage = computed(() => primaryNavPage(page.value))
const onlineCount = computed(() => props.devices.filter((d) => d.status === 'online').length)
const vowifiReadyCount = computed(() => props.devices.filter((d) => d.vowifiStatus === 'registered').length)
const selectedDevice = computed(() => props.devices.find((d) => d.id === selectedDeviceId.value) ?? null)
const currentNav = computed(() => navItems.find((item) => item.page === activePrimaryPage.value))

watch(page, () => {
  mobileDrawerOpen.value = false
  closeSearchDialog(false)
})

function toggleSidebarCollapse() {
  sidebarCollapsed.value = !sidebarCollapsed.value
  if (typeof window !== 'undefined') {
    window.localStorage.setItem('smshub.sidebar', sidebarCollapsed.value ? 'collapsed' : 'expanded')
  }
}

function openSearchDialog(toggle = false) {
  const dlg = searchDialogRef.value
  if (!dlg) return
  if (dlg.open) {
    if (toggle) {
      closeSearchDialog(true)
    } else {
      searchInputRef.value?.focus()
      searchInputRef.value?.select()
    }
    return
  }
  previousFocusEl = document.activeElement instanceof HTMLElement ? document.activeElement : null
  dlg.showModal()
  void nextTick(() => {
    searchInputRef.value?.focus()
    searchInputRef.value?.select()
  })
}

function closeSearchDialog(restoreFocus = true) {
  const dlg = searchDialogRef.value
  if (dlg?.open) {
    dlg.close()
  }
  const target = previousFocusEl
  previousFocusEl = null
  if (restoreFocus && target && target.isConnected) {
    void nextTick(() => {
      target.focus()
    })
  }
}

function onSearchDialogBackdropClick(ev: MouseEvent) {
  if (ev.target === searchDialogRef.value) {
    closeSearchDialog(true)
  }
}

function onSearchDialogKeyDown(ev: KeyboardEvent) {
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
      return { text: `VoWiFi`, tone: 'ok' }
    }
  }
  if (target === 'routes' && props.unreadFailureCount && props.unreadFailureCount > 0) {
    return { text: String(props.unreadFailureCount), tone: 'warn' }
  }
  return null
}

function onGlobalKeyDown(ev: KeyboardEvent) {
  if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === 'k') {
    ev.preventDefault()
    openSearchDialog(false)
  }
}

onMounted(() => window.addEventListener('keydown', onGlobalKeyDown))
onBeforeUnmount(() => window.removeEventListener('keydown', onGlobalKeyDown))
</script>

<template>
  <div :class="['app', { 'is-sidebar-collapsed': sidebarCollapsed }]">
    <div v-if="mobileDrawerOpen" class="mobile-nav-backdrop" @click="mobileDrawerOpen = false"></div>

    <!-- Clean Linear/Tailscale Sidebar -->
    <aside :class="['sidebar', { 'is-open': mobileDrawerOpen, 'is-collapsed': sidebarCollapsed }]">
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
        <div class="nav-label">核心工作台</div>
        <button
          v-for="item in navItems.slice(0, 5)"
          :key="item.page"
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

        <div class="nav-label">系统与运维</div>
        <button
          v-for="item in navItems.slice(5)"
          :key="item.page"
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
      </nav>

      <!-- Mobile-only terminal switcher inside drawer -->
      <div v-if="sortedDevices.length > 0" class="drawer-device-box">
        <label>当前操作终端</label>
        <UiSelect
          v-model="selectedDeviceId"
          :options="deviceSelectOptions"
          size="sm"
          block
          menu-header="切换默认操作终端"
          aria-label="切换全局默认操作终端"
        />
      </div>

      <div class="sidebar-footer" :title="onlineCount > 0 ? `${onlineCount} 路模组在线` : '暂无在线模组'">
        <span :class="['sidebar-dot', onlineCount > 0 ? 'is-online' : 'is-offline']"></span>
        <div class="sidebar-footer-copy">
          <b>{{ onlineCount > 0 ? `${onlineCount} 路模组在线` : '离线待机' }}</b>
          <small>{{ wsConnected ? '实时同步中' : '轮询同步中' }}</small>
        </div>
      </div>
    </aside>

    <div class="main">
      <!-- Lean Single-Row 52px Header (Integrated Sub-Nav + Live Telemetry Picker) -->
      <header class="topbar">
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
            v-if="sortedDevices.length > 0"
            v-model="selectedDeviceId"
            :options="deviceSelectOptions"
            align="right"
            :min-menu-width="290"
            menu-header="切换全局默认操作终端"
            aria-label="切换全局默认操作终端"
            trigger-class="topbar-device-picker"
          >
            <template #trigger="{ open: pickerOpen }">
              <span :class="['picker-status-dot', selectedDevice?.status === 'online' ? 'is-online' : 'is-offline']"></span>
              <span class="topbar-picker-value">
                {{ selectedDevice ? shortDeviceName(selectedDevice.name, 14) : '选择终端' }}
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
      <div v-if="$slots.subnav" class="mobile-subnav-bar">
        <slot name="subnav" />
      </div>

      <!-- Command-Palette Global Search Native Modal Dialog (built-in focus trap + Escape restore) -->
      <dialog
        ref="searchDialogRef"
        class="cmd-search-dialog"
        aria-label="全局搜索短信"
        @cancel.prevent="closeSearchDialog(true)"
        @click="onSearchDialogBackdropClick"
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
    <nav class="mobile-tabbar" aria-label="底部快捷导航">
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
    </nav>
  </div>
</template>
