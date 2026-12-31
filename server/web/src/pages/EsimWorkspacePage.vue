<script setup lang="ts">
import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { api } from '../api'
import AppIcon from '../components/AppIcon.vue'
import { useToast } from '../composables/useToast'
import type {
  CreateEsimTaskRequest,
  Device,
  DeviceCommand,
  EsimCapabilities,
  EsimOperationTask,
  EsimProfile,
  EsimSubscription,
  EsimTask,
  LogEntry,
  Page,
  VoWiFiConfig,
  VoWiFiStateSnapshot
} from '../types'
import {
  activeSimCarrierLabel,
  activeSimPhone,
  copyText,
  formatLogTime,
  normalizeIccidKey,
  profileDisplayPhone,
  shortDeviceName,
  statusClass,
  trustedDetectedPhone
} from '../utils/ui'

const props = defineProps<{
  devices: Device[]
  profiles: EsimProfile[]
  vowifiStates?: VoWiFiStateSnapshot[]
  vowifiConfigs?: VoWiFiConfig[]
  vowifiBusy?: boolean
  vowifiBusyMap?: Record<string, boolean>
  subscriptions: EsimSubscription[]
  logs: LogEntry[]
  esimCapabilities: EsimCapabilities
  profileCommandBusy: Record<string, boolean>
  savingProfileId?: string
}>()

const selectedDeviceId = defineModel<string>('selectedDeviceId', { required: true })
const esimTasks = defineModel<EsimTask[]>('esimTasks', { required: true })
const commands = defineModel<DeviceCommand[]>('commands', { required: true })

const emit = defineEmits<{
  navigate: [page: Page, deviceId?: string]
  openCompose: [deviceId?: string, phone?: string, iccid?: string]
  openDialer: [deviceId: string, iccid: string, settingsMode?: boolean]
  connectVoWiFi: [deviceId: string, iccid: string]
  disconnectVoWiFi: [deviceId: string, iccid: string]
  toggleAnchor: [profile: EsimProfile]
  openTools: [deviceId: string]
  editProfileMeta: [profile: EsimProfile]
  saveProfileMeta: [profile: EsimProfile, country: string, phoneNumber: string, smsc: string]
  openSubscription: [profile: EsimProfile]
  profileCommand: [profile: EsimProfile, type: string]
}>()

const { toastSuccess, toastError, toastInfo } = useToast()

const showEsimChipDetails = ref(false)
const showEsimTaskDialog = ref(false)
const profileRefreshBusy = ref(false)
const taskSubmitting = ref(false)
const esimQrResult = ref('')
const esimQrDecoding = ref(false)
const esimQrDragOver = ref(false)
const esimQrInput = ref<HTMLInputElement | null>(null)
const esimTaskForm = ref({ activationCode: '', confirmationCode: '' })
const confirmationCodeRequired = ref(false)

const profileStateFilter = ref<'all' | 'enabled' | 'vowifi' | 'standby'>('all')
const profileSearch = ref('')
const editingCardId = ref('')
const copiedKey = ref('')
const cardDrafts = reactive<Record<string, { country: string; phoneNumber: string; smsc: string }>>({})

const selectedEsimDevice = computed(() => props.devices.find((device) => device.id === selectedDeviceId.value) ?? null)

function profileVoWiFiState(profile: EsimProfile): VoWiFiStateSnapshot | null {
  const norm = normalizeIccidKey(profile.iccid)
  if (!norm || !props.vowifiStates?.length) return null
  return props.vowifiStates.find((s) => s.deviceId === profile.deviceId && normalizeIccidKey(s.iccid) === norm) ?? null
}

function profileVoWiFiConfig(profile: EsimProfile): VoWiFiConfig | null {
  const norm = normalizeIccidKey(profile.iccid)
  if (!norm || !props.vowifiConfigs?.length) return null
  return props.vowifiConfigs.find((c) => c.deviceId === profile.deviceId && normalizeIccidKey(c.iccid) === norm) ?? null
}

function profileVoWiFiBadgeLabel(profile: EsimProfile): string {
  const st = profileVoWiFiState(profile)
  if (!st) return ''
  if (st.active) {
    return profile.state === 'enabled' ? '● VoWiFi 已连接' : '● VoWiFi 常驻在线'
  }
  if (st.switchLimited || st.status === 'switch_limited') return 'VoWiFi 护卡熔断'
  if (st.authQueued) return 'VoWiFi 排队借卡中'
  if (st.status === 'authenticating') return 'VoWiFi 借卡鉴权中'
  if (st.status === 'connecting' || st.status === 'reconnecting') return 'VoWiFi 握手中'
  if (st.status === 'action_required') return 'VoWiFi 需登记地址'
  if (st.status === 'failed' && st.enabled) return 'VoWiFi 连接失败'
  return ''
}

function isProfileVoWiFiBusy(profile: EsimProfile): boolean {
  if (props.vowifiBusy) return true
  if (!props.vowifiBusyMap) return false
  const key = `${profile.deviceId}::${normalizeIccidKey(profile.iccid) || '__slot__'}`
  return Boolean(props.vowifiBusyMap[key])
}

function isProfileVoWiFiHandshaking(profile: EsimProfile): boolean {
  const st = profileVoWiFiState(profile)
  return Boolean(st?.authQueued || ['authenticating', 'connecting', 'reconnecting'].includes(st?.status || ''))
}

function isProfileVoWiFiEnabledInactive(profile: EsimProfile): boolean {
  const st = profileVoWiFiState(profile)
  if (st?.active || isProfileVoWiFiHandshaking(profile)) return false
  return Boolean(
    st?.enabled ||
      profileVoWiFiConfig(profile)?.enabled ||
      ['action_required', 'switch_limited'].includes(st?.status || '')
  )
}

const slotBorrowingState = computed<VoWiFiStateSnapshot | null>(() => {
  if (!selectedDeviceId.value || !props.vowifiStates?.length) return null
  return (
    props.vowifiStates.find(
      (s) => s.deviceId === selectedDeviceId.value && (s.authQueued || s.status === 'authenticating')
    ) ?? null
  )
})

const isSlotBorrowingCard = computed(() => Boolean(slotBorrowingState.value))

const selectedDeviceProfilesRaw = computed(() =>
  props.profiles.filter((profile) => profile.deviceId === selectedDeviceId.value && profile.available !== false)
)

const slotHasExplicitAnchor = computed(() => selectedDeviceProfilesRaw.value.some((p) => Boolean(p.cellularAnchor)))

function isTemporarilyBorrowedProfile(profile: EsimProfile): boolean {
  if (profile.state !== 'enabled' || profile.cellularAnchor || !slotHasExplicitAnchor.value) return false
  const st = profileVoWiFiState(profile)
  return Boolean(st && (st.status === 'authenticating' || st.status === 'connecting'))
}

function profileEffectiveCellularRank(profile: EsimProfile): number {
  if (isSlotBorrowingCard.value && slotHasExplicitAnchor.value) {
    if (profile.cellularAnchor) return 0
    if (profile.state === 'enabled' && !isTemporarilyBorrowedProfile(profile)) return 1
    return 2
  }
  return profile.state === 'enabled' ? 0 : 1
}

const selectedDeviceProfiles = computed(() =>
  [...selectedDeviceProfilesRaw.value].sort((a, b) => {
    const aRank = profileEffectiveCellularRank(a)
    const bRank = profileEffectiveCellularRank(b)
    if (aRank !== bRank) return aRank - bRank
    const aAnchor = a.cellularAnchor ? 0 : 1
    const bAnchor = b.cellularAnchor ? 0 : 1
    if (aAnchor !== bAnchor) return aAnchor - bAnchor
    const aVw = profileVoWiFiState(a)?.active ? 0 : 1
    const bVw = profileVoWiFiState(b)?.active ? 0 : 1
    if (aVw !== bVw) return aVw - bVw
    const aHasMeta = a.country || a.phoneNumber ? 0 : 1
    const bHasMeta = b.country || b.phoneNumber ? 0 : 1
    if (aHasMeta !== bHasMeta) return aHasMeta - bHasMeta
    return primaryProfileTitle(a).localeCompare(primaryProfileTitle(b), 'zh-CN')
  })
)

const isPhysicalSimSlot = computed(() => {
  const dev = selectedEsimDevice.value
  if (!dev || selectedDeviceProfiles.value.length > 0) return false
  if (dev.capabilities?.esimState === 'unsupported') return true
  return Boolean(dev.iccid || dev.operator || dev.phoneNumber) && !dev.eid
})

const enabledProfileCount = computed(() => selectedDeviceProfiles.value.filter((p) => p.state === 'enabled').length)
const vowifiOnlineProfileCount = computed(
  () => selectedDeviceProfiles.value.filter((p) => Boolean(profileVoWiFiState(p)?.active)).length
)
const vowifiFilterMatchCount = computed(
  () =>
    selectedDeviceProfiles.value.filter(
      (p) =>
        Boolean(profileVoWiFiState(p)?.active) ||
        isProfileVoWiFiHandshaking(p) ||
        isProfileVoWiFiEnabledInactive(p)
    ).length
)
const standbyProfileCount = computed(() => selectedDeviceProfiles.value.filter((p) => p.state !== 'enabled').length)

const visibleProfiles = computed(() => {
  const kw = profileSearch.value.trim().toLowerCase()
  return selectedDeviceProfiles.value.filter((profile) => {
    if (profileStateFilter.value === 'enabled' && profile.state !== 'enabled' && !(isSlotBorrowingCard.value && profile.cellularAnchor)) {
      return false
    }
    if (
      profileStateFilter.value === 'vowifi' &&
      !profileVoWiFiState(profile)?.active &&
      !isProfileVoWiFiHandshaking(profile) &&
      !isProfileVoWiFiEnabledInactive(profile)
    ) {
      return false
    }
    if (profileStateFilter.value === 'standby' && profile.state === 'enabled' && !isTemporarilyBorrowedProfile(profile)) {
      return false
    }
    if (!kw) return true
    const haystack = [
      profile.nickname,
      profile.profileName,
      profile.provider,
      profile.country,
      profile.phoneNumber,
      trustedDetectedPhone(profile),
      profile.smsc,
      profile.iccid
    ]
      .join(' ')
      .toLowerCase()
    return haystack.includes(kw)
  })
})

const activeEsimProfile = computed(() => selectedDeviceProfiles.value.find((profile) => profile.state === 'enabled') ?? null)

const alternateDeviceWithProfiles = computed(() => {
  if (selectedDeviceProfiles.value.length > 0) return null
  const otherWithProfiles = props.devices.find((d) => d.id !== selectedDeviceId.value && props.profiles.some((p) => p.deviceId === d.id))
  if (!otherWithProfiles) return null
  const count = props.profiles.filter((p) => p.deviceId === otherWithProfiles.id).length
  return { device: otherWithProfiles, count }
})

function primaryProfileTitle(profile: EsimProfile): string {
  return profile.nickname || profile.profileName || profile.provider || '未命名 Profile'
}

function secondaryProfileSubtitle(profile: EsimProfile): string {
  const title = primaryProfileTitle(profile)
  const parts: string[] = []
  if (profile.provider && profile.provider.toLowerCase() !== title.toLowerCase()) parts.push(profile.provider)
  if (
    profile.profileName &&
    profile.profileName.toLowerCase() !== title.toLowerCase() &&
    profile.profileName.toLowerCase() !== (profile.provider || '').toLowerCase()
  ) {
    parts.push(profile.profileName)
  }
  return parts.join(' · ') || 'SGP.22 eUICC Profile'
}

function startCardEdit(profile: EsimProfile) {
  cardDrafts[profile.id] = {
    country: profile.country || '',
    phoneNumber: profileDisplayPhone(profile),
    smsc: profile.smsc || ''
  }
  editingCardId.value = profile.id
}

function cancelCardEdit() {
  editingCardId.value = ''
}

function saveCardEdit(profile: EsimProfile) {
  const draft = cardDrafts[profile.id]
  if (!draft) return
  emit('saveProfileMeta', profile, draft.country.trim(), draft.phoneNumber.trim(), draft.smsc.trim())
  editingCardId.value = ''
}

async function copyField(value: string, key: string, label: string) {
  if (!value || !(await copyText(value))) return
  copiedKey.value = key
  toastSuccess(label)
  window.setTimeout(() => {
    if (copiedKey.value === key) copiedKey.value = ''
  }, 1500)
}

function commandOperationTask(command: DeviceCommand): EsimOperationTask {
  const status = command.status || 'pending'
  const progress = ['succeeded', 'success', 'completed'].includes(status) ? 100 : status === 'claimed' ? 45 : status === 'failed' ? 0 : 10
  const stages: Record<string, Record<string, string>> = {
    esim_enable_profile: { pending: '等待串口执行启用命令', claimed: '正在通过串口切换并验证 Profile', succeeded: 'Profile 已启用并验证', success: 'Profile 已启用并验证', completed: 'Profile 已启用并验证', failed: command.result || 'Profile 启用失败' },
    esim_disable_profile: { pending: '等待串口执行停用命令', claimed: '正在通过串口停用 Profile', succeeded: 'Profile 已停用', success: 'Profile 已停用', completed: 'Profile 已停用', failed: command.result || 'Profile 停用失败' },
    esim_delete_profile: { pending: '等待串口执行删除命令', claimed: '正在通过串口删除 Profile', succeeded: 'Profile 已删除', success: 'Profile 已删除', completed: 'Profile 已删除', failed: command.result || 'Profile 删除失败' },
    esim_refresh_profiles: { pending: '等待串口读取命令', claimed: '正在通过串口读取 eUICC Profile', succeeded: 'Profile 列表已同步', success: 'Profile 列表已同步', completed: 'Profile 列表已同步', failed: command.result || 'Profile 刷新失败' }
  }
  return {
    id: command.id,
    deviceId: command.deviceId,
    type: command.type,
    status,
    stage: stages[command.type]?.[status] || command.result || '正在执行 Profile 操作',
    progress,
    createdAt: command.createdAt
  }
}

const selectedDeviceTasks = computed<EsimOperationTask[]>(() => {
  const downloads: EsimOperationTask[] = esimTasks.value
    .filter((task) => task.deviceId === selectedDeviceId.value)
    .map((task) => ({ ...task }))
  const profileCommands: EsimOperationTask[] = commands.value
    .filter(
      (command) =>
        command.deviceId === selectedDeviceId.value &&
        ['esim_enable_profile', 'esim_disable_profile', 'esim_delete_profile', 'esim_refresh_profiles'].includes(command.type)
    )
    .map((command) => commandOperationTask(command))
  return [...downloads, ...profileCommands].sort((a, b) => {
    const timeDiff = new Date(b.createdAt || 0).getTime() - new Date(a.createdAt || 0).getTime()
    if (timeDiff !== 0) return timeDiff
    return Number(b.id.split('-').pop() || 0) - Number(a.id.split('-').pop() || 0)
  })
})

const activeDeviceTasks = computed(() =>
  selectedDeviceTasks.value.filter((task) => !['succeeded', 'success', 'completed', 'failed'].includes(task.status))
)
const completedDeviceTasks = computed(() =>
  selectedDeviceTasks.value.filter((task) => ['succeeded', 'success', 'completed', 'failed'].includes(task.status))
)

const selectedEsimCommands = computed(() =>
  commands.value
    .filter((item) => item.deviceId === selectedDeviceId.value && item.type.startsWith('esim_'))
    .sort((a, b) => {
      const timeDiff = new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime()
      if (timeDiff !== 0) return timeDiff
      return Number(b.id.split('-').pop() || 0) - Number(a.id.split('-').pop() || 0)
    })
)
watch(selectedDeviceId, () => {
  editingCardId.value = ''
})

function formatEsimMemory(bytes: number) {
  if (!bytes || bytes < 0) return '未知'
  if (bytes >= 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(2)} MB`
  if (bytes >= 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${bytes} B`
}

function esimCategoryLabel(value: string) {
  const labels: Record<string, string> = { basic: '基础 eUICC', medium: '中型 eUICC', contactless: '非接触式 eUICC', other: '其他 eUICC' }
  return labels[value] || value || '标准 eUICC'
}

function esimStatusLabel(status: string) {
  const labels: Record<string, string> = { pending: '等待执行', claimed: '执行中', running: '执行中', succeeded: '成功', success: '成功', completed: '完成', failed: '失败', error: '错误', disabled: '已停用', enabled: '已启用' }
  return labels[status] || status
}

function esimCommandLabel(type: string) {
  const labels: Record<string, string> = {
    esim_download_profile: '下载 Profile',
    esim_enable_profile: '启用 Profile',
    esim_disable_profile: '停用 Profile',
    esim_delete_profile: '删除 Profile',
    esim_refresh_profiles: '刷新 Profile'
  }
  return labels[type] || type.replace(/_/g, ' ')
}

function esimTaskLabel(type: string) {
  const labels: Record<string, string> = {
    download_profile: '添加 eSIM',
    esim_enable_profile: '启用 Profile',
    esim_disable_profile: '停用 Profile',
    esim_delete_profile: '删除 Profile',
    esim_refresh_profiles: '刷新 Profile'
  }
  return labels[type] || type.replace(/_/g, ' ')
}

function esimTaskDisplayStage(task: EsimOperationTask) {
  const stage = task.stage || '等待任务状态'
  const normalized = stage.toLowerCase()
  if (normalized.includes('profile has not yet been released or deleted')) return '运营商尚未释放该 Profile，或已将其删除'
  if (normalized.includes("eid doesn't match") || normalized.includes('eid does not match')) return '该 Profile 绑定的 EID 与当前终端不一致'
  if (normalized.includes('matchingid') && normalized.includes('refus')) return '运营商拒绝了该激活码的 Matching ID'
  if (normalized.includes('already in use')) return '该 Profile 正在使用中，可能已被其他设备领取'
  if (normalized.includes('confirmation code is missing') || normalized.includes('confirmation_code：required')) return '该 Profile 需要确认码'
  if (normalized.includes('confirmation code is refused')) return '确认码不正确或已失效'
  if (normalized.includes('download order has expired')) return '该 Profile 下载订单已经过期'
  if (normalized.includes('sufficient space')) return 'eUICC 空间不足，无法安装新 Profile'
  if (normalized.includes('http transport failed')) return '无法连接运营商 SM-DP+ 服务'
  return stage
}

function esimTaskAdvice(task: EsimOperationTask) {
  if (task.status !== 'failed') return ''
  const normalized = task.stage.toLowerCase()
  if (normalized.includes('profile has not yet been released or deleted')) return '请停止重复尝试，联系 eSIM 供应商释放该 Profile 或签发新的激活码。'
  if (normalized.includes("eid doesn't match") || normalized.includes('eid does not match')) return `请让供应商将 Profile 重新绑定到当前 EID：${selectedEsimDevice.value?.eid || '-'}`
  if (normalized.includes('matchingid') || normalized.includes('already in use') || normalized.includes('download order has expired')) return '请联系 eSIM 供应商重置下载订单或签发新的激活码。'
  if (normalized.includes('confirmation')) return '请核对供应商提供的确认码，避免连续尝试触发次数限制。'
  if (normalized.includes('sufficient space')) return '请先删除不再使用的 Profile，再重新下载。'
  if (normalized.includes('http transport failed')) return '请检查服务端 DNS、系统时间、CA 证书和外网连接。'
  return '请展开阶段日志确认失败位置，再根据原始错误联系运营商或检查终端连接。'
}

function esimTaskHistory(task: EsimOperationTask) {
  if (task.history?.length) return task.history
  return [{ status: task.status, stage: task.stage, progress: task.progress, createdAt: task.updatedAt || task.createdAt || '' }]
}

function profileHasActiveCommand(profile: EsimProfile) {
  const targetNorm = normalizeIccidKey(profile.iccid)
  return commands.value.some(
    (command) =>
      command.deviceId === profile.deviceId &&
      ['pending', 'claimed'].includes(command.status) &&
      targetNorm !== '' &&
      normalizeIccidKey(String(command.payload?.iccid || '')) === targetNorm
  )
}

function profileCommandLabel(profile: EsimProfile) {
  if (profile.state === 'enabled') return '当前启用'
  if (props.profileCommandBusy[profile.id] || profileHasActiveCommand(profile)) return '切换中...'
  return '切换启用'
}

function profileSubscription(profile: EsimProfile) {
  return props.subscriptions.find((sub) => sub.profileId === profile.id) ?? null
}

function inferProviderSmsc(profile: EsimProfile): string {
  const hint = `${profile.provider || ''} ${profile.profileName || ''} ${profile.nickname || ''}`.toLowerCase()
  if (hint.includes('giffgaff')) return '+447802002606'
  if (hint.includes('tesco')) return '+447802092035'
  if (hint.includes('educom') || hint.includes('drei')) return '+4366000660'
  if (hint.includes('simyo')) return '+31653131313'
  if (hint.includes('dito')) return '+639910000005'
  if (hint.includes('mtx')) return '+352691000999'
  return ''
}

function effectiveSmscDisplay(profile: EsimProfile): { text: string; isCustomOrRead: boolean } {
  if (profile.smsc) {
    return { text: `${profile.smsc} (自定义)`, isCustomOrRead: true }
  }
  if (
    selectedEsimDevice.value?.iccid &&
    normalizeIccidKey(selectedEsimDevice.value.iccid) === normalizeIccidKey(profile.iccid) &&
    selectedEsimDevice.value.smsc
  ) {
    return { text: `${selectedEsimDevice.value.smsc} (当前生效)`, isCustomOrRead: true }
  }
  const byProvider = inferProviderSmsc(profile)
  if (byProvider) {
    return { text: `${byProvider} (运营商字典)`, isCustomOrRead: false }
  }
  return { text: '自动按运营商/IMSI 匹配', isCustomOrRead: false }
}

async function refreshTerminalProfiles() {
  if (!selectedEsimDevice.value || selectedEsimDevice.value.status !== 'online' || profileRefreshBusy.value) return
  profileRefreshBusy.value = true
  try {
    const command = await api.post<DeviceCommand>('/api/admin/commands', {
      deviceId: selectedEsimDevice.value.id,
      type: 'esim_refresh_profiles',
      payload: {}
    })
    commands.value = [command, ...commands.value.filter((item) => item.id !== command.id)]
    toastSuccess(`已下发读取命令 ${command.id}，同步完成后将自动更新列表`)
  } catch (err) {
    toastError(err instanceof Error ? `Profile 刷新失败：${err.message}` : 'Profile 刷新失败')
  } finally {
    profileRefreshBusy.value = false
  }
}

function parseActivationCode(value: string) {
  const code = value.trim()
  esimTaskForm.value.activationCode = code
  const parts = code.split('$')
  if (code.toUpperCase().startsWith('LPA:1$') && parts.length >= 5) {
    confirmationCodeRequired.value = parts[4].trim() === '1'
  } else {
    confirmationCodeRequired.value = false
  }
}

function clearEsimTaskForm() {
  esimTaskForm.value = { activationCode: '', confirmationCode: '' }
  confirmationCodeRequired.value = false
  esimQrResult.value = ''
  esimQrDragOver.value = false
}

async function decodeQrBlob(blob: Blob, sourceLabel: string) {
  if (esimQrDecoding.value) return
  esimQrDecoding.value = true
  esimQrResult.value = `正在解析${sourceLabel}...`
  try {
    const { decodeQrFile } = await import('../utils/qr')
    const value = await decodeQrFile(blob)
    if (!value) {
      esimQrResult.value = '未识别到二维码内容，请使用清晰、完整的二维码图片。'
      return
    }
    parseActivationCode(value)
    if (value.toUpperCase().startsWith('LPA:')) {
      esimQrResult.value = confirmationCodeRequired.value
        ? `已从${sourceLabel}识别 eSIM 激活码（该套餐要求填写确认码）`
        : `已从${sourceLabel}识别 eSIM 激活码`
      toastSuccess(`已从${sourceLabel}自动填充 eSIM 激活码`)
    } else {
      esimQrResult.value = `已从${sourceLabel}识别二维码内容，请确认是否为 eSIM 激活码`
    }
  } catch (decodeError) {
    esimQrResult.value =
      decodeError instanceof Error && decodeError.message === 'image-load-failed'
        ? '无法读取图片，请转换为 PNG 或 JPG 后重试。'
        : '二维码解析失败，请使用清晰、完整且未裁掉边缘的图片。'
  } finally {
    esimQrDecoding.value = false
  }
}

async function readEsimQr(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  if (!file) return
  try {
    await decodeQrBlob(file, '上传图片')
  } finally {
    input.value = ''
  }
}

function extractImageFromClipboard(data: DataTransfer | null): File | null {
  if (!data) return null
  if (data.items) {
    for (const item of Array.from(data.items)) {
      if (item.kind === 'file' && item.type.startsWith('image/')) {
        const file = item.getAsFile()
        if (file) return file
      }
    }
  }
  if (data.files) {
    for (const file of Array.from(data.files)) {
      if (file.type.startsWith('image/')) return file
    }
  }
  return null
}

function onWindowPaste(event: ClipboardEvent) {
  if (!showEsimTaskDialog.value) return
  const imageFile = extractImageFromClipboard(event.clipboardData)
  if (imageFile) {
    event.preventDefault()
    void decodeQrBlob(imageFile, '粘贴截图')
    return
  }
  // If user pasted raw LPA text while focus is outside text inputs, populate activation code directly.
  const target = event.target as HTMLElement | null
  const inEditable = Boolean(target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.isContentEditable))
  if (!inEditable) {
    const pastedText = event.clipboardData?.getData('text/plain')?.trim() || ''
    if (pastedText.toUpperCase().startsWith('LPA:1$')) {
      event.preventDefault()
      parseActivationCode(pastedText)
      esimQrResult.value = confirmationCodeRequired.value
        ? '已粘贴 eSIM 激活码（该套餐要求填写确认码）'
        : '已粘贴 eSIM 激活码'
    }
  }
}

async function pasteEsimQrFromClipboard() {
  if (esimQrDecoding.value) return
  if (!navigator.clipboard || typeof navigator.clipboard.read !== 'function') {
    esimQrResult.value = '当前非 HTTPS 环境不支持按钮直读剪贴板，请直接按 Ctrl+V / ⌘V 粘贴二维码截图。'
    toastInfo('请直接按 Ctrl+V / ⌘V 粘贴二维码截图')
    return
  }
  try {
    const items = await navigator.clipboard.read()
    for (const item of items) {
      const imageType = item.types.find((t) => t.startsWith('image/'))
      if (imageType) {
        const blob = await item.getType(imageType)
        await decodeQrBlob(blob, '剪贴板图片')
        return
      }
    }
    for (const item of items) {
      if (item.types.includes('text/plain')) {
        const textBlob = await item.getType('text/plain')
        const text = (await textBlob.text()).trim()
        if (text.toUpperCase().startsWith('LPA:')) {
          parseActivationCode(text)
          esimQrResult.value = confirmationCodeRequired.value
            ? '已从剪贴板填入 eSIM 激活码（该套餐要求填写确认码）'
            : '已从剪贴板填入 eSIM 激活码'
          toastSuccess('已从剪贴板填入 eSIM 激活码')
          return
        }
      }
    }
    esimQrResult.value = '剪贴板中未检测到二维码图片或 LPA 激活码，请先截图/复制后重试。'
  } catch {
    esimQrResult.value = '无法通过按钮读取剪贴板（可能未授权或非 HTTPS），请直接按 Ctrl+V / ⌘V 粘贴截图。'
    toastInfo('请直接按 Ctrl+V / ⌘V 粘贴二维码截图')
  }
}

function onQrDragOver(event: DragEvent) {
  event.preventDefault()
  esimQrDragOver.value = true
}

function onQrDragLeave() {
  esimQrDragOver.value = false
}

function onQrDrop(event: DragEvent) {
  event.preventDefault()
  esimQrDragOver.value = false
  const file = extractImageFromClipboard(event.dataTransfer)
  if (!file) {
    esimQrResult.value = '请拖入 PNG、JPG 或 WebP 格式的二维码图片。'
    return
  }
  void decodeQrBlob(file, '拖入图片')
}

watch(showEsimTaskDialog, (open) => {
  if (open) {
    window.addEventListener('paste', onWindowPaste)
  } else {
    window.removeEventListener('paste', onWindowPaste)
    esimQrDragOver.value = false
  }
})

onBeforeUnmount(() => {
  window.removeEventListener('paste', onWindowPaste)
})

async function createEsimTask() {
  if (taskSubmitting.value || !selectedDeviceId.value) return
  taskSubmitting.value = true
  const payload: CreateEsimTaskRequest = {
    deviceId: selectedDeviceId.value,
    activationCode: esimTaskForm.value.activationCode.trim(),
    confirmationCode: esimTaskForm.value.confirmationCode.trim()
  }
  try {
    const task = await api.post<EsimTask>('/api/admin/esim/tasks', payload)
    esimTasks.value = [task, ...esimTasks.value.filter((item) => item.id !== task.id)]
    toastSuccess(`已启动 eSIM 下载任务 ${task.id}`)
    clearEsimTaskForm()
    showEsimTaskDialog.value = false
  } catch (err) {
    toastError(err instanceof Error ? `下载任务启动失败：${err.message}` : '下载任务启动失败')
  } finally {
    taskSubmitting.value = false
  }
}
</script>

<template>
  <section class="page esim-page">
    <div class="v2-compact-bar">
      <div class="toolbar">
        <template v-if="selectedEsimDevice">
          <span :class="['quiet-dot', selectedEsimDevice.status === 'online' ? 'ok' : '']"></span>
          <b>{{ shortDeviceName(selectedEsimDevice.name, 18) }}</b>
          <span class="slot-chip mono">剩余 {{ formatEsimMemory(selectedEsimDevice.esimFreeNvMemory) }}</span>
        </template>
        <button
          v-if="!esimCapabilities.profileDownload"
          class="status warn clickable-pill"
          type="button"
          @click="toastInfo('将 lpac 可执行文件放入 server/tools/lpac/ 或设置 LPAC_PATH 即可开启新卡下载；日常切卡与删卡已由纯 Go 原生支持')"
        >
          未装 lpac · 仅限切卡
        </button>
      </div>
      <div class="toolbar">
        <div class="view-mode-pills" role="group" aria-label="卡池视图模式">
          <button class="pill-btn active" type="button">卡片视图</button>
          <button class="pill-btn" type="button" @click="emit('navigate', 'esim-profiles', selectedDeviceId || undefined)">台账表格</button>
        </div>
        <button
          v-if="!isPhysicalSimSlot"
          class="btn small"
          type="button"
          :disabled="!selectedEsimDevice"
          @click="showEsimChipDetails = !showEsimChipDetails"
        >
          <AppIcon name="sim" :size="14" />
          <span>{{ showEsimChipDetails ? '收起芯片信息' : '芯片信息' }}</span>
        </button>
        <button
          v-if="!isPhysicalSimSlot"
          class="btn small"
          type="button"
          :disabled="!selectedEsimDevice || selectedEsimDevice.status !== 'online' || profileRefreshBusy || isSlotBorrowingCard"
          :title="isSlotBorrowingCard ? '正在临时借卡完成 VoWiFi 鉴权，请稍候...' : undefined"
          @click="refreshTerminalProfiles"
        >
          <AppIcon name="refresh" :size="13" :class="{ 'is-spinning': profileRefreshBusy }" />
          <span>{{ profileRefreshBusy ? '同步中...' : '从芯片同步' }}</span>
        </button>
        <button
          v-if="!isPhysicalSimSlot"
          class="btn small primary"
          type="button"
          :disabled="!selectedEsimDevice || !esimCapabilities.profileDownload || selectedEsimDevice.status !== 'online' || isSlotBorrowingCard"
          :title="!esimCapabilities.profileDownload ? esimCapabilities.reason : (isSlotBorrowingCard ? '正在临时借卡完成 VoWiFi 鉴权，归位后可下载新 eSIM' : (selectedEsimDevice?.status !== 'online' ? '需模组在线才可下载新 eSIM' : '下载安装新 eSIM'))"
          @click="showEsimTaskDialog = true"
        >
          <AppIcon name="plus" :size="14" />
          <span>下载新 eSIM</span>
        </button>
      </div>
    </div>

    <!-- Optional eUICC Chip Info Drawer -->
    <section v-if="selectedEsimDevice && showEsimChipDetails" class="card esim-chip-panel top-gap">
      <div class="card-head">
        <div><b>eSIM 芯片与容量（EUICCInfo2）</b><small class="mono">EID {{ selectedEsimDevice.eid || '-' }}</small></div>
        <span class="status info">{{ esimCategoryLabel(selectedEsimDevice.esimCategory) }}</span>
      </div>
      <div class="esim-chip-grid">
        <div class="esim-chip-memory"><span>剩余非易失存储</span><b>{{ formatEsimMemory(selectedEsimDevice.esimFreeNvMemory) }}</b><small>可安装新 Profile 的空间</small></div>
        <div class="esim-chip-memory"><span>剩余易失内存</span><b>{{ formatEsimMemory(selectedEsimDevice.esimFreeVolatileMemory) }}</b><small>eUICC 运行时可用内存</small></div>
        <div class="esim-chip-memory"><span>eUICC 固件 / SVN</span><b>{{ selectedEsimDevice.esimFirmwareVersion || '-' }}</b><small>SGP.22 {{ selectedEsimDevice.esimSvn || '-' }}</small></div>
        <div class="esim-chip-memory"><span>SAS 认证号</span><b class="small-value mono">{{ selectedEsimDevice.esimSasAccreditationNumber || '-' }}</b><small>GP {{ selectedEsimDevice.esimGlobalPlatformVersion || '-' }}</small></div>
      </div>
    </section>

    <!-- Live Running Task Banner (shown prominently ONLY when a switch or download is actively executing) -->
    <section v-if="activeDeviceTasks.length > 0" class="card esim-live-task-banner top-gap">
      <div class="card-head">
        <div class="toolbar">
          <span class="tools-pulse"></span>
          <b>正在执行 eSIM 任务（{{ activeDeviceTasks.length }}）</b>
        </div>
        <span class="status warn">请勿拔除 USB 线</span>
      </div>
      <div class="esim-live-task-grid">
        <article v-for="task in activeDeviceTasks" :key="task.id" class="esim-task-item active">
          <div>
            <b>{{ esimTaskLabel(task.type) }}</b>
            <span :class="['status', statusClass(task.status)]">{{ esimStatusLabel(task.status) }}</span>
          </div>
          <p>{{ esimTaskDisplayStage(task) }}</p>
          <div class="esim-task-value"><span>{{ task.progress }}%</span><small class="mono">{{ task.id }}</small></div>
          <div class="progress"><span :style="{ width: `${task.progress}%` }"></span></div>
        </article>
      </div>
    </section>

    <!-- Live VoWiFi Time-Shared Card Borrowing Banner -->
    <section v-if="selectedEsimDevice && slotBorrowingState" class="card esim-live-task-banner top-gap">
      <div class="card-head">
        <div class="toolbar">
          <span class="tools-pulse"></span>
          <b>
            正在分时借用 eUICC 芯片进行 VoWiFi 双向鉴权（{{ slotBorrowingState.profileName || slotBorrowingState.iccid }}）
          </b>
        </div>
        <div class="toolbar">
          <small class="muted">鉴权注册完成后将自动释放读卡通道并切回蜂窝主卡</small>
          <button
            v-if="slotBorrowingState.iccid"
            class="btn small"
            type="button"
            @click="emit('disconnectVoWiFi', selectedEsimDevice.id, slotBorrowingState.iccid)"
          >
            取消借卡
          </button>
        </div>
      </div>
    </section>

    <!-- Full-Width Responsive SIM Card Grid (Zero Blank Void!) -->
    <section v-if="selectedEsimDevice" class="card esim-profiles-panel top-gap">
      <div class="card-head esim-grid-head">
        <div class="toolbar">
          <b>卡内 Profile 列表（{{ selectedDeviceProfiles.length }}）</b>
          <span v-if="activeEsimProfile" class="status ok">
            ● 蜂窝驻网：{{ primaryProfileTitle(activeEsimProfile) }}
          </span>
          <span v-if="vowifiOnlineProfileCount > 0" class="status info">
            ● VoWiFi 常驻在线：{{ vowifiOnlineProfileCount }} 号
          </span>
          <span v-if="selectedEsimDevice.status !== 'online'" class="status gray">离线快照</span>
        </div>

        <div v-if="selectedDeviceProfiles.length > 0" class="esim-grid-controls">
          <div class="filter-pills">
            <button :class="['pill-btn', { active: profileStateFilter === 'all' }]" type="button" @click="profileStateFilter = 'all'">
              全部 ({{ selectedDeviceProfiles.length }})
            </button>
            <button :class="['pill-btn', { active: profileStateFilter === 'enabled' }]" type="button" @click="profileStateFilter = 'enabled'">
              蜂窝启用 ({{ enabledProfileCount }})
            </button>
            <button
              v-if="vowifiFilterMatchCount > 0 || profileStateFilter === 'vowifi'"
              :class="['pill-btn', { active: profileStateFilter === 'vowifi' }]"
              type="button"
              @click="profileStateFilter = 'vowifi'"
            >
              VoWiFi 线路 ({{ vowifiFilterMatchCount }})
            </button>
            <button :class="['pill-btn', { active: profileStateFilter === 'standby' }]" type="button" @click="profileStateFilter = 'standby'">
              芯片待机 ({{ standbyProfileCount }})
            </button>
          </div>

          <div class="esim-card-search-wrap">
            <AppIcon name="search" :size="14" class="topbar-search-icon" />
            <input
              v-model="profileSearch"
              class="field esim-card-search"
              placeholder="筛选运营商、国家、号码或 ICCID..."
            />
          </div>
        </div>
      </div>

      <div v-if="visibleProfiles.length > 0" class="esim-sim-grid">
        <article
          v-for="profile in visibleProfiles"
          :key="profile.id"
          :class="['esim-sim-card', { 'is-enabled': profile.state === 'enabled' }]"
        >
          <!-- SIM Card Header -->
          <div class="sim-card-top">
            <div class="sim-card-brand">
              <span :class="['sim-chip-badge', { 'is-enabled': profile.state === 'enabled' }]">
                <AppIcon name="sim" :size="16" />
              </span>
              <div class="sim-card-titles">
                <b>{{ primaryProfileTitle(profile) }}</b>
                <small>{{ secondaryProfileSubtitle(profile) }}</small>
              </div>
            </div>

            <div class="sim-card-pills">
              <span v-if="profile.country" class="slot-tag">{{ profile.country }}</span>
              <span
                v-if="profile.cellularAnchor"
                class="status info"
                title="蜂窝归位主卡：其他号码临时借卡完成 VoWiFi 鉴权后将自动切回此卡驻留 4G 基站"
              >
                ★ 蜂窝主卡
              </span>
              <span
                v-if="profileVoWiFiBadgeLabel(profile)"
                :class="['status', statusClass(profileVoWiFiState(profile)?.status || 'idle')]"
                :title="
                  profileVoWiFiState(profile)?.active
                    ? `内网 IP: ${profileVoWiFiState(profile)?.innerIp || 'IPSec'}（已释放读卡占用，可免切卡收发短信与接打电话）`
                    : profileVoWiFiState(profile)?.lastError || 'Wi-Fi Calling 状态'
                "
              >
                {{ profileVoWiFiBadgeLabel(profile) }}
              </span>
              <span
                :class="['status', isTemporarilyBorrowedProfile(profile) ? 'warn' : statusClass(profile.state)]"
              >
                {{
                  isTemporarilyBorrowedProfile(profile)
                    ? '● 临时借卡中'
                    : profile.state === 'enabled'
                      ? '● 蜂窝启用'
                      : '芯片待机'
                }}
              </span>
            </div>
          </div>

          <!-- Hero Phone Number Strip (when not editing) -->
          <div v-if="!(editingCardId === profile.id && cardDrafts[profile.id])" class="sim-card-phone-hero">
            <b :class="['mono', { 'is-unset': !profileDisplayPhone(profile) }]">
              {{ profileDisplayPhone(profile) || '待填写本机号码' }}
            </b>
            <button
              v-if="profileDisplayPhone(profile)"
              class="btn small"
              type="button"
              title="复制本机号码"
              @click="copyField(profileDisplayPhone(profile), `num-${profile.id}`, '已复制本机号码')"
            >
              <AppIcon :name="copiedKey === `num-${profile.id}` ? 'check' : 'copy'" :size="12" />
              <span>{{ copiedKey === `num-${profile.id}` ? '已复制' : '复制号码' }}</span>
            </button>
          </div>

          <!-- Inline Quick Edit Mode -->
          <form
            v-if="editingCardId === profile.id && cardDrafts[profile.id]"
            class="sim-card-edit-form"
            @submit.prevent="saveCardEdit(profile)"
          >
            <div class="sim-edit-grid">
              <div>
                <label>国家/地区</label>
                <input v-model="cardDrafts[profile.id].country" class="field compact-field" placeholder="如：英国 / 菲律宾" />
              </div>
              <div>
                <label>本机号码</label>
                <input v-model="cardDrafts[profile.id].phoneNumber" class="field compact-field mono" placeholder="请输入本机号码" />
              </div>
              <div class="sim-edit-full">
                <label>自定义短信中心 SMSC（留空自动匹配）</label>
                <input v-model="cardDrafts[profile.id].smsc" class="field compact-field mono" placeholder="留空自动匹配" />
              </div>
            </div>
            <div class="sim-edit-actions">
              <button
                v-if="trustedDetectedPhone(profile) && cardDrafts[profile.id].phoneNumber !== trustedDetectedPhone(profile)"
                class="link-btn"
                type="button"
                @click="cardDrafts[profile.id].phoneNumber = trustedDetectedPhone(profile)"
              >
                填入读卡号 {{ trustedDetectedPhone(profile) }}
              </button>
              <span v-else></span>
              <div class="toolbar">
                <button class="btn small" type="button" @click="cancelCardEdit">取消</button>
                <button class="btn small primary" type="submit" :disabled="savingProfileId === profile.id">
                  {{ savingProfileId === profile.id ? '保存中' : '保存' }}
                </button>
              </div>
            </div>
          </form>

          <!-- Clean SIM Metadata Specs -->
          <div v-else class="sim-card-specs">
            <div class="sim-spec-cell">
              <span>短信中心 SMSC</span>
              <b :class="['mono', { 'is-unset': !effectiveSmscDisplay(profile).isCustomOrRead }]" :title="effectiveSmscDisplay(profile).text">
                {{ effectiveSmscDisplay(profile).text }}
              </b>
            </div>

            <div class="sim-spec-cell">
              <span>自动保号策略</span>
              <b v-if="profileSubscription(profile)" class="sim-sub-active">
                {{ profileSubscription(profile)?.type === 'recharge' ? '充值提醒' : (profileSubscription(profile)?.type === 'data_keepalive' ? '流量保活' : '短信保活') }} · {{ profileSubscription(profile)?.intervalDays }}天
              </b>
              <b v-else class="is-unset">暂未配置</b>
            </div>

            <div class="sim-spec-cell" style="grid-column: 1 / -1">
              <span>ICCID</span>
              <div class="sim-spec-val-row">
                <b class="mono sim-iccid-text" :title="profile.iccid">{{ profile.iccid }}</b>
                <button
                  class="sim-copy-btn"
                  type="button"
                  title="复制 ICCID"
                  @click="copyField(profile.iccid, `iccid-${profile.id}`, '已复制 ICCID')"
                >
                  <AppIcon :name="copiedKey === `iccid-${profile.id}` ? 'check' : 'copy'" :size="12" />
                </button>
              </div>
            </div>
          </div>

          <!-- SIM Card Footer Action Bar -->
          <div class="sim-card-foot">
            <div class="sim-card-links">
              <button class="icon-inline-btn" type="button" @click="startCardEdit(profile)">
                <AppIcon name="edit" :size="12" />
                <span>改号/SMSC</span>
              </button>
              <span>·</span>
              <button class="icon-inline-btn" type="button" @click="emit('openSubscription', profile)">
                <AppIcon name="calendar" :size="12" />
                <span>{{ profileSubscription(profile) ? '改保号' : '配保号' }}</span>
              </button>
              <span>·</span>
              <button
                class="icon-inline-btn"
                type="button"
                :title="
                  profile.cellularAnchor
                    ? '取消蜂窝归位主卡锁定'
                    : '设为蜂窝归位主卡：其他号码借卡完成 VoWiFi 鉴权后自动切回此卡驻留基站'
                "
                @click="emit('toggleAnchor', profile)"
              >
                <span>{{ profile.cellularAnchor ? '★ 取消主卡' : '☆ 设为主卡' }}</span>
              </button>
              <span>·</span>
              <button
                class="icon-inline-btn"
                type="button"
                title="配置此号码的独立代理与 VoWiFi 常驻参数"
                @click="emit('openDialer', selectedEsimDevice.id, profile.iccid, true)"
              >
                <AppIcon name="wifi" :size="12" />
                <span>{{ profileVoWiFiConfig(profile)?.proxyUrl ? 'VoWiFi(代理)' : 'VoWiFi设置' }}</span>
              </button>
              <template v-if="profile.state === 'enabled' || profileVoWiFiState(profile)?.active">
                <span>·</span>
                <button
                  class="icon-inline-btn"
                  type="button"
                  title="使用此号码直接发送短信"
                  @click="emit('openCompose', selectedEsimDevice.id, undefined, profile.iccid)"
                >
                  <AppIcon name="send" :size="12" />
                  <span>发信</span>
                </button>
              </template>
              <template v-if="profileVoWiFiState(profile)?.active">
                <span>·</span>
                <button
                  class="icon-inline-btn"
                  type="button"
                  title="使用此号码的 Wi-Fi Calling 拨打电话"
                  @click="emit('openDialer', selectedEsimDevice.id, profile.iccid, false)"
                >
                  <AppIcon name="phone" :size="12" />
                  <span>拨号</span>
                </button>
              </template>
            </div>

            <div class="sim-card-btns">
              <button
                v-if="profileVoWiFiState(profile)?.active"
                class="btn small"
                type="button"
                :disabled="isProfileVoWiFiBusy(profile)"
                title="断开此号码的后台 Wi-Fi Calling 常驻隧道"
                @click="emit('disconnectVoWiFi', selectedEsimDevice.id, profile.iccid)"
              >
                断开 VoWiFi
              </button>
              <button
                v-else-if="isProfileVoWiFiHandshaking(profile)"
                class="btn small"
                type="button"
                :disabled="isProfileVoWiFiBusy(profile)"
                title="取消排队或中断当前 VoWiFi 借卡握手，停止自动重连"
                @click="emit('disconnectVoWiFi', selectedEsimDevice.id, profile.iccid)"
              >
                取消连接
              </button>
              <template v-else-if="selectedEsimDevice?.capabilities?.vowifi !== false">
                <button
                  class="btn small"
                  type="button"
                  :disabled="isProfileVoWiFiBusy(profile) || selectedEsimDevice?.status !== 'online'"
                  :title="
                    selectedEsimDevice?.status !== 'online'
                      ? '需模组在线以借用 eSIM 完成 AKA 鉴权'
                      : profile.state === 'enabled'
                        ? '连接此号码的 Wi-Fi Calling 并保持常驻在线'
                        : '自动临时借卡完成 2 次鉴权后后台常驻在线（不影响其他已在线 VoWiFi 号码）'
                  "
                  @click="emit('connectVoWiFi', selectedEsimDevice.id, profile.iccid)"
                >
                  <AppIcon name="wifi" :size="13" />
                  <span>{{ isProfileVoWiFiEnabledInactive(profile) ? '重试 VoWiFi' : '常驻 VoWiFi' }}</span>
                </button>
                <button
                  v-if="isProfileVoWiFiEnabledInactive(profile)"
                  class="btn small"
                  type="button"
                  :disabled="isProfileVoWiFiBusy(profile)"
                  title="关闭该号码的 VoWiFi 自动重连配置"
                  @click="emit('disconnectVoWiFi', selectedEsimDevice.id, profile.iccid)"
                >
                  停止重连
                </button>
              </template>

              <button
                v-if="profile.state !== 'enabled'"
                class="btn small primary"
                type="button"
                :disabled="profileCommandBusy[profile.id] || profileHasActiveCommand(profile) || isSlotBorrowingCard || selectedEsimDevice?.status !== 'online'"
                :title="isSlotBorrowingCard ? '正在临时借卡进行 VoWiFi 鉴权，完成后将自动归位' : (selectedEsimDevice?.status !== 'online' ? '需模组在线后才可切卡' : '切换为当前 4G 蜂窝基站驻网 Profile')"
                @click="emit('profileCommand', profile, 'esim_enable_profile')"
              >
                {{ profileCommandLabel(profile) }}
              </button>
              <button
                v-else
                class="btn small"
                type="button"
                :disabled="profileCommandBusy[profile.id] || profileHasActiveCommand(profile) || isSlotBorrowingCard || selectedEsimDevice?.status !== 'online'"
                :title="isSlotBorrowingCard ? '正在临时借卡进行 VoWiFi 鉴权，完成后将自动归位' : undefined"
                @click="emit('profileCommand', profile, 'esim_disable_profile')"
              >
                停用蜂窝
              </button>
              <button
                class="btn small ghost-danger"
                type="button"
                :disabled="profileCommandBusy[profile.id] || profileHasActiveCommand(profile) || isSlotBorrowingCard || selectedEsimDevice?.status !== 'online'"
                :title="isSlotBorrowingCard ? '借卡鉴权进行中，暂不可删除 Profile' : '从芯片删除该 Profile'"
                @click="emit('profileCommand', profile, 'esim_delete_profile')"
              >
                <AppIcon name="trash" :size="13" />
              </button>
            </div>
          </div>
        </article>
      </div>

      <div v-else-if="selectedDeviceProfiles.length > 0" class="empty esim-empty">
        <b>没有符合筛选条件的 Profile</b>
        <button class="btn small" type="button" @click="profileStateFilter = 'all'; profileSearch = ''">清除筛选</button>
      </div>

      <div v-else-if="isPhysicalSimSlot && selectedEsimDevice" class="physical-sim-card-wrap">
        <article class="esim-sim-card is-enabled">
          <div class="sim-card-top">
            <div class="sim-card-brand">
              <span class="sim-chip-badge is-enabled">
                <AppIcon name="sim" :size="16" />
              </span>
              <div class="sim-card-titles">
                <b>{{ activeSimCarrierLabel(selectedEsimDevice, profiles) || '实体 SIM 卡' }}</b>
                <small>物理 SIM 插槽（非 SGP.22 eUICC 芯片）</small>
              </div>
            </div>
            <div class="sim-card-pills">
              <span class="slot-tag">实体 SIM</span>
              <span :class="['status', selectedEsimDevice.status === 'online' ? 'ok' : 'gray']">
                {{ selectedEsimDevice.status === 'online' ? '● 在线驻网' : '离线' }}
              </span>
            </div>
          </div>

          <div class="sim-card-phone-hero">
            <b :class="['mono', { 'is-unset': !activeSimPhone(selectedEsimDevice, profiles) }]">
              {{ activeSimPhone(selectedEsimDevice, profiles) || '未读取到本机号码' }}
            </b>
            <button
              v-if="activeSimPhone(selectedEsimDevice, profiles)"
              class="btn small"
              type="button"
              @click="copyField(activeSimPhone(selectedEsimDevice, profiles), `phys-num-${selectedEsimDevice.id}`, '已复制本机号码')"
            >
              <AppIcon :name="copiedKey === `phys-num-${selectedEsimDevice.id}` ? 'check' : 'copy'" :size="12" />
              <span>{{ copiedKey === `phys-num-${selectedEsimDevice.id}` ? '已复制' : '复制号码' }}</span>
            </button>
          </div>

          <div class="sim-card-specs">
            <div class="sim-spec-cell">
              <span>短信中心 SMSC</span>
              <b class="mono">{{ selectedEsimDevice.smsc || '自动按运营商/IMSI 匹配' }}</b>
            </div>
            <div class="sim-spec-cell">
              <span>ICCID</span>
              <div class="sim-spec-val-row">
                <b class="mono sim-iccid-text">{{ selectedEsimDevice.iccid || '-' }}</b>
                <button
                  v-if="selectedEsimDevice.iccid"
                  class="sim-copy-btn"
                  type="button"
                  title="复制 ICCID"
                  @click="copyField(selectedEsimDevice.iccid, `phys-iccid-${selectedEsimDevice.id}`, '已复制 ICCID')"
                >
                  <AppIcon :name="copiedKey === `phys-iccid-${selectedEsimDevice.id}` ? 'check' : 'copy'" :size="12" />
                </button>
              </div>
            </div>
          </div>

          <div class="sim-card-foot">
            <div class="sim-card-links">
              <button class="icon-inline-btn" type="button" @click="emit('openCompose', selectedEsimDevice.id)">
                <AppIcon name="send" :size="12" />
                <span>发短信</span>
              </button>
              <span>·</span>
              <button class="icon-inline-btn" type="button" @click="emit('navigate', 'esim-subscriptions', selectedEsimDevice.id)">
                <AppIcon name="calendar" :size="12" />
                <span>保活月历</span>
              </button>
              <span>·</span>
              <button class="icon-inline-btn" type="button" @click="emit('openTools', selectedEsimDevice.id)">
                <AppIcon name="terminal" :size="12" />
                <span>AT 诊断</span>
              </button>
            </div>
            <button
              v-if="alternateDeviceWithProfiles"
              class="btn small"
              type="button"
              @click="selectedDeviceId = alternateDeviceWithProfiles.device.id"
            >
              查看 eSIM 卡槽 ({{ alternateDeviceWithProfiles.count }})
            </button>
          </div>
        </article>
      </div>

      <div v-else class="empty esim-empty">
        <b>当前所选终端暂无 eSIM Profile 记录</b>
        <template v-if="alternateDeviceWithProfiles">
          <small>
            检测到另一插槽「{{ shortDeviceName(alternateDeviceWithProfiles.device.name, 22) }}」已归档 {{ alternateDeviceWithProfiles.count }} 张 Profile。
          </small>
          <button class="btn small primary" type="button" @click="selectedDeviceId = alternateDeviceWithProfiles.device.id">
            切换到该插槽查看 ({{ alternateDeviceWithProfiles.count }})
          </button>
        </template>
        <small v-else>连接在线模组后点击右上角“从芯片同步”或下载新 eSIM。</small>
      </div>
    </section>

    <!-- Compact Collapsible History & APDU Logs (Never steals main screen width!) -->
    <div v-if="selectedEsimDevice && (completedDeviceTasks.length > 0 || selectedEsimCommands.length > 0)" class="esim-bottom-drawers top-gap">
      <details v-if="completedDeviceTasks.length > 0" class="card collapsible-card">
        <summary class="card-head collapsible-summary">
          <div>
            <b>最近切卡与下载任务记录</b>
            <small>点击展开查看历史阶段日志与排障建议</small>
          </div>
          <span class="status gray">{{ completedDeviceTasks.length }} 条已完成</span>
        </summary>
        <div class="esim-completed-tasks">
          <details v-for="task in completedDeviceTasks.slice(0, 6)" :key="task.id" class="esim-completed-row">
            <summary>
              <div>
                <b>{{ esimTaskLabel(task.type) }}</b>
                <small>{{ esimTaskDisplayStage(task) }}</small>
                <small v-if="esimTaskAdvice(task)" class="esim-task-advice">{{ esimTaskAdvice(task) }}</small>
              </div>
              <span :class="['status', statusClass(task.status)]">{{ esimStatusLabel(task.status) }}</span>
            </summary>
            <ol class="esim-task-history">
              <li v-for="(event, index) in esimTaskHistory(task)" :key="`${event.createdAt}-${index}`">
                <time>{{ event.createdAt ? formatLogTime(event.createdAt) : '-' }}</time>
                <span>{{ event.stage }}</span>
                <b>{{ event.progress }}%</b>
              </li>
            </ol>
          </details>
        </div>
      </details>

      <div v-if="selectedEsimCommands.length > 0" class="card esim-audit-link-bar">
        <div>
          <b>底层 eSIM APDU 命令流水（{{ selectedEsimCommands.length }} 条）</b>
          <small>已统一归档至「硬件与运维 · 日志与审计」便于与 AT 诊断及系统日志对照排查</small>
        </div>
        <button class="btn small" type="button" @click="emit('navigate', 'audit', selectedEsimDevice.id)">
          前往日志与审计查看 →
        </button>
      </div>
    </div>

    <!-- Download New eSIM Modal -->
    <div v-if="showEsimTaskDialog" class="modal-backdrop">
      <form class="card esim-task-form esim-task-modal" @submit.prevent="createEsimTask">
        <div class="card-head">
          <div><b>下载安装新 eSIM</b><small>{{ selectedEsimDevice?.name || '未选择终端' }}</small></div>
          <button class="btn small" type="button" @click="showEsimTaskDialog = false">关闭</button>
        </div>
        <div class="esim-form-body">
          <div class="alert">下载由服务端 LPA 通过加密 SM-DP+ 连接与 USB 透明桥完成，期间请勿拔除 USB 线。</div>
          <input ref="esimQrInput" class="visually-hidden" type="file" accept="image/png,image/jpeg,image/webp,image/gif,image/bmp" @change="readEsimQr">
          <div
            :class="['qr-upload', { 'is-dragover': esimQrDragOver }]"
            role="button"
            tabindex="0"
            @click="esimQrInput?.click()"
            @keydown.enter.prevent="esimQrInput?.click()"
            @dragover="onQrDragOver"
            @dragleave="onQrDragLeave"
            @drop="onQrDrop"
          >
            <b>上传、拖拽或 Ctrl+V 粘贴运营商 eSIM 二维码图片</b>
            <span>{{ esimQrResult || '支持 PNG、JPG、WebP 截图自动解析，弹窗内可直接按 Ctrl+V / ⌘V 粘贴截图' }}</span>
            <div class="qr-upload-actions">
              <button class="btn small" type="button" :disabled="esimQrDecoding" @click.stop="esimQrInput?.click()">
                选择图片文件
              </button>
              <button class="btn small" type="button" :disabled="esimQrDecoding" @click.stop="pasteEsimQrFromClipboard">
                {{ esimQrDecoding ? '正在解析...' : '粘贴剪贴板图片' }}
              </button>
            </div>
          </div>
          <div class="esim-form-divider"><span>或手动粘贴激活码</span></div>
          <div class="form-section">
            <label>LPA 激活码</label>
            <textarea
              v-model="esimTaskForm.activationCode"
              class="activation-code"
              placeholder="LPA:1$smdp.example.com$MATCHING-ID"
              required
              @input="parseActivationCode(esimTaskForm.activationCode)"
            ></textarea>
            <small>激活码属于敏感凭据，日志与审计会自动脱敏。</small>
          </div>
          <div class="form-section">
            <label>
              确认码（Confirmation Code）
              <span v-if="confirmationCodeRequired" class="status warn" style="margin-left: 6px">运营商要求必填</span>
            </label>
            <input
              v-model="esimTaskForm.confirmationCode"
              class="field"
              :placeholder="confirmationCodeRequired ? '请输入运营商单独提供的确认码（非 OID）' : '无要求可留空'"
              :required="confirmationCodeRequired"
            >
          </div>
          <div class="esim-task-target">
            <span>目标终端</span>
            <b>{{ selectedEsimDevice?.name }}</b>
            <small class="mono">EID {{ selectedEsimDevice?.eid || '-' }}</small>
          </div>
          <div class="toolbar esim-dialog-actions">
            <button class="btn" type="button" @click="clearEsimTaskForm">清空</button>
            <button
              class="btn primary"
              type="submit"
              :disabled="taskSubmitting || !selectedEsimDevice || selectedEsimDevice.status !== 'online' || !esimTaskForm.activationCode.trim().toUpperCase().startsWith('LPA:1$')"
            >
              {{ taskSubmitting ? '正在启动...' : '开始下载安装' }}
            </button>
          </div>
        </div>
      </form>
    </div>
  </section>
</template>
