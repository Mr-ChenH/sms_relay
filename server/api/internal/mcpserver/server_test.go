package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/store"
)

type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}

func TestDisabledServerReturnsNotFound(t *testing.T) {
	s := newTestStore(t)
	recorder := httptest.NewRecorder()
	New(s, Config{}).Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNotFound)
	}
}

func TestServerRequiresBearerToken(t *testing.T) {
	s := newTestStore(t)
	recorder := httptest.NewRecorder()
	New(s, Config{Token: "secret"}).Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestMCPListsAndCallsReadOnlyTools(t *testing.T) {
	s := newTestStore(t)
	server := httptest.NewServer(New(s, Config{Token: "secret"}).Handler())
	defer server.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "sms-hub-test", Version: "1.0.0"}, nil)
	httpClient := &http.Client{Transport: bearerTransport{base: http.DefaultTransport, token: "secret"}}
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             server.URL,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 11 {
		t.Fatalf("got %d tools, want 11", len(tools.Tools))
	}

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_overview"})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || result.StructuredContent == nil {
		t.Fatalf("unexpected result: %#v", result)
	}
}

func TestSendSMSRequiresWriteOptIn(t *testing.T) {
	s := newTestStore(t)
	server := New(s, Config{Token: "secret"})
	_, _, err := server.sendSMS(context.Background(), nil, sendSMSInput{DeviceID: "device", Phone: "+8613800138000", Body: "test"})
	if err == nil {
		t.Fatal("expected write-disabled error")
	}
}

func TestSendSMSEnabledCreatesTask(t *testing.T) {
	s := newTestStore(t)
	_, err := s.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "terminal-1", Name: "Test terminal"})
	if err != nil {
		t.Fatal(err)
	}
	server := New(s, Config{Token: "secret", AllowWrite: true})
	_, result, err := server.sendSMS(context.Background(), nil, sendSMSInput{DeviceID: "terminal-1", Phone: "+8613800138000", Body: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if result.CommandID == "" || result.Status != "pending" {
		t.Fatalf("unexpected result: %#v", result)
	}
}

func TestSwitchEsimProfileValidatesAndCreatesCommand(t *testing.T) {
	s := newTestStore(t)
	device, err := s.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "terminal-1", Name: "Test terminal"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ReplaceTerminalEsimProfiles(model.TerminalEsimProfilesRequest{
		DeviceID: "terminal-1",
		Profiles: []model.TerminalEsimProfileInput{
			{ICCID: "8901000000000000001", ProfileName: "Current", State: "enabled"},
			{ICCID: "8901000000000000002", ProfileName: "Backup", State: "disabled"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	server := New(s, Config{Token: "secret", AllowWrite: true})
	_, profiles, err := server.listEsimProfiles(context.Background(), nil, deviceInput{DeviceID: device.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles.Profiles) != 2 {
		t.Fatalf("got %d profiles, want 2", len(profiles.Profiles))
	}

	_, _, err = server.switchEsimProfile(context.Background(), nil, switchProfileInput{DeviceID: device.ID, ICCID: "unknown"})
	if err == nil {
		t.Fatal("expected unknown ICCID error")
	}

	_, command, err := server.switchEsimProfile(context.Background(), nil, switchProfileInput{DeviceID: device.ID, ICCID: "8901000000000000002"})
	if err != nil {
		t.Fatal(err)
	}
	if command.Type != "esim_enable_profile" || command.Payload["iccid"] != "8901000000000000002" {
		t.Fatalf("unexpected command: %#v", command)
	}

	_, found, err := server.getCommandStatus(context.Background(), nil, commandStatusInput{CommandID: command.ID})
	if err != nil {
		t.Fatal(err)
	}
	if found.ID != command.ID || found.Status != "pending" {
		t.Fatalf("unexpected command status: %#v", found)
	}
}

func TestSwitchEsimProfileRequiresWriteOptIn(t *testing.T) {
	s := newTestStore(t)
	server := New(s, Config{Token: "secret"})
	_, _, err := server.switchEsimProfile(context.Background(), nil, switchProfileInput{DeviceID: "device", ICCID: "iccid"})
	if err == nil {
		t.Fatal("expected write-disabled error")
	}
}

type stubUSSD struct {
	lastReq model.USSDRequest
}

func (u *stubUSSD) SendUSSD(_ context.Context, req model.USSDRequest) (model.USSDResponse, error) {
	u.lastReq = req
	return model.USSDResponse{DeviceID: req.DeviceID, Channel: req.Channel, Text: "Balance: 12.50 GBP", Closed: true}, nil
}

func TestMCPDynamicConfigHotReloadAndSendUSSD(t *testing.T) {
	s := newTestStore(t)
	ussd := &stubUSSD{}
	current := Config{}
	srv := New(s, Config{
		ConfigProvider: func() Config { return current },
		USSD:           ussd,
	})

	// Disabled initially -> 404
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", rec.Code)
	}

	// Enable token dynamically without rebuilding server -> unauthorized without token
	current = Config{Token: "dyn-token", AllowWrite: false}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}

	// Write tool blocked when AllowWrite=false
	if _, _, err := srv.sendUSSD(context.Background(), nil, sendUSSDInput{DeviceID: "dev-1", Code: "*100#"}); err == nil {
		t.Fatal("expected write-disabled error for send_ussd")
	}

	// Enable AllowWrite dynamically -> send_ussd succeeds immediately
	current.AllowWrite = true
	_, resp, err := srv.sendUSSD(context.Background(), nil, sendUSSDInput{DeviceID: "dev-1", Code: "*100#"})
	if err != nil {
		t.Fatalf("sendUSSD() error = %v", err)
	}
	if resp.Text != "Balance: 12.50 GBP" || ussd.lastReq.Channel != "auto" {
		t.Fatalf("unexpected USSD response/req: %+v / %+v", resp, ussd.lastReq)
	}
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "mcp-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}
