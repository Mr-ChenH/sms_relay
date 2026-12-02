package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

const (
	adminMaxJSONBodyBytes = 1 << 20
	adminSessionCookie    = "smshub_session"
)

func deriveSessionToken(adminToken string) string {
	if adminToken == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte("smshub-admin-cookie-v1"))
	mac.Write([]byte(adminToken))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if s.adminToken == "" {
		return true
	}
	if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
		if after, ok := strings.CutPrefix(authHeader, "Bearer "); ok {
			candidate := strings.TrimSpace(after)
			if subtle.ConstantTimeCompare([]byte(candidate), []byte(s.adminToken)) == 1 {
				return true
			}
		}
	}
	if c, err := r.Cookie(adminSessionCookie); err == nil && c.Value != "" {
		if subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.sessionValue)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data: map[string]bool{
			"authRequired":  s.adminToken != "",
			"authenticated": s.isAuthenticated(r),
		},
	})
}

func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	if s.adminToken == "" {
		writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]bool{"authenticated": true}})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Token)), []byte(s.adminToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, model.APIResponse{Success: false, Error: "管理访问令牌错误"})
		return
	}
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    s.sessionValue,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   30 * 24 * 3600,
	})
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]bool{"authenticated": true}})
}

func (s *Server) authLogout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]bool{"authenticated": false}})
}

func (s *Server) isRequestOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, requestHostPort(r)) || strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if s.publicBaseURL != "" {
		if pub, pubErr := url.Parse(s.publicBaseURL); pubErr == nil && strings.EqualFold(u.Host, pub.Host) {
			return true
		}
	}
	for _, allowed := range s.allowedOrigins {
		if allowed == "*" || strings.EqualFold(allowed, origin) {
			return true
		}
	}
	return false
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		originAllowed := s.isRequestOriginAllowed(r)
		if origin != "" && originAllowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			if origin != "" && !originAllowed {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		isAdminAPI := strings.HasPrefix(r.URL.Path, "/api/admin/") || strings.HasPrefix(r.URL.Path, "/api/ws/")
		if isAdminAPI {
			// Block cross-site state mutations & reads from untrusted browser Origins even without token auth
			if origin != "" && !originAllowed {
				writeJSON(w, http.StatusForbidden, model.APIResponse{Success: false, Error: "cross-origin request blocked"})
				return
			}
			if !s.isAuthenticated(r) {
				writeJSON(w, http.StatusUnauthorized, model.APIResponse{Success: false, Error: "unauthorized: admin token required"})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, out interface{}) bool {
	r.Body = http.MaxBytesReader(w, r.Body, adminMaxJSONBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "invalid or oversized JSON body"})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value model.APIResponse) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeStoreError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	msg := err.Error()
	switch {
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
		msg = strings.TrimPrefix(msg, "not found: ")
	case errors.Is(err, store.ErrConflict):
		status = http.StatusConflict
		msg = strings.TrimPrefix(msg, "conflict: ")
	case errors.Is(err, store.ErrValidation):
		status = http.StatusBadRequest
		msg = strings.TrimPrefix(msg, "validation error: ")
	}
	writeJSON(w, status, model.APIResponse{Success: false, Error: msg})
}

func (s *Server) redactAppriseService(svc model.AppriseService) model.AppriseService {
	if len(svc.Config) > 0 {
		copied := make(map[string]string, len(svc.Config))
		for k, v := range svc.Config {
			copied[k] = v
		}
		svc.Config = copied
	}
	hasSecrets := make(map[string]bool)
	if provider, ok := s.notifier.Provider(svc.Type); ok {
		for _, key := range notify.SecretKeys(provider.Spec().ServiceFields) {
			if strings.TrimSpace(svc.Config[key]) != "" {
				hasSecrets[key] = true
				delete(svc.Config, key)
			}
		}
	}
	if svc.HermesWebhookSecret != "" || hasSecrets["secret"] {
		svc.HasHermesWebhookSecret = true
		hasSecrets["secret"] = true
		svc.HermesWebhookSecret = ""
	}
	if len(hasSecrets) > 0 {
		svc.HasSecrets = hasSecrets
	}
	return svc
}

func (s *Server) redactAppriseServices(items []model.AppriseService) []model.AppriseService {
	out := make([]model.AppriseService, len(items))
	for i, item := range items {
		out[i] = s.redactAppriseService(item)
	}
	return out
}

func (s *Server) redactAppriseTarget(target model.AppriseTarget) model.AppriseTarget {
	if len(target.Config) > 0 {
		copied := make(map[string]string, len(target.Config))
		for k, v := range target.Config {
			copied[k] = v
		}
		target.Config = copied
	}
	if svc, ok := s.store.FindAppriseService(target.ServiceID); ok {
		if provider, ok := s.notifier.Provider(svc.Type); ok {
			hasSecrets := make(map[string]bool)
			for _, key := range notify.SecretKeys(provider.Spec().TargetFields) {
				if strings.TrimSpace(target.Config[key]) != "" {
					hasSecrets[key] = true
					delete(target.Config, key)
				}
			}
			if len(hasSecrets) > 0 {
				target.HasSecrets = hasSecrets
			}
		}
	}
	return target
}

func (s *Server) redactAppriseTargets(items []model.AppriseTarget) []model.AppriseTarget {
	out := make([]model.AppriseTarget, len(items))
	for i, item := range items {
		out[i] = s.redactAppriseTarget(item)
	}
	return out
}
