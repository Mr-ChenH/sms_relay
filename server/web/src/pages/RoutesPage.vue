<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { api } from '../api'
import AppIcon from '../components/AppIcon.vue'
import UiSelect, { type UiSelectOption } from '../components/UiSelect.vue'
import { confirmDialog } from '../composables/useConfirm'
import { useToast } from '../composables/useToast'
import type {
  AppriseService,
  AppriseTarget,
  CreateAppriseServiceRequest,
  CreateAppriseTargetRequest,
  CreateRoutingRuleRequest,
  Device,
  MCPSettings,
  NotifyFieldSpec,
  NotifyProviderSpec,
  RoutingRule
} from '../types'
import { copyText, displayDeviceName, shortDeviceName, statusClass } from '../utils/ui'

const props = defineProps<{
  devices: Device[]
  publicBaseUrl: string
  refreshTick?: number
}>()

const appriseServices = defineModel<AppriseService[]>('appriseServices', { required: true })
const channels = defineModel<AppriseTarget[]>('channels', { required: true })
const rules = defineModel<RoutingRule[]>('rules', { required: true })

const { toastSuccess, toastError } = useToast()

type WorkspaceTab = 'channels' | 'rules' | 'tools' | 'guide'
const activeTab = ref<WorkspaceTab>('channels')
const setupTab = ref<'yaml' | 'cli' | 'skill'>('yaml')
const copiedKey = ref('')

// Pluggable provider catalog loaded dynamically from GET /api/admin/notify-providers
const providers = ref<NotifyProviderSpec[]>([])

const providerMap = computed(() => {
  const map = new Map<string, NotifyProviderSpec>()
  for (const p of providers.value) map.set(p.type, p)
  return map
})

function providerSpec(type: string): NotifyProviderSpec | undefined {
  return providerMap.value.get(type) || providers.value[0]
}

function providerName(type: string): string {
  return providerMap.value.get(type)?.name || type || 'Hermes Agent'
}

function serviceOfTarget(target: AppriseTarget): AppriseService | undefined {
  return appriseServices.value.find((s) => s.id === target.serviceId)
}

const showServiceForm = ref(false)
const showTargetForm = ref(false)
const showRoutingRuleForm = ref(false)

const editingServiceId = ref('')
const editingServiceSecrets = ref<Record<string, boolean>>({})
const serviceBusy = ref(false)

const editingTargetId = ref('')
const editingTargetSecrets = ref<Record<string, boolean>>({})
const targetBusy = ref(false)

const editingRoutingRuleId = ref('')
const ruleBusy = ref(false)

const serviceForm = ref({
  type: 'hermes',
  name: 'Hermes Agent 主机',
  baseUrl: 'http://192.168.1.50:8644',
  config: {} as Record<string, string>,
  notifyTimeoutSeconds: 15,
  enabled: true
})

const targetForm = ref({
  serviceId: '',
  name: 'QQBot 短信通知',
  config: {} as Record<string, string>,
  tagsText: 'all',
  enabled: true,
  titleTemplate: '短信来自 {{sender}}',
  bodyTemplate: '{{body}}\n\n终端: {{device}}\n时间: {{timestamp}}'
})

const routingRuleForm = ref({
  name: '',
  senderContains: '',
  bodyKeywordsText: '',
  deviceIds: [] as string[],
  tagsText: '',
  targetIds: [] as string[],
  enabled: true
})

const activeServiceProvider = computed(() => providerSpec(serviceForm.value.type))
const activeTargetProvider = computed(() => {
  const svc = appriseServices.value.find((s) => s.id === targetForm.value.serviceId)
  return providerSpec(svc?.type || 'hermes')
})

function initFieldConfig(fields: NotifyFieldSpec[], existing?: Record<string, string>): Record<string, string> {
  const cfg: Record<string, string> = {}
  for (const field of fields) {
    if (field.type === 'password') {
      cfg[field.key] = ''
    } else {
      cfg[field.key] = existing?.[field.key] ?? field.default ?? ''
    }
  }
  return cfg
}

function onServiceProviderChange() {
  const spec = activeServiceProvider.value
  if (!spec) return
  if (!editingServiceId.value) {
    serviceForm.value.baseUrl = spec.defaultBaseUrl || ''
    serviceForm.value.name = `${spec.name} 网关`
  }
  serviceForm.value.config = initFieldConfig(spec.serviceFields, serviceForm.value.config)
}

function onTargetServiceChange() {
  const spec = activeTargetProvider.value
  if (!spec) return
  targetForm.value.config = initFieldConfig(spec.targetFields, targetForm.value.config)
}

// Dynamic MCP bidirectional control state
const mcpSettings = ref<MCPSettings | null>(null)
const mcpBusy = ref(false)
const showMcpToken = ref(false)

async function loadMetadata() {
  try {
    const [providerList, mcpData] = await Promise.all([
      api.get<NotifyProviderSpec[]>('/api/admin/notify-providers'),
      api.get<MCPSettings>('/api/admin/mcp-settings')
    ])
    providers.value = providerList
    mcpSettings.value = mcpData
  } catch (err) {
    toastError(err instanceof Error ? `读取联动配置失败：${err.message}` : '读取联动配置失败')
  }
}

onMounted(() => {
  void loadMetadata()
})

watch(
  () => props.refreshTick,
  (tick, prev) => {
    if (tick !== undefined && prev !== undefined && tick !== prev) {
      void loadMetadata()
    }
  }
)

async function updateMcpToggle(patch: { enabled?: boolean; allowWrite?: boolean; regenerateToken?: boolean }) {
  if (mcpBusy.value) return
  const current = mcpSettings.value
  const nextEnabled = patch.enabled ?? current?.enabled ?? false
  const nextAllowWrite = patch.allowWrite ?? current?.allowWrite ?? false

  if (patch.regenerateToken) {
    const ok = await confirmDialog({
      title: '重新生成 MCP 访问令牌',
      message: '生成新 Token 后，旧 Token 将立即失效，需要同步更新 Hermes 电脑上的 config.yaml。确认继续吗？',
      confirmText: '重新生成',
      danger: true
    })
    if (!ok) return
  }

  mcpBusy.value = true
  try {
    const updated = await api.put<MCPSettings>('/api/admin/mcp-settings', {
      enabled: nextEnabled,
      allowWrite: nextAllowWrite,
      regenerateToken: Boolean(patch.regenerateToken)
    })
    mcpSettings.value = updated
    if (patch.regenerateToken) {
      showMcpToken.value = true
      toastSuccess('已轮换 MCP Token 并立即生效')
    } else if (patch.enabled !== undefined) {
      toastSuccess(updated.enabled ? '已启用 MCP 反向控制服务' : '已关闭 MCP 反向控制服务')
    } else if (patch.allowWrite !== undefined) {
      toastSuccess(updated.allowWrite ? '已开放 MCP 写操作控制' : '已切换为 MCP 仅只读模式')
    }
  } catch (err) {
    toastError(err instanceof Error ? `更新 MCP 配置失败：${err.message}` : '更新 MCP 配置失败')
  } finally {
    mcpBusy.value = false
  }
}

const mcpEnabled = computed(() => Boolean(mcpSettings.value?.enabled))
const mcpAllowWrite = computed(() => Boolean(mcpSettings.value?.allowWrite))
const activeMcpEndpoint = computed(
  () => mcpSettings.value?.lanEndpointUrl || mcpSettings.value?.endpointUrl || `${(props.publicBaseUrl || window.location.origin).replace(/\/$/, '')}/mcp`
)
const maskedMcpToken = computed(() => {
  const token = mcpSettings.value?.token || ''
  if (!token) return '开启 MCP 后自动生成'
  if (showMcpToken.value) return token
  if (token.length <= 14) return '••••••••••••'
  return `${token.slice(0, 12)}••••••••${token.slice(-4)}`
})

const readTools = computed(() => (mcpSettings.value?.tools || []).filter((t) => !t.write))
const writeTools = computed(() => (mcpSettings.value?.tools || []).filter((t) => t.write))
const activeMcpToolsCount = computed(() => {
  if (!mcpEnabled.value) return 0
  return mcpAllowWrite.value ? (mcpSettings.value?.tools?.length || 0) : readTools.value.length
})

const enabledServices = computed(() => appriseServices.value.filter((item) => item.enabled))
const enabledTargets = computed(() => channels.value.filter((item) => item.enabled))
const enabledRules = computed(() => rules.value.filter((item) => item.enabled))

const primaryService = computed(() => enabledServices.value[0] || appriseServices.value[0] || null)
const primaryTarget = computed(() => {
  if (primaryService.value) {
    return (
      enabledTargets.value.find((t) => t.serviceId === primaryService.value?.id) ||
      channels.value.find((t) => t.serviceId === primaryService.value?.id) ||
      null
    )
  }
  return enabledTargets.value[0] || channels.value[0] || null
})

const outboundHealth = computed<'ok' | 'warn' | 'gray'>(() => {
  if (enabledServices.value.length === 0 || enabledTargets.value.length === 0) return 'gray'
  if (enabledTargets.value.some((t) => t.lastStatus === 'failed') || enabledServices.value.some((s) => s.lastStatus === 'failed')) {
    return 'warn'
  }
  return 'ok'
})

const outboundHealthLabel = computed(() => {
  if (enabledServices.value.length === 0) return '待添加服务'
  if (enabledTargets.value.length === 0) return '待添加渠道'
  if (outboundHealth.value === 'warn') return '存在推送异常'
  return '推送链路就绪'
})

const primaryWebhookUrl = computed(() => {
  if (!primaryService.value) return ''
  const base = (primaryService.value.baseUrl || '').replace(/\/+$/, '')
  const route = (primaryTarget.value?.config?.route || primaryTarget.value?.configKey || 'smshub').replace(/^\/+|\/+$/g, '')
  return base ? `${base}/webhooks/${route}` : `/webhooks/${route}`
})

const primaryHasSecret = computed(() =>
  Boolean(primaryService.value?.hasSecrets?.secret || primaryService.value?.hasHermesWebhookSecret)
)

function buildHermesConfigYaml(tokenVal: string): string {
  const routeName = (primaryTarget.value?.config?.route || primaryTarget.value?.configKey || 'smshub').replace(/^\/+|\/+$/g, '') || 'smshub'
  const qqTarget = (primaryTarget.value?.config?.recipient || primaryTarget.value?.recipient || '').trim()
  const hasSecret = Boolean(primaryService.value?.hasSecrets?.secret || primaryService.value?.hasHermesWebhookSecret)
  const secretHint = hasSecret ? '<与 SMS Hub 一致的 Webhook Secret>' : '<填写随机密钥（局域网禁止 INSECURE_NO_AUTH）>'
  const deliverExtra = qqTarget ? `\n          deliver_extra:\n            chat_id: "${qqTarget}"` : ''

  return `# 追加到另一台电脑上的 ~/.hermes/config.yaml
# 1) 入站控制：让 Hermes + QQBot 通过 MCP 直接查询短信、发短信、切 eSIM、查 USSD
mcp_servers:
  smshub:
    url: "${activeMcpEndpoint.value}"
    headers:
      Authorization: "Bearer ${tokenVal}"

# 2) 出站推送：接收 SMS Hub 短信/保活事件并转发到 QQBot
#    同时确保 ~/.hermes/.env 中已设置 WEBHOOK_ENABLED=true 和 WEBHOOK_HOST=0.0.0.0
platforms:
  webhook:
    enabled: true
    extra:
      port: 8644
      routes:
        ${routeName}:
          secret: "${secretHint}"
          prompt: |
            收到来自 SMS Hub 的通知，请简洁整理后直接发送给用户：
            标题：{title}
            正文：{body}
            若是验证码短信，请在第一行突出显示验证码数字；不要调用任何发短信或切卡写操作。
          deliver: "qqbot"${deliverExtra}`
}

const hermesConfigYamlMasked = computed(() => buildHermesConfigYaml('<MCP_TOKEN>'))

const hermesConfigYamlReal = computed(() =>
  buildHermesConfigYaml(mcpSettings.value?.token || '<MCP_TOKEN>')
)

const hermesConfigYaml = computed(() =>
  showMcpToken.value && mcpSettings.value?.token
    ? hermesConfigYamlReal.value
    : hermesConfigYamlMasked.value
)

const hermesCliCommands = computed(() => {
  const routeName = (primaryTarget.value?.config?.route || primaryTarget.value?.configKey || 'smshub').replace(/^\/+|\/+$/g, '') || 'smshub'
  const qqTarget = (primaryTarget.value?.config?.recipient || primaryTarget.value?.recipient || '').trim()
  const chatArg = qqTarget ? ` \\\n  --deliver-chat-id "${qqTarget}"` : ''

  return `# 在安装 Hermes Agent 的电脑上执行：
# 1. 确保 ~/.hermes/.env 开启跨机监听
#    WEBHOOK_ENABLED=true
#    WEBHOOK_HOST=0.0.0.0
#    WEBHOOK_PORT=8644

# 2. 订阅 SMS Hub 短信推送路由并转发到 QQBot
hermes webhook subscribe ${routeName} \\
  --prompt "收到 SMS Hub 通知：{title}\\n{body}\\n如果是验证码请首行提取验证码并精简回复用户。" \\
  --deliver qqbot${chatArg} \\
  --secret "<与 SMS Hub 一致的随机密钥>"

# 3. 检查 Hermes Webhook 网关是否就绪
curl http://127.0.0.1:8644/health`
})

const hermesSkillGuide = computed(() => {
  return `---
name: smshub
description: 通过 SMS Hub MCP 管理物理短信卡槽、收发短信、查询验证码、切换 eSIM Profile 与发送 USSD 查询码。
---

# SMS Hub QQBot 控制规范

1. **查验证码/短信**：调用 \`search_sms\` 或 \`get_overview\`，优先展示最新收到的验证码数字、发件人与所属卡槽。
2. **查终端与卡槽**：调用 \`list_devices\` 查看在线状态、手机号、运营商与信号强度；调用 \`list_esim_profiles\` 查看 eSIM 列表。
3. **写操作安全确认**：调用 \`send_sms\`（发短信）或 \`switch_esim_profile\`（切 eSIM 会短暂断网）前，若用户指令未明确指定目标卡槽/号码/内容，先向用户确认后再执行。
4. **追踪异步结果**：发短信、刷新状态、切 eSIM 会返回 \`commandId\`，等待 2~5 秒后可调用 \`get_command_status\` 向用户汇报最终执行结果。
5. **收到 Webhook 推送时**：仅整理并转发通知内容给 QQBot，禁止自动回复未知发件人或执行写操作。`
})

const activeSnippetMeta = computed(() => {
  if (setupTab.value === 'yaml') return { file: '~/.hermes/config.yaml', text: hermesConfigYaml.value }
  if (setupTab.value === 'cli') return { file: 'hermes-cli.sh', text: hermesCliCommands.value }
  return { file: '~/.hermes/skills/smshub/SKILL.md', text: hermesSkillGuide.value }
})

async function copyWithFeedback(key: string, text: string, label: string) {
  if (!text) return
  const ok = await copyText(text)
  if (!ok) {
    toastError('复制失败，请手动选中复制')
    return
  }
  copiedKey.value = key
  toastSuccess(`已复制${label}`)
  window.setTimeout(() => {
    if (copiedKey.value === key) copiedKey.value = ''
  }, 1600)
}

const providerSelectOptions = computed<UiSelectOption[]>(() =>
  providers.value.map((p) => ({ value: p.type, label: p.name }))
)
const serviceSelectOptions = computed<UiSelectOption[]>(() =>
  appriseServices.value.map((service) => ({
    value: service.id,
    label: service.name,
    sub: providerName(service.type),
    dot: service.enabled ? 'ok' : 'off'
  }))
)

function localizedRouteStatus(enabled: boolean, status: string): string {
  if (!enabled) return '已停用'
  const key = (status || '').trim().toLowerCase()
  const map: Record<string, string> = {
    success: '正常',
    succeeded: '正常',
    ok: '正常',
    healthy: '正常',
    connected: '已连接',
    configured: '已配置',
    ready: '已就绪',
    failed: '异常',
    error: '异常',
    not_tested: '待测试',
    untested: '待测试'
  }
  return map[key] || status || '待测试'
}

function redactInlineTokens(text: string): string {
  if (!text) return ''
  const trimmed = text.trim()
  if (trimmed.toLowerCase() === 'connected') return '网关连接正常'
  if (trimmed.toLowerCase() === 'sent') return '最近一次推送成功'
  const dialMatch = /dial tcp ([^:\s]+:\d+)/i.exec(trimmed)
  if (dialMatch) {
    if (/timeout|deadline/i.test(trimmed)) return `连接网关 ${dialMatch[1]} 超时`
    return `无法连接通知网关 ${dialMatch[1]}（请检查服务状态及防火墙）`
  }
  return text
    .replace(/(key=|token=|secret=)([0-9a-zA-Z_-]{8,})/gi, (_, prefix: string, val: string) =>
      val.length <= 10 ? `${prefix}****` : `${prefix}${val.slice(0, 4)}***${val.slice(-4)}`
    )
    .replace(/[0-9a-zA-Z_-]{28,}/g, (token) => `${token.slice(0, 6)}***${token.slice(-4)}`)
}

function hasServiceSecret(service: AppriseService): boolean {
  const spec = providerMap.value.get(service.type)
  const secretFields = (spec?.serviceFields || []).filter((f) => f.type === 'password')
  if (secretFields.length === 0) return false
  return secretFields.some((f) => Boolean(service.hasSecrets?.[f.key] || (f.key === 'secret' && service.hasHermesWebhookSecret)))
}

function routingRuleConditions(rule: RoutingRule) {
  const conditions: string[] = []
  if (rule.senderContains) conditions.push(`发件人含「${rule.senderContains}」`)
  if (rule.bodyKeywords?.length) conditions.push(`关键词：${rule.bodyKeywords.join(' / ')}`)
  if (rule.deviceIds?.length) {
    conditions.push(`终端：${rule.deviceIds.map((id) => shortDeviceName(props.devices.find((d) => d.id === id)?.name || id, 16)).join('、')}`)
  }
  if (rule.tags?.length) conditions.push(`标签：${rule.tags.join('、')}`)
  return conditions.join(' · ') || '匹配全部入站短信'
}

function routingRuleTargetNames(rule: RoutingRule): string[] {
  return (rule.targetIds || [])
    .map((id) => channels.value.find((target) => target.id === id)?.name || id)
    .filter(Boolean)
}

function toggleRuleDevice(deviceId: string) {
  const cur = new Set(routingRuleForm.value.deviceIds)
  if (cur.has(deviceId)) cur.delete(deviceId)
  else cur.add(deviceId)
  routingRuleForm.value.deviceIds = Array.from(cur)
}

function toggleRuleTarget(targetId: string) {
  const cur = new Set(routingRuleForm.value.targetIds)
  if (cur.has(targetId)) cur.delete(targetId)
  else cur.add(targetId)
  routingRuleForm.value.targetIds = Array.from(cur)
}

function openCreateServiceForm() {
  const defaultSpec = providers.value[0]
  const defaultType = defaultSpec?.type || 'hermes'
  editingServiceId.value = ''
  editingServiceSecrets.value = {}
  serviceForm.value = {
    type: defaultType,
    name: appriseServices.value.length === 0 ? `${defaultSpec?.name || 'Hermes Agent'} 主机` : `${defaultSpec?.name || '通知'} 网关 ${appriseServices.value.length + 1}`,
    baseUrl: defaultSpec?.defaultBaseUrl || 'http://192.168.1.50:8644',
    config: initFieldConfig(defaultSpec?.serviceFields || []),
    notifyTimeoutSeconds: 15,
    enabled: true
  }
  showServiceForm.value = true
}

function resetServiceForm() {
  editingServiceId.value = ''
  editingServiceSecrets.value = {}
  showServiceForm.value = false
}

function editService(service: AppriseService) {
  const spec = providerSpec(service.type)
  editingServiceId.value = service.id
  editingServiceSecrets.value = {
    ...(service.hasSecrets || {}),
    ...(service.hasHermesWebhookSecret ? { secret: true } : {})
  }
  serviceForm.value = {
    type: service.type || spec?.type || 'hermes',
    name: service.name,
    baseUrl: service.baseUrl,
    config: initFieldConfig(spec?.serviceFields || [], service.config),
    notifyTimeoutSeconds: service.notifyTimeoutSeconds || 15,
    enabled: service.enabled
  }
  showServiceForm.value = true
}

async function saveService() {
  if (serviceBusy.value) return
  serviceBusy.value = true
  const payload: CreateAppriseServiceRequest = {
    type: serviceForm.value.type,
    name: serviceForm.value.name.trim(),
    baseUrl: serviceForm.value.baseUrl.trim(),
    config: { ...serviceForm.value.config },
    notifyTimeoutSeconds: serviceForm.value.notifyTimeoutSeconds,
    enabled: serviceForm.value.enabled
  }
  try {
    if (editingServiceId.value) {
      const service = await api.put<AppriseService>(`/api/admin/apprise-services/${editingServiceId.value}`, payload)
      appriseServices.value = await api.get<AppriseService[]>('/api/admin/apprise-services')
      channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
      toastSuccess(`已更新通知服务「${service.name}」`)
      resetServiceForm()
      return
    }
    const service = await api.post<AppriseService>('/api/admin/apprise-services', payload)
    appriseServices.value = await api.get<AppriseService[]>('/api/admin/apprise-services')
    targetForm.value.serviceId = service.id
    toastSuccess(`已添加通知服务「${service.name}」`)
    resetServiceForm()
  } catch (err) {
    toastError(err instanceof Error ? `保存服务失败：${err.message}` : '保存服务失败')
  } finally {
    serviceBusy.value = false
  }
}

async function deleteService(service: AppriseService) {
  if (serviceBusy.value) return
  const ok = await confirmDialog({
    title: '删除通知服务',
    message: `确认删除通知服务「${service.name}」吗？请先确保其下没有关联的推送渠道。`,
    confirmText: '确认删除',
    danger: true
  })
  if (!ok) return
  serviceBusy.value = true
  try {
    await api.delete<{ status: string }>(`/api/admin/apprise-services/${service.id}`)
    appriseServices.value = await api.get<AppriseService[]>('/api/admin/apprise-services')
    toastSuccess(`已删除服务「${service.name}」`)
  } catch (err) {
    toastError(err instanceof Error ? `删除失败：${err.message}` : '删除失败')
  } finally {
    serviceBusy.value = false
  }
}

async function testService(serviceId: string) {
  if (serviceBusy.value) return
  serviceBusy.value = true
  try {
    const response = await api.post<{ service: AppriseService; result: { ok: boolean; message: string; statusCode: number } }>(
      '/api/admin/apprise-services/test',
      { serviceId }
    )
    appriseServices.value = appriseServices.value.map((item) => (item.id === response.service.id ? response.service : item))
    if (response.result.ok) toastSuccess(`${response.service.name} 连通性检测通过`)
    else toastError(`${response.service.name} 不可达：${redactInlineTokens(response.result.message)}`)
  } catch (err) {
    toastError(err instanceof Error ? `测试连接失败：${err.message}` : '测试连接失败')
  } finally {
    serviceBusy.value = false
  }
}

function openCreateTargetForm(serviceId = '') {
  editingTargetId.value = ''
  editingTargetSecrets.value = {}
  const selectedServiceId = serviceId || targetForm.value.serviceId || appriseServices.value[0]?.id || ''
  const selectedService = appriseServices.value.find((s) => s.id === selectedServiceId)
  const spec = providerSpec(selectedService?.type || 'hermes')
  targetForm.value = {
    serviceId: selectedServiceId,
    name: channels.value.length === 0 ? 'QQBot 短信通知' : '',
    config: initFieldConfig(spec?.targetFields || []),
    tagsText: 'all',
    enabled: true,
    titleTemplate: '短信来自 {{sender}}',
    bodyTemplate: '{{body}}\n\n终端: {{device}}\n时间: {{timestamp}}'
  }
  showTargetForm.value = true
}

function editTarget(target: AppriseTarget) {
  editingTargetId.value = target.id
  editingTargetSecrets.value = { ...(target.hasSecrets || {}) }
  const svc = serviceOfTarget(target)
  const spec = providerSpec(svc?.type || 'hermes')
  const existingConfig: Record<string, string> = {
    ...(target.config || {}),
    ...(target.configKey && !target.config?.route ? { route: target.configKey } : {}),
    ...(target.recipient && !target.config?.recipient ? { recipient: target.recipient } : {})
  }
  targetForm.value = {
    serviceId: target.serviceId,
    name: target.name,
    config: initFieldConfig(spec?.targetFields || [], existingConfig),
    tagsText: target.tags.join(','),
    enabled: target.enabled,
    titleTemplate: target.titleTemplate,
    bodyTemplate: target.bodyTemplate
  }
  showTargetForm.value = true
}

function resetTargetForm() {
  editingTargetId.value = ''
  editingTargetSecrets.value = {}
  showTargetForm.value = false
}

async function saveTarget() {
  if (targetBusy.value) return
  targetBusy.value = true
  const payload: CreateAppriseTargetRequest = {
    serviceId: targetForm.value.serviceId,
    name: targetForm.value.name.trim(),
    config: { ...targetForm.value.config },
    tags: targetForm.value.tagsText.split(',').map((tag) => tag.trim()).filter(Boolean),
    enabled: targetForm.value.enabled,
    titleTemplate: targetForm.value.titleTemplate,
    bodyTemplate: targetForm.value.bodyTemplate
  }
  try {
    if (editingTargetId.value) {
      const target = await api.put<AppriseTarget>(`/api/admin/apprise-targets/${editingTargetId.value}`, payload)
      channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
      toastSuccess(`已更新推送渠道「${target.name}」`)
      resetTargetForm()
      return
    }
    const target = await api.post<AppriseTarget>('/api/admin/apprise-targets', payload)
    channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
    toastSuccess(`已添加推送渠道「${target.name}」`)
    resetTargetForm()
  } catch (err) {
    toastError(err instanceof Error ? `保存渠道失败：${err.message}` : '保存渠道失败')
  } finally {
    targetBusy.value = false
  }
}

async function deleteTarget(target: AppriseTarget) {
  if (targetBusy.value) return
  const ok = await confirmDialog({
    title: '删除推送渠道',
    message: `确认删除推送渠道「${target.name}」吗？`,
    confirmText: '确认删除',
    danger: true
  })
  if (!ok) return
  targetBusy.value = true
  try {
    await api.delete<{ status: string }>(`/api/admin/apprise-targets/${target.id}`)
    channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
    toastSuccess(`已删除渠道「${target.name}」`)
  } catch (err) {
    toastError(err instanceof Error ? `删除渠道失败：${err.message}` : '删除渠道失败')
  } finally {
    targetBusy.value = false
  }
}

async function testTarget(target: AppriseTarget) {
  if (targetBusy.value) return
  targetBusy.value = true
  try {
    const result = await api.post<{ ok: boolean; message: string }>('/api/admin/notify-test', {
      targetId: target.id,
      title: 'SMS Hub 联动测试',
      body: '你好！这是一条来自 SMS Hub 的测试推送，通知通道工作正常。'
    })
    channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
    if (result.ok) toastSuccess(`测试推送已送达「${target.name}」`)
    else toastError(`${target.name} 推送失败：${redactInlineTokens(result.message)}`)
  } catch (err) {
    toastError(err instanceof Error ? `测试推送失败：${err.message}` : '测试推送失败')
  } finally {
    targetBusy.value = false
  }
}

function editRoutingRule(rule: RoutingRule) {
  editingRoutingRuleId.value = rule.id
  const existingTargetIds = new Set(channels.value.map((t) => t.id))
  routingRuleForm.value = {
    name: rule.name,
    senderContains: rule.senderContains || '',
    bodyKeywordsText: (rule.bodyKeywords || []).join(','),
    deviceIds: [...(rule.deviceIds || [])],
    tagsText: (rule.tags || []).join(','),
    targetIds: (rule.targetIds || []).filter((id) => existingTargetIds.has(id)),
    enabled: rule.enabled
  }
  showRoutingRuleForm.value = true
}

function resetRoutingRuleForm() {
  editingRoutingRuleId.value = ''
  routingRuleForm.value = {
    name: '',
    senderContains: '',
    bodyKeywordsText: '',
    deviceIds: [],
    tagsText: '',
    targetIds: [],
    enabled: true
  }
  showRoutingRuleForm.value = false
}

async function saveRoutingRule() {
  if (ruleBusy.value) return
  ruleBusy.value = true
  const payload: CreateRoutingRuleRequest = {
    name: routingRuleForm.value.name.trim(),
    senderContains: routingRuleForm.value.senderContains.trim(),
    bodyKeywords: routingRuleForm.value.bodyKeywordsText.split(',').map((value) => value.trim()).filter(Boolean),
    deviceIds: routingRuleForm.value.deviceIds,
    tags: routingRuleForm.value.tagsText.split(',').map((value) => value.trim()).filter(Boolean),
    targetIds: routingRuleForm.value.targetIds,
    enabled: routingRuleForm.value.enabled
  }
  try {
    if (editingRoutingRuleId.value) {
      const rule = await api.put<RoutingRule>(`/api/admin/routing-rules/${editingRoutingRuleId.value}`, payload)
      rules.value = await api.get<RoutingRule[]>('/api/admin/routing-rules')
      toastSuccess(`已更新路由规则「${rule.name}」`)
      resetRoutingRuleForm()
      return
    }
    const rule = await api.post<RoutingRule>('/api/admin/routing-rules', payload)
    rules.value = await api.get<RoutingRule[]>('/api/admin/routing-rules')
    toastSuccess(`已添加路由规则「${rule.name}」`)
    resetRoutingRuleForm()
  } catch (err) {
    toastError(err instanceof Error ? `保存规则失败：${err.message}` : '保存规则失败')
  } finally {
    ruleBusy.value = false
  }
}

async function deleteRoutingRule(rule: RoutingRule) {
  if (ruleBusy.value) return
  const ok = await confirmDialog({
    title: '删除短信路由规则',
    message: `确认删除路由规则「${rule.name}」吗？`,
    confirmText: '确认删除',
    danger: true
  })
  if (!ok) return
  ruleBusy.value = true
  try {
    await api.delete<{ status: string }>(`/api/admin/routing-rules/${rule.id}`)
    rules.value = await api.get<RoutingRule[]>('/api/admin/routing-rules')
    toastSuccess(`已删除规则「${rule.name}」`)
  } catch (err) {
    toastError(err instanceof Error ? `删除规则失败：${err.message}` : '删除规则失败')
  } finally {
    ruleBusy.value = false
  }
}
</script>

<template>
  <section class="page routes-page">
    <div class="v2-compact-bar">
      <div class="toolbar">
        <span :class="['quiet-dot', outboundHealth === 'ok' ? 'ok' : (outboundHealth === 'warn' ? 'warn' : '')]"></span>
        <span class="muted" style="font-size: 12.5px">出站推送 {{ outboundHealthLabel }} · MCP {{ mcpEnabled ? (mcpAllowWrite ? '读写开放' : '只读开放') : '已关闭' }}</span>
      </div>
      <div class="toolbar">
        <button class="btn small" type="button" @click="activeTab = 'guide'">
          <AppIcon name="terminal" :size="14" />
          <span>Hermes 接入代码</span>
        </button>
        <button class="btn small primary" type="button" @click="openCreateServiceForm">
          <AppIcon name="plus" :size="14" />
          <span>添加通知服务</span>
        </button>
      </div>
    </div>

    <!-- Symmetrical Bidirectional Link Cockpit -->
    <div class="hermes-hero-grid top-gap">
      <!-- Outbound Card -->
      <section class="card hermes-hero-card">
        <div class="hermes-hero-head">
          <div class="hermes-hero-title">
            <span :class="['hermes-icon-badge', outboundHealth === 'ok' ? 'is-ok' : outboundHealth === 'warn' ? 'is-warn' : 'is-muted']">
              <AppIcon name="send" :size="17" />
            </span>
            <div>
              <b>出站消息推送</b>
              <small>SMS Hub 短信 / 保活事件 → 外部通知网关</small>
            </div>
          </div>
          <span :class="['status', outboundHealth]">{{ outboundHealthLabel }}</span>
        </div>

        <div class="hermes-flow-box">
          <template v-if="primaryService">
            <div class="hermes-flow-node">
              <span class="hermes-flow-kicker">{{ providerName(primaryService.type) }} 网关</span>
              <b>{{ primaryService.name }}</b>
              <small class="mono">{{ primaryService.baseUrl }}</small>
            </div>
            <span class="hermes-flow-arrow" aria-hidden="true">→</span>
            <div class="hermes-flow-node">
              <span class="hermes-flow-kicker">主推送渠道</span>
              <template v-if="primaryTarget">
                <b>{{ primaryTarget.name }}</b>
                <small class="mono">/webhooks/{{ primaryTarget.config?.route || primaryTarget.configKey || 'smshub' }}</small>
              </template>
              <template v-else>
                <b class="muted">尚未创建渠道</b>
                <small>点击下方按钮添加推送路由</small>
              </template>
            </div>
          </template>
          <div v-else class="hermes-flow-empty">
            <b>尚未接入任何通知网关</b>
            <small>添加 Hermes Agent 地址（默认端口 8644）即可将短信与保活提醒实时推至 QQBot。</small>
          </div>
        </div>

        <div v-if="primaryService" class="hermes-cred-rows">
          <div class="hermes-cred-item">
            <span class="hermes-cred-label">推送接口</span>
            <code class="hermes-cred-val mono" :title="primaryWebhookUrl">{{ primaryWebhookUrl }}</code>
            <button
              class="btn small"
              type="button"
              @click="copyWithFeedback('outbound-url', primaryWebhookUrl, '推送接口地址')"
            >
              {{ copiedKey === 'outbound-url' ? '已复制' : '复制' }}
            </button>
          </div>
          <div class="hermes-cred-item">
            <span class="hermes-cred-label">鉴权状态</span>
            <code class="hermes-cred-val">
              {{ primaryHasSecret ? '已配请求头密钥' : '未配置密钥' }} · 超时 {{ primaryService.notifyTimeoutSeconds || 15 }}s · {{ redactInlineTokens(primaryService.lastMessage || '网关就绪') }}
            </code>
            <button
              class="btn small"
              type="button"
              @click="editService(primaryService)"
            >
              编辑
            </button>
          </div>
        </div>

        <div class="hermes-hero-foot">
          <div class="hermes-hero-stats">
            <span>服务 <b>{{ enabledServices.length }}/{{ appriseServices.length }}</b></span>
            <span>渠道 <b>{{ enabledTargets.length }}/{{ channels.length }}</b></span>
            <span>规则 <b>{{ enabledRules.length }}</b></span>
          </div>
          <div class="toolbar">
            <button
              v-if="primaryService"
              class="btn small"
              type="button"
              :disabled="serviceBusy"
              @click="testService(primaryService.id)"
            >
              检测连通
            </button>
            <button
              v-if="primaryTarget"
              class="btn small primary"
              type="button"
              :disabled="targetBusy"
              @click="testTarget(primaryTarget)"
            >
              发测试推送
            </button>
            <button
              v-else-if="primaryService"
              class="btn small primary"
              type="button"
              @click="openCreateTargetForm(primaryService.id)"
            >
              + 创建推送渠道
            </button>
          </div>
        </div>
      </section>

      <!-- Inbound MCP Card -->
      <section class="card hermes-hero-card">
        <div class="hermes-hero-head">
          <div class="hermes-hero-title">
            <span :class="['hermes-icon-badge', mcpEnabled ? 'is-brand' : 'is-muted']">
              <AppIcon name="terminal" :size="17" />
            </span>
            <div>
              <b>MCP 反向控制</b>
              <small>QQBot → Hermes Agent → 本机短信与 eSIM 控制</small>
            </div>
          </div>
          <span :class="['status', mcpEnabled ? (mcpAllowWrite ? 'ok' : 'info') : 'gray']">
            {{ mcpEnabled ? (mcpAllowWrite ? `读写开放 · ${activeMcpToolsCount} 项` : `仅只读 · ${activeMcpToolsCount} 项`) : '已关闭' }}
          </span>
        </div>

        <div class="hermes-switch-list">
          <label class="hermes-switch-row">
            <div>
              <b>启用 MCP 服务</b>
              <small>开放 <code>POST /mcp</code>，修改后立即热生效</small>
            </div>
            <span class="ui-switch">
              <input
                type="checkbox"
                :checked="mcpEnabled"
                :disabled="mcpBusy"
                @change="(ev) => { const el = ev.target as HTMLInputElement; const next = el.checked; el.checked = mcpEnabled; void updateMcpToggle({ enabled: next }) }"
              >
              <span class="ui-switch-track"></span>
            </span>
          </label>

          <label :class="['hermes-switch-row', { 'is-dim': !mcpEnabled }]">
            <div>
              <b>允许写操作控制</b>
              <small>开放发短信、切换 eSIM、刷新状态与发 USSD</small>
            </div>
            <span class="ui-switch">
              <input
                type="checkbox"
                :checked="mcpAllowWrite"
                :disabled="mcpBusy || !mcpEnabled"
                @change="(ev) => { const el = ev.target as HTMLInputElement; const next = el.checked; el.checked = mcpAllowWrite; void updateMcpToggle({ allowWrite: next }) }"
              >
              <span class="ui-switch-track"></span>
            </span>
          </label>
        </div>

        <div class="hermes-cred-rows">
          <div class="hermes-cred-item">
            <span class="hermes-cred-label">接入地址</span>
            <code class="mono hermes-cred-val" :title="activeMcpEndpoint">{{ activeMcpEndpoint }}</code>
            <button class="btn small" type="button" @click="copyWithFeedback('endpoint', activeMcpEndpoint, ' MCP 地址')">
              {{ copiedKey === 'endpoint' ? '已复制' : '复制' }}
            </button>
          </div>
          <div class="hermes-cred-item">
            <span class="hermes-cred-label">访问令牌</span>
            <code class="mono hermes-cred-val">{{ maskedMcpToken }}</code>
            <div class="toolbar">
              <button class="btn small" type="button" :disabled="!mcpSettings?.token" @click="showMcpToken = !showMcpToken">
                {{ showMcpToken ? '隐藏' : '显示' }}
              </button>
              <button
                class="btn small"
                type="button"
                :disabled="!mcpSettings?.token"
                @click="copyWithFeedback('token', mcpSettings?.token || '', ' MCP Token')"
              >
                {{ copiedKey === 'token' ? '已复制' : '复制' }}
              </button>
              <button
                class="btn small"
                type="button"
                :disabled="mcpBusy || !mcpEnabled"
                @click="updateMcpToggle({ regenerateToken: true })"
              >
                轮换
              </button>
            </div>
          </div>
        </div>
      </section>
    </div>

    <!-- Clean Segmented Workspace Navigation -->
    <div class="workspace-subnav top-gap" role="tablist" aria-label="联动配置视图切换">
      <button :class="['subnav-tab', { active: activeTab === 'channels' }]" type="button" @click="activeTab = 'channels'">
        服务与推送渠道 ({{ appriseServices.length }} / {{ channels.length }})
      </button>
      <button :class="['subnav-tab', { active: activeTab === 'rules' }]" type="button" @click="activeTab = 'rules'">
        短信路由规则 ({{ rules.length }})
      </button>
      <button :class="['subnav-tab', { active: activeTab === 'tools' }]" type="button" @click="activeTab = 'tools'">
        MCP 工具能力 ({{ mcpSettings?.tools?.length || 11 }})
      </button>
      <button :class="['subnav-tab', { active: activeTab === 'guide' }]" type="button" @click="activeTab = 'guide'">
        Hermes 接入代码
      </button>
    </div>

    <!-- TAB 1: Services & Targets -->
    <div v-if="activeTab === 'channels'" class="grid routes-config-grid">
      <section class="card routes-panel">
        <div class="card-head">
          <div>
            <b>通知服务</b>
            <small>已注册 {{ providers.map((p) => p.name).join(' / ') || 'Hermes Agent' }} Provider</small>
          </div>
          <button class="btn small" type="button" @click="openCreateServiceForm">+ 添加服务</button>
        </div>

        <div v-if="appriseServices.length" class="routes-item-list">
          <article v-for="service in appriseServices" :key="service.id" class="routes-item hermes-entity-item">
            <div class="routes-item-main">
              <div class="routes-item-title">
                <span :class="['hermes-dot', service.enabled ? statusClass(service.lastStatus) : 'gray']"></span>
                <b>{{ service.name }}</b>
                <span class="status info">{{ providerName(service.type) }}</span>
                <span :class="['status', service.enabled ? statusClass(service.lastStatus) : 'gray']">
                  {{ localizedRouteStatus(service.enabled, service.lastStatus) }}
                </span>
              </div>
              <div class="hermes-meta-pills">
                <span class="mono hermes-meta-chip">{{ service.baseUrl }}</span>
                <span class="hermes-meta-chip">超时 {{ service.notifyTimeoutSeconds || 15 }}s</span>
                <span v-if="hasServiceSecret(service)" class="hermes-meta-chip is-secure">
                  <AppIcon name="shield" :size="12" /> 已配密钥
                </span>
              </div>
              <small v-if="service.lastMessage" class="routes-diag-line" :title="redactInlineTokens(service.lastMessage)">
                {{ redactInlineTokens(service.lastMessage) }}
              </small>
            </div>
            <div class="routes-item-actions">
              <button class="btn small" type="button" :disabled="serviceBusy" @click="testService(service.id)">测试连接</button>
              <button class="btn small" type="button" @click="openCreateTargetForm(service.id)">+ 配渠道</button>
              <button class="btn small" type="button" :disabled="serviceBusy" @click="editService(service)">编辑</button>
              <button class="btn small ghost-danger" type="button" :disabled="serviceBusy" @click="deleteService(service)">删除</button>
            </div>
          </article>
        </div>
        <div v-else class="empty">
          <b>暂无通知服务</b>
          <small>点击右上角「添加服务」填入 Hermes Webhook 网关地址。</small>
        </div>
      </section>

      <section class="card routes-panel">
        <div class="card-head">
          <div>
            <b>推送渠道（Target）</b>
            <small>绑定目标路由、接收方与短信渲染模板</small>
          </div>
          <button class="btn small" type="button" :disabled="appriseServices.length === 0" @click="openCreateTargetForm()">+ 添加渠道</button>
        </div>

        <div v-if="channels.length" class="routes-item-list">
          <article v-for="ch in channels" :key="ch.id" class="routes-item hermes-entity-item">
            <div class="routes-item-main">
              <div class="routes-item-title">
                <span :class="['hermes-dot', ch.enabled ? statusClass(ch.lastStatus) : 'gray']"></span>
                <b>{{ ch.name }}</b>
                <span :class="['status', ch.enabled ? statusClass(ch.lastStatus) : 'gray']">
                  {{ localizedRouteStatus(ch.enabled, ch.lastStatus) }}
                </span>
              </div>
              <div class="hermes-meta-pills">
                <span class="hermes-meta-chip">{{ ch.serviceName }}</span>
                <span v-if="ch.config?.route || ch.configKey" class="mono hermes-meta-chip">
                  POST /webhooks/{{ ch.config?.route || ch.configKey }}
                </span>
                <span class="hermes-meta-chip">
                  目标：{{ ch.config?.recipient || ch.recipient || '默认通道' }}
                </span>
              </div>
              <small v-if="ch.description" class="routes-diag-line" :title="redactInlineTokens(ch.description)">
                {{ redactInlineTokens(ch.description) }}
              </small>
            </div>
            <div class="routes-item-actions">
              <button class="btn small primary" type="button" :disabled="targetBusy" @click="testTarget(ch)">发测试推送</button>
              <button class="btn small" type="button" :disabled="targetBusy" @click="editTarget(ch)">编辑</button>
              <button class="btn small ghost-danger" type="button" :disabled="targetBusy" @click="deleteTarget(ch)">删除</button>
            </div>
          </article>
        </div>
        <div v-else class="empty">
          <b>暂无推送渠道</b>
          <small>请先添加左侧通知服务，再创建一个指向路由（如 <code>smshub</code>）的推送渠道。</small>
        </div>
      </section>
    </div>

    <!-- TAB 2: Routing Rules -->
    <section v-else-if="activeTab === 'rules'" class="card routes-rules-panel">
      <div class="card-head">
        <div>
          <b>短信路由规则</b>
          <small>规则内条件为 AND 关系、关键词为 OR 关系；未启用任何规则时，所有短信默认推至全部已启用渠道</small>
        </div>
        <button class="btn small primary" type="button" :disabled="channels.length === 0" @click="showRoutingRuleForm = true">+ 新增规则</button>
      </div>
      <div v-if="rules.length > 0" class="routes-table-wrap">
        <table>
          <thead>
            <tr><th>规则名称</th><th>匹配条件</th><th>推送渠道</th><th>状态</th><th style="width: 150px">操作</th></tr>
          </thead>
          <tbody>
            <tr v-for="rule in rules" :key="rule.id">
              <td><b>{{ rule.name }}</b></td>
              <td class="routes-condition">{{ routingRuleConditions(rule) }}</td>
              <td>
                <div v-if="routingRuleTargetNames(rule).length" class="hermes-meta-pills">
                  <span v-for="name in routingRuleTargetNames(rule)" :key="name" class="hermes-meta-chip">{{ name }}</span>
                </div>
                <span v-else class="status warn">未绑定渠道</span>
              </td>
              <td><span :class="['status', rule.enabled ? 'ok' : 'gray']">{{ rule.enabled ? '启用中' : '已停用' }}</span></td>
              <td>
                <div class="toolbar">
                  <button class="btn small" type="button" :disabled="ruleBusy" @click="editRoutingRule(rule)">编辑</button>
                  <button class="btn small ghost-danger" type="button" :disabled="ruleBusy" @click="deleteRoutingRule(rule)">删除</button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div v-else class="empty">
        <b>尚未设置定制路由规则</b>
        <small>当前默认策略：全部入站短信会自动推送至所有已启用渠道。</small>
      </div>
    </section>

    <!-- TAB 3: MCP Tool Capabilities (Grouped Read vs Write) -->
    <div v-else-if="activeTab === 'tools'" class="grid hermes-tools-split">
      <section class="card">
        <div class="card-head">
          <div>
            <b>只读查询能力（{{ readTools.length }} 项）</b>
            <small>启用 MCP 后即开放，不产生运营商费用、不改变设备状态</small>
          </div>
          <span :class="['status', mcpEnabled ? 'ok' : 'gray']">{{ mcpEnabled ? '已开放' : '未启用' }}</span>
        </div>
        <div class="hermes-cap-list">
          <div v-for="tool in readTools" :key="tool.name" :class="['hermes-cap-row', { 'is-locked': !mcpEnabled }]">
            <div class="hermes-cap-head">
              <b>{{ tool.title }}</b>
              <code class="mono">{{ tool.name }}</code>
            </div>
            <small>{{ tool.description }}</small>
          </div>
        </div>
      </section>

      <section class="card">
        <div class="card-head">
          <div>
            <b>远程控制写能力（{{ writeTools.length }} 项）</b>
            <small>需额外开启「允许写操作控制」，发短信或切卡会产生费用或短暂断网</small>
          </div>
          <span :class="['status', mcpEnabled && mcpAllowWrite ? 'warn' : 'gray']">
            {{ mcpEnabled && mcpAllowWrite ? '读写开放' : '已锁定' }}
          </span>
        </div>
        <div class="hermes-cap-list">
          <div v-for="tool in writeTools" :key="tool.name" :class="['hermes-cap-row is-write', { 'is-locked': !mcpEnabled || !mcpAllowWrite }]">
            <div class="hermes-cap-head">
              <b>{{ tool.title }}</b>
              <code class="mono">{{ tool.name }}</code>
            </div>
            <small>{{ tool.description }}</small>
          </div>
        </div>
      </section>
    </div>

    <!-- TAB 4: Full-Width Spacious Hermes Setup Guide -->
    <section v-else class="card hermes-guide-panel">
      <div class="card-head">
        <div>
          <b>Hermes Agent 端一键接入代码</b>
          <small>已自动填入当前局域网 MCP 地址与推送路由名；预览默认脱敏隐藏 Token，与上方凭据开关同步</small>
        </div>
        <div class="hermes-tab-bar">
          <button :class="['hermes-tab', { active: setupTab === 'yaml' }]" type="button" @click="setupTab = 'yaml'">config.yaml 完整配置</button>
          <button :class="['hermes-tab', { active: setupTab === 'cli' }]" type="button" @click="setupTab = 'cli'">CLI 快捷订阅</button>
          <button :class="['hermes-tab', { active: setupTab === 'skill' }]" type="button" @click="setupTab = 'skill'">SKILL.md 规范</button>
        </div>
      </div>

      <div class="hermes-guide-body">
        <div class="hermes-code-card">
          <div class="hermes-code-bar">
            <div class="hermes-code-meta">
              <span class="mono">{{ activeSnippetMeta.file }}</span>
              <span
                v-if="setupTab === 'yaml'"
                :class="['hermes-code-badge', showMcpToken && mcpSettings?.token ? 'is-exposed' : 'is-masked']"
              >
                {{ showMcpToken && mcpSettings?.token ? '已显示真实 Token' : 'Token 已脱敏 (<MCP_TOKEN>)' }}
              </span>
            </div>
            <div v-if="setupTab === 'yaml'" class="hermes-code-actions">
              <button
                v-if="mcpSettings?.token"
                class="btn small hermes-code-btn"
                type="button"
                @click="showMcpToken = !showMcpToken"
              >
                {{ showMcpToken ? '隐藏 Token' : '显示真实 Token' }}
              </button>
              <button
                class="btn small hermes-code-btn"
                type="button"
                @click="copyWithFeedback('code-yaml-masked', hermesConfigYamlMasked, '脱敏配置示例')"
              >
                {{ copiedKey === 'code-yaml-masked' ? '✓ 已复制示例' : '复制脱敏示例' }}
              </button>
              <button
                class="btn small primary"
                type="button"
                :disabled="!mcpSettings?.token"
                @click="copyWithFeedback('code-yaml-real', hermesConfigYamlReal, '含真实凭据的配置（请注意保密）')"
              >
                {{ copiedKey === 'code-yaml-real' ? '✓ 已复制含凭据配置' : '复制含真实凭据的配置' }}
              </button>
            </div>
            <button
              v-else
              class="btn small primary"
              type="button"
              @click="copyWithFeedback(`code-${setupTab}`, activeSnippetMeta.text, '配置代码')"
            >
              {{ copiedKey === `code-${setupTab}` ? '✓ 已复制' : '一键复制' }}
            </button>
          </div>
          <pre class="hermes-code-pre mono">{{ activeSnippetMeta.text }}</pre>
        </div>

        <div class="hermes-guide-tips">
          <div class="hermes-tip-item">
            <b>1. 跨机监听与密钥</b>
            <small>Hermes 电脑需在 <code>~/.hermes/.env</code> 设置 <code>WEBHOOK_HOST=0.0.0.0</code> 并使用非空随机密钥（局域网禁止 <code>INSECURE_NO_AUTH</code>）。</small>
          </div>
          <div class="hermes-tip-item">
            <b>2. 鉴权头全兼容</b>
            <small>SMS Hub 发送推送时自动同时携带 <code>X-Gitlab-Token</code>、<code>X-Hub-Signature-256</code> 与 <code>X-Webhook-Signature</code>，兼容各类 Hermes 路由校验模式。</small>
          </div>
          <div class="hermes-tip-item">
            <b>3. 局域网防火墙放行</b>
            <small>本机需放行入站 <code>TCP 8080</code>（供 Hermes 调 MCP），Hermes 电脑需放行入站 <code>TCP 8644</code>（供本机推 Webhook）。</small>
          </div>
        </div>
      </div>
    </section>

    <!-- Schema-Driven Service Modal -->
    <div v-if="showServiceForm" class="modal-backdrop" @click.self="resetServiceForm">
      <form class="card form modal" @submit.prevent="saveService">
        <div class="card-head">
          <div>
            <b>{{ editingServiceId ? '编辑通知服务' : '新增通知服务' }}</b>
            <small>{{ activeServiceProvider?.description || '配置通知网关参数' }}</small>
          </div>
          <button class="icon-btn" type="button" aria-label="关闭" @click="resetServiceForm">
            <AppIcon name="close" :size="16" />
          </button>
        </div>

        <template v-if="providers.length > 1">
          <label>通知类型（Provider）</label>
          <UiSelect
            v-model="serviceForm.type"
            :options="providerSelectOptions"
            :disabled="!!editingServiceId"
            block
            aria-label="选择通知类型"
            @change="onServiceProviderChange"
          />
        </template>

        <label>服务名称</label>
        <input v-model="serviceForm.name" class="field" placeholder="例如：Hermes Agent 主机" required>

        <label>{{ activeServiceProvider?.baseUrlLabel || '服务地址' }}</label>
        <input
          v-model="serviceForm.baseUrl"
          class="field mono"
          type="url"
          :placeholder="activeServiceProvider?.defaultBaseUrl || 'http://192.168.1.50:8644'"
          required
        >
        <small v-if="activeServiceProvider?.baseUrlHelp">{{ activeServiceProvider.baseUrlHelp }}</small>

        <template v-for="field in activeServiceProvider?.serviceFields || []" :key="field.key">
          <label>{{ field.label }}</label>
          <input
            v-model="serviceForm.config[field.key]"
            class="field mono"
            :type="field.type === 'password' ? 'password' : field.type === 'url' ? 'url' : 'text'"
            :autocomplete="field.type === 'password' ? 'new-password' : 'off'"
            :placeholder="field.type === 'password' && editingServiceId && editingServiceSecrets[field.key] ? '已配置密钥，留空保持不变' : (field.placeholder || '')"
            :required="field.required && !(field.type === 'password' && editingServiceId && editingServiceSecrets[field.key])"
          >
          <small v-if="field.help">{{ field.help }}</small>
        </template>

        <label>通知超时（秒）</label>
        <input v-model.number="serviceForm.notifyTimeoutSeconds" class="field" type="number" min="3" max="120" step="1" required>
        <label class="checkbox-row"><input v-model="serviceForm.enabled" type="checkbox"> 启用此通知服务</label>
        <div class="toolbar" style="justify-content: flex-end">
          <button class="btn" type="button" @click="resetServiceForm">取消</button>
          <button class="btn primary" type="submit" :disabled="serviceBusy">
            {{ serviceBusy ? '保存中...' : (editingServiceId ? '保存修改' : '添加服务') }}
          </button>
        </div>
      </form>
    </div>

    <!-- Schema-Driven Target Modal -->
    <div v-if="showTargetForm" class="modal-backdrop" @click.self="resetTargetForm">
      <form class="card form modal routes-target-modal" @submit.prevent="saveTarget">
        <div class="card-head">
          <div><b>{{ editingTargetId ? '编辑推送渠道' : '新增推送渠道' }}</b><small>绑定通知服务、目标参数与正文模板</small></div>
          <button class="icon-btn" type="button" aria-label="关闭" @click="resetTargetForm">
            <AppIcon name="close" :size="16" />
          </button>
        </div>
        <div class="form-grid-2">
          <div class="form-section">
            <label>所属通知服务</label>
            <UiSelect
              v-model="targetForm.serviceId"
              :options="serviceSelectOptions"
              block
              aria-label="选择所属通知服务"
              @change="onTargetServiceChange"
            />
          </div>
          <div class="form-section">
            <label>渠道名称</label>
            <input v-model="targetForm.name" class="field" placeholder="例如：QQBot 短信通知" required>
          </div>
          <div v-for="field in activeTargetProvider?.targetFields || []" :key="field.key" class="form-section">
            <label>{{ field.label }}</label>
            <input
              v-model="targetForm.config[field.key]"
              class="field mono"
              :type="field.type === 'password' ? 'password' : field.type === 'url' ? 'url' : 'text'"
              :autocomplete="field.type === 'password' ? 'new-password' : 'off'"
              :placeholder="field.type === 'password' && editingTargetId && editingTargetSecrets[field.key] ? '已配置密钥，留空保持不变' : (field.placeholder || '')"
              :required="field.required && !(field.type === 'password' && editingTargetId && editingTargetSecrets[field.key])"
            >
            <small v-if="field.help">{{ field.help }}</small>
          </div>
        </div>
        <label>标题模板</label>
        <input v-model="targetForm.titleTemplate" class="field" placeholder="短信来自 {{sender}}">
        <label>内容模板</label>
        <textarea v-model="targetForm.bodyTemplate" placeholder="{{body}}"></textarea>
        <small v-pre>支持变量：{{sender}}、{{body}}、{{device}}、{{timestamp}}、{{tag}}</small>
        <label class="checkbox-row"><input v-model="targetForm.enabled" type="checkbox"> 启用该推送渠道</label>
        <div class="toolbar" style="justify-content: flex-end">
          <button class="btn" type="button" @click="resetTargetForm">取消</button>
          <button class="btn primary" type="submit" :disabled="targetBusy">
            {{ targetBusy ? '保存中...' : (editingTargetId ? '保存修改' : '保存渠道') }}
          </button>
        </div>
      </form>
    </div>

    <!-- Routing Rule Modal -->
    <div v-if="showRoutingRuleForm" class="modal-backdrop" @click.self="resetRoutingRuleForm">
      <form class="card modal structured-modal routes-rule-modal" @submit.prevent="saveRoutingRule">
        <div class="card-head modal-sticky-head">
          <div><b>{{ editingRoutingRuleId ? '编辑路由规则' : '新增路由规则' }}</b><small>同一规则内的非空条件需同时满足</small></div>
          <button class="icon-btn" type="button" aria-label="关闭" @click="resetRoutingRuleForm">
            <AppIcon name="close" :size="16" />
          </button>
        </div>

        <div class="modal-scroll-body">
          <div class="form-grid-2">
            <div class="form-section">
              <label>规则名称</label>
              <input v-model="routingRuleForm.name" class="field" placeholder="例如：银行验证码优先推送" required>
            </div>
            <div class="form-section">
              <label>短信标签过滤（逗号分隔，留空不限）</label>
              <input v-model="routingRuleForm.tagsText" class="field" placeholder="例如：验证码">
            </div>
            <div class="form-section">
              <label>发送者包含</label>
              <input v-model="routingRuleForm.senderContains" class="field" placeholder="例如：HSBC；留空不限">
            </div>
            <div class="form-section">
              <label>正文关键词（匹配任一，逗号分隔）</label>
              <input v-model="routingRuleForm.bodyKeywordsText" class="field" placeholder="验证码, code, OTP">
            </div>
          </div>

          <div class="form-section">
            <label>限定接收终端（不勾选代表匹配全部终端）</label>
            <div class="multi-check-grid">
              <button
                v-for="device in devices"
                :key="device.id"
                type="button"
                :class="['check-chip', { selected: routingRuleForm.deviceIds.includes(device.id) }]"
                @click="toggleRuleDevice(device.id)"
              >
                <span class="check-chip-box">
                  <AppIcon v-if="routingRuleForm.deviceIds.includes(device.id)" name="check" :size="12" />
                </span>
                <span class="check-chip-label">{{ displayDeviceName(device.name) }}</span>
                <small class="mono">{{ device.phoneNumber || '号码未设' }}</small>
              </button>
            </div>
          </div>

          <div class="form-section">
            <label>推送至渠道（至少点选 1 个已启用渠道）</label>
            <div class="multi-check-grid">
              <button
                v-for="target in channels"
                :key="target.id"
                type="button"
                :disabled="!target.enabled && !routingRuleForm.targetIds.includes(target.id)"
                :class="['check-chip', { selected: routingRuleForm.targetIds.includes(target.id) }]"
                @click="toggleRuleTarget(target.id)"
              >
                <span class="check-chip-box">
                  <AppIcon v-if="routingRuleForm.targetIds.includes(target.id)" name="check" :size="12" />
                </span>
                <span class="check-chip-label">{{ target.name }}</span>
                <small>{{ target.enabled ? target.serviceName : '已停用' }}</small>
              </button>
            </div>
          </div>

          <label class="checkbox-row"><input v-model="routingRuleForm.enabled" type="checkbox"> 启用该路由规则</label>
        </div>

        <div class="modal-sticky-foot">
          <button class="btn" type="button" @click="resetRoutingRuleForm">取消</button>
          <button class="btn primary" type="submit" :disabled="ruleBusy || routingRuleForm.targetIds.length === 0">
            {{ ruleBusy ? '保存中...' : (editingRoutingRuleId ? '保存修改' : '保存规则') }}
          </button>
        </div>
      </form>
    </div>
  </section>
</template>
