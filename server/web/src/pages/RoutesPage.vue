<script setup lang="ts">
import { computed, ref } from 'vue'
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

const openILinkCapabilityOptions = [
  { value: 'get_overview', label: '查看总览' },
  { value: 'list_devices', label: '终端列表' },
  { value: 'search_sms', label: '检索短信' },
  { value: 'list_esim_profiles', label: 'eSIM Profile' },
  { value: 'get_command_status', label: '命令状态' },
  { value: 'send_sms', label: '发送短信' },
  { value: 'refresh_device_status', label: '刷新终端状态' },
  { value: 'switch_esim_profile', label: '切换 eSIM Profile' }
] as const
const allOpenILinkCapabilities = openILinkCapabilityOptions.map((item) => item.value)

const showAppriseServiceForm = ref(false)
const showAppriseForm = ref(false)
const showRoutingRuleForm = ref(false)

const editingAppriseServiceId = ref('')
const editingServiceHasSecret = ref(false)
const serviceBusy = ref(false)

const editingAppriseTargetId = ref('')
const targetBusy = ref(false)

const editingRoutingRuleId = ref('')
const ruleBusy = ref(false)

const appriseServiceForm = ref({
  type: 'apprise' as 'apprise' | 'openilink',
  name: '备用 Apprise API',
  baseUrl: 'http://localhost:8000',
  notifyTimeoutSeconds: 15,
  enabled: true,
  openilinkInboundEnabled: false,
  openilinkWebhookSecret: '',
  openilinkInstallationIdsText: '',
  openilinkCapabilities: [...allOpenILinkCapabilities] as string[]
})

const appriseForm = ref({
  serviceId: '',
  name: '',
  configKey: 'default',
  recipient: '',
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

const openILinkWebhookURL = computed(
  () => `${(props.publicBaseUrl || window.location.origin).replace(/\/$/, '')}/api/integrations/openilink/webhook`
)

function isOpenILinkService(serviceId: string) {
  return appriseServices.value.find((service) => service.id === serviceId)?.type === 'openilink'
}

function isOpenILinkInboundEnabled(serviceId: string) {
  const service = appriseServices.value.find((item) => item.id === serviceId)
  return service?.type === 'openilink' && service.openilinkInboundEnabled
}

function notificationServiceLabel(service: AppriseService) {
  return service.type === 'openilink' ? 'OpeniLink Hub' : 'Apprise API'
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
    untested: '尚未测试'
  }
  return map[key] || status || '尚未测试'
}

function redactInlineTokens(text: string): string {
  if (!text) return ''
  const trimmed = text.trim()
  if (trimmed.toLowerCase() === 'connected') return '服务网关连接正常'
  if (trimmed.toLowerCase() === 'configured') return '已完成基础配置'
  const dialMatch = /dial tcp ([^:\s]+:\d+)/i.exec(trimmed)
  if (dialMatch) {
    if (/timeout|deadline/i.test(trimmed)) return `连接网关 ${dialMatch[1]} 超时`
    return `无法连接服务网关 ${dialMatch[1]}（目标未启动或拒绝连接）`
  }
  return text
    .replace(/(key=|token=|secret=)([0-9a-zA-Z_-]{8,})/gi, (_, prefix: string, val: string) =>
      val.length <= 10 ? `${prefix}****` : `${prefix}${val.slice(0, 4)}***${val.slice(-4)}`
    )
    .replace(/[0-9a-zA-Z_-]{24,}/g, (token) => `${token.slice(0, 5)}***${token.slice(-4)}`)
}

function syncTargetServiceFields() {
  if (isOpenILinkService(appriseForm.value.serviceId)) {
    if (appriseForm.value.configKey === 'default') appriseForm.value.configKey = ''
    return
  }
  if (!appriseForm.value.configKey) appriseForm.value.configKey = 'default'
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

async function copyOpenILinkWebhookURL() {
  const ok = await copyText(openILinkWebhookURL.value)
  if (ok) toastSuccess('已复制 OpeniLink Webhook 地址')
  else toastError('复制失败，请手动选中复制')
}

function resetAppriseServiceForm() {
  editingAppriseServiceId.value = ''
  editingServiceHasSecret.value = false
  appriseServiceForm.value = {
    type: 'apprise',
    name: '备用 Apprise API',
    baseUrl: 'http://localhost:8000',
    notifyTimeoutSeconds: 15,
    enabled: true,
    openilinkInboundEnabled: false,
    openilinkWebhookSecret: '',
    openilinkInstallationIdsText: '',
    openilinkCapabilities: [...allOpenILinkCapabilities]
  }
  showAppriseServiceForm.value = false
}

function editAppriseService(service: AppriseService) {
  editingAppriseServiceId.value = service.id
  editingServiceHasSecret.value = Boolean(service.hasOpenilinkWebhookSecret || service.openilinkWebhookSecret)
  appriseServiceForm.value = {
    type: service.type || 'apprise',
    name: service.name,
    baseUrl: service.baseUrl,
    notifyTimeoutSeconds: service.notifyTimeoutSeconds || 15,
    enabled: service.enabled,
    openilinkInboundEnabled: service.openilinkInboundEnabled || false,
    openilinkWebhookSecret: '',
    openilinkInstallationIdsText: (service.openilinkInstallationIds || []).join(','),
    openilinkCapabilities: [...(service.openilinkCapabilities?.length ? service.openilinkCapabilities : allOpenILinkCapabilities)]
  }
  showAppriseServiceForm.value = true
}

async function saveAppriseService() {
  if (serviceBusy.value) return
  serviceBusy.value = true
  const payload: CreateAppriseServiceRequest = {
    type: appriseServiceForm.value.type,
    name: appriseServiceForm.value.name.trim(),
    baseUrl: appriseServiceForm.value.baseUrl.trim(),
    notifyTimeoutSeconds: appriseServiceForm.value.notifyTimeoutSeconds,
    enabled: appriseServiceForm.value.enabled,
    openilinkInboundEnabled: appriseServiceForm.value.type === 'openilink' && appriseServiceForm.value.openilinkInboundEnabled,
    openilinkWebhookSecret: appriseServiceForm.value.openilinkWebhookSecret.trim(),
    openilinkInstallationIds: appriseServiceForm.value.openilinkInstallationIdsText.split(',').map((v) => v.trim()).filter(Boolean),
    openilinkCapabilities: appriseServiceForm.value.openilinkCapabilities
  }
  try {
    if (editingAppriseServiceId.value) {
      const service = await api.put<AppriseService>(`/api/admin/apprise-services/${editingAppriseServiceId.value}`, payload)
      appriseServices.value = await api.get<AppriseService[]>('/api/admin/apprise-services')
      channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
      toastSuccess(`已更新服务「${service.name}」`)
      resetAppriseServiceForm()
      return
    }
    const service = await api.post<AppriseService>('/api/admin/apprise-services', payload)
    appriseServices.value = await api.get<AppriseService[]>('/api/admin/apprise-services')
    appriseForm.value.serviceId = service.id
    toastSuccess(`已添加服务「${service.name}」`)
    resetAppriseServiceForm()
  } catch (err) {
    toastError(err instanceof Error ? `保存服务失败：${err.message}` : '保存服务失败')
  } finally {
    serviceBusy.value = false
  }
}

async function deleteAppriseService(service: AppriseService) {
  if (serviceBusy.value) return
  const ok = await confirmDialog({
    title: '删除通知服务',
    message: `确认删除通知服务「${service.name}」吗？关联该服务的 Target 将无法继续推送。`,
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
    toastError(err instanceof Error ? `删除服务失败：${err.message}` : '删除服务失败')
  } finally {
    serviceBusy.value = false
  }
}

async function testAppriseService(serviceId: string) {
  if (serviceBusy.value) return
  serviceBusy.value = true
  try {
    const response = await api.post<{ service: AppriseService; result: { ok: boolean; message: string; statusCode: number } }>(
      '/api/admin/apprise-services/test',
      { serviceId }
    )
    appriseServices.value = appriseServices.value.map((item) => (item.id === response.service.id ? response.service : item))
    if (response.result.ok) toastSuccess(`${response.service.name} 连接测试成功`)
    else toastError(`${response.service.name} 连接失败：${redactInlineTokens(response.result.message)}`)
  } catch (err) {
    toastError(err instanceof Error ? `测试服务失败：${err.message}` : '测试服务失败')
  } finally {
    serviceBusy.value = false
  }
}

function openAppriseTargetForm(serviceId = '') {
  editingAppriseTargetId.value = ''
  const selectedServiceId = serviceId || appriseForm.value.serviceId || appriseServices.value[0]?.id || ''
  appriseForm.value = {
    serviceId: selectedServiceId,
    name: '',
    configKey: isOpenILinkService(selectedServiceId) ? '' : 'default',
    recipient: '',
    tagsText: 'all',
    enabled: true,
    titleTemplate: '短信来自 {{sender}}',
    bodyTemplate: '{{body}}\n\n终端: {{device}}\n时间: {{timestamp}}'
  }
  showAppriseForm.value = true
}

function editAppriseTarget(target: AppriseTarget) {
  editingAppriseTargetId.value = target.id
  appriseForm.value = {
    serviceId: target.serviceId,
    name: target.name,
    configKey: isOpenILinkService(target.serviceId) ? '' : target.configKey,
    recipient: target.recipient || '',
    tagsText: target.tags.join(','),
    enabled: target.enabled,
    titleTemplate: target.titleTemplate,
    bodyTemplate: target.bodyTemplate
  }
  showAppriseForm.value = true
}

function resetAppriseTargetForm() {
  editingAppriseTargetId.value = ''
  const defaultServiceId = appriseServices.value[0]?.id || ''
  appriseForm.value = {
    serviceId: defaultServiceId,
    name: '',
    configKey: isOpenILinkService(defaultServiceId) ? '' : 'default',
    recipient: '',
    tagsText: 'all',
    enabled: true,
    titleTemplate: '短信来自 {{sender}}',
    bodyTemplate: '{{body}}\n\n终端: {{device}}\n时间: {{timestamp}}'
  }
  showAppriseForm.value = false
}

async function createAppriseTarget() {
  if (targetBusy.value) return
  targetBusy.value = true
  const payload: CreateAppriseTargetRequest = {
    serviceId: appriseForm.value.serviceId,
    name: appriseForm.value.name.trim(),
    configKey: appriseForm.value.configKey.trim(),
    recipient: appriseForm.value.recipient.trim(),
    tags: appriseForm.value.tagsText.split(',').map((tag) => tag.trim()).filter(Boolean),
    enabled: appriseForm.value.enabled,
    titleTemplate: appriseForm.value.titleTemplate,
    bodyTemplate: appriseForm.value.bodyTemplate
  }
  try {
    if (editingAppriseTargetId.value) {
      const target = await api.put<AppriseTarget>(`/api/admin/apprise-targets/${editingAppriseTargetId.value}`, payload)
      channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
      toastSuccess(`已更新接收渠道「${target.name}」`)
      resetAppriseTargetForm()
      return
    }
    const target = await api.post<AppriseTarget>('/api/admin/apprise-targets', payload)
    channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
    toastSuccess(`已添加接收渠道「${target.name}」`)
    resetAppriseTargetForm()
  } catch (err) {
    toastError(err instanceof Error ? `保存渠道失败：${err.message}` : '保存渠道失败')
  } finally {
    targetBusy.value = false
  }
}

async function deleteAppriseTarget(target: AppriseTarget) {
  if (targetBusy.value) return
  const ok = await confirmDialog({
    title: '删除通知渠道 Target',
    message: `确认删除接收渠道「${target.name}」吗？`,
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

async function testAppriseTarget(target: AppriseTarget) {
  if (targetBusy.value) return
  targetBusy.value = true
  try {
    const result = await api.post<{ ok: boolean; message: string }>('/api/admin/notify-test', {
      targetId: target.id,
      title: 'SMS Hub test',
      body: 'Notification target test'
    })
    channels.value = await api.get<AppriseTarget[]>('/api/admin/apprise-targets')
    if (result.ok) toastSuccess(`测试通知已送达「${target.name}」`)
    else toastError(`${target.name} 推送失败：${redactInlineTokens(result.message)}`)
  } catch (err) {
    toastError(err instanceof Error ? `测试通知失败：${err.message}` : '测试通知失败')
  } finally {
    targetBusy.value = false
  }
}

async function syncOpenILinkTools(target: AppriseTarget) {
  if (targetBusy.value) return
  targetBusy.value = true
  try {
    await api.post(`/api/admin/openilink-targets/${target.id}/sync-tools`, {})
    toastSuccess(`已同步「${target.name}」的 OpeniLink 命令与 AI 工具`)
  } catch (err) {
    toastError(err instanceof Error ? `Tools 同步失败：${err.message}` : 'Tools 同步失败')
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
        <h1>消息分发与集成</h1>
        <p>按「1. 通知服务 → 2. 接收渠道 Target → 3. 短信路由规则」三步完成外部机器人或邮箱分发。</p>
      </div>
    </div>

    <div class="grid cols-3 routes-metrics">
      <div class="card metric">
        <span>步骤 1 · 通知服务</span>
        <b>{{ appriseServices.filter((item) => item.enabled).length }} <small class="metric-denom">/ {{ appriseServices.length }}</small></b>
        <small>Apprise API 或 OpeniLink Hub</small>
      </div>
      <div class="card metric">
        <span>步骤 2 · 接收渠道 Target</span>
        <b>{{ channels.filter((item) => item.enabled).length }} <small class="metric-denom">/ {{ channels.length }}</small></b>
        <small>具体机器人、Webhook 与正文模板</small>
      </div>
      <div class="card metric">
        <span>步骤 3 · 路由规则</span>
        <b>{{ rules.filter((item) => item.enabled).length }} <small class="metric-denom">/ {{ rules.length }}</small></b>
        <small>{{ rules.some((item) => item.enabled) ? '按条件精准匹配分发' : '未设规则时默认推送全部启用渠道' }}</small>
      </div>
    </div>

    <div class="grid routes-config-grid top-gap">
      <!-- Panel 1: Services -->
      <section class="card routes-panel">
        <div class="card-head">
          <div><b>通知服务</b><small>底层推送网关连接</small></div>
          <button class="btn small" type="button" @click="showAppriseServiceForm = true">+ 添加服务</button>
        </div>
        <div v-if="appriseServices.length" class="routes-item-list">
          <div v-for="service in appriseServices" :key="service.id" class="routes-item">
            <div class="routes-item-main">
              <div class="routes-item-title">
                <b>{{ service.name }}</b>
                <span class="status info">{{ notificationServiceLabel(service) }}</span>
                <span :class="['status', service.enabled ? statusClass(service.lastStatus) : 'gray']">
                  {{ localizedRouteStatus(service.enabled, service.lastStatus) }}
                </span>
              </div>
              <small class="mono">{{ service.baseUrl }} · 超时 {{ service.notifyTimeoutSeconds || 15 }}s</small>
              <small v-if="service.type === 'openilink'">
                反向控制：{{ service.openilinkInboundEnabled ? `已开放 ${service.openilinkCapabilities.length} 项工具` : '未开启' }}
              </small>
              <small v-if="service.lastMessage" class="routes-diag-line" :title="redactInlineTokens(service.lastMessage)">
                {{ redactInlineTokens(service.lastMessage) }}
              </small>
            </div>
            <div class="routes-item-actions">
              <button class="btn small" type="button" :disabled="serviceBusy" @click="testAppriseService(service.id)">测试连接</button>
              <button v-if="service.type === 'openilink'" class="btn small" type="button" @click="copyOpenILinkWebhookURL">复制 Webhook</button>
              <button v-if="service.type === 'openilink'" class="btn small" type="button" @click="openAppriseTargetForm(service.id)">配 Token</button>
              <button class="btn small" type="button" :disabled="serviceBusy" @click="editAppriseService(service)">编辑</button>
              <button class="btn small ghost-danger" type="button" :disabled="serviceBusy" @click="deleteAppriseService(service)">删除</button>
            </div>
          </div>
        </div>
        <div v-else class="empty"><b>暂无通知服务</b><small>请先添加 Apprise API 或 OpeniLink Hub 服务地址。</small></div>
      </section>

      <!-- Panel 2: Targets -->
      <section class="card routes-panel">
        <div class="card-head">
          <div><b>接收渠道 Target</b><small>绑定推送接收方与变量模板</small></div>
          <button class="btn small" type="button" :disabled="appriseServices.length === 0" @click="openAppriseTargetForm()">+ 添加渠道</button>
        </div>
        <div v-if="channels.length" class="routes-item-list">
          <div v-for="ch in channels" :key="ch.id" class="routes-item">
            <div class="routes-item-main">
              <div class="routes-item-title">
                <b>{{ ch.name }}</b>
                <span :class="['status', ch.enabled ? statusClass(ch.lastStatus) : 'gray']">
                  {{ localizedRouteStatus(ch.enabled, ch.lastStatus) }}
                </span>
              </div>
              <small v-if="isOpenILinkService(ch.serviceId)">
                {{ ch.serviceName }} · {{ ch.recipient || '默认接收人' }}
              </small>
              <small v-else>
                {{ ch.serviceName }} · key={{ redactInlineTokens(ch.configKey) }}
                <template v-if="ch.tags?.length"> · 标签: {{ ch.tags.map((t) => (t === 'all' ? '全部' : t)).join(', ') }}</template>
              </small>
              <small v-if="ch.description" class="routes-diag-line" :title="redactInlineTokens(ch.description)">
                {{ redactInlineTokens(ch.description) }}
              </small>
            </div>
            <div class="routes-item-actions">
              <button class="btn small" type="button" :disabled="targetBusy" @click="testAppriseTarget(ch)">发测试通知</button>
              <button v-if="isOpenILinkInboundEnabled(ch.serviceId)" class="btn small" type="button" :disabled="targetBusy" @click="syncOpenILinkTools(ch)">同步 Tools</button>
              <button class="btn small" type="button" :disabled="targetBusy" @click="editAppriseTarget(ch)">编辑</button>
              <button class="btn small ghost-danger" type="button" :disabled="targetBusy" @click="deleteAppriseTarget(ch)">删除</button>
            </div>
          </div>
        </div>
        <div v-else class="empty"><b>暂无接收渠道</b><small>添加渠道绑定具体机器人与通知正文模板。</small></div>
      </section>
    </div>

    <!-- Panel 3: Routing Rules -->
    <section class="card routes-rules-panel top-gap">
        <div class="card-head">
          <div>
            <b>短信路由规则</b>
            <small>规则内字段为 AND 关系，关键词为 OR 关系；多条命中自动去重合并渠道</small>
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
                <span v-else class="status warn">未绑定接收渠道</span>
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
        <small>当前默认策略：所有新收到的短信将自动推送至全部已启用的接收渠道 Target。</small>
      </div>
    </section>

    <!-- Service Modal -->
    <div v-if="showAppriseServiceForm" class="modal-backdrop" @click.self="resetAppriseServiceForm">
      <form class="card form modal" @submit.prevent="saveAppriseService">
        <div class="card-head">
          <div><b>{{ editingAppriseServiceId ? '编辑通知服务' : '新增通知服务' }}</b><small>配置 Apprise API 或 OpeniLink Hub</small></div>
          <button class="btn small" type="button" @click="resetAppriseServiceForm">关闭</button>
        </div>
        <label>服务类型</label>
        <select v-model="appriseServiceForm.type" class="field">
          <option value="apprise">Apprise API</option>
          <option value="openilink">OpeniLink Hub</option>
        </select>
        <label>服务名称</label>
        <input v-model="appriseServiceForm.name" class="field" :placeholder="appriseServiceForm.type === 'openilink' ? '例如：家庭微信机器人' : '例如：主 Apprise API'" required>
        <label>{{ appriseServiceForm.type === 'openilink' ? 'OpeniLink Hub 地址' : 'Apprise API 地址' }}</label>
        <input v-model="appriseServiceForm.baseUrl" class="field" type="url" :placeholder="appriseServiceForm.type === 'openilink' ? 'http://openilink-hub:9800' : 'http://apprise:8000'" required>
        <template v-if="appriseServiceForm.type === 'openilink'">
          <small>Hub 地址用于连接测试；安装实例 App Token 在保存服务后通过“配 Token”添加。</small>
          <label>Webhook 接收地址</label>
          <div class="webhook-url-row">
            <input class="field mono" :value="openILinkWebhookURL" readonly>
            <button class="btn" type="button" @click="copyOpenILinkWebhookURL">复制</button>
          </div>
          <label class="checkbox-row"><input v-model="appriseServiceForm.openilinkInboundEnabled" type="checkbox"> 启用 OpeniLink 反向控制</label>
          <template v-if="appriseServiceForm.openilinkInboundEnabled">
            <label>Webhook Secret</label>
            <input
              v-model="appriseServiceForm.openilinkWebhookSecret"
              class="field"
              type="password"
              autocomplete="new-password"
              :placeholder="editingAppriseServiceId && editingServiceHasSecret ? '已配置密钥，留空保持不变' : '输入 Webhook 签名密钥'"
              :required="!editingAppriseServiceId || !editingServiceHasSecret"
            >
            <label>允许的 Installation ID（逗号分隔）</label>
            <input v-model="appriseServiceForm.openilinkInstallationIdsText" class="field" placeholder="inst_xxx" required>
            <label>开放功能</label>
            <div class="form-grid-2">
              <label v-for="capability in openILinkCapabilityOptions" :key="capability.value" class="checkbox-row">
                <input v-model="appriseServiceForm.openilinkCapabilities" type="checkbox" :value="capability.value"> {{ capability.label }}
              </label>
            </div>
          </template>
        </template>
        <label>通知超时（秒）</label>
        <input v-model.number="appriseServiceForm.notifyTimeoutSeconds" class="field" type="number" min="3" max="120" step="1" required>
        <label class="checkbox-row"><input v-model="appriseServiceForm.enabled" type="checkbox"> 启用通知分发</label>
        <div class="toolbar" style="justify-content: flex-end">
          <button class="btn" type="button" @click="resetAppriseServiceForm">取消</button>
          <button
            class="btn primary"
            type="submit"
            :disabled="serviceBusy || (appriseServiceForm.type === 'openilink' && appriseServiceForm.openilinkInboundEnabled && appriseServiceForm.openilinkCapabilities.length === 0)"
          >
            {{ serviceBusy ? '保存中...' : (editingAppriseServiceId ? '保存修改' : '添加服务') }}
          </button>
        </div>
      </form>
    </div>

    <!-- Target Modal -->
    <div v-if="showAppriseForm" class="modal-backdrop" @click.self="resetAppriseTargetForm">
      <form class="card form modal routes-target-modal" @submit.prevent="createAppriseTarget">
        <div class="card-head">
          <div><b>{{ editingAppriseTargetId ? '编辑接收渠道 Target' : '新增接收渠道 Target' }}</b><small>配置接收方与短信模板</small></div>
          <button class="btn small" type="button" @click="resetAppriseTargetForm">关闭</button>
        </div>
        <div class="form-grid-2">
          <div class="form-section">
            <label>所属通知服务</label>
            <select v-model="appriseForm.serviceId" class="field" required @change="syncTargetServiceFields">
              <option v-for="service in appriseServices" :key="service.id" :value="service.id">
                {{ service.name }} / {{ notificationServiceLabel(service) }}
              </option>
            </select>
          </div>
          <div class="form-section">
            <label>渠道名称</label>
            <input v-model="appriseForm.name" class="field" placeholder="例如：微信验证码机器人" required>
          </div>
          <template v-if="isOpenILinkService(appriseForm.serviceId)">
            <div class="form-section">
              <label>安装实例 App Token</label>
              <input
                v-model="appriseForm.configKey"
                class="field"
                type="password"
                autocomplete="new-password"
                :placeholder="editingAppriseTargetId ? '已配置 App Token，留空保持不变' : '粘贴 OpeniLink App Token'"
                :required="!editingAppriseTargetId"
              >
            </div>
            <div class="form-section">
              <label>接收人</label>
              <input v-model="appriseForm.recipient" class="field" placeholder="留空使用默认接收人">
            </div>
          </template>
          <template v-else>
            <div class="form-section">
              <label>Config Key</label>
              <input v-model="appriseForm.configKey" class="field" placeholder="default" required>
            </div>
            <div class="form-section">
              <label>Tags（逗号分隔）</label>
              <input v-model="appriseForm.tagsText" class="field" placeholder="all,verification">
            </div>
          </template>
        </div>
        <label>标题模板</label>
        <input v-model="appriseForm.titleTemplate" class="field" placeholder="短信来自 {{sender}}">
        <label>内容模板</label>
        <textarea v-model="appriseForm.bodyTemplate" placeholder="{{body}}"></textarea>
        <small v-pre>支持变量：{{sender}}、{{body}}、{{device}}、{{timestamp}}</small>
        <label class="checkbox-row"><input v-model="appriseForm.enabled" type="checkbox"> 启用该渠道</label>
        <div class="toolbar" style="justify-content: flex-end">
          <button class="btn" type="button" @click="resetAppriseTargetForm">取消</button>
          <button class="btn primary" type="submit" :disabled="targetBusy">
            {{ targetBusy ? '保存中...' : (editingAppriseTargetId ? '保存修改' : '保存渠道') }}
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
            <label>推送至渠道 Target（至少点选 1 个已启用渠道）</label>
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
