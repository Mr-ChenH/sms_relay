package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

func TestInferredBaseURLPreservesRequestPort(t *testing.T) {
	req := httptest.NewRequest("GET", "http://192.0.2.10:18082/api/admin/public-config", nil)
	if got := inferredBaseURL(req); got != "http://192.0.2.10:18082" {
		t.Fatalf("inferredBaseURL() = %q", got)
	}
}

func TestInferredBaseURLUsesForwardedHostAndProtoOnlyWhenTrusted(t *testing.T) {
	req := httptest.NewRequest("GET", "http://127.0.0.1:8080/api/admin/public-config", nil)
	req.Header.Set("X-Forwarded-Host", "sms.example.test:8443")
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := inferredBaseURLFor(req, false); got != "http://127.0.0.1:8080" {
		t.Fatalf("untrusted inferredBaseURLFor() = %q, want http://127.0.0.1:8080", got)
	}
	if got := inferredBaseURLFor(req, true); got != "https://sms.example.test:8443" {
		t.Fatalf("trusted inferredBaseURLFor() = %q, want https://sms.example.test:8443", got)
	}
}

func TestInferredBaseURLDefaultsTo8080WithoutPort(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.test/api/admin/public-config", nil)
	req.Host = "example.test"
	if got := inferredBaseURL(req); got != "http://example.test:8080" {
		t.Fatalf("inferredBaseURL() = %q", got)
	}
}

func TestEndpointsExposeServerClockAndTimezone(t *testing.T) {
	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })
	loc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = loc

	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "clock.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	for _, path := range []string{"/api/health", "/api/auth/status", "/api/admin/public-config", "/api/admin/dashboard"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", path, res.Code, res.Body.String())
		}
		var body struct {
			Success bool `json:"success"`
			Data    struct {
				ServerTime string `json:"serverTime"`
				Timezone   string `json:"timezone"`
				UTCOffset  string `json:"utcOffset"`
			} `json:"data"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s unmarshal failed: %v", path, err)
		}
		if !body.Success {
			t.Fatalf("%s expected success=true", path)
		}
		if body.Data.Timezone != "Asia/Tokyo" {
			t.Fatalf("%s timezone = %q, want Asia/Tokyo", path, body.Data.Timezone)
		}
		if body.Data.UTCOffset != "UTC+09:00" {
			t.Fatalf("%s utcOffset = %q, want UTC+09:00", path, body.Data.UTCOffset)
		}
		if parsed, err := time.Parse(time.RFC3339Nano, body.Data.ServerTime); err != nil || parsed.IsZero() {
			t.Fatalf("%s invalid serverTime %q: %v", path, body.Data.ServerTime, err)
		}
	}
}

func TestDashboardFiltersByScopedDeviceID(t *testing.T) {
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "dash-scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dev1, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-a", Name: "Slot A"})
	if err != nil {
		t.Fatal(err)
	}
	dev2, err := st.RegisterTerminal(model.TerminalRegisterRequest{DeviceID: "slot-b", Name: "Slot B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-a", TerminalMessageID: "m1", Sender: "10086", Body: "Hello A", Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-b", TerminalMessageID: "m2", Sender: "10010", Body: "Hello B1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.StoreTerminalSMS(model.TerminalSMSRequest{
		DeviceID: "slot-b", TerminalMessageID: "m3", Sender: "10010", Body: "Hello B2", Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, notify.NewClient())
	defer srv.Close()
	handler := srv.Handler()

	checkScope := func(query string, wantToday int) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/admin/dashboard"+query, nil)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("GET /api/admin/dashboard%s = %d", query, res.Code)
		}
		var body struct {
			Data model.Dashboard `json:"data"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.TodaySMS != wantToday || len(body.Data.RecentSMS) != wantToday {
			t.Fatalf("dashboard%s todaySms=%d recent=%d, want %d", query, body.Data.TodaySMS, len(body.Data.RecentSMS), wantToday)
		}
	}

	checkScope("", 3)
	checkScope("?deviceId="+dev1.ID, 1)
	checkScope("?deviceId="+dev2.ID, 2)
}
