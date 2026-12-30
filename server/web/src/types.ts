export type Page =
  | 'overview'
  | 'sms'
  | 'send'
  | 'dialer'
  | 'dialer-settings'
  | 'esim'
  | 'esim-profiles'
  | 'esim-subscriptions'
  | 'devices'
  | 'tools'
  | 'logs'
  | 'audit'
  | 'routes'
  | 'mcp'
  | 'backup'

export interface PublicConfig {
  apiBaseUrl: string
  serialPorts?: string
  serverTime?: string
  timezone?: string
  utcOffset?: string
}

export interface BridgeSlotStatus {
  slot: number
  deviceId: string
  active: boolean
  powerOn: boolean
}

export interface BridgeStatus {
  port: string
  bridgeId: string
  firmware: string
  identityProvisional?: boolean
  slots: number
  activeSlots: number
  deviceIds?: string[]
  slotStates?: BridgeSlotStatus[]
  freeHeapKb: number
  uptimeSec: number
}

export type CapabilityState = 'supported' | 'unsupported' | 'unknown'

export interface ModemCapabilities {
  transport?: 'esp32_bridge' | 'direct_usb' | string
  driver?: string
  hardwarePower: boolean
  hardwareReset: boolean
  softReset: boolean
  smsReceive: boolean
  smsSend: boolean
  smsStorage?: string
  smsReadyNote?: string
  cellularVoice: boolean
  cellularVoiceState?: CapabilityState
  ussd: boolean
  ussdState?: CapabilityState
  dataPing: boolean
  dataPingState?: CapabilityState
  simApdu: boolean
  simApduState?: CapabilityState
  esim: boolean
  esimState?: CapabilityState
  vowifi: boolean
  vowifiState?: CapabilityState
}

export interface ApiResponse<T> {
  success: boolean
  data?: T
  error?: string
}

export interface Device {
  id: string
  deviceId: string
  name: string
  status: string
  adminDisabled?: boolean
  hardwareModel: string
  firmwareVersion?: string
  serialPort?: string
  bridgeId?: string
  slot?: number
  capabilities?: ModemCapabilities
  imei?: string
  imsi?: string
  smsc?: string
  vowifiStatus?: string
  iccid: string
  eid: string
  esimSvn: string
  esimFirmwareVersion: string
  esimGlobalPlatformVersion: string
  esimCategory: string
  esimSasAccreditationNumber: string
  esimFreeNvMemory: number
  esimFreeVolatileMemory: number
  operator: string
  phoneNumber: string
  cellularRssi: number
  cellularCsq: number
  freeHeapKb: number
  uptime: string
  lastSeenAt: string
}

export interface SMSMessage {
  id: string
  deviceId: string
  deviceName: string
  iccid?: string
  sender: string
  recipient: string
  body: string
  timestamp: string
  tag: string
  deliveryStatus: string
  deliverySummary: string
  concatInfo: string
}

export interface SMSList {
  items: SMSMessage[]
  total: number
  page: number
  pageSize: number
  totalAll: number
  version?: string | number
  earliestAt: string
}

export interface SmsDraft {
  phone: string
  body: string
}

export interface TroubleshootingContext {
  commandId: string
  deviceId: string
  deviceLabel: string
  commandLabel: string
  status: string
  createdAt: string
}

export interface Dashboard {
  serverTime?: string
  timezone?: string
  utcOffset?: string
  onlineDevices: number
  totalDevices: number
  todaySms: number
  deliveryFailures: number
  globalDeliveryFailures?: number
  runningEsimTasks: number
  recentSms: SMSMessage[]
  alerts: Array<{ time: string; title: string; message: string }>
  esimSubscriptions: EsimSubscription[]
}

export interface NotifyFieldSpec {
  key: string
  label: string
  type: 'text' | 'password' | 'url'
  required: boolean
  default?: string
  placeholder?: string
  help?: string
}

export interface NotifyProviderSpec {
  type: string
  name: string
  description: string
  defaultBaseUrl?: string
  baseUrlLabel: string
  baseUrlHelp?: string
  serviceFields: NotifyFieldSpec[]
  targetFields: NotifyFieldSpec[]
}

export interface AppriseService {
  id: string
  type: string
  name: string
  baseUrl: string
  notifyTimeoutSeconds: number
  enabled: boolean
  config?: Record<string, string>
  hasSecrets?: Record<string, boolean>
  hasHermesWebhookSecret?: boolean
  lastStatus: string
  lastMessage: string
}

export interface CreateAppriseServiceRequest {
  type: string
  name: string
  baseUrl: string
  notifyTimeoutSeconds: number
  enabled: boolean
  config?: Record<string, string>
}

export interface MCPToolInfo {
  name: string
  title: string
  description: string
  write: boolean
}

export interface MCPSettings {
  enabled: boolean
  allowWrite: boolean
  token: string
  hasToken: boolean
  endpointUrl: string
  lanEndpointUrl?: string
  tools: MCPToolInfo[]
}

export interface UpdateMCPSettingsRequest {
  enabled: boolean
  allowWrite: boolean
  token?: string
  regenerateToken?: boolean
}

export interface AppriseTarget {
  id: string
  serviceId: string
  serviceName: string
  name: string
  config?: Record<string, string>
  hasSecrets?: Record<string, boolean>
  configKey: string
  recipient: string
  tags: string[]
  enabled: boolean
  titleTemplate: string
  bodyTemplate: string
  lastStatus: string
  description: string
}

export interface CreateAppriseTargetRequest {
  serviceId: string
  name: string
  config?: Record<string, string>
  configKey?: string
  recipient?: string
  tags: string[]
  enabled: boolean
  titleTemplate: string
  bodyTemplate: string
}

export interface RoutingRule {
  id: string
  name: string
  senderContains: string
  bodyKeywords: string[]
  deviceIds: string[]
  tags: string[]
  targetIds: string[]
  enabled: boolean
}

export interface CreateRoutingRuleRequest {
  name: string
  senderContains: string
  bodyKeywords: string[]
  deviceIds: string[]
  tags: string[]
  targetIds: string[]
  enabled: boolean
}

export interface EsimCapabilities {
  profileDownload: boolean
  reason: string
}

export interface EsimProfile {
  id: string
  deviceId: string
  iccid: string
  aid: string
  nickname: string
  provider: string
  country: string
  phoneNumber: string
  smsc?: string
  detectedPhoneNumber: string
  phoneNumberSource?: string
  phoneNumberConflict?: string
  profileName: string
  state: string
  cellularAnchor?: boolean
  available: boolean
  lastSeenAt: string
}

export interface EsimTaskEvent {
  status: string
  stage: string
  progress: number
  createdAt: string
}

export interface EsimOperationTask {
  id: string
  deviceId: string
  type: string
  status: string
  stage: string
  progress: number
  history?: EsimTaskEvent[]
  createdAt?: string
  updatedAt?: string
}

export interface EsimTask {
  id: string
  deviceId: string
  type: string
  status: string
  stage: string
  progress: number
  history: EsimTaskEvent[]
  createdAt: string
  updatedAt: string
}

export interface CreateEsimTaskRequest {
  deviceId: string
  activationCode: string
  confirmationCode: string
}

export interface EsimSubscription {
  id: string
  profileId: string
  profileName: string
  iccid: string
  deviceId: string
  deviceName: string
  country: string
  enabled: boolean
  type: 'recharge' | 'sms_keepalive' | 'data_keepalive'
  intervalDays: number
  startAt: string
  rechargeAmount: string
  keepaliveNumber: string
  keepaliveMessage: string
  targetIds: string[]
  nextRunAt: string
  status: string
  note: string
}

export interface CreateEsimSubscriptionRequest {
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

export interface LogEntry {
  id: string
  deviceId: string
  deviceName: string
  level: string
  message: string
  createdAt: string
}

export interface AuditLog {
  id: string
  commandId?: string
  actor: string
  deviceName: string
  action: string
  parameterSummary: string
  result: string
  createdAt: string
}

export interface CommandResult {
  commandId: string
  status: string
  message: string
}

export interface DeviceCommand {
  id: string
  deviceId: string
  type: string
  payload: Record<string, unknown>
  status: string
  result?: string
  createdAt: string
  completedAt?: string
}

export interface CreateDeviceCommandRequest {
  deviceId: string
  type: string
  payload: Record<string, unknown>
}

export interface VoWiFiConfig {
  deviceId: string
  iccid?: string
  resident?: boolean
  enabled: boolean
  autoSmsOverIms: boolean
  imei?: string
  epdg?: string
  proxyUrl?: string
  hasProxyPassword?: boolean
  ikePort?: number
  transport?: string
  sipPort?: number
  homeDomain?: string
  privateIdentity?: string
  publicIdentity?: string
  userAgent?: string
  geolocationCountry?: string
}

export interface VoWiFiStateSnapshot {
  lineKey?: string
  deviceId: string
  deviceName?: string
  profileId?: string
  profileName?: string
  phoneNumber?: string
  enabled?: boolean
  resident?: boolean
  cardActive?: boolean
  detachedCard?: boolean
  authQueued?: boolean
  switchLimited?: boolean
  status: string
  active: boolean
  iccid?: string
  imsi?: string
  mccMnc?: string
  imei?: string
  epdg?: string
  innerIp?: string
  pcscfIp?: string
  actionUrl?: string
  actionPostData?: string
  lastError?: string
}

export interface VoWiFiOverview {
  configs: VoWiFiConfig[]
  states: VoWiFiStateSnapshot[]
}

export interface CallTranscriptSegment {
  id: string
  speaker: 'remote' | string
  original: string
  translated?: string
  error?: string
  partial?: boolean
  revision?: number
  timestamp: string
}

export interface CallTranscriptLiveEvent {
  callId: string
  segmentId: string
  clear?: boolean
  segment?: CallTranscriptSegment
}

export interface CallRecord {
  id: string
  deviceId: string
  deviceName: string
  iccid?: string
  lineLabel?: string
  channel: 'vowifi' | 'cellular' | string
  direction: 'incoming' | 'outgoing' | string
  remoteNumber: string
  state: 'dialing' | 'ringing' | 'early_media' | 'answering' | 'active' | 'ending' | 'ended' | 'missed' | 'failed' | string
  codec?: string
  muted?: boolean
  cause?: string
  translateEnabled?: boolean
  translateError?: string
  transcript?: CallTranscriptSegment[]
  startedAt: string
  answeredAt?: string
  endedAt?: string
  durationSec: number
}

export interface CallTranslationConfig {
  enabled: boolean
  autoStart: boolean
  provider: 'openai' | 'gemini' | string
  sourceLanguage?: string
  targetLanguage?: string
  openaiBaseUrl?: string
  openaiApiKey?: string
  hasOpenaiApiKey?: boolean
  asrModel?: string
  chatBaseUrl?: string
  chatApiKey?: string
  hasChatApiKey?: boolean
  chatModel?: string
  geminiBaseUrl?: string
  geminiApiKey?: string
  hasGeminiApiKey?: boolean
  geminiModel?: string
  proxyUrl?: string
  hasProxyPassword?: boolean
  updatedAt?: string
}

export interface CallTranslationTestResult {
  ok: boolean
  provider: string
  latencyMs: number
  sampleOriginal?: string
  sampleTranslated?: string
  detail?: string
}

export interface USSDResponse {
  deviceId?: string
  iccid?: string
  lineLabel?: string
  channel: string
  text: string
  waitingReply: boolean
  closed?: boolean
  receivedAt?: string
}

export interface BackupSummary {
  schemaVersion: number
  dbSizeBytes: number
  devices: number
  sms: number
  notifyServices: number
  notifyTargets: number
  routingRules: number
  esimProfiles: number
  esimTasks: number
  esimSubscriptions: number
  keepaliveRuns: number
  vowifiConfigs: number
  callRecords: number
  logs: number
  audit: number
  commands: number
  mcpEnabled: boolean
  mcpAllowWrite: boolean
  generatedAt: string
}

export interface AuthStatus {
  authRequired: boolean
  authenticated: boolean
  tokenMissing?: boolean
  serverTime?: string
  timezone?: string
  utcOffset?: string
}

export interface WsEventEnvelope<T = unknown> {
  type: string
  payload?: T
  ts: string
}
