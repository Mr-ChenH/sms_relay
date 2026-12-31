package httpapi

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

func TestStatelessSignedSessionSurvivesRestartResistsBogusLogoutFloodAndPersistsRevocation(t *testing.T) {
	t.Setenv("SMS_HUB_API_ADDR", "0.0.0.0:8080")
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "super-secret-token-2026")

	dbPath := filepath.Join(t.TempDir(), "auth.db")
	st1, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	srv1 := New(st1, notify.NewClient())
	h1 := srv1.Handler()

	loginOnce := func(h http.Handler) *http.Cookie {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/login", bytes.NewBufferString(`{"token":"super-secret-token-2026"}`))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("login status = %d, body = %s", res.Code, res.Body.String())
		}
		for _, c := range res.Result().Cookies() {
			if c.Name == adminSessionCookie && c.Value != "" {
				return c
			}
		}
		t.Fatalf("expected %s cookie after login", adminSessionCookie)
		return nil
	}

	// Browser A stays logged in; Browser B logs out
	cookieA := loginOnce(h1)
	cookieB := loginOnce(h1)

	// Lowercase Bearer scheme is also accepted
	bearerReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/admin/devices", nil)
	bearerReq.Header.Set("Authorization", "bearer super-secret-token-2026")
	bearerRes := httptest.NewRecorder()
	h1.ServeHTTP(bearerRes, bearerReq)
	if bearerRes.Code != http.StatusOK {
		t.Fatalf("expected lowercase bearer header to succeed, got %d", bearerRes.Code)
	}

	// Browser B logs out on srv1
	logoutReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/logout", bytes.NewBufferString(`{}`))
	logoutReq.AddCookie(cookieB)
	logoutRes := httptest.NewRecorder()
	h1.ServeHTTP(logoutRes, logoutReq)
	if logoutRes.Code != http.StatusOK {
		t.Fatalf("logout failed: %d", logoutRes.Code)
	}

	// Flood 1200 unauthenticated logout requests with forged/bogus cookies: must NOT evict cookieB's revocation!
	for i := 0; i < 1200; i++ {
		floodReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/logout", bytes.NewBufferString(`{}`))
		floodReq.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: fmt.Sprintf("v1.forged%d.ffffffff.badhmac", i)})
		floodRes := httptest.NewRecorder()
		h1.ServeHTTP(floodRes, floodReq)
	}

	checkB1 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/admin/devices", nil)
	checkB1.AddCookie(cookieB)
	resB1 := httptest.NewRecorder()
	h1.ServeHTTP(resB1, checkB1)
	if resB1.Code != http.StatusUnauthorized {
		t.Fatalf("expected revoked cookieB to stay 401 after bogus logout flood, got %d", resB1.Code)
	}

	srv1.Close()
	_ = st1.Close()

	// Reopen SQLite and create new server instance #2 (full container restart):
	// cookieA MUST stay authenticated (200), while revoked cookieB MUST stay rejected (401)!
	st2, err := store.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	srv2 := New(st2, notify.NewClient())
	defer srv2.Close()
	h2 := srv2.Handler()

	checkA2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/admin/devices", nil)
	checkA2.AddCookie(cookieA)
	resA2 := httptest.NewRecorder()
	h2.ServeHTTP(resA2, checkA2)
	if resA2.Code != http.StatusOK {
		t.Fatalf("expected active cookieA to survive restart, got %d", resA2.Code)
	}

	checkB2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/admin/devices", nil)
	checkB2.AddCookie(cookieB)
	resB2 := httptest.NewRecorder()
	h2.ServeHTTP(resB2, checkB2)
	if resB2.Code != http.StatusUnauthorized {
		t.Fatalf("expected revoked cookieB to remain 401 across SQLite/container restart, got %d", resB2.Code)
	}

	// Rotating SMS_HUB_ADMIN_TOKEN invalidates cookieA immediately
	t.Setenv("SMS_HUB_ADMIN_TOKEN", "rotated-new-token-9999")
	srv3 := New(st2, notify.NewClient())
	defer srv3.Close()
	h3 := srv3.Handler()

	rotatedReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/admin/devices", nil)
	rotatedReq.AddCookie(cookieA)
	rotatedRes := httptest.NewRecorder()
	h3.ServeHTTP(rotatedRes, rotatedReq)
	if rotatedRes.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after SMS_HUB_ADMIN_TOKEN rotation, got %d", rotatedRes.Code)
	}
}
