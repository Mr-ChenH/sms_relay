<script setup lang="ts">
import { computed, watch } from 'vue'
import { useServerClock } from '../composables/useServerClock'
import type { AppriseTarget, Device, EsimProfile, EsimSubscription } from '../types'
import { profileDisplayPhone, sortDevices, toDeviceSelectOptions } from '../utils/ui'
import AppIcon from './AppIcon.vue'
import UiSelect, { type UiSelectOption } from './UiSelect.vue'

const { serverTimezone, serverUtcOffset } = useServerClock()

export interface SubscriptionFormState {
  profileId: string
  enabled: boolean
  type: 'recharge' | 'sms_keepalive' | 'data_keepalive'
  intervalDays: number
  startAt: string
  rechargeAmount: string
  keepaliveNumber: string
  keepaliveMessage: string
  targetIds: string[]
  note: string
}

const props = defineProps<{
  open: boolean
  editingId: string
  deviceId: string
  devices: Device[]
  profiles: EsimProfile[]
  subscriptions: EsimSubscription[]
  channels: AppriseTarget[]
  submitting?: boolean
  errorMessage?: string
}>()

const form = defineModel<SubscriptionFormState>('form', { required: true })

const emit = defineEmits<{
  close: []
  save: []
  selectDevice: [deviceId: string]
}>()

const sortedDevices = computed(() => sortDevices(props.devices))
const dialogDevice = computed(() => props.devices.find((d) => d.id === props.deviceId) ?? null)
const dialogSupportsDataPing = computed(() => {
  const dev = dialogDevice.value
  if (!dev) return false
  if (dev.capabilities) {
    if (dev.capabilities.dataPingState === 'unsupported') return false
    if (dev.capabilities.dataPingState === 'supported') return true
    return Boolean(dev.capabilities.dataPing)
  }
  const upper = (dev.hardwareModel || '').toUpperCase()
  return !upper || upper.includes('ML307') || upper.includes('ML302') || upper.includes('ML305') || upper.includes('CMIOT')
})
const dialogProfiles = computed(() => props.profiles.filter((p) => p.deviceId === props.deviceId))
const availableProfiles = computed(() =>
  dialogProfiles.value.filter((p) => !props.subscriptions.some((sub) => sub.profileId === p.id))
)
const selectableProfiles = computed(() => (props.editingId ? dialogProfiles.value : availableProfiles.value))
const selectedProfile = computed(() => dialogProfiles.value.find((p) => p.id === form.value.profileId) ?? null)
const selectableTargets = computed(() =>
  props.channels.filter((item) => item.enabled || form.value.targetIds.includes(item.id))
)

function profileOptionLabel(profile: EsimProfile) {
  const name = profile.nickname || profile.profileName || profile.provider || '未命名 Profile'
  const resolvedPhone = profileDisplayPhone(profile)
  const phone = resolvedPhone ? ` · ${resolvedPhone}` : ''
  const state = profile.state === 'enabled' ? '[启用中] ' : ''
  return `${state}${name}${phone} (${profile.iccid.slice(-6)})`
}

function toggleTarget(targetId: string) {
  const cur = new Set(form.value.targetIds)
  if (cur.has(targetId)) cur.delete(targetId)
  else cur.add(targetId)
  form.value.targetIds = Array.from(cur)
}

watch(
  () => form.value.type,
  (nextType) => {
    if (nextType === 'data_keepalive') {
      if (!form.value.keepaliveNumber || form.value.keepaliveNumber.startsWith('+') || form.value.keepaliveNumber === '10086') {
        form.value.keepaliveNumber = '1.1.1.1'
      }
      if (!['60KB', '15KB', '1KB'].includes(form.value.keepaliveMessage)) {
        form.value.keepaliveMessage = '60KB'
      }
    } else if (nextType === 'sms_keepalive') {
      if (form.value.keepaliveNumber === '1.1.1.1' || form.value.keepaliveNumber === '8.8.8.8') {
        form.value.keepaliveNumber = ''
      }
      if (['60KB', '15KB', '1KB'].includes(form.value.keepaliveMessage)) {
        form.value.keepaliveMessage = 'Keepalive ping'
      }
    }
  }
)
const deviceSelectOptions = computed(() => toDeviceSelectOptions(props.devices, props.profiles))
const profileSelectOptions = computed<UiSelectOption[]>(() =>
  selectableProfiles.value.length === 0
    ? [{ value: '', label: '该终端无未配置保号的 Profile', disabled: true }]
    : selectableProfiles.value.map((profile) => ({
        value: profile.id,
        label: profileOptionLabel(profile),
        sub: profile.iccid
      }))
)
const subscriptionTypeOptions = computed<UiSelectOption[]>(() => [
  {
    value: 'data_keepalive',
    label: dialogSupportsDataPing.value ? '流量 Ping 保活（极省推荐）' : '流量 Ping 保活（当前模组未适配）',
    disabled: !dialogSupportsDataPing.value
  },
  { value: 'sms_keepalive', label: '自动短信保活' },
  { value: 'recharge', label: '充值提醒' }
])

watch(
  dialogSupportsDataPing,
  (supported) => {
    if (!supported && !props.editingId && form.value.type === 'data_keepalive') {
      form.value.type = 'sms_keepalive'
    }
  },
  { immediate: true }
)
const keepaliveDataOptions: UiSelectOption[] = [
  { value: '60KB', label: '稳妥扣费档 (~60 KB)', sub: 'giffgaff 约扣 1p/£0.01' },
  { value: '15KB', label: '轻量探测档 (~15 KB)', sub: '按 1KB 起算运营商' },
  { value: '1KB', label: '极小单包档 (~1 KB)', sub: '2 次 256B Ping' }
]
</script>

<template>
  <div v-if="open" class="modal-backdrop">
    <form class="card modal structured-modal" @submit.prevent="emit('save')">
      <div class="card-head modal-sticky-head">
        <div>
          <b>{{ editingId ? '编辑订阅保活策略' : '新增订阅保活策略' }}</b>
          <small>周期触发充值提醒或自动切卡发信保活</small>
        </div>
        <button class="icon-btn" type="button" aria-label="关闭" @click="emit('close')">
          <AppIcon name="close" :size="16" />
        </button>
      </div>

      <div class="modal-scroll-body">
        <div v-if="errorMessage" class="alert danger">{{ errorMessage }}</div>

        <div class="form-grid-2">
          <div class="form-section">
            <label>所属终端</label>
            <UiSelect
              :model-value="deviceId"
              :options="deviceSelectOptions"
              :disabled="!!editingId"
              block
              aria-label="选择所属终端"
              @update:model-value="emit('selectDevice', String($event))"
            />
          </div>

          <div class="form-section">
            <label>目标 Profile</label>
            <UiSelect
              v-model="form.profileId"
              :options="profileSelectOptions"
              :disabled="!!editingId"
              placeholder="请选择 Profile"
              block
              aria-label="选择目标 Profile"
            />
          </div>
        </div>

        <div v-if="selectedProfile" class="subscription-profile-summary">
          <div><span>运营商</span><b>{{ selectedProfile.provider || '-' }}</b></div>
          <div><span>本机号码</span><b class="mono">{{ profileDisplayPhone(selectedProfile) || '待设置' }}</b></div>
          <div style="grid-column: 1 / -1"><span>ICCID</span><b class="mono">{{ selectedProfile.iccid }}</b></div>
        </div>

        <div class="form-grid-3">
          <div class="form-section">
            <label>策略类型</label>
            <UiSelect
              :model-value="form.type"
              :options="subscriptionTypeOptions"
              block
              aria-label="选择策略类型"
              @update:model-value="form.type = $event as SubscriptionFormState['type']"
            />
          </div>
          <div class="form-section">
            <label>执行周期（天）</label>
            <input v-model.number="form.intervalDays" class="field" type="number" min="1" required />
          </div>
          <div class="form-section">
            <label>
              起算时间
              <small v-if="serverTimezone || serverUtcOffset" class="muted mono" style="font-weight: 500">
                ({{ serverTimezone || serverUtcOffset }})
              </small>
            </label>
            <input v-model="form.startAt" class="field" type="datetime-local" required />
          </div>
        </div>

        <div v-if="form.type === 'data_keepalive' && !dialogSupportsDataPing" class="alert warn">
          当前终端模组（{{ dialogDevice?.hardwareModel || '未知型号' }}）未适配蜂窝流量 Ping 指令，切卡后无法执行保活，请切换为「自动短信保活」或「充值提醒」。
        </div>

        <div v-if="form.type === 'recharge'" class="form-section">
          <label>充值金额 / 套餐说明</label>
          <input v-model="form.rechargeAmount" class="field" placeholder="例如：10 GBP / 20 CNY" />
        </div>
        <div v-else-if="form.type === 'data_keepalive'" class="form-grid-2">
          <div class="form-section">
            <label>Ping 探测目标 IP / 域名</label>
            <input v-model="form.keepaliveNumber" class="field mono" placeholder="1.1.1.1（不通时自动回退 8.8.8.8 / 223.5.5.5）" required />
          </div>
          <div class="form-section">
            <label>定量流量档位（模组零后台防跑流）</label>
            <UiSelect
              v-model="form.keepaliveMessage"
              :options="keepaliveDataOptions"
              block
              aria-label="选择定量流量档位"
            />
          </div>
        </div>
        <div v-else class="form-grid-2">
          <div class="form-section">
            <label>保活接收号码（含国际区号）</label>
            <input v-model="form.keepaliveNumber" class="field mono" placeholder="请输入保活接收号码" required />
          </div>
          <div class="form-section">
            <label>保活短信正文</label>
            <input v-model="form.keepaliveMessage" class="field" placeholder="Keepalive ping" required />
          </div>
        </div>

        <div class="form-section">
          <label>结果通知渠道 Target（点选一个或多个）</label>
          <div v-if="selectableTargets.length > 0" class="multi-check-grid">
            <button
              v-for="target in selectableTargets"
              :key="target.id"
              type="button"
              :class="['check-chip', { selected: form.targetIds.includes(target.id) }]"
              @click="toggleTarget(target.id)"
            >
              <span class="check-chip-box">
                <AppIcon v-if="form.targetIds.includes(target.id)" name="check" :size="12" />
              </span>
              <span class="check-chip-label">{{ target.name }}</span>
              <small>{{ target.enabled ? target.serviceName : '已停用 · 点击移除' }}</small>
            </button>
          </div>
          <small v-else class="text-danger">
            尚未启用任何通知渠道，请先前往「Hermes 联动」添加并启用至少一个推送渠道。
          </small>
        </div>

        <div class="form-section">
          <label>备注（选填）</label>
          <input v-model="form.note" class="field" placeholder="例如：最低余额要求、保号规则说明等" />
        </div>

        <label class="hermes-switch-row">
          <div>
            <b>立即启用该排期策略</b>
            <small>关闭后保留配置但暂停到期自动执行</small>
          </div>
          <span class="ui-switch">
            <input v-model="form.enabled" type="checkbox" />
            <span class="ui-switch-track"></span>
          </span>
        </label>
      </div>

      <div class="modal-sticky-foot">
        <button class="btn" type="button" @click="emit('close')">取消</button>
        <button
          class="btn primary"
          type="submit"
          :disabled="submitting || !form.profileId || form.targetIds.length === 0"
        >
          {{ submitting ? '保存中...' : (editingId ? '保存修改' : '保存策略') }}
        </button>
      </div>
    </form>
  </div>
</template>
