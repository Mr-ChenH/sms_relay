package mcpserver

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/store"
)

const Version = "1.1.0"

type USSDController interface {
	SendUSSD(ctx context.Context, req model.USSDRequest) (model.USSDResponse, error)
}

type Config struct {
	Token          string
	AllowWrite     bool
	ConfigProvider func() Config
	USSD           USSDController
}

type ToolInfo struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Write       bool   `json:"write"`
}

type Server struct {
	store          *store.Store
	config         Config
	configProvider func() Config
	ussd           USSDController
	handler        http.Handler
}

type emptyInput struct{}

type searchSMSInput struct {
	Query    string `json:"query,omitempty" jsonschema:"Search SMS body, sender, recipient, or message ID"`
	Page     int    `json:"page,omitempty" jsonschema:"Page number starting at 1"`
	PageSize int    `json:"pageSize,omitempty" jsonschema:"Results per page from 1 to 100"`
}

type sendSMSInput struct {
	DeviceID string `json:"deviceId" jsonschema:"required,Device ID returned by list_devices"`
	ICCID    string `json:"iccid,omitempty" jsonschema:"Optional target eSIM profile ICCID when sending via a background resident VoWiFi number on the same terminal"`
	Phone    string `json:"phone" jsonschema:"required,Destination phone number including country code when applicable"`
	Body     string `json:"body" jsonschema:"required,SMS message body"`
}

type deviceInput struct {
	DeviceID string `json:"deviceId" jsonschema:"required,Device ID returned by list_devices"`
}

type optionalDeviceInput struct {
	DeviceID string `json:"deviceId,omitempty" jsonschema:"Optional Device ID to filter results"`
}

type commandStatusInput struct {
	CommandID string `json:"commandId" jsonschema:"required,Command ID returned by a control tool"`
}

type switchProfileInput struct {
	DeviceID string `json:"deviceId" jsonschema:"required,Device ID returned by list_devices"`
	ICCID    string `json:"iccid" jsonschema:"required,Target ICCID returned by list_esim_profiles"`
}

type sendUSSDInput struct {
	DeviceID string `json:"deviceId" jsonschema:"required,Device ID returned by list_devices"`
	ICCID    string `json:"iccid,omitempty" jsonschema:"Optional target eSIM profile ICCID when sending IMS USSD via a background resident VoWiFi number"`
	Code     string `json:"code" jsonschema:"required,USSD code such as *100# or *#62#"`
	Channel  string `json:"channel,omitempty" jsonschema:"Optional transport: auto, vowifi, or cellular"`
}

type profileListOutput struct {
	Device   model.Device        `json:"device"`
	Profiles []model.EsimProfile `json:"profiles"`
}

func ToolCatalog() []ToolInfo {
	return []ToolInfo{
		{Name: "get_overview", Title: "查看总览", Description: "查看终端在线数、今日短信、分发异常及最近短信", Write: false},
		{Name: "list_devices", Title: "终端列表", Description: "查看各卡槽模组状态、手机号、运营商、信号强度与 ICCID", Write: false},
		{Name: "search_sms", Title: "检索短信", Description: "按发件人、正文关键词或验证码检索历史短信", Write: false},
		{Name: "list_esim_profiles", Title: "查看 eSIM", Description: "列出指定终端的全部 eSIM Profile 及当前启用状态", Write: false},
		{Name: "list_esim_subscriptions", Title: "保活与充值计划", Description: "查看 eSIM 周期保活与充值提醒任务安排", Write: false},
		{Name: "list_calls", Title: "通话记录", Description: "查询近期 VoWiFi / 蜂窝通话记录", Write: false},
		{Name: "get_command_status", Title: "命令状态", Description: "轮询发短信、切 eSIM 或刷新状态命令的执行结果", Write: false},
		{Name: "send_sms", Title: "发送短信", Description: "通过指定卡槽终端对外发送短信（产生运营商费用）", Write: true},
		{Name: "switch_esim_profile", Title: "切换 eSIM", Description: "按 ICCID 切换指定终端的启用 eSIM Profile", Write: true},
		{Name: "refresh_device_status", Title: "刷新终端状态", Description: "触发指定终端立即重新查询网络、信号和号码信息", Write: true},
		{Name: "send_ussd", Title: "发送 USSD 码", Description: "向运营商发送 USSD 查询码（如查话费/余额）并返回结果", Write: true},
	}
}

func New(s *store.Store, config Config) *Server {
	config.Token = strings.TrimSpace(config.Token)
	server := &Server{
		store:          s,
		config:         config,
		configProvider: config.ConfigProvider,
		ussd:           config.USSD,
	}
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "sms-hub", Version: Version}, nil)

	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "get_overview",
		Title:       "Get SMS Hub overview",
		Description: "Return terminal health, SMS traffic, delivery failures, running eSIM tasks, and recent SMS messages.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.getOverview)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "list_devices",
		Title:       "List SMS terminals",
		Description: "List registered SMS terminals with connectivity, SIM/eSIM, carrier, signal, and last-seen information.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.listDevices)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "search_sms",
		Title:       "Search historical SMS",
		Description: "Search stored SMS messages by body, sender, recipient, or message ID with pagination.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.searchSMS)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "list_esim_profiles",
		Title:       "List eSIM profiles",
		Description: "List known eSIM profiles for one terminal, including ICCID, provider, nickname, and enabled state.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.listEsimProfiles)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "list_esim_subscriptions",
		Title:       "List eSIM keepalive and recharge subscriptions",
		Description: "List all configured eSIM keepalive and recharge reminder schedules across terminals.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.listEsimSubscriptions)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "list_calls",
		Title:       "List recent call records",
		Description: "List recent VoWiFi and cellular call records, optionally filtered by deviceId.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.listCalls)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "get_command_status",
		Title:       "Get command status",
		Description: "Look up the current state and terminal result for a command created by an MCP control tool.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, server.getCommandStatus)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "send_sms",
		Title:       "Send an SMS",
		Description: "Create an outbound SMS task for a terminal. This incurs carrier charges and requires MCP write permission.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: false},
	}, server.sendSMS)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "switch_esim_profile",
		Title:       "Switch active eSIM profile",
		Description: "Enable a known eSIM profile on a terminal by ICCID. This interrupts cellular connectivity and requires MCP write permission.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
	}, server.switchEsimProfile)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "refresh_device_status",
		Title:       "Refresh terminal status",
		Description: "Queue a standard status query for a terminal and return a command ID for polling. Requires MCP write permission.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
	}, server.refreshDeviceStatus)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "send_ussd",
		Title:       "Send a USSD code",
		Description: "Send a carrier USSD code (such as *100# for balance check) via a terminal and return the response text. Requires MCP write permission.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: false},
	}, server.sendUSSD)

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: 1 << 20,
	})
	server.handler = server.authenticateDynamic(streamable)
	return server
}

func (s *Server) activeConfig() Config {
	if s == nil {
		return Config{}
	}
	if s.configProvider != nil {
		cfg := s.configProvider()
		cfg.Token = strings.TrimSpace(cfg.Token)
		return cfg
	}
	return s.config
}

func (s *Server) Enabled() bool {
	return s != nil && s.activeConfig().Token != ""
}

func (s *Server) Handler() http.Handler {
	if s == nil {
		return http.NotFoundHandler()
	}
	if s.configProvider == nil && s.config.Token == "" {
		return http.NotFoundHandler()
	}
	return s.handler
}

func (s *Server) getOverview(context.Context, *mcp.CallToolRequest, emptyInput) (*mcp.CallToolResult, model.Dashboard, error) {
	return nil, s.store.Dashboard(), nil
}

func (s *Server) listDevices(context.Context, *mcp.CallToolRequest, emptyInput) (*mcp.CallToolResult, []model.Device, error) {
	return nil, s.store.Devices(), nil
}

func (s *Server) searchSMS(_ context.Context, _ *mcp.CallToolRequest, input searchSMSInput) (*mcp.CallToolResult, model.SMSList, error) {
	page := input.Page
	if page < 1 {
		page = 1
	}
	pageSize := input.PageSize
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return nil, s.store.SMS(strings.TrimSpace(input.Query), page, pageSize), nil
}

func (s *Server) listEsimProfiles(_ context.Context, _ *mcp.CallToolRequest, input deviceInput) (*mcp.CallToolResult, profileListOutput, error) {
	deviceID := strings.TrimSpace(input.DeviceID)
	device, ok := s.store.FindDevice(deviceID)
	if !ok {
		return nil, profileListOutput{}, mcpError("device not found")
	}
	profiles := make([]model.EsimProfile, 0)
	for _, profile := range s.store.EsimProfiles() {
		if profile.DeviceID == device.ID {
			profiles = append(profiles, profile)
		}
	}
	return nil, profileListOutput{Device: device, Profiles: profiles}, nil
}

func (s *Server) listEsimSubscriptions(context.Context, *mcp.CallToolRequest, emptyInput) (*mcp.CallToolResult, []model.EsimSubscription, error) {
	return nil, s.store.EsimSubscriptions(), nil
}

func (s *Server) listCalls(_ context.Context, _ *mcp.CallToolRequest, input optionalDeviceInput) (*mcp.CallToolResult, []model.CallRecord, error) {
	return nil, s.store.CallRecords(strings.TrimSpace(input.DeviceID)), nil
}

func (s *Server) getCommandStatus(_ context.Context, _ *mcp.CallToolRequest, input commandStatusInput) (*mcp.CallToolResult, model.DeviceCommand, error) {
	commandID := strings.TrimSpace(input.CommandID)
	if commandID == "" {
		return nil, model.DeviceCommand{}, mcpError("commandId is required")
	}
	for _, command := range s.store.Commands() {
		if command.ID == commandID {
			return nil, command, nil
		}
	}
	return nil, model.DeviceCommand{}, mcpError("command not found")
}

func (s *Server) sendSMS(_ context.Context, _ *mcp.CallToolRequest, input sendSMSInput) (*mcp.CallToolResult, model.CommandResult, error) {
	if !s.activeConfig().AllowWrite {
		return nil, model.CommandResult{}, mcpError("MCP write tools are disabled; enable MCP write control in SMS Hub settings or set SMS_HUB_MCP_ALLOW_WRITE=true")
	}
	return s.sendSMSResult(input)
}

func (s *Server) sendSMSResult(input sendSMSInput) (*mcp.CallToolResult, model.CommandResult, error) {
	deviceID := strings.TrimSpace(input.DeviceID)
	iccid := strings.TrimSpace(input.ICCID)
	phone := strings.TrimSpace(input.Phone)
	body := strings.TrimSpace(input.Body)
	if deviceID == "" || phone == "" || body == "" {
		return nil, model.CommandResult{}, mcpError("deviceId, phone, and body are required")
	}
	result, err := s.store.CreateSendSMSTask(model.SendSMSRequest{DeviceID: deviceID, ICCID: iccid, Phone: phone, Body: body})
	return nil, result, err
}

func (s *Server) switchEsimProfile(_ context.Context, _ *mcp.CallToolRequest, input switchProfileInput) (*mcp.CallToolResult, model.DeviceCommand, error) {
	if !s.activeConfig().AllowWrite {
		return nil, model.DeviceCommand{}, mcpError("MCP write tools are disabled; enable MCP write control in SMS Hub settings or set SMS_HUB_MCP_ALLOW_WRITE=true")
	}
	deviceID := strings.TrimSpace(input.DeviceID)
	iccid := strings.TrimSpace(input.ICCID)
	device, ok := s.store.FindDevice(deviceID)
	if !ok {
		return nil, model.DeviceCommand{}, mcpError("device not found")
	}
	if device.Status != "online" {
		return nil, model.DeviceCommand{}, mcpError("device is offline; refusing to switch profile")
	}
	normTarget := normalizeMCPICCID(iccid)
	profileFound := false
	for _, profile := range s.store.EsimProfiles() {
		if profile.DeviceID == device.ID && (profile.ICCID == iccid || (normTarget != "" && normalizeMCPICCID(profile.ICCID) == normTarget)) {
			profileFound = true
			if !profile.Available {
				return nil, model.DeviceCommand{}, mcpError("profile is no longer present in the physical eUICC card")
			}
			if profile.State == "enabled" || (normTarget != "" && normalizeMCPICCID(device.ICCID) == normTarget) {
				return nil, model.DeviceCommand{}, mcpError("profile is already enabled")
			}
			iccid = profile.ICCID
			break
		}
	}
	if !profileFound {
		return nil, model.DeviceCommand{}, mcpError("profile ICCID is not registered for this device")
	}
	command, err := s.store.CreateDeviceCommand(model.CreateDeviceCommandRequest{
		DeviceID: device.ID,
		Type:     "esim_enable_profile",
		Payload:  map[string]interface{}{"iccid": iccid},
	})
	return nil, command, err
}

func (s *Server) refreshDeviceStatus(_ context.Context, _ *mcp.CallToolRequest, input deviceInput) (*mcp.CallToolResult, model.DeviceCommand, error) {
	if !s.activeConfig().AllowWrite {
		return nil, model.DeviceCommand{}, mcpError("MCP write tools are disabled; enable MCP write control in SMS Hub settings or set SMS_HUB_MCP_ALLOW_WRITE=true")
	}
	deviceID := strings.TrimSpace(input.DeviceID)
	if deviceID == "" {
		return nil, model.DeviceCommand{}, mcpError("deviceId is required")
	}
	command, err := s.store.CreateDeviceCommand(model.CreateDeviceCommandRequest{DeviceID: deviceID, Type: "query_status"})
	return nil, command, err
}

func (s *Server) sendUSSD(ctx context.Context, _ *mcp.CallToolRequest, input sendUSSDInput) (*mcp.CallToolResult, model.USSDResponse, error) {
	if !s.activeConfig().AllowWrite {
		return nil, model.USSDResponse{}, mcpError("MCP write tools are disabled; enable MCP write control in SMS Hub settings or set SMS_HUB_MCP_ALLOW_WRITE=true")
	}
	if s.ussd == nil {
		return nil, model.USSDResponse{}, mcpError("USSD controller is not available")
	}
	deviceID := strings.TrimSpace(input.DeviceID)
	code := strings.TrimSpace(input.Code)
	channel := strings.TrimSpace(input.Channel)
	if channel == "" {
		channel = "auto"
	}
	if deviceID == "" || code == "" {
		return nil, model.USSDResponse{}, mcpError("deviceId and code are required")
	}
	res, err := s.ussd.SendUSSD(ctx, model.USSDRequest{
		DeviceID: deviceID,
		ICCID:    strings.TrimSpace(input.ICCID),
		Channel:  channel,
		Code:     code,
	})
	return nil, res, err
}

type mcpError string

func (e mcpError) Error() string { return string(e) }

func normalizeMCPICCID(raw string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "Ff"))
}

func (s *Server) authenticateDynamic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := s.activeConfig().Token
		if token == "" {
			http.NotFound(w, r)
			return
		}
		rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
		provided := ""
		if len(rawAuth) > 7 && strings.EqualFold(rawAuth[:7], "Bearer ") {
			provided = strings.TrimSpace(rawAuth[7:])
		}
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sms-hub-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
