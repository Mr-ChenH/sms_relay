package httpapi

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"sms-forwarding/server/api/internal/lpa"
	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
	"sms-forwarding/server/api/internal/webui"
)

type BridgeController interface {
	Bridges() []model.BridgeStatus
	Rescan(ctx context.Context) []model.BridgeStatus
}

type VoWiFiController interface {
	States() []model.VoWiFiStateSnapshot
	UpdateConfig(ctx context.Context, cfg model.VoWiFiConfig) (model.VoWiFiConfig, model.VoWiFiStateSnapshot, error)
	Connect(ctx context.Context, deviceID string) (model.VoWiFiStateSnapshot, error)
	Disconnect(ctx context.Context, deviceID string) (model.VoWiFiStateSnapshot, error)
	Calls(deviceID string) []model.CallRecord
	Dial(ctx context.Context, req model.DialCallRequest) (model.CallRecord, error)
	Answer(ctx context.Context, callID string) (model.CallRecord, error)
	Hangup(ctx context.Context, callID string) (model.CallRecord, error)
	SetMute(callID string, muted bool) (model.CallRecord, error)
	SendDTMF(ctx context.Context, callID, digits string) error
	DeleteCall(callID string) error
	AttachAudio(callID string) (<-chan []byte, func([]byte), func(), error)
	SendUSSD(ctx context.Context, req model.USSDRequest) (model.USSDResponse, error)
}

type Server struct {
	store            *store.Store
	notifier         *notify.Client
	publicBaseURL    string
	serialPortsSpec  string
	adminToken       string
	sessionValue     string
	allowedOrigins   []string
	lpaRunner        *lpa.Runner
	bridges          BridgeController
	vowifi           VoWiFiController
	events          *eventHub
	smsNotifySem    chan struct{}
	bgCtx           context.Context
	bgCancel        context.CancelFunc
}

func parseCommaOrigins(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func New(s *store.Store, notifier *notify.Client, runners ...*lpa.Runner) *Server {
	serialSpec := strings.TrimSpace(os.Getenv("SMS_HUB_SERIAL_PORTS"))
	if serialSpec == "" {
		serialSpec = "auto"
	}
	adminToken := strings.TrimSpace(os.Getenv("SMS_HUB_ADMIN_TOKEN"))
	bgCtx, bgCancel := context.WithCancel(context.Background())

	server := &Server{
		store:            s,
		notifier:         notifier,
		publicBaseURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("SMS_HUB_PUBLIC_BASE_URL")), "/"),
		serialPortsSpec:  serialSpec,
		adminToken:       adminToken,
		sessionValue:     deriveSessionToken(adminToken),
		allowedOrigins:   parseCommaOrigins(os.Getenv("SMS_HUB_CORS_ORIGINS")),
		events:          newEventHub(),
		smsNotifySem:    make(chan struct{}, 8),
		bgCtx:           bgCtx,
		bgCancel:        bgCancel,
	}
	if len(runners) > 0 {
		server.lpaRunner = runners[0]
	}
	s.SetEventHook(server.events.Publish)
	s.SetSMSStoredHook(func(sms model.SMSMessage) {
		server.dispatchSMS(server.bgCtx, sms)
	})
	return server
}

func (s *Server) Close() {
	if s.bgCancel != nil {
		s.bgCancel()
	}
	if s.events != nil {
		s.events.Close()
	}
}

func (s *Server) SetBridgeController(bridges BridgeController) {
	s.bridges = bridges
}

func (s *Server) SetVoWiFiController(vowifi VoWiFiController) {
	s.vowifi = vowifi
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/auth/status", s.authStatus)
	mux.HandleFunc("POST /api/auth/login", s.authLogin)
	mux.HandleFunc("POST /api/auth/logout", s.authLogout)

	mux.HandleFunc("GET /api/ws/events", s.streamEvents)

	mux.HandleFunc("GET /api/admin/dashboard", s.dashboard)
	mux.HandleFunc("GET /api/admin/public-config", s.publicConfig)
	mux.HandleFunc("GET /api/admin/bridges", s.listBridges)
	mux.HandleFunc("POST /api/admin/bridges/rescan", s.rescanBridges)
	mux.HandleFunc("GET /api/admin/devices", s.devices)
	mux.HandleFunc("PUT /api/admin/devices/{id}", s.updateDevice)
	mux.HandleFunc("DELETE /api/admin/devices/{id}", s.deleteDevice)
	mux.HandleFunc("GET /api/admin/sms", s.sms)
	mux.HandleFunc("DELETE /api/admin/sms/{id}", s.deleteSMS)
	mux.HandleFunc("POST /api/admin/outbound-sms", s.sendSMS)
	mux.HandleFunc("GET /api/admin/commands", s.commands)
	mux.HandleFunc("POST /api/admin/commands", s.createCommand)
	mux.HandleFunc("GET /api/admin/notify-providers", s.notifyProviders)
	mux.HandleFunc("GET /api/admin/apprise-services", s.appriseServices)
	mux.HandleFunc("POST /api/admin/apprise-services", s.createAppriseService)
	mux.HandleFunc("PUT /api/admin/apprise-services/{id}", s.updateAppriseService)
	mux.HandleFunc("DELETE /api/admin/apprise-services/{id}", s.deleteAppriseService)
	mux.HandleFunc("POST /api/admin/apprise-services/test", s.testAppriseService)
	mux.HandleFunc("GET /api/admin/apprise-targets", s.appriseTargets)
	mux.HandleFunc("POST /api/admin/apprise-targets", s.createAppriseTarget)
	mux.HandleFunc("PUT /api/admin/apprise-targets/{id}", s.updateAppriseTarget)
	mux.HandleFunc("DELETE /api/admin/apprise-targets/{id}", s.deleteAppriseTarget)
	mux.HandleFunc("POST /api/admin/notify-test", s.notifyTest)
	mux.HandleFunc("GET /api/admin/mcp-settings", s.mcpSettings)
	mux.HandleFunc("PUT /api/admin/mcp-settings", s.updateMCPSettings)
	mux.HandleFunc("GET /api/admin/routing-rules", s.rules)
	mux.HandleFunc("POST /api/admin/routing-rules", s.createRule)
	mux.HandleFunc("PUT /api/admin/routing-rules/{id}", s.updateRule)
	mux.HandleFunc("DELETE /api/admin/routing-rules/{id}", s.deleteRule)
	mux.HandleFunc("GET /api/admin/esim/profiles", s.esimProfiles)
	mux.HandleFunc("PUT /api/admin/esim/profiles/{id}", s.updateEsimProfile)
	mux.HandleFunc("GET /api/admin/esim/capabilities", s.esimCapabilities)
	mux.HandleFunc("GET /api/admin/esim/tasks", s.esimTasks)
	mux.HandleFunc("POST /api/admin/esim/tasks", s.createEsimTask)
	mux.HandleFunc("GET /api/admin/esim/subscriptions", s.esimSubscriptions)
	mux.HandleFunc("POST /api/admin/esim/subscriptions", s.createEsimSubscription)
	mux.HandleFunc("PUT /api/admin/esim/subscriptions/{id}", s.updateEsimSubscription)
	mux.HandleFunc("DELETE /api/admin/esim/subscriptions/{id}", s.deleteEsimSubscription)
	mux.HandleFunc("GET /api/admin/logs", s.logs)
	mux.HandleFunc("DELETE /api/admin/logs", s.clearLogs)
	mux.HandleFunc("GET /api/admin/audit", s.audit)
	mux.HandleFunc("GET /api/admin/backup/summary", s.backupSummary)
	mux.HandleFunc("GET /api/admin/backup/export", s.exportBackupJSON)
	mux.HandleFunc("GET /api/admin/backup/sqlite", s.exportBackupSQLite)
	mux.HandleFunc("POST /api/admin/backup/import", s.importBackupJSON)

	mux.HandleFunc("GET /api/admin/vowifi", s.vowifiOverview)
	mux.HandleFunc("PUT /api/admin/vowifi/{deviceId}", s.updateVoWiFiConfig)
	mux.HandleFunc("POST /api/admin/vowifi/{deviceId}/connect", s.connectVoWiFi)
	mux.HandleFunc("POST /api/admin/vowifi/{deviceId}/disconnect", s.disconnectVoWiFi)
	mux.HandleFunc("GET /api/admin/calls", s.listCalls)
	mux.HandleFunc("POST /api/admin/calls/dial", s.dialCall)
	mux.HandleFunc("POST /api/admin/calls/{id}/answer", s.answerCall)
	mux.HandleFunc("POST /api/admin/calls/{id}/hangup", s.hangupCall)
	mux.HandleFunc("POST /api/admin/calls/{id}/dtmf", s.sendCallDTMF)
	mux.HandleFunc("POST /api/admin/calls/{id}/mute", s.muteCall)
	mux.HandleFunc("DELETE /api/admin/calls/{id}", s.deleteCall)
	mux.HandleFunc("GET /api/admin/calls/audio", s.streamCallAudio)
	mux.HandleFunc("POST /api/admin/ussd", s.sendUSSD)

	var webCandidates []string
	if webDir := strings.TrimSpace(os.Getenv("SMS_HUB_WEB_DIR")); webDir != "" {
		webCandidates = append(webCandidates, webDir)
	} else {
		webCandidates = append(webCandidates,
			filepath.Join("..", "web", "dist"),
			filepath.Join("web", "dist"),
			filepath.Join("server", "web", "dist"),
			"/app/web",
		)
	}
	for _, candidate := range webCandidates {
		if webHandler, ok := webui.Handler(candidate); ok {
			log.Printf("serving web console from %s", candidate)
			mux.Handle("/", webHandler)
			break
		}
	}

	return s.securityMiddleware(mux)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func inferredBaseURL(r *http.Request) string {
	hostPort := requestHostPort(r)
	if _, _, err := net.SplitHostPort(hostPort); err != nil && strings.Count(hostPort, ":") == 0 {
		hostPort += ":8080"
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + hostPort
}

func requestHostPort(r *http.Request) string {
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	if strings.Contains(host, ",") {
		host = strings.TrimSpace(strings.Split(host, ",")[0])
	}
	return strings.TrimSpace(host)
}
