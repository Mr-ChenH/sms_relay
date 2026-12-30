package model

import "time"

type APIResponse struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
}

type BridgeSlotStatus struct {
	Slot     int    `json:"slot"`
	DeviceID string `json:"deviceId"`
	Active   bool   `json:"active"`
	PowerOn  bool   `json:"powerOn"`
}

type BridgeStatus struct {
	Port                string             `json:"port"`
	BridgeID            string             `json:"bridgeId"`
	Firmware            string             `json:"firmware"`
	IdentityProvisional bool               `json:"identityProvisional,omitempty"`
	Slots               int                `json:"slots"`
	ActiveSlots         int                `json:"activeSlots"`
	DeviceIDs           []string           `json:"deviceIds"`
	SlotStates          []BridgeSlotStatus `json:"slotStates,omitempty"`
	FreeHeapKB          int                `json:"freeHeapKb"`
	UptimeSec           int64              `json:"uptimeSec"`
}

type CapabilityState string

const (
	CapabilitySupported   CapabilityState = "supported"
	CapabilityUnsupported CapabilityState = "unsupported"
	CapabilityUnknown     CapabilityState = "unknown"
)

type ModemCapabilities struct {
	Transport          string          `json:"transport,omitempty"`          // "esp32_bridge" | "direct_usb"
	Driver             string          `json:"driver,omitempty"`             // "ml307" | "clm920" | "quectel" | "simcom" | "generic"
	HardwarePower      bool            `json:"hardwarePower"`                // ESP32 EN pin PowerOn/PowerOff
	HardwareReset      bool            `json:"hardwareReset"`                // ESP32 EN pin hard reset
	SoftReset          bool            `json:"softReset"`                    // AT soft reset (AT+MREBOOT / AT+CFUN=1,1)
	SMSReceive         bool            `json:"smsReceive"`                   // verified PDU + CPMS/CNMI ready
	SMSSend            bool            `json:"smsSend"`                      // verified PDU mode ready
	SMSStorage         string          `json:"smsStorage,omitempty"`         // active CPMS storage e.g. "ME" | "SM" | "MT"
	SMSReadyNote       string          `json:"smsReadyNote,omitempty"`       // warning if SMS init partially failed
	CellularVoice      bool            `json:"cellularVoice"`                // true only when confirmed supported
	CellularVoiceState CapabilityState `json:"cellularVoiceState,omitempty"` // "supported" | "unsupported" | "unknown"
	USSD               bool            `json:"ussd"`                         // true only when confirmed supported
	USSDState          CapabilityState `json:"ussdState,omitempty"`          // "supported" | "unsupported" | "unknown"
	DataPing           bool            `json:"dataPing"`                     // AT cellular data Ping/keepalive confirmed supported
	DataPingState      CapabilityState `json:"dataPingState,omitempty"`      // "supported" | "unsupported" | "unknown"
	SIMAPDU            bool            `json:"simApdu"`                      // runtime-probed AT+CCHO/CCHC/CGLA support
	SIMAPDUState       CapabilityState `json:"simApduState,omitempty"`       // "supported" | "unsupported" | "unknown"
	ESIM               bool            `json:"esim"`                         // runtime-probed eUICC ISD-R presence
	ESIMState          CapabilityState `json:"esimState,omitempty"`          // "supported" | "unsupported" | "unknown"
	VoWiFi             bool            `json:"vowifi"`                       // hardware SIM APDU prerequisite met (carrier eligibility checked separately)
	VoWiFiState        CapabilityState `json:"vowifiState,omitempty"`        // "supported" | "unsupported" | "unknown"
}

type Device struct {
	ID                         string             `json:"id"`
	DeviceID                   string             `json:"deviceId"`
	Name                       string             `json:"name"`
	Status                     string             `json:"status"`
	AdminDisabled              bool               `json:"adminDisabled,omitempty"`
	FirmwareVersion            string             `json:"firmwareVersion"`
	HardwareModel              string             `json:"hardwareModel"`
	SerialPort                 string             `json:"serialPort,omitempty"`
	BridgeID                   string             `json:"bridgeId,omitempty"`
	Slot                       int                `json:"slot,omitempty"`
	Capabilities               *ModemCapabilities `json:"capabilities,omitempty"`
	IMEI                       string             `json:"imei,omitempty"`
	IMSI                       string             `json:"imsi,omitempty"`
	SMSC                       string             `json:"smsc,omitempty"`
	VoWiFiStatus               string             `json:"vowifiStatus,omitempty"`
	VoWiFiSummary              string             `json:"vowifiSummary,omitempty"`
	ICCID                      string             `json:"iccid"`
	EID                        string             `json:"eid"`
	EsimProfileVersion         string             `json:"esimProfileVersion"`
	EsimSVN                    string             `json:"esimSvn"`
	EsimFirmwareVersion        string             `json:"esimFirmwareVersion"`
	EsimGlobalPlatformVersion  string             `json:"esimGlobalPlatformVersion"`
	EsimCategory               string             `json:"esimCategory"`
	EsimSASAccreditationNumber string             `json:"esimSasAccreditationNumber"`
	EsimInstalledApplications  uint32             `json:"esimInstalledApplications"`
	EsimFreeNVMemory           uint32             `json:"esimFreeNvMemory"`
	EsimFreeVolatileMemory     uint32             `json:"esimFreeVolatileMemory"`
	Operator                   string             `json:"operator"`
	PhoneNumber                string             `json:"phoneNumber"`
	CellularRSSI               int                `json:"cellularRssi"`
	CellularCSQ                int                `json:"cellularCsq"`
	FreeHeapKB                 int                `json:"freeHeapKb"`
	Uptime                     string             `json:"uptime"`
	LastSeenAt                 time.Time          `json:"lastSeenAt"`
}

type UpdateDeviceRequest struct {
	Name string `json:"name"`
}

type SMSMessage struct {
	ID                string    `json:"id"`
	TerminalMessageID string    `json:"terminalMessageId"`
	DeviceID          string    `json:"deviceId"`
	DeviceName        string    `json:"deviceName"`
	ICCID             string    `json:"iccid,omitempty"`
	Sender            string    `json:"sender"`
	Recipient         string    `json:"recipient"`
	Body              string    `json:"body"`
	Timestamp         time.Time `json:"timestamp"`
	Tag               string    `json:"tag"`
	DeliveryStatus    string    `json:"deliveryStatus"`
	DeliverySummary   string    `json:"deliverySummary"`
	ConcatInfo        string    `json:"concatInfo"`
}

type SMSDeliveryTask struct {
	SMSID     string    `json:"smsId"`
	TargetID  string    `json:"targetId"`
	Status    string    `json:"status"` // pending | success | failed | skipped
	Attempts  int       `json:"attempts"`
	LastError string    `json:"lastError,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type SMSList struct {
	Items      []SMSMessage `json:"items"`
	Total      int          `json:"total"`
	Page       int          `json:"page"`
	PageSize   int          `json:"pageSize"`
	TotalAll   int          `json:"totalAll"`
	Version    string       `json:"version"`
	EarliestAt time.Time    `json:"earliestAt"`
}

type AppriseService struct {
	ID                     string            `json:"id"`
	Type                   string            `json:"type"`
	Name                   string            `json:"name"`
	BaseURL                string            `json:"baseUrl"`
	NotifyTimeoutSeconds   int               `json:"notifyTimeoutSeconds"`
	Enabled                bool              `json:"enabled"`
	Config                 map[string]string `json:"config,omitempty"`
	HasSecrets             map[string]bool   `json:"hasSecrets,omitempty"`
	HermesWebhookSecret    string            `json:"hermesWebhookSecret,omitempty"`
	HasHermesWebhookSecret bool              `json:"hasHermesWebhookSecret,omitempty"`
	LastStatus             string            `json:"lastStatus"`
	LastMessage            string            `json:"lastMessage"`
	UpdatedAt              time.Time         `json:"updatedAt"`
}

type CreateAppriseServiceRequest struct {
	Type                 string            `json:"type"`
	Name                 string            `json:"name"`
	BaseURL              string            `json:"baseUrl"`
	NotifyTimeoutSeconds int               `json:"notifyTimeoutSeconds"`
	Enabled              bool              `json:"enabled"`
	Config               map[string]string `json:"config,omitempty"`
	HermesWebhookSecret  string            `json:"hermesWebhookSecret,omitempty"`
}

type MCPSettings struct {
	Enabled    bool      `json:"enabled"`
	Token      string    `json:"token"`
	AllowWrite bool      `json:"allowWrite"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type UpdateMCPSettingsRequest struct {
	Enabled         bool   `json:"enabled"`
	Token           string `json:"token,omitempty"`
	AllowWrite      bool   `json:"allowWrite"`
	RegenerateToken bool   `json:"regenerateToken,omitempty"`
}

type UpdateAppriseServiceRequest = CreateAppriseServiceRequest

type AppriseTarget struct {
	ID            string            `json:"id"`
	ServiceID     string            `json:"serviceId"`
	ServiceName   string            `json:"serviceName"`
	Name          string            `json:"name"`
	Config        map[string]string `json:"config,omitempty"`
	HasSecrets    map[string]bool   `json:"hasSecrets,omitempty"`
	ConfigKey     string            `json:"configKey"`
	Recipient     string            `json:"recipient"`
	Tags          []string          `json:"tags"`
	Enabled       bool              `json:"enabled"`
	TitleTemplate string            `json:"titleTemplate"`
	BodyTemplate  string            `json:"bodyTemplate"`
	LastStatus    string            `json:"lastStatus"`
	Description   string            `json:"description"`
}

type CreateAppriseTargetRequest struct {
	ServiceID     string            `json:"serviceId"`
	Name          string            `json:"name"`
	Config        map[string]string `json:"config,omitempty"`
	ConfigKey     string            `json:"configKey"`
	Recipient     string            `json:"recipient"`
	Tags          []string          `json:"tags"`
	Enabled       bool              `json:"enabled"`
	TitleTemplate string            `json:"titleTemplate"`
	BodyTemplate  string            `json:"bodyTemplate"`
}

type RoutingRule struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	SenderContains string   `json:"senderContains,omitempty"`
	BodyKeywords   []string `json:"bodyKeywords,omitempty"`
	DeviceIDs      []string `json:"deviceIds,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	TargetIDs      []string `json:"targetIds,omitempty"`
	Enabled        bool     `json:"enabled"`
}

type CreateRoutingRuleRequest struct {
	Name           string   `json:"name"`
	SenderContains string   `json:"senderContains"`
	BodyKeywords   []string `json:"bodyKeywords"`
	DeviceIDs      []string `json:"deviceIds"`
	Tags           []string `json:"tags"`
	TargetIDs      []string `json:"targetIds"`
	Enabled        bool     `json:"enabled"`
}

type UpdateRoutingRuleRequest = CreateRoutingRuleRequest

type EsimProfile struct {
	ID                       string    `json:"id"`
	DeviceID                 string    `json:"deviceId"`
	ICCID                    string    `json:"iccid"`
	AID                      string    `json:"aid"`
	Nickname                 string    `json:"nickname"`
	Provider                 string    `json:"provider"`
	Country                  string    `json:"country"`
	PhoneNumber              string    `json:"phoneNumber"`
	SMSC                     string    `json:"smsc,omitempty"`
	DetectedPhoneNumber      string    `json:"detectedPhoneNumber"`
	DetectedPhoneCount       int       `json:"detectedPhoneCount"`
	DetectedPhoneFirstSeenAt time.Time `json:"detectedPhoneFirstSeenAt,omitempty"`
	DetectedPhoneLastSeenAt  time.Time `json:"detectedPhoneLastSeenAt,omitempty"`
	PhoneNumberSource        string    `json:"phoneNumberSource"`
	PhoneNumberConflict      string    `json:"phoneNumberConflict"`
	ProfileName              string    `json:"profileName"`
	State                    string    `json:"state"`
	CellularAnchor           bool      `json:"cellularAnchor,omitempty"`
	Available                bool      `json:"available"`
	MissingSince             time.Time `json:"missingSince,omitempty"`
	LastSeenAt               time.Time `json:"lastSeenAt"`
}

type UpdateEsimProfileRequest struct {
	Country        string `json:"country"`
	PhoneNumber    string `json:"phoneNumber"`
	SMSC           string `json:"smsc"`
	CellularAnchor *bool  `json:"cellularAnchor,omitempty"`
}

type EsimTaskEvent struct {
	Status    string    `json:"status"`
	Stage     string    `json:"stage"`
	Progress  int       `json:"progress"`
	CreatedAt time.Time `json:"createdAt"`
}

type EsimTask struct {
	ID        string          `json:"id"`
	DeviceID  string          `json:"deviceId"`
	AuditID   string          `json:"auditId,omitempty"`
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	Stage     string          `json:"stage"`
	Progress  int             `json:"progress"`
	History   []EsimTaskEvent `json:"history"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

type CreateEsimTaskRequest struct {
	DeviceID         string `json:"deviceId"`
	ActivationCode   string `json:"activationCode"`
	ConfirmationCode string `json:"confirmationCode"`
}

type EsimSubscription struct {
	ID               string    `json:"id"`
	ProfileID        string    `json:"profileId"`
	ProfileName      string    `json:"profileName"`
	ICCID            string    `json:"iccid"`
	DeviceID         string    `json:"deviceId"`
	DeviceName       string    `json:"deviceName"`
	Country          string    `json:"country"`
	Enabled          bool      `json:"enabled"`
	Type             string    `json:"type"`
	IntervalDays     int       `json:"intervalDays"`
	StartAt          time.Time `json:"startAt"`
	RechargeAmount   string    `json:"rechargeAmount"`
	KeepaliveNumber  string    `json:"keepaliveNumber"`
	KeepaliveMessage string    `json:"keepaliveMessage"`
	TargetIDs        []string  `json:"targetIds"`
	NextRunAt        time.Time `json:"nextRunAt"`
	LastRunAt        time.Time `json:"lastRunAt"`
	Status           string    `json:"status"`
	Note             string    `json:"note"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type EsimKeepaliveRun struct {
	ID                   string    `json:"id"`
	SubscriptionID       string    `json:"subscriptionId"`
	KeepaliveType        string    `json:"keepaliveType,omitempty"`
	DeviceID             string    `json:"deviceId"`
	TargetProfileID      string    `json:"targetProfileId"`
	TargetICCID          string    `json:"targetIccid"`
	OriginalICCID        string    `json:"originalIccid"`
	Phone                string    `json:"phone"`
	Message              string    `json:"message"`
	TargetIDs            []string  `json:"targetIds"`
	VoWiFiShortcut       bool      `json:"vowifiShortcut,omitempty"`
	Stage                string    `json:"stage"`
	CommandID            string    `json:"commandId"`
	SMSResult            string    `json:"smsResult"`
	Error                string    `json:"error"`
	NotificationSent     bool      `json:"notificationSent"`
	NotificationAttempts int       `json:"notificationAttempts,omitempty"`
	CreatedAt            time.Time `json:"createdAt"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

type CreateEsimSubscriptionRequest struct {
	ProfileID        string    `json:"profileId"`
	Enabled          bool      `json:"enabled"`
	Type             string    `json:"type"`
	IntervalDays     int       `json:"intervalDays"`
	StartAt          time.Time `json:"startAt"`
	RechargeAmount   string    `json:"rechargeAmount"`
	KeepaliveNumber  string    `json:"keepaliveNumber"`
	KeepaliveMessage string    `json:"keepaliveMessage"`
	TargetIDs        []string  `json:"targetIds"`
	Note             string    `json:"note"`
}

type UpdateEsimSubscriptionRequest struct {
	Enabled          bool      `json:"enabled"`
	Type             string    `json:"type"`
	IntervalDays     int       `json:"intervalDays"`
	StartAt          time.Time `json:"startAt"`
	RechargeAmount   string    `json:"rechargeAmount"`
	KeepaliveNumber  string    `json:"keepaliveNumber"`
	KeepaliveMessage string    `json:"keepaliveMessage"`
	TargetIDs        []string  `json:"targetIds"`
	Note             string    `json:"note"`
}

type LogEntry struct {
	ID         string    `json:"id"`
	DeviceID   string    `json:"deviceId"`
	DeviceName string    `json:"deviceName"`
	Level      string    `json:"level"`
	Message    string    `json:"message"`
	CreatedAt  time.Time `json:"createdAt"`
}

type AuditLog struct {
	ID               string    `json:"id"`
	CommandID        string    `json:"commandId,omitempty"`
	Actor            string    `json:"actor"`
	DeviceName       string    `json:"deviceName"`
	Action           string    `json:"action"`
	ParameterSummary string    `json:"parameterSummary"`
	Result           string    `json:"result"`
	CreatedAt        time.Time `json:"createdAt"`
}

type Dashboard struct {
	ServerTime             string             `json:"serverTime,omitempty"`
	Timezone               string             `json:"timezone,omitempty"`
	UTCOffset              string             `json:"utcOffset,omitempty"`
	OnlineDevices          int                `json:"onlineDevices"`
	TotalDevices           int                `json:"totalDevices"`
	TodaySMS               int                `json:"todaySms"`
	DeliveryFailures       int                `json:"deliveryFailures"`
	GlobalDeliveryFailures int                `json:"globalDeliveryFailures"`
	RunningEsimTasks       int                `json:"runningEsimTasks"`
	RecentSMS              []SMSMessage       `json:"recentSms"`
	Alerts                 []Alert            `json:"alerts"`
	EsimSubscriptions      []EsimSubscription `json:"esimSubscriptions"`
}

type Alert struct {
	Time    string `json:"time"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

type SendSMSRequest struct {
	DeviceID string `json:"deviceId"`
	ICCID    string `json:"iccid,omitempty"`
	Phone    string `json:"phone"`
	Body     string `json:"body"`
}

type CommandResult struct {
	CommandID string `json:"commandId"`
	Status    string `json:"status"`
	Message   string `json:"message"`
}

type NotifyTestRequest struct {
	TargetID string `json:"targetId"`
	Title    string `json:"title"`
	Body     string `json:"body"`
}

type NotifyResult struct {
	TargetID   string `json:"targetId"`
	TargetName string `json:"targetName"`
	OK         bool   `json:"ok"`
	StatusCode int    `json:"statusCode"`
	Message    string `json:"message"`
}

type DeviceCommand struct {
	ID            string                 `json:"id"`
	SourceEventID string                 `json:"sourceEventId,omitempty"`
	DeviceID      string                 `json:"deviceId"`
	Type          string                 `json:"type"`
	Payload       map[string]interface{} `json:"payload"`
	Status        string                 `json:"status"`
	Result        string                 `json:"result,omitempty"`
	CreatedAt     time.Time              `json:"createdAt"`
	ClaimedAt     *time.Time             `json:"claimedAt,omitempty"`
	CompletedAt   *time.Time             `json:"completedAt,omitempty"`
}

type CreateDeviceCommandRequest struct {
	DeviceID string                 `json:"deviceId"`
	Type     string                 `json:"type"`
	Payload  map[string]interface{} `json:"payload"`
}

type TerminalRegisterRequest struct {
	DeviceID        string
	Name            string
	FirmwareVersion string
	HardwareModel   string
	SerialPort      string
	BridgeID        string
	Slot            int
	Capabilities    *ModemCapabilities
}

type TerminalHeartbeatRequest struct {
	DeviceID                   string
	FirmwareVersion            string
	HardwareModel              string
	SerialPort                 string
	BridgeID                   string
	Slot                       int
	Capabilities               *ModemCapabilities
	IMEI                       string
	IMSI                       string
	SMSC                       string
	ICCID                      string
	EID                        string
	EsimProfileVersion         string
	EsimSVN                    string
	EsimFirmwareVersion        string
	EsimGlobalPlatformVersion  string
	EsimCategory               string
	EsimSASAccreditationNumber string
	EsimInstalledApplications  uint32
	EsimFreeNVMemory           uint32
	EsimFreeVolatileMemory     uint32
	Operator                   string
	PhoneNumber                string
	DetectedPhoneNumber        string
	ClearSIMIdentity           bool
	CellularRSSI               int
	CellularCSQ                int
	FreeHeapKB                 int
	Uptime                     string
}

type TerminalSMSRequest struct {
	DeviceID          string
	TerminalMessageID string
	ICCID             string
	Sender            string
	Recipient         string
	Body              string
	Timestamp         time.Time
	ConcatInfo        string
}

type TerminalLogRequest struct {
	DeviceID string
	Logs     []LogInput
}

type LogInput struct {
	Level   string
	Message string
}

type TerminalEsimProfileInput struct {
	ICCID       string
	AID         string
	Nickname    string
	Provider    string
	ProfileName string
	State       string
}

type TerminalEsimProfilesRequest struct {
	DeviceID string
	Profiles []TerminalEsimProfileInput
}

type TerminalCommandResultRequest struct {
	DeviceID string
	Status   string
	Result   string
}

type VoWiFiConfig struct {
	DeviceID           string    `json:"deviceId"`
	ICCID              string    `json:"iccid,omitempty"`
	Resident           bool      `json:"resident"`
	Enabled            bool      `json:"enabled"`
	AutoSMSOverIMS     bool      `json:"autoSmsOverIms"`
	IMEI               string    `json:"imei,omitempty"`
	EPDG               string    `json:"epdg,omitempty"`
	ProxyURL           string    `json:"proxyUrl,omitempty"`
	HasProxyPassword   bool      `json:"hasProxyPassword,omitempty"`
	IKEPort            int       `json:"ikePort,omitempty"`
	Transport          string    `json:"transport,omitempty"`
	SIPPort            int       `json:"sipPort,omitempty"`
	HomeDomain         string    `json:"homeDomain,omitempty"`
	PrivateIdentity    string    `json:"privateIdentity,omitempty"`
	PublicIdentity     string    `json:"publicIdentity,omitempty"`
	UserAgent          string    `json:"userAgent,omitempty"`
	GeolocationCountry string    `json:"geolocationCountry,omitempty"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

type VoWiFiActionRequest struct {
	ICCID string `json:"iccid,omitempty"`
}

type VoWiFiStateSnapshot struct {
	LineKey        string    `json:"lineKey,omitempty"`
	DeviceID       string    `json:"deviceId"`
	DeviceName     string    `json:"deviceName"`
	ProfileID      string    `json:"profileId,omitempty"`
	ProfileName    string    `json:"profileName,omitempty"`
	PhoneNumber    string    `json:"phoneNumber,omitempty"`
	Enabled        bool      `json:"enabled"`
	Resident       bool      `json:"resident"`
	CardActive     bool      `json:"cardActive"`
	DetachedCard   bool      `json:"detachedCard,omitempty"`
	AuthQueued     bool      `json:"authQueued,omitempty"`
	SwitchLimited  bool      `json:"switchLimited,omitempty"`
	Status         string    `json:"status"`
	Active         bool      `json:"active"`
	ICCID          string    `json:"iccid,omitempty"`
	IMSI           string    `json:"imsi,omitempty"`
	MCCMNC         string    `json:"mccMnc,omitempty"`
	IMEI           string    `json:"imei,omitempty"`
	EPDG           string    `json:"epdg,omitempty"`
	InnerIP        string    `json:"innerIp,omitempty"`
	PCSCFIP        string    `json:"pcscfIp,omitempty"`
	ActionURL      string    `json:"actionUrl,omitempty"`
	ActionPostData string    `json:"actionPostData,omitempty"`
	LastError      string    `json:"lastError,omitempty"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type CallTranscriptSegment struct {
	ID         string    `json:"id"`
	Speaker    string    `json:"speaker"` // "remote"
	Original   string    `json:"original"`
	Translated string    `json:"translated,omitempty"`
	Error      string    `json:"error,omitempty"`
	Partial    bool      `json:"partial,omitempty"`
	Revision   int       `json:"revision,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
}

type CallTranscriptLiveEvent struct {
	CallID    string                 `json:"callId"`
	SegmentID string                 `json:"segmentId"`
	Clear     bool                   `json:"clear,omitempty"`
	Segment   *CallTranscriptSegment `json:"segment,omitempty"`
}

type CallRecord struct {
	ID               string                  `json:"id"`
	DeviceID         string                  `json:"deviceId"`
	DeviceName       string                  `json:"deviceName"`
	ICCID            string                  `json:"iccid,omitempty"`
	LineLabel        string                  `json:"lineLabel,omitempty"`
	Channel          string                  `json:"channel"`
	Direction        string                  `json:"direction"`
	RemoteNumber     string                  `json:"remoteNumber"`
	State            string                  `json:"state"`
	Codec            string                  `json:"codec,omitempty"`
	Muted            bool                    `json:"muted,omitempty"`
	Cause            string                  `json:"cause,omitempty"`
	TranslateEnabled bool                    `json:"translateEnabled,omitempty"`
	TranslateError   string                  `json:"translateError,omitempty"`
	Transcript       []CallTranscriptSegment `json:"transcript,omitempty"`
	StartedAt        time.Time               `json:"startedAt"`
	AnsweredAt       *time.Time              `json:"answeredAt,omitempty"`
	EndedAt          *time.Time              `json:"endedAt,omitempty"`
	DurationSec      int                     `json:"durationSec"`
}

type CallTranslationConfig struct {
	Enabled          bool      `json:"enabled"`
	AutoStart        bool      `json:"autoStart"`
	Provider         string    `json:"provider"` // "openai" | "gemini"
	SourceLanguage   string    `json:"sourceLanguage,omitempty"`
	TargetLanguage   string    `json:"targetLanguage,omitempty"`
	OpenAIBaseURL    string    `json:"openaiBaseUrl,omitempty"`
	OpenAIAPIKey     string    `json:"openaiApiKey,omitempty"`
	HasOpenAIAPIKey  bool      `json:"hasOpenaiApiKey,omitempty"`
	ASRModel         string    `json:"asrModel,omitempty"`
	ChatBaseURL      string    `json:"chatBaseUrl,omitempty"`
	ChatAPIKey       string    `json:"chatApiKey,omitempty"`
	HasChatAPIKey    bool      `json:"hasChatApiKey,omitempty"`
	ChatModel        string    `json:"chatModel,omitempty"`
	GeminiBaseURL    string    `json:"geminiBaseUrl,omitempty"`
	GeminiAPIKey     string    `json:"geminiApiKey,omitempty"`
	HasGeminiAPIKey  bool      `json:"hasGeminiApiKey,omitempty"`
	GeminiModel      string    `json:"geminiModel,omitempty"`
	ProxyURL         string    `json:"proxyUrl,omitempty"`
	HasProxyPassword bool      `json:"hasProxyPassword,omitempty"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type CallTranslationTestResult struct {
	OK               bool   `json:"ok"`
	Provider         string `json:"provider"`
	LatencyMS        int64  `json:"latencyMs"`
	SampleOriginal   string `json:"sampleOriginal,omitempty"`
	SampleTranslated string `json:"sampleTranslated,omitempty"`
	Detail           string `json:"detail,omitempty"`
}

type DialCallRequest struct {
	DeviceID string `json:"deviceId"`
	ICCID    string `json:"iccid,omitempty"`
	Channel  string `json:"channel"`
	Number   string `json:"number"`
}

type CallDTMFRequest struct {
	Digits string `json:"digits"`
}

type USSDRequest struct {
	DeviceID string `json:"deviceId"`
	ICCID    string `json:"iccid,omitempty"`
	Channel  string `json:"channel"`
	Code     string `json:"code"`
	Reply    bool   `json:"reply,omitempty"`
	Cancel   bool   `json:"cancel,omitempty"`
}

type USSDResponse struct {
	DeviceID     string    `json:"deviceId"`
	ICCID        string    `json:"iccid,omitempty"`
	LineLabel    string    `json:"lineLabel,omitempty"`
	Channel      string    `json:"channel"`
	Text         string    `json:"text"`
	Closed       bool      `json:"closed"`
	WaitingReply bool      `json:"waitingReply"`
	ReceivedAt   time.Time `json:"receivedAt"`
}
