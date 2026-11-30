<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { Device, Page } from '../types'
import { formatDeviceOption, mobileBottomNavItems, navItems, primaryNavPage, shortDeviceName, sortDevices } from '../utils/ui'
import AppIcon from './AppIcon.vue'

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
}>()

const emit = defineEmits<{
  refresh: []
  globalSearch: []
  openCompose: []
  logout: []
}>()

const mobileDrawerOpen = ref(false)

const sortedDevices = computed(() => sortDevices(props.devices))
const activePrimaryPage = computed(() => primaryNavPage(page.value))
const onlineCount = computed(() => props.devices.filter((d) => d.status === 'online').length)
const vowifiReadyCount = computed(() => props.devices.filter((d) => d.vowifiStatus === 'registered').length)
const selectedDevice = computed(() => props.devices.find((d) => d.id === selectedDeviceId.value) ?? null)
const currentNav = computed(() => navItems.find((item) => item.page === activePrimaryPage.value))

watch(page, () => {
  mobileDrawerOpen.value = false
})

function selectNav(target: Page) {
  page.value = target
  mobileDrawerOpen.value = false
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
      return { text: `VoWiFi ${vowifiReadyCount.value}`, tone: 'ok' }
    }
  }
  if (target === 'routes' && props.unreadFailureCount && props.unreadFailureCount > 0) {
    return { text: String(props.unreadFailureCount), tone: 'warn' }
  }
  return null
}
</script>

<template>
  <div class="app">
    <!-- Mobile Drawer Backdrop -->
    <div v-if="mobileDrawerOpen" class="mobile-nav-backdrop" @click="mobileDrawerOpen = false"></div>

    <!-- Desktop Sidebar & Mobile Slide-Over Drawer -->
    <aside :class="['sidebar', { 'is-open': mobileDrawerOpen }]">
      <div class="brand-row">
        <div class="brand" role="button" tabindex="0" @click="selectNav('overview')" @keydown.enter="selectNav('overview')">
          <span class="brand-mark">
            <AppIcon name="inbox" :size="17" />
          </span>
          <div class="brand-copy">
            <b>SMS Hub</b>
            <small>USB 桥接短信与 eSIM 中枢</small>
          </div>
        </div>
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
            @click="selectNav(item.page)"
          >
            <AppIcon :name="item.icon" :size="17" />
            <span class="nav-item-text">{{ item.label }}</span>
            <span v-if="navBadge(item.page)" :class="['nav-badge', `is-${navBadge(item.page)?.tone}`]">
              {{ navBadge(item.page)?.text }}
            </span>
          </button>
        </template>
      </nav>

      <!-- Mobile-only terminal switcher inside drawer -->
      <div v-if="sortedDevices.length > 0" class="drawer-device-box">
        <label>当前操作终端</label>
        <select v-model="selectedDeviceId" class="field drawer-device-select">
          <option v-for="device in sortedDevices" :key="device.id" :value="device.id">
            {{ formatDeviceOption(device) }}
          </option>
        </select>
      </div>

      <div class="sidebar-footer">
        <span :class="['sidebar-dot', onlineCount > 0 ? 'is-online' : 'is-offline']"></span>
        <div class="sidebar-footer-copy">
          <b>{{ onlineCount > 0 ? `${onlineCount} 路模组在线` : '暂无在线模组' }}</b>
          <small>{{ wsConnected ? 'WebSocket 实时流已连接' : '轮询自动同步模式' }}</small>
        </div>
      </div>
    </aside>

    <div class="main">
      <header class="topbar">
        <button class="icon-btn mobile-menu-btn" type="button" aria-label="打开菜单" @click="mobileDrawerOpen = true">
          <AppIcon name="menu" :size="19" />
        </button>

        <div class="topbar-breadcrumb">
          <span class="muted">{{ currentNav?.group || '控制台' }}</span>
          <b>{{ currentNav?.label || 'SMS Hub' }}</b>
        </div>

        <div class="topbar-search-wrap">
          <AppIcon name="search" :size="15" class="topbar-search-icon" />
          <input
            v-model="globalSearch"
            class="topbar-search"
            type="search"
            placeholder="搜索发送方、验证码或短信正文，回车直达..."
            @keydown.enter="emit('globalSearch')"
          />
        </div>

        <div class="topbar-right">
          <div v-if="sortedDevices.length > 0" class="topbar-device-picker" title="点击切换全局默认操作终端">
            <span :class="['picker-status-dot', selectedDevice?.status === 'online' ? 'is-online' : 'is-offline']"></span>
            <span class="topbar-picker-label">终端</span>
            <span class="topbar-picker-value">
              {{ selectedDevice ? shortDeviceName(selectedDevice.name, 16) : '选择终端' }}
              <small class="topbar-picker-sub">
                · {{ selectedDevice?.status === 'online' ? (selectedDevice.serialPort || selectedDevice.operator || '在线') : '离线' }}
              </small>
            </span>
            <span class="topbar-picker-caret" aria-hidden="true">▾</span>
            <select v-model="selectedDeviceId" class="topbar-select-overlay" aria-label="切换全局默认操作终端">
              <option v-for="device in sortedDevices" :key="device.id" :value="device.id">
                {{ formatDeviceOption(device) }}
              </option>
            </select>
          </div>

          <button
            class="btn icon-action-btn"
            type="button"
            :disabled="refreshing"
            :title="refreshing ? '正在同步数据' : '刷新当前视图'"
            @click="emit('refresh')"
          >
            <AppIcon name="refresh" :size="15" :class="{ 'is-spinning': refreshing }" />
            <span class="hide-xs">{{ refreshing ? '同步中' : '刷新' }}</span>
          </button>

          <button
            class="btn primary"
            type="button"
            :disabled="devices.length === 0"
            @click="emit('openCompose')"
          >
            <AppIcon name="send" :size="15" />
            <span>发短信</span>
          </button>

          <button
            v-if="authRequired"
            class="btn icon-action-btn"
            type="button"
            title="锁定管理员会话"
            @click="emit('logout')"
          >
            <AppIcon name="lock" :size="15" />
          </button>
        </div>
      </header>

      <main class="content">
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
        <AppIcon :name="item.icon" :size="19" />
        <span>{{ item.shortLabel }}</span>
      </button>
    </nav>
  </div>
</template>
