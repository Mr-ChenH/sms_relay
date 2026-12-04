package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

func TestSecurityBlocksCrossOriginAndRedactsSecrets(t *testing.T) {
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = st.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type:    "hermes",
		Name:    "Hermes Agent",
		BaseURL: "http://hermes.local:8644",
		Config:  map[string]string{"secret": "top-secret-webhook-key"},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	// 1. Cross-origin browser request from evil.example must be blocked with 403 and no wildcard CORS header
	crossReq := httptest.NewRequest(http.MethodGet, "http://localhost:8080/api/admin/sms", nil)
	crossReq.Header.Set("Origin", "https://evil.example")
	crossRes := httptest.NewRecorder()
	handler.ServeHTTP(crossRes, crossReq)
	if crossRes.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted cross-origin admin read, got %d", crossRes.Code)
	}
	if gotCORS := crossRes.Header().Get("Access-Control-Allow-Origin"); gotCORS != "" {
		t.Fatalf("unexpected CORS header for evil origin: %q", gotCORS)
	}

	// 2. Same-origin request succeeds and redacts provider password fields generically
	sameReq := httptest.NewRequest(http.MethodGet, "http://localhost:8080/api/admin/apprise-services", nil)
	sameReq.Header.Set("Origin", "http://localhost:8080")
	sameRes := httptest.NewRecorder()
	handler.ServeHTTP(sameRes, sameReq)
	if sameRes.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin request, got %d", sameRes.Code)
	}
	if strings.Contains(sameRes.Body.String(), "top-secret-webhook-key") {
		t.Fatalf("plaintext webhook secret leaked in response: %s", sameRes.Body.String())
	}
	if !strings.Contains(sameRes.Body.String(), `"hasSecrets":{"secret":true}`) {
		t.Fatalf("expected hasSecrets.secret=true in response: %s", sameRes.Body.String())
	}

	// 3. Provider metadata endpoint advertises registered providers
	provReq := httptest.NewRequest(http.MethodGet, "http://localhost:8080/api/admin/notify-providers", nil)
	provRes := httptest.NewRecorder()
	handler.ServeHTTP(provRes, provReq)
	if provRes.Code != http.StatusOK || !strings.Contains(provRes.Body.String(), `"type":"hermes"`) {
		t.Fatalf("notify-providers response = %d %s", provRes.Code, provRes.Body.String())
	}
}

func TestAdminTokenCookieAndBearerAuth(t *testing.T) {
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "my-super-admin-token")
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	// Unauthenticated request -> 401
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil)
	unauthRes := httptest.NewRecorder()
	handler.ServeHTTP(unauthRes, unauthReq)
	if unauthRes.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRes.Code)
	}

	// Login exchanges token for HttpOnly session cookie
	loginBody, _ := json.Marshal(map[string]string{"token": "my-super-admin-token"})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	loginRes := httptest.NewRecorder()
	handler.ServeHTTP(loginRes, loginReq)
	if loginRes.Code != http.StatusOK {
		t.Fatalf("expected 200 on login, got %d: %s", loginRes.Code, loginRes.Body.String())
	}
	cookies := loginRes.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie after login")
	}

	// Cookie-authenticated request -> 200
	authedReq := httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil)
	authedReq.AddCookie(cookies[0])
	authedRes := httptest.NewRecorder()
	handler.ServeHTTP(authedRes, authedReq)
	if authedRes.Code != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", authedRes.Code)
	}

	// Cross-origin logout CSRF must be blocked with 403
	evilLogoutReq := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/auth/logout", nil)
	evilLogoutReq.Header.Set("Origin", "https://evil.example")
	evilLogoutReq.AddCookie(cookies[0])
	evilLogoutRes := httptest.NewRecorder()
	handler.ServeHTTP(evilLogoutRes, evilLogoutReq)
	if evilLogoutRes.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin logout, got %d", evilLogoutRes.Code)
	}

	// Same-origin logout revokes the session cookie server-side
	logoutReq := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/auth/logout", nil)
	logoutReq.Header.Set("Origin", "http://localhost:8080")
	logoutReq.AddCookie(cookies[0])
	logoutRes := httptest.NewRecorder()
	handler.ServeHTTP(logoutRes, logoutReq)
	if logoutRes.Code != http.StatusOK {
		t.Fatalf("expected 200 on logout, got %d", logoutRes.Code)
	}

	// Reusing revoked cookie must now return 401
	revokedReq := httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil)
	revokedReq.AddCookie(cookies[0])
	revokedRes := httptest.NewRecorder()
	handler.ServeHTTP(revokedRes, revokedReq)
	if revokedRes.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with revoked session cookie, got %d", revokedRes.Code)
	}
}

func TestWildcardCORSDoesNotAllowCredentialsAndRedactsVoWiFiProxyPassword(t *testing.T) {
	t.Setenv("SMS_HUB_CORS_ORIGINS", "*")
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "cors.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dev, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID: dev.ID,
		Enabled:  true,
		ProxyURL: "socks5://alice:super-secret-pass@proxy.example:1080",
	}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "http://localhost:8080/api/admin/vowifi", nil)
	req.Header.Set("Origin", "https://external.example")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", res.Code)
	}
	if got := res.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("ACAO = %q, want *", got)
	}
	if got := res.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("wildcard CORS must not emit Access-Control-Allow-Credentials, got %q", got)
	}
	if strings.Contains(res.Body.String(), "super-secret-pass") {
		t.Fatalf("plaintext SOCKS5 proxy password leaked: %s", res.Body.String())
	}
	if !strings.Contains(res.Body.String(), `"hasProxyPassword":true`) {
		t.Fatalf("expected hasProxyPassword=true in response: %s", res.Body.String())
	}

	// Saving masked placeholder back must preserve stored password
	if _, err := st.UpsertVoWiFiConfig(model.VoWiFiConfig{
		DeviceID: dev.ID,
		Enabled:  true,
		ProxyURL: "socks5://alice:***@proxy.example:1080",
	}); err != nil {
		t.Fatal(err)
	}
	stored, ok := st.FindVoWiFiConfig(dev.ID)
	if !ok || !strings.Contains(stored.ProxyURL, "super-secret-pass") {
		t.Fatalf("expected stored proxy password to be preserved, got %+v", stored)
	}
}

func TestLoginRateLimiting(t *testing.T) {
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "correct-secret-token")
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "ratelimit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	badBody, _ := json.Marshal(map[string]string{"token": "wrong"})
	for i := 0; i < maxLoginFailures; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(badBody))
		req.RemoteAddr = "203.0.113.5:54321"
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, res.Code)
		}
	}

	blockedReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(badBody))
	blockedReq.RemoteAddr = "203.0.113.5:54321"
	blockedRes := httptest.NewRecorder()
	handler.ServeHTTP(blockedRes, blockedReq)
	if blockedRes.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after rate limit exceeded, got %d", blockedRes.Code)
	}
}

func TestExposedBindWithoutAdminTokenBlocksAdminAPI(t *testing.T) {
	t.Setenv("SMS_HUB_BIND_ADDR", "0.0.0.0")
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "")
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "exposed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when exposed on 0.0.0.0 without admin token, got %d: %s", res.Code, res.Body.String())
	}

	statusReq := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	statusRes := httptest.NewRecorder()
	handler.ServeHTTP(statusRes, statusReq)
	if statusRes.Code != http.StatusOK || !strings.Contains(statusRes.Body.String(), `"tokenMissing":true`) {
		t.Fatalf("expected tokenMissing=true in auth status, got %d %s", statusRes.Code, statusRes.Body.String())
	}
}

type recordingProvider struct {
	mu      sync.Mutex
	sentFor map[string]int
}

func (p *recordingProvider) Spec() notify.ProviderSpec {
	return notify.ProviderSpec{Type: "hermes", Name: "Test Recorder", BaseURLLabel: "URL"}
}
func (p *recordingProvider) ValidateService(string, map[string]string) error             { return nil }
func (p *recordingProvider) ValidateTarget(map[string]string) error                      { return nil }
func (p *recordingProvider) FormatTargetSummary(name string, _ map[string]string) string { return name }
func (p *recordingProvider) Check(context.Context, *http.Client, string, map[string]string) notify.Result {
	return notify.Result{OK: true, StatusCode: 200, Message: "ok"}
}
func (p *recordingProvider) Send(_ context.Context, _ *http.Client, _ string, _ time.Duration, _, targetCfg map[string]string, _ notify.Message) notify.Result {
	p.mu.Lock()
	if p.sentFor == nil {
		p.sentFor = make(map[string]int)
	}
	p.sentFor[targetCfg["route"]]++
	p.mu.Unlock()
	return notify.Result{OK: true, StatusCode: 200, Message: "delivered"}
}

func TestPendingSMSDeliveryResumesAfterRestartWithoutDuplicatingSucceededTarget(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "resume.db")
	st1, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st1.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	svc, err := st1.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "Recorder", BaseURL: "http://recorder.local:8644", Enabled: true,
	})
	if err != nil {
		_ = st1.Close()
		t.Fatal(err)
	}
	tgt1, err := st1.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 1", Config: map[string]string{"route": "t1"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt2, err := st1.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 2", Config: map[string]string{"route": "t2"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Register a no-op hook simulating process crash before dispatch finishes
	st1.SetSMSStoredHook(func(model.SMSMessage) {})
	msg, inserted, err := st1.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "resume-msg-1", Sender: "10086", Body: "Code 123456", Timestamp: time.Now(),
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}
	// Simulate target 1 already succeeded before the process crashed, while target 2 stayed pending
	if err := st1.RecordSMSDeliveryResult(msg.ID, tgt1.ID, "success", ""); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Restart: reopen SQLite store and start a new httpapi.Server
	st2, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	rec := &recordingProvider{}
	notifier := notify.NewClient()
	notifier.Register(rec)
	srv := New(st2, notifier)
	defer srv.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items := st2.SMS("", 1, 10).Items
		if len(items) == 1 && items[0].DeliveryStatus == "success" && strings.Contains(items[0].DeliverySummary, "2/2") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	rec.mu.Lock()
	gotT1 := rec.sentFor["t1"]
	gotT2 := rec.sentFor["t2"]
	rec.mu.Unlock()
	if gotT1 != 0 || gotT2 != 1 {
		t.Fatalf("unexpected delivery counts after restart: t1=%d (want 0), t2=%d (want 1)", gotT1, gotT2)
	}
	items := st2.SMS("", 1, 10).Items
	if len(items) != 1 || items[0].DeliveryStatus != "success" || !strings.Contains(items[0].DeliverySummary, "2/2") {
		t.Fatalf("unexpected final SMS delivery state after resume: %+v (tgt2=%s)", items, tgt2.ID)
	}
}

func TestExposedAPIAddrWithoutAdminTokenBlocksAdminAPI(t *testing.T) {
	t.Setenv("SMS_HUB_API_ADDR", ":8080")
	t.Setenv("SMS_HUB_BIND_ADDR", "")
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "")
	t.Setenv("SMS_HUB_PUBLIC_BASE_URL", "")
	t.Setenv("SMS_HUB_ALLOW_INSECURE_NO_AUTH", "")

	cfg := ResolveBindConfig()
	if cfg.ListenAddr != ":8080" || !cfg.Exposed {
		t.Fatalf("expected ResolveBindConfig to mark :8080 as exposed, got %+v", cfg)
	}

	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "apiaddr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when SMS_HUB_API_ADDR=:8080 without admin token, got %d: %s", res.Code, res.Body.String())
	}
}

type blockingCancelProvider struct {
	started chan struct{}
}

func (p *blockingCancelProvider) Spec() notify.ProviderSpec {
	return notify.ProviderSpec{Type: "hermes", Name: "Blocking Provider", BaseURLLabel: "URL"}
}
func (p *blockingCancelProvider) ValidateService(string, map[string]string) error { return nil }
func (p *blockingCancelProvider) ValidateTarget(map[string]string) error          { return nil }
func (p *blockingCancelProvider) FormatTargetSummary(name string, _ map[string]string) string {
	return name
}
func (p *blockingCancelProvider) Check(context.Context, *http.Client, string, map[string]string) notify.Result {
	return notify.Result{OK: true, StatusCode: 200, Message: "ok"}
}
func (p *blockingCancelProvider) Send(ctx context.Context, _ *http.Client, _ string, _ time.Duration, _, _ map[string]string, _ notify.Message) notify.Result {
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return notify.Result{OK: false, Message: ctx.Err().Error()}
}

func TestGracefulShutdownPreservesPendingDeliveryAndResumesOnRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shutdown-resume.db")
	st1, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st1.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	svc, err := st1.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "ShutdownSvc", BaseURL: "http://recorder.local:8644", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st1.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 1", Config: map[string]string{"route": "t1"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	blocker := &blockingCancelProvider{started: make(chan struct{}, 1)}
	n1 := notify.NewClient()
	n1.Register(blocker)
	srv1 := New(st1, n1)

	msg, inserted, err := st1.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "shutdown-msg-1", Sender: "10086", Body: "Shutdown OTP 654321", Timestamp: time.Now(),
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}

	select {
	case <-blocker.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight delivery to start")
	}

	// Simulate graceful shutdown canceling the in-flight HTTP request
	srv1.Close()

	tasksAfterShutdown := st1.SMSDeliveryTasks(msg.ID)
	if len(tasksAfterShutdown) != 1 || tasksAfterShutdown[0].Status != "pending" {
		t.Fatalf("expected task to remain pending after shutdown cancel, got %+v", tasksAfterShutdown)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Restart server with healthy provider -> interrupted task MUST be delivered automatically
	st2, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	rec := &recordingProvider{}
	n2 := notify.NewClient()
	n2.Register(rec)
	srv2 := New(st2, n2)
	defer srv2.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items := st2.SMS("", 1, 10).Items
		if len(items) == 1 && items[0].DeliveryStatus == "success" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	rec.mu.Lock()
	delivered := rec.sentFor["t1"]
	rec.mu.Unlock()
	if delivered != 1 {
		t.Fatalf("expected interrupted task to be resumed and delivered once after restart, got %d", delivered)
	}
}

func TestNonLoopbackListenAddrRequiresAdminTokenEvenWithLoopbackBindEnv(t *testing.T) {
	t.Setenv("SMS_HUB_API_ADDR", ":8080")
	t.Setenv("SMS_HUB_BIND_ADDR", "127.0.0.1")
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "")
	t.Setenv("SMS_HUB_PUBLIC_BASE_URL", "")
	t.Setenv("SMS_HUB_ALLOW_INSECURE_NO_AUTH", "")

	cfg := ResolveBindConfig()
	if !cfg.Exposed {
		t.Fatalf("expected :8080 listen address to be treated as exposed even when SMS_HUB_BIND_ADDR=127.0.0.1, got %+v", cfg)
	}

	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "container-exposed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/admin/dashboard", nil)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when listening on :8080 without admin token, got %d: %s", res.Code, res.Body.String())
	}
}

func TestStartupReconcilesRetryingSMSWhenAllDeliveryTasksAlreadySucceeded(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reconcile.db")
	st1, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st1.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	svc, err := st1.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type: "hermes", Name: "ReconcileSvc", BaseURL: "http://recorder.local:8644", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt1, err := st1.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 1", Config: map[string]string{"route": "t1"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt2, err := st1.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: svc.ID, Name: "Target 2", Config: map[string]string{"route": "t2"}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Store SMS WITHOUT registering onSMSStored hook first -> delivery tasks must still be created!
	msg, inserted, err := st1.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-1", TerminalMessageID: "reconcile-msg-1", Sender: "10086", Body: "OTP 778899", Timestamp: time.Now(),
	})
	if err != nil || !inserted {
		t.Fatalf("StoreTerminalSMS failed: inserted=%v err=%v", inserted, err)
	}
	if msg.DeliveryStatus != "retrying" {
		t.Fatalf("expected initial deliveryStatus=retrying even before hook registration, got %q", msg.DeliveryStatus)
	}
	// Mark BOTH delivery targets as succeeded while leaving sms_messages.delivery_status = "retrying"
	if err := st1.RecordSMSDeliveryResult(msg.ID, tgt1.ID, "success", ""); err != nil {
		t.Fatal(err)
	}
	if err := st1.RecordSMSDeliveryResult(msg.ID, tgt2.ID, "success", ""); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen and start server: must NOT re-send to either target, yet must reconcile SMS to "success" (2/2)
	st2, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	rec := &recordingProvider{}
	n := notify.NewClient()
	n.Register(rec)
	srv := New(st2, n)
	defer srv.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items := st2.SMS("", 1, 10).Items
		if len(items) == 1 && items[0].DeliveryStatus == "success" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	rec.mu.Lock()
	gotT1 := rec.sentFor["t1"]
	gotT2 := rec.sentFor["t2"]
	rec.mu.Unlock()
	if gotT1 != 0 || gotT2 != 0 {
		t.Fatalf("expected zero duplicate sends on startup status reconciliation, got t1=%d t2=%d", gotT1, gotT2)
	}
	items := st2.SMS("", 1, 10).Items
	if len(items) != 1 || items[0].DeliveryStatus != "success" || !strings.Contains(items[0].DeliverySummary, "2/2") {
		t.Fatalf("expected SMS status reconciled to success (2/2), got %+v", items)
	}
}

func TestDeleteMissingEsimProfileEndpoint(t *testing.T) {
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "esim-http-del.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-1", Name: "Slot 1"}); err != nil {
		t.Fatal(err)
	}
	profiles, err := st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: "slot-1",
		Profiles: []model.TerminalEsimProfileInput{{ICCID: "8901000000000000088", State: "disabled"}},
	})
	if err != nil || len(profiles) != 1 {
		t.Fatalf("seed profile failed: %+v %v", profiles, err)
	}
	profileID := profiles[0].ID

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	// In-card profile -> 400 Bad Request
	req1 := httptest.NewRequest(http.MethodDelete, "/api/admin/esim/profiles/"+profileID, nil)
	res1 := httptest.NewRecorder()
	handler.ServeHTTP(res1, req1)
	if res1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when deleting available profile, got %d: %s", res1.Code, res1.Body.String())
	}

	// Mark missing via sync -> 200 OK
	if _, err := st.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{DeviceID: "slot-1"}); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodDelete, "/api/admin/esim/profiles/"+profileID, nil)
	res2 := httptest.NewRecorder()
	handler.ServeHTTP(res2, req2)
	if res2.Code != http.StatusOK {
		t.Fatalf("expected 200 when deleting missing profile, got %d: %s", res2.Code, res2.Body.String())
	}
	if len(st.EsimProfiles()) != 0 {
		t.Fatalf("expected 0 remaining profiles, got %+v", st.EsimProfiles())
	}
}
