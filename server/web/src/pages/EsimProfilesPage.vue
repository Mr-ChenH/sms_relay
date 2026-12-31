<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import type { Device, EsimProfile, EsimSubscription } from '../types'
import {
  activeSimCarrierLabel,
  formatTime,
  normalizeIccidKey,
  shortDeviceName,
  statusClass,
  trustedDetectedPhone
} from '../utils/ui'

const props = defineProps<{
  profiles: EsimProfile[]
  devices: Device[]
  subscriptions: EsimSubscription[]
  savingId: string
  deletingId?: string
  initialQuery?: string
}>()

const emit = defineEmits<{
  refresh: []
  openCards: []
  save: [profile: EsimProfile, country: string, phoneNumber: string, smsc: string]
  enableProfile: [profile: EsimProfile]
  configureSubscription: [profile: EsimProfile]
  deleteProfile: [profile: EsimProfile]
}>()

type QuickFilter = 'all' | 'enabled' | 'incomplete' | 'subscribed' | 'missing'

const deviceId = defineModel<string>('deviceId', { default: 'all' })

const query = ref(props.initialQuery || '')
const quickFilter = ref<QuickFilter>('all')
const editingId = ref('')
const drafts = reactive<Record<string, { country: string; phoneNumber: string; smsc: string }>>({})
const safeProfiles = computed(() => (Array.isArray(props.profiles) ? props.profiles : []))
const safeDevices = computed(() => (Array.isArray(props.devices) ? props.devices : []))
const safeSubscriptions = computed(() => (Array.isArray(props.subscriptions) ? props.subscriptions : []))

const scopedDevice = computed(() =>
  deviceId.value && deviceId.value !== 'all' ? safeDevices.value.find((d) => d.id === deviceId.value) ?? null : null
)

function ensureProfileDraft(profile: EsimProfile) {
  if (!profile?.id) return
  if (!drafts[profile.id]) {
    drafts[profile.id] = {
      country: profile.country || '',
      phoneNumber: profile.phoneNumber || '',
      smsc: profile.smsc || ''
    }
  }
}

watch(
  () => props.initialQuery,
  (val) => {
    if (val !== undefined) query.value = val
  }
)

watch(
  safeProfiles,
  (list) => {
    for (const profile of list) {
      ensureProfileDraft(profile)
    }
  },
  { immediate: true }
)

function safeLocaleCompare(a: string, b: string): number {
  try {
    return a.localeCompare(b, 'zh-CN')
  } catch {
    return a < b ? -1 : a > b ? 1 : 0
  }
}

const scopedProfiles = computed(() =>
  deviceId.value === 'all' ? safeProfiles.value : safeProfiles.value.filter((profile) => profile.deviceId === deviceId.value)
)
const missingCount = computed(() => scopedProfiles.value.filter((profile) => !profile.available).length)
const incompleteCount = computed(() => scopedProfiles.value.filter((profile) => !profile.country || !profile.phoneNumber).length)
const enabledCount = computed(() => scopedProfiles.value.filter((profile) => profile.available && profile.state === 'enabled').length)
const subscribedCount = computed(() => scopedProfiles.value.filter((profile) => Boolean(subscriptionFor(profile))).length)

const rows = computed(() =>
  safeProfiles.value
    .filter((profile) => {
      if (!profile?.id) return false
      ensureProfileDraft(profile)
      const sub = subscriptionFor(profile)
      if (quickFilter.value === 'enabled' && !(profile.available && profile.state === 'enabled')) return false
      if (quickFilter.value === 'incomplete' && Boolean(profile.country && profile.phoneNumber)) return false
      if (quickFilter.value === 'subscribed' && !sub) return false
      if (quickFilter.value === 'missing' && profile.available) return false
      if (deviceId.value !== 'all' && profile.deviceId !== deviceId.value) return false

      const device = safeDevices.value.find((item) => item.id === profile.deviceId)
      const text = [
        profile.iccid,
        profile.aid,
        profile.nickname,
        profile.profileName,
        profile.provider,
        profile.country,
        profile.phoneNumber,
        profile.detectedPhoneNumber,
        profile.smsc,
        device?.name,
        device?.deviceId
      ]
        .join(' ')
        .toLowerCase()
      return text.includes((query.value || '').trim().toLowerCase())
    })
    .sort((a, b) => {
      const priority = (profile: EsimProfile) => {
        if (profile.available && profile.state === 'enabled') return 0
        if (!profile.country || !profile.phoneNumber) return 1
        if (profile.available) return 2
        return 3
      }
      return priority(a) - priority(b) || safeLocaleCompare(profileLabel(a), profileLabel(b))
    })
)

function clearFilters() {
  query.value = ''
  quickFilter.value = 'all'
  deviceId.value = 'all'
  editingId.value = ''
}

function startEdit(profile: EsimProfile) {
  drafts[profile.id] = {
    country: profile.country || '',
    phoneNumber: profile.phoneNumber || '',
    smsc: profile.smsc || ''
  }
  editingId.value = profile.id
}

function cancelEdit(profile: EsimProfile) {
  drafts[profile.id] = {
    country: profile.country || '',
    phoneNumber: profile.phoneNumber || '',
    smsc: profile.smsc || ''
  }
  editingId.value = ''
}

function saveEdit(profile: EsimProfile) {
  const draft = drafts[profile.id]
  if (!draft || !hasChanges(profile)) return
  emit('save', profile, draft.country.trim(), draft.phoneNumber.trim(), draft.smsc.trim())
  editingId.value = ''
}

function quickAdoptPhone(profile: EsimProfile) {
  const detected = trustedDetectedPhone(profile)
  if (!detected) return
  emit('save', profile, profile.country || '', detected, profile.smsc || '')
}

function useDetectedPhoneInDraft(profile: EsimProfile) {
  const detected = trustedDetectedPhone(profile)
  if (!detected) return
  if (!drafts[profile.id]) startEdit(profile)
  drafts[profile.id].phoneNumber = detected
}

function hasChanges(profile: EsimProfile) {
  const draft = drafts[profile.id]
  return (
    !!draft &&
    (draft.country.trim() !== (profile.country || '') ||
      draft.phoneNumber.trim() !== (profile.phoneNumber || '') ||
      draft.smsc.trim() !== (profile.smsc || ''))
  )
}

function deviceFor(profile: EsimProfile) {
  return safeDevices.value.find((device) => device.id === profile.deviceId)
}

function subscriptionFor(profile: EsimProfile) {
  return safeSubscriptions.value.find((sub) => sub.profileId === profile.id)
}

function effectiveSmscLabel(profile: EsimProfile): string {
  if (profile.smsc) return `${profile.smsc} (自定义)`
  const dev = deviceFor(profile)
  if (dev?.iccid && normalizeIccidKey(dev.iccid) === normalizeIccidKey(profile.iccid) && dev.smsc) {
    return `${dev.smsc} (当前生效)`
  }
  const hint = `${profile.provider || ''} ${profile.profileName || ''} ${profile.nickname || ''}`.toLowerCase()
  if (hint.includes('giffgaff')) return '+447802002606 (字典)'
  if (hint.includes('educom') || hint.includes('drei')) return '+4366000660 (字典)'
  if (hint.includes('simyo')) return '+31653131313 (字典)'
  if (hint.includes('dito')) return '+639910000005 (字典)'
  if (hint.includes('mtx')) return '+352691000999 (字典)'
  return '自动按运营商/IMSI 匹配'
}

function profileLabel(profile: EsimProfile) {
  return profile.nickname || profile.profileName || profile.provider || '未命名 Profile'
}
</script>

<template>
  <section class="page profile-management-page">

    <div class="card inbox-toolbar-card">
      <div class="toolbar" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
        <div class="filter-pills">
          <button :class="['pill-btn', { active: quickFilter === 'all' }]" type="button" @click="quickFilter = 'all'">
            全部 ({{ scopedProfiles.length }})
          </button>
          <button :class="['pill-btn', { active: quickFilter === 'enabled' }]" type="button" @click="quickFilter = 'enabled'">
            当前启用 ({{ enabledCount }})
          </button>
          <button :class="['pill-btn', { active: quickFilter === 'incomplete' }]" type="button" @click="quickFilter = 'incomplete'">
            待补全号码/地区 ({{ incompleteCount }})
          </button>
          <button :class="['pill-btn', { active: quickFilter === 'subscribed' }]" type="button" @click="quickFilter = 'subscribed'">
            已配保号 ({{ subscribedCount }})
          </button>
          <button v-if="missingCount > 0" :class="['pill-btn', { active: quickFilter === 'missing' }]" type="button" @click="quickFilter = 'missing'">
            已不在卡内 ({{ missingCount }})
          </button>
        </div>
        <div class="view-mode-pills" role="group" aria-label="卡池视图模式">
          <button class="pill-btn" type="button" @click="emit('openCards')">卡片视图</button>
          <button class="pill-btn active" type="button">台账表格</button>
        </div>
      </div>

      <div class="inbox-search-row">
        <div v-if="scopedDevice" class="inbox-scope-chip" style="flex: 0 0 auto">
          <span class="inbox-scope-chip-text">
            <span>当前终端：</span><b>{{ shortDeviceName(scopedDevice.name, 16) }}</b>
            <span v-if="activeSimCarrierLabel(scopedDevice, safeProfiles)"> · {{ activeSimCarrierLabel(scopedDevice, safeProfiles) }}</span>
          </span>
          <button class="link-btn" type="button" @click="deviceId = 'all'">查看全部 ({{ safeProfiles.length }})</button>
        </div>

        <input
          v-model="query"
          class="field"
          style="flex: 1 1 240px"
          placeholder="搜索号码、SMSC、ICCID、国家或运营商..."
        />

        <button v-if="quickFilter !== 'all' || deviceId !== 'all' || query.trim()" class="btn" type="button" @click="clearFilters">
          重置筛选
        </button>
      </div>
    </div>

    <div class="card profile-management-panel top-gap">
      <div class="profile-management-table hide-tablet">
        <table>
          <thead>
            <tr>
              <th>Profile / 运营商</th>
              <th>所属终端</th>
              <th>在卡状态</th>
              <th>国家/地区</th>
              <th>本机号码 / 自定义 SMSC</th>
              <th>保号策略</th>
              <th>最后同步</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="profile in rows"
              :key="profile.id"
              :class="{
                'profile-missing-row': !profile.available,
                'profile-enabled-row': profile.available && profile.state === 'enabled'
              }"
            >
              <td>
                <b>{{ profileLabel(profile) }}</b>
                <small>{{ profile.provider || '运营商未知' }}</small>
                <small class="mono nowrap">ICCID {{ profile.iccid || '-' }}</small>
              </td>
              <td class="nowrap">
                <b>{{ shortDeviceName(deviceFor(profile)?.name || '未知终端', 18) }}</b>
                <small class="mono">{{ deviceFor(profile)?.serialPort || deviceFor(profile)?.deviceId || profile.deviceId }}</small>
              </td>
              <td class="nowrap">
                <span :class="['status', profile.available ? statusClass(profile.state) : 'gray']">
                  {{ profile.available ? (profile.state === 'enabled' ? '● 当前启用' : '卡内待机') : '已不在卡内' }}
                </span>
              </td>
              <td class="nowrap">
                <template v-if="editingId === profile.id && drafts[profile.id]">
                  <input
                    v-model="drafts[profile.id].country"
                    class="field compact-field"
                    placeholder="如：英国 / 美国"
                    @keydown.enter="saveEdit(profile)"
                    @keydown.esc="cancelEdit(profile)"
                  />
                </template>
                <span v-else>{{ profile.country || '未填写' }}</span>
              </td>
              <td class="nowrap">
                <template v-if="editingId === profile.id && drafts[profile.id]">
                  <div class="stack-fields">
                    <input
                      v-model="drafts[profile.id].phoneNumber"
                      class="field compact-field mono"
                      placeholder="本机号码"
                      @keydown.enter="saveEdit(profile)"
                      @keydown.esc="cancelEdit(profile)"
                    />
                    <input
                      v-model="drafts[profile.id].smsc"
                      class="field compact-field mono"
                      placeholder="自定义 SMSC（留空自动匹配）"
                      @keydown.enter="saveEdit(profile)"
                      @keydown.esc="cancelEdit(profile)"
                    />
                    <button
                      v-if="trustedDetectedPhone(profile) && drafts[profile.id].phoneNumber !== trustedDetectedPhone(profile)"
                      class="link-btn"
                      type="button"
                      @click="useDetectedPhoneInDraft(profile)"
                    >
                      填入读卡号 {{ trustedDetectedPhone(profile) }}
                    </button>
                  </div>
                </template>
                <template v-else>
                  <b :class="['mono nowrap', { muted: !profile.phoneNumber }]">{{ profile.phoneNumber || '号码未填' }}</b>
                  <small class="mono nowrap">SMSC: {{ effectiveSmscLabel(profile) }}</small>
                  <div v-if="trustedDetectedPhone(profile) && trustedDetectedPhone(profile) !== profile.phoneNumber" class="adopt-phone-row nowrap">
                    <small class="mono">读卡号: {{ trustedDetectedPhone(profile) }}</small>
                    <button class="link-btn" type="button" :disabled="savingId === profile.id" @click="quickAdoptPhone(profile)">
                      一键采纳
                    </button>
                  </div>
                </template>
              </td>
              <td class="nowrap">
                <template v-if="subscriptionFor(profile)">
                  <b>{{ subscriptionFor(profile)?.type === 'recharge' ? '充值提醒' : (subscriptionFor(profile)?.type === 'data_keepalive' ? '流量保活' : '短信保活') }}</b>
                  <small class="nowrap">每 {{ subscriptionFor(profile)?.intervalDays }} 天 · {{ subscriptionFor(profile)?.enabled ? '启用中' : '已停用' }}</small>
                </template>
                <span v-else class="muted">未配置</span>
              </td>
              <td class="nowrap">
                <span v-if="profile.lastSeenAt">{{ formatTime(profile.lastSeenAt) }}</span>
                <span v-else>-</span>
              </td>
              <td>
                <div v-if="editingId === profile.id" class="profile-row-actions">
                  <button class="btn small primary" type="button" :disabled="savingId === profile.id || !hasChanges(profile)" @click="saveEdit(profile)">
                    {{ savingId === profile.id ? '保存中' : '保存' }}
                  </button>
                  <button class="btn small" type="button" @click="cancelEdit(profile)">取消</button>
                </div>
                <div v-else class="row-actions-wrap">
                  <button class="btn small" type="button" :disabled="savingId === profile.id || deletingId === profile.id" @click="startEdit(profile)">编辑</button>
                  <button
                    v-if="profile.available && profile.state !== 'enabled'"
                    class="btn small primary"
                    type="button"
                    :disabled="deviceFor(profile)?.status !== 'online'"
                    @click="emit('enableProfile', profile)"
                  >
                    启用
                  </button>
                  <button
                    v-if="profile.available || subscriptionFor(profile)"
                    class="btn small"
                    type="button"
                    :disabled="deletingId === profile.id"
                    @click="emit('configureSubscription', profile)"
                  >
                    {{ subscriptionFor(profile) ? '改保号' : '配保号' }}
                  </button>
                  <button
                    v-if="!profile.available"
                    class="btn small danger"
                    type="button"
                    :disabled="deletingId === profile.id"
                    @click="emit('deleteProfile', profile)"
                  >
                    {{ deletingId === profile.id ? '删除中' : '删除' }}
                  </button>
                </div>
              </td>
            </tr>
            <tr v-if="rows.length === 0">
              <td colspan="8" class="empty muted">没有符合当前筛选条件的 eSIM Profile。</td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- Tablet / Mobile Card View (<1100px, zero horizontal scrollbar) -->
      <div class="ledger-mobile-cards show-tablet">
        <article v-for="profile in rows" :key="`m-${profile.id}`" class="ledger-mobile-card">
          <div class="feed-row-top">
            <div>
              <b>{{ profileLabel(profile) }}</b>
              <small class="mono">{{ profile.iccid }}</small>
            </div>
            <span :class="['status', profile.available ? statusClass(profile.state) : 'gray']">
              {{ profile.available ? (profile.state === 'enabled' ? '● 启用中' : '待机') : '不在卡内' }}
            </span>
          </div>
          <div class="ledger-mobile-meta">
            <span>终端：{{ shortDeviceName(deviceFor(profile)?.name || '-', 18) }}</span>
            <span>地区：{{ profile.country || '未填' }}</span>
            <span class="mono">号码：{{ profile.phoneNumber || '未填' }}</span>
            <span class="mono">SMSC：{{ effectiveSmscLabel(profile) }}</span>
          </div>
          <div v-if="trustedDetectedPhone(profile) && trustedDetectedPhone(profile) !== profile.phoneNumber && editingId !== profile.id" class="adopt-phone-row">
            <small class="mono">检测到读卡号：{{ trustedDetectedPhone(profile) }}</small>
            <button class="link-btn" type="button" :disabled="savingId === profile.id" @click="quickAdoptPhone(profile)">
              一键采纳
            </button>
          </div>
          <div v-if="editingId === profile.id && drafts[profile.id]" class="stack-fields">
            <input v-model="drafts[profile.id].country" class="field compact-field" placeholder="国家/地区" />
            <input v-model="drafts[profile.id].phoneNumber" class="field compact-field mono" placeholder="本机号码" />
            <input v-model="drafts[profile.id].smsc" class="field compact-field mono" placeholder="自定义 SMSC（留空自动）" />
            <div class="toolbar">
              <button class="btn small primary" type="button" :disabled="savingId === profile.id || !hasChanges(profile)" @click="saveEdit(profile)">保存</button>
              <button class="btn small" type="button" @click="cancelEdit(profile)">取消</button>
            </div>
          </div>
          <div v-else class="toolbar">
            <button class="btn small" type="button" :disabled="deletingId === profile.id" @click="startEdit(profile)">编辑</button>
            <button
              v-if="profile.available && profile.state !== 'enabled'"
              class="btn small primary"
              type="button"
              :disabled="deviceFor(profile)?.status !== 'online'"
              @click="emit('enableProfile', profile)"
            >
              启用
            </button>
            <button
              v-if="profile.available || subscriptionFor(profile)"
              class="btn small"
              type="button"
              :disabled="deletingId === profile.id"
              @click="emit('configureSubscription', profile)"
            >
              {{ subscriptionFor(profile) ? '改保号' : '配保号' }}
            </button>
            <button
              v-if="!profile.available"
              class="btn small danger"
              type="button"
              :disabled="deletingId === profile.id"
              @click="emit('deleteProfile', profile)"
            >
              {{ deletingId === profile.id ? '删除中' : '删除' }}
            </button>
          </div>
        </article>
        <div v-if="rows.length === 0" class="empty muted">没有符合当前筛选条件的 eSIM Profile。</div>
      </div>
    </div>
  </section>
</template>
