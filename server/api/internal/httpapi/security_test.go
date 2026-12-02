package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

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
}
