<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api } from '../api'
import AppIcon from '../components/AppIcon.vue'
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
}>()

const appriseServices = defineModel<AppriseService[]>('appriseServices', { required: true })
const channels = defineModel<AppriseTarget[]>('channels', { required: true })
const rules = defineModel<RoutingRule[]>('rules', { required: true })

const { toastSuccess, toastError } = useToast()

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
  return providerMap.value.get(type)?.name || type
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
const mcpForm = ref({
  enabled: false,
  allowWrite: true
})
const mcpBusy = ref(false)
const showMcpToken = ref(false)
const setupTab = ref<'yaml' | 'cli' | 'skill'>('yaml')

async function loadMetadata() {
  try {
    const [providerList, mcpData] = await Promise.all([
      api.get<NotifyProviderSpec[]>('/api/admin/notify-providers'),
      api.get<MCPSettings>('/api/admin/mcp-settings')
    ])
    providers.value = providerList
    mcpSettings.value = mcpData
    mcpForm.value = {
      enabled: mcpData.enabled,
      allowWrite: mcpData.allowWrite
    }
  } catch (err) {
    toastError(err instanceof Error ? `读取联动配置失败：${err.message}` : '读取联动配置失败')
  }
}

onMounted(() => {
  void loadMetadata()
})

async function saveMcpSettings(regenerateToken = false) {
  if (mcpBusy.value) return
  if (regenerateToken) {
    const ok = await confirmDialog({
      title: '重新生成 MCP Token',
      message: '生成新 Token 后，旧 Token 会立即失效，需要同步更新 Hermes 电脑上的 config.yaml。确认继续吗？',
      confirmText: '重新生成',
      danger: true
    })
    if (!ok) return
  }
  mcpBusy.value = true
  try {
    const updated = await api.put<MCPSettings>('/api/admin/mcp-settings', {
      enabled: mcpForm.value.enabled,
      allowWrite: mcpForm.value.allowWrite,
      regenerateToken
    })
    mcpSettings.value = updated
    mcpForm.value = {
      enabled: updated.enabled,
      allowWrite: updated.allowWrite
    }
    if (regenerateToken) {
      showMcpToken.value = true
      toastSuccess('已重新生成 MCP 访问令牌并立即生效')
    } else {
      toastSuccess(updated.enabled ? 'MCP 双向控制配置已保存并热生效' : '已关闭 MCP 双向控制')
    }
  } catch (err) {
    toastError(err instanceof Error ? `保存 MCP 配置失败：${err.message}` : '保存 MCP 配置失败')
  } finally {
    mcpBusy.value = false
  }
}

const activeMcpEndpoint = computed(
  () => mcpSettings.value?.lanEndpointUrl || mcpSettings.value?.endpointUrl || `${(props.publicBaseUrl || window.location.origin).replace(/\/$/, '')}/mcp`
)

const activeMcpToolsCount = computed(() => {
  const tools = mcpSettings.value?.tools || []
  if (!mcpForm.value.enabled) return 0
  return mcpForm.value.allowWrite ? tools.length : tools.filter((t) => !t.write).length
})

const primaryHermesService = computed(
  () => appriseServices.value.find((s) => s.type === 'hermes' && s.enabled) || appriseServices.value.find((s) => s.type === 'hermes') || null
)
const primaryHermesTarget = computed(() => {
  if (!primaryHermesService.value) return null
  return (
    channels.value.find((t) => t.serviceId === primaryHermesService.value?.id && t.enabled) ||
    channels.value.find((t) => t.serviceId === primaryHermesService.value?.id) ||
    null
  )
})

const hermesConfigYaml = computed(() => {
  const routeName = (primaryHermesTarget.value?.config?.route || primaryHermesTarget.value?.configKey || 'smshub').replace(/^\/+|\/+$/g, '') || 'smshub'
  const qqTarget = (primaryHermesTarget.value?.config?.recipient || primaryHermesTarget.value?.recipient || '').trim()
  const hasSecret = Boolean(primaryHermesService.value?.hasSecrets?.secret || primaryHermesService.value?.hasHermesWebhookSecret)
  const secretHint = hasSecret ? '<与 SMS Hub 一致的 Webhook Secret>' : '<填写随机密钥（局域网禁止 INSECURE_NO_AUTH）>'
  const tokenVal = mcpSettings.value?.token || '<先在左侧开启 MCP 并保存自动生成 Token>'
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
})

const hermesCliCommands = computed(() => {
  const routeName = (primaryHermesTarget.value?.config?.route || primaryHermesTarget.value?.configKey || 'smshub').replace(/^\/+|\/+$/g, '') || 'smshub'
  const qqTarget = (primaryHermesTarget.value?.config?.recipient || primaryHermesTarget.value?.recipient || '').trim()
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

const activeSnippetText = computed(() => {
  if (setupTab.value === 'yaml') return hermesConfigYaml.value
  if (setupTab.value === 'cli') return hermesCliCommands.value
  return hermesSkillGuide.value
})

async function copySnippet(text: string, label: string) {
  const ok = await copyText(text)
  if (ok) toastSuccess(`已复制${label}`)
  else toastError('复制失败，请手动选中复制')
}

function localizedRouteStatus(enabled: boolean, status: string): string {
  if (!enabled) return '已停用'
  const key = (status || '').trim().toLowerCase()
  const map: Record<string, string> = {
    success: '连接正常',
    succeeded: '连接正常',
    ok: '连接正常',
    healthy: '连接正常',
    connected: '已连接',
    configured: '已配置',
    ready: '已就绪',
    failed: '连接异常',
    error: '连接异常',
    not_tested: '尚未测试',
    untested: '尚未测试'
  }
  return map[key] || status || '尚未测试'
}

function redactInlineTokens(text: string): string {
  if (!text) return ''
  const trimmed = text.trim()
  if (trimmed.toLowerCase() === 'connected') return '网关连接正常'
  if (trimmed.toLowerCase() === 'sent') return '推送成功'
  const dialMatch = /dial tcp ([^:\s]+:\d+)/i.exec(trimmed)
  if (dialMatch) {
    if (/timeout|deadline/i.test(trimmed)) return `连接网关 ${dialMatch[1]} 超时`
    return `无法连接通知网关 ${dialMatch[1]}（请检查服务是否启动及防火墙放行）`
  }
  return text
    .replace(/(key=|token=|secret=)([0-9a-zA-Z_-]{8,})/gi, (_, prefix: string, val: string) =>
      val.length <= 10 ? `${prefix}****` : `${prefix}${val.slice(0, 4)}***${val.slice(-4)}`
    )
    .replace(/[0-9a-zA-Z_-]{28,}/g, (token) => `${token.slice(0, 6)}***${token.slice(-4)}`)
}

function serviceSecretSummary(service: AppriseService): string {
  const spec = providerMap.value.get(service.type)
  const secretFields = (spec?.serviceFields || []).filter((f) => f.type === 'password')
  if (secretFields.length === 0) return ''
  const configured = secretFields.some((f) => Boolean(service.hasSecrets?.[f.key] || (f.key === 'secret' && service.hasHermesWebhookSecret)))
  return configured ? '已配置密钥认证' : '未配置密钥'
}

function routingRuleConditions(rule: RoutingRule) {
  const conditions: string[] = []
  if (rule.senderContains) conditions.push(`发送者含「${rule.senderContains}」`)
  if (rule.bodyKeywords?.length) conditions.push(`关键词：${rule.bodyKeywords.join(' / ')}`)
  if (rule.deviceIds?.length) {
    conditions.push(`限定终端：${rule.deviceIds.map((id) => shortDeviceName(props.devices.find((d) => d.id === id)?.name || id, 16)).join('、')}`)
  }
  if (rule.tags?.length) conditions.push(`标签：${rule.tags.join('、')}`)
  return conditions.join('；') || '匹配全部入站短信'
}

function routingRuleTargets(rule: RoutingRule) {
  return (rule.targetIds || [])
    .map((id) => channels.value.find((target) => target.id === id)?.name || id)
    .filter(Boolean)
    .join('、')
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
  routingRuleForm.value = {
    name: rule.name,
    senderContains: rule.senderContains || '',
    bodyKeywordsText: (rule.bodyKeywords || []).join(','),
    deviceIds: [...(rule.deviceIds || [])],
    tagsText: (rule.tags || []).join(','),
    targetIds: [...(rule.targetIds || [])],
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
    <div class="page-head">
      <div>
        <h1>通知与 Hermes 双向联动</h1>
        <p>采用插件化 Provider 通知架构（当前内置 Hermes Agent，可按需扩展更多通道）；入站通过 MCP 让 QQBot 直接控制短信与 eSIM。</p>
      </div>
    </div>

    <div class="grid cols-3 routes-metrics">
      <div class="card metric">
        <span>步骤 1 · 通知服务</span>
        <b>{{ appriseServices.filter((item) => item.enabled).length }} <small class="metric-denom">/ {{ appriseServices.length }}</small></b>
        <small>已注册 {{ providers.length }} 种 Provider（{{ providers.map((p) => p.name).join(' / ') || 'Hermes Agent' }}）</small>
      </div>
      <div class="card metric">
        <span>步骤 2 · 推送渠道</span>
        <b>{{ channels.filter((item) => item.enabled).length }} <small class="metric-denom">/ {{ channels.length }}</small></b>
        <small>{{ rules.some((item) => item.enabled) ? `${rules.filter((item) => item.enabled).length} 条路由规则生效中` : '未设规则时默认推送全部启用渠道' }}</small>
      </div>
      <div class="card metric">
        <span>入站 · QQBot 反向控制 (MCP)</span>
        <b>{{ mcpForm.enabled ? (mcpForm.allowWrite ? '读写就绪' : '仅只读') : '未开启' }}</b>
        <small>{{ mcpForm.enabled ? `已开放 ${activeMcpToolsCount} 项 MCP 控制工具` : '开启后可在 QQBot 对话直接操控 SMS Hub' }}</small>
      </div>
    </div>

    <!-- Bidirectional Control Card: QQBot -> Hermes -> SMS Hub MCP -->
    <section class="card hermes-mcp-panel top-gap">
      <div class="card-head">
        <div>
          <b>QQBot 反向控制（SMS Hub MCP Server）</b>
          <small>在 Hermes 电脑配置下方 MCP 地址与 Token，即可直接在 QQBot 对话里查验证码、发短信、切换 eSIM 或发 USSD</small>
        </div>
        <span :class="['status', mcpForm.enabled ? 'ok' : 'gray']">
          {{ mcpForm.enabled ? (mcpForm.allowWrite ? '双向控制 · 读写开放' : '双向控制 · 只读模式') : '未启用' }}
        </span>
      </div>

      <div class="hermes-mcp-grid">
        <div class="hermes-mcp-controls">
          <div class="hermes-switch-box">
            <label class="checkbox-row">
              <input v-model="mcpForm.enabled" type="checkbox">
              <span><b>启用 MCP 反向控制服务</b>（<code>POST /mcp</code>，修改后立即热生效）</span>
            </label>
            <label class="checkbox-row">
              <input v-model="mcpForm.allowWrite" type="checkbox" :disabled="!mcpForm.enabled">
              <span><b>允许写操作控制</b>（开放发短信、切换 eSIM Profile、刷新终端状态、发送 USSD）</span>
            </label>
          </div>

          <div class="form-section">
            <label>MCP 接入地址（推荐填给另一台 Hermes 电脑）</label>
            <div class="webhook-url-row">
              <input class="field mono" :value="activeMcpEndpoint" readonly>
              <button class="btn small" type="button" @click="copySnippet(activeMcpEndpoint, ' MCP 地址')">复制地址</button>
            </div>
            <small v-if="mcpSettings?.lanEndpointUrl && mcpSettings.lanEndpointUrl !== mcpSettings.endpointUrl">
              已自动识别本机局域网地址；若跨公网或使用 Tailscale，请替换为你实际可达的 IP / 域名。
            </small>
          </div>

          <div class="form-section">
            <label>Bearer 访问令牌（Token）</label>
            <div class="webhook-url-row">
              <input
                class="field mono"
                :type="showMcpToken ? 'text' : 'password'"
                :value="mcpSettings?.token || ''"
                placeholder="启用并保存后将自动生成安全随机 Token"
                readonly
              >
              <div class="toolbar">
                <button class="btn small" type="button" :disabled="!mcpSettings?.token" @click="showMcpToken = !showMcpToken">
                  {{ showMcpToken ? '隐藏' : '显示' }}
                </button>
                <button class="btn small" type="button" :disabled="!mcpSettings?.token" @click="copySnippet(mcpSettings?.token || '', ' MCP Token')">
                  复制
                </button>
              </div>
            </div>
          </div>

          <div class="toolbar">
            <button class="btn primary small" type="button" :disabled="mcpBusy" @click="saveMcpSettings(false)">
              {{ mcpBusy ? '保存中...' : '保存并热生效' }}
            </button>
            <button class="btn small" type="button" :disabled="mcpBusy || !mcpForm.enabled" @click="saveMcpSettings(true)">
              重新生成 Token
            </button>
          </div>

          <div v-if="mcpSettings?.tools?.length" class="hermes-tool-wrap">
            <label>开放给 Hermes Agent 的工具清单（共 {{ mcpSettings.tools.length }} 项）</label>
            <div class="hermes-tool-grid">
              <div
                v-for="tool in mcpSettings.tools"
                :key="tool.name"
                :class="['hermes-tool-pill', { 'is-write': tool.write, 'is-disabled': !mcpForm.enabled || (tool.write && !mcpForm.allowWrite) }]"
                :title="tool.description"
              >
                <span class="mono">{{ tool.name }}</span>
                <small>{{ tool.title }} · {{ tool.write ? '写' : '读' }}</small>
              </div>
            </div>
          </div>
        </div>

        <div class="hermes-snippet-col">
          <div class="hermes-tab-bar">
            <button :class="['hermes-tab', { active: setupTab === 'yaml' }]" type="button" @click="setupTab = 'yaml'">config.yaml 完整配置</button>
            <button :class="['hermes-tab', { active: setupTab === 'cli' }]" type="button" @click="setupTab = 'cli'">CLI 订阅命令</button>
            <button :class="['hermes-tab', { active: setupTab === 'skill' }]" type="button" @click="setupTab = 'skill'">SKILL.md 推荐规范</button>
            <button class="btn small" type="button" style="margin-left: auto" @click="copySnippet(activeSnippetText, '配置片段')">一键复制</button>
          </div>
          <pre class="hermes-code-box mono">{{ activeSnippetText }}</pre>
        </div>
      </div>
    </section>

    <div class="grid routes-config-grid top-gap">
      <!-- Panel 1: Notification Services (Schema-driven) -->
      <section class="card routes-panel">
        <div class="card-head">
          <div>
            <b>步骤 1 · 通知服务（Provider 实例）</b>
            <small>配置下游推送网关地址、密钥与超时参数</small>
          </div>
          <button class="btn small" type="button" @click="openCreateServiceForm">+ 添加通知服务</button>
        </div>
        <div v-if="appriseServices.length" class="routes-item-list">
          <div v-for="service in appriseServices" :key="service.id" class="routes-item">
            <div class="routes-item-main">
              <div class="routes-item-title">
                <b>{{ service.name }}</b>
                <span class="status info">{{ providerName(service.type) }}</span>
                <span :class="['status', service.enabled ? statusClass(service.lastStatus) : 'gray']">
                  {{ localizedRouteStatus(service.enabled, service.lastStatus) }}
                </span>
              </div>
              <small class="mono">
                {{ service.baseUrl }} · 超时 {{ service.notifyTimeoutSeconds || 15 }}s
                <template v-if="serviceSecretSummary(service)"> · {{ serviceSecretSummary(service) }}</template>
              </small>
              <small v-if="service.lastMessage" class="routes-diag-line" :title="redactInlineTokens(service.lastMessage)">
                {{ redactInlineTokens(service.lastMessage) }}
              </small>
            </div>
            <div class="routes-item-actions">
              <button class="btn small" type="button" :disabled="serviceBusy" @click="testService(service.id)">测试连接</button>
              <button class="btn small" type="button" @click="openCreateTargetForm(service.id)">+ 配推送渠道</button>
              <button class="btn small" type="button" :disabled="serviceBusy" @click="editService(service)">编辑</button>
              <button class="btn small ghost-danger" type="button" :disabled="serviceBusy" @click="deleteService(service)">删除</button>
            </div>
          </div>
        </div>
        <div v-else class="empty">
          <b>尚未配置通知服务</b>
          <small>点击右上角添加通知服务（如 Hermes Agent 网关）。</small>
        </div>
      </section>

      <!-- Panel 2: Notification Targets (Schema-driven) -->
      <section class="card routes-panel">
        <div class="card-head">
          <div>
            <b>步骤 2 · 推送渠道（Target）</b>
            <small>绑定具体路由、接收方与短信正文模板</small>
          </div>
          <button class="btn small" type="button" :disabled="appriseServices.length === 0" @click="openCreateTargetForm()">+ 添加推送渠道</button>
        </div>
        <div v-if="channels.length" class="routes-item-list">
          <div v-for="ch in channels" :key="ch.id" class="routes-item">
            <div class="routes-item-main">
              <div class="routes-item-title">
                <b>{{ ch.name }}</b>
                <span class="status info">{{ providerName(serviceOfTarget(ch)?.type || '') }}</span>
                <span :class="['status', ch.enabled ? statusClass(ch.lastStatus) : 'gray']">
                  {{ localizedRouteStatus(ch.enabled, ch.lastStatus) }}
                </span>
              </div>
              <small class="mono">
                {{ ch.serviceName }}
                <template v-if="ch.config?.route || ch.configKey"> · route: {{ ch.config?.route || ch.configKey }}</template>
                <template v-if="ch.config?.recipient || ch.recipient"> · 目标: {{ ch.config?.recipient || ch.recipient }}</template>
              </small>
              <small v-if="ch.description" class="routes-diag-line" :title="redactInlineTokens(ch.description)">
                {{ redactInlineTokens(ch.description) }}
              </small>
            </div>
            <div class="routes-item-actions">
              <button class="btn small" type="button" :disabled="targetBusy" @click="testTarget(ch)">发测试推送</button>
              <button class="btn small" type="button" :disabled="targetBusy" @click="editTarget(ch)">编辑</button>
              <button class="btn small ghost-danger" type="button" :disabled="targetBusy" @click="deleteTarget(ch)">删除</button>
            </div>
          </div>
        </div>
        <div v-else class="empty">
          <b>暂无推送渠道</b>
          <small>先添加左侧通知服务，再创建一个推送渠道即可接收短信和保活提醒。</small>
        </div>
      </section>
    </div>

    <!-- Panel 3: Routing Rules -->
    <section class="card routes-rules-panel top-gap">
      <div class="card-head">
        <div>
          <b>步骤 3 · 短信路由规则（可选）</b>
          <small>规则内字段为 AND 关系，关键词为 OR 关系；未设置启用规则时，全部短信将自动推送至所有已启用渠道</small>
        </div>
        <button class="btn small primary" type="button" :disabled="channels.length === 0" @click="showRoutingRuleForm = true">+ 新增规则</button>
      </div>
      <div v-if="rules.length > 0" class="routes-table-wrap">
        <table>
          <thead>
            <tr><th>规则名称</th><th>匹配条件</th><th>推送至渠道</th><th>状态</th><th>操作</th></tr>
          </thead>
          <tbody>
            <tr v-for="rule in rules" :key="rule.id">
              <td><b>{{ rule.name }}</b></td>
              <td class="routes-condition">{{ routingRuleConditions(rule) }}</td>
              <td>
                <span v-if="routingRuleTargets(rule)">{{ routingRuleTargets(rule) }}</span>
                <span v-else class="status warn">未绑定推送渠道</span>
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
        <small>当前默认策略：所有新收到的短信将自动推送至全部已启用的推送渠道。</small>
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
          <button class="btn small" type="button" @click="resetServiceForm">关闭</button>
        </div>

        <template v-if="providers.length > 1">
          <label>通知类型（Provider）</label>
          <select v-model="serviceForm.type" class="field" :disabled="!!editingServiceId" @change="onServiceProviderChange">
            <option v-for="p in providers" :key="p.type" :value="p.type">{{ p.name }}</option>
          </select>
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
          <button class="btn small" type="button" @click="resetTargetForm">关闭</button>
        </div>
        <div class="form-grid-2">
          <div class="form-section">
            <label>所属通知服务</label>
            <select v-model="targetForm.serviceId" class="field" required @change="onTargetServiceChange">
              <option v-for="service in appriseServices" :key="service.id" :value="service.id">
                {{ service.name }} / {{ providerName(service.type) }}
              </option>
            </select>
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
                :disabled="!target.enabled"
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
