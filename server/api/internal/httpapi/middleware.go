package httpapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

const (
	adminMaxJSONBodyBytes = 1 << 20
	adminSessionCookie    = "smshub_session"
	adminSessionTTL       = 30 * 24 * time.Hour
	maxActiveSessions     = 128
	loginFailureWindow    = time.Minute
	maxLoginFailures      = 10
	maxTrackedLoginIPs    = 1024
)

func generateSessionToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (s *Server) signStatelessSessionPayload(payload string) string {
	mac := hmac.New(sha256.New, []byte(s.adminToken))
	_, _ = mac.Write([]byte("smshub-admin-session-v1:"))
	_, _ = mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) issueSessionToken() (string, error) {
	now := time.Now()
	if s.adminToken != "" {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", err
		}
		expUnix := now.Add(adminSessionTTL).Unix()
		payload := "v1." + hex.EncodeToString(nonce[:]) + "." + strconv.FormatInt(expUnix, 16)
		return payload + "." + s.signStatelessSessionPayload(payload), nil
	}

	tok, err := generateSessionToken()
	if err != nil {
		return "", err
	}
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[string]time.Time)
	}
	for k, exp := range s.sessions {
		if now.After(exp) {
			delete(s.sessions, k)
		}
	}
	if len(s.sessions) >= maxActiveSessions {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range s.sessions {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(s.sessions, oldestKey)
		}
	}
	s.sessions[tok] = now.Add(adminSessionTTL)
	return tok, nil
}

func (s *Server) parseAndVerifyStatelessToken(candidate string, now time.Time) (nonce string, expUnix int64, ok bool) {
	if s.adminToken == "" || !strings.HasPrefix(candidate, "v1.") {
		return "", 0, false
	}
	parts := strings.Split(candidate, ".")
	if len(parts) != 4 || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return "", 0, false
	}
	exp, err := strconv.ParseInt(parts[2], 16, 64)
	if err != nil || now.Unix() >= exp {
		return "", 0, false
	}
	payload := parts[0] + "." + parts[1] + "." + parts[2]
	expectedSig := s.signStatelessSessionPayload(payload)
	if subtle.ConstantTimeCompare([]byte(parts[3]), []byte(expectedSig)) != 1 {
		return "", 0, false
	}
	return parts[1], exp, true
}

func (s *Server) isValidSessionToken(candidate string) bool {
	if candidate == "" {
		return false
	}
	now := time.Now()
	s.sessionsMu.Lock()
	for k, exp := range s.revokedSessions {
		if now.After(exp) {
			delete(s.revokedSessions, k)
		}
	}
	if _, revoked := s.revokedSessions[candidate]; revoked {
		s.sessionsMu.Unlock()
		return false
	}
	for tok, exp := range s.sessions {
		if now.After(exp) {
			delete(s.sessions, tok)
			continue
		}
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(tok)) == 1 {
			s.sessionsMu.Unlock()
			return true
		}
	}
	s.sessionsMu.Unlock()

	nonce, _, ok := s.parseAndVerifyStatelessToken(candidate, now)
	if !ok {
		return false
	}
	if s.store != nil && s.store.IsAdminSessionNonceRevoked(nonce, now.Unix()) {
		return false
	}
	return true
}

func (s *Server) revokeSessionToken(candidate string) {
	if candidate == "" {
		return
	}
	now := time.Now()
	nonce, expUnix, validStateless := s.parseAndVerifyStatelessToken(candidate, now)

	s.sessionsMu.Lock()
	_, hadInMemory := s.sessions[candidate]
	delete(s.sessions, candidate)
	if validStateless || hadInMemory {
		if s.revokedSessions == nil {
			s.revokedSessions = make(map[string]time.Time)
		}
		for k, exp := range s.revokedSessions {
			if now.After(exp) {
				delete(s.revokedSessions, k)
			}
		}
		if len(s.revokedSessions) >= 1024 {
			var oldestKey string
			var oldestExp time.Time
			for k, exp := range s.revokedSessions {
				if oldestKey == "" || exp.Before(oldestExp) {
					oldestKey = k
					oldestExp = exp
				}
			}
			if oldestKey != "" {
				delete(s.revokedSessions, oldestKey)
			}
		}
		expTime := now.Add(adminSessionTTL)
		if validStateless {
			expTime = time.Unix(expUnix, 0)
		}
		s.revokedSessions[candidate] = expTime
	}
	s.sessionsMu.Unlock()

	if validStateless && s.store != nil {
		s.store.RevokeAdminSessionNonce(nonce, expUnix)
	}
}

func (s *Server) clientIP(r *http.Request) string {
	if s.trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if first != "" {
				return first
			}
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (s *Server) isLoginRateLimited(ip string) bool {
	now := time.Now()
	cutoff := now.Add(-loginFailureWindow)
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	recent := s.loginFailures[ip][:0]
	for _, ts := range s.loginFailures[ip] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	if len(recent) == 0 {
		delete(s.loginFailures, ip)
		return false
	}
	s.loginFailures[ip] = recent
	return len(recent) >= maxLoginFailures
}

func (s *Server) recordLoginFailure(ip string) {
	now := time.Now()
	cutoff := now.Add(-loginFailureWindow)
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginFailures == nil {
		s.loginFailures = make(map[string][]time.Time)
	}
	if _, exists := s.loginFailures[ip]; !exists && len(s.loginFailures) >= maxTrackedLoginIPs {
		for k, list := range s.loginFailures {
			kept := list[:0]
			for _, ts := range list {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(s.loginFailures, k)
			} else {
				s.loginFailures[k] = kept
			}
		}
		if len(s.loginFailures) >= maxTrackedLoginIPs {
			var oldestIP string
			var oldestTS time.Time
			for k, list := range s.loginFailures {
				if len(list) == 0 {
					oldestIP = k
					break
				}
				if oldestIP == "" || list[len(list)-1].Before(oldestTS) {
					oldestIP = k
					oldestTS = list[len(list)-1]
				}
			}
			if oldestIP != "" {
				delete(s.loginFailures, oldestIP)
			}
		}
	}
	recent := s.loginFailures[ip][:0]
	for _, ts := range s.loginFailures[ip] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	s.loginFailures[ip] = append(recent, now)
}

func (s *Server) clearLoginFailures(ip string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	delete(s.loginFailures, ip)
}

func (s *Server) isHTTPSRequest(r *http.Request) bool {
	return r.TLS != nil || (s.trustProxy && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if !s.requireAdminToken {
		return true
	}
	if s.adminToken == "" {
		return false
	}
	if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		candidate := strings.TrimSpace(authHeader[7:])
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(s.adminToken)) == 1 {
			return true
		}
	}
	if c, err := r.Cookie(adminSessionCookie); err == nil && c.Value != "" {
		if s.isValidSessionToken(c.Value) {
			return true
		}
	}
	return false
}

func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	serverTime, tzName, utcOffset := model.CurrentClockInfo(time.Now())
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data: map[string]any{
			"authRequired":  s.requireAdminToken,
			"authenticated": s.isAuthenticated(r),
			"tokenMissing":  s.requireAdminToken && s.adminToken == "",
			"serverTime":    serverTime,
			"timezone":      tzName,
			"utcOffset":     utcOffset,
		},
	})
}

func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminToken {
		writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]bool{"authenticated": true}})
		return
	}
	if s.adminToken == "" {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "服务已对外暴露但未配置 SMS_HUB_ADMIN_TOKEN，请先在服务端配置管理令牌后再登录"})
		return
	}
	ip := s.clientIP(r)
	if s.isLoginRateLimited(ip) {
		writeJSON(w, http.StatusTooManyRequests, model.APIResponse{Success: false, Error: "登录尝试过于频繁，请 1 分钟后再试"})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Token)), []byte(s.adminToken)) != 1 {
		s.recordLoginFailure(ip)
		writeJSON(w, http.StatusUnauthorized, model.APIResponse{Success: false, Error: "管理访问令牌错误"})
		return
	}
	s.clearLoginFailures(ip)
	sessionVal, err := s.issueSessionToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, model.APIResponse{Success: false, Error: "创建会话失败"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    sessionVal,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(adminSessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]bool{"authenticated": true}})
}

func (s *Server) authLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(adminSessionCookie); err == nil && c.Value != "" {
		s.revokeSessionToken(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]bool{"authenticated": false}})
}

func (s *Server) isRequestOriginAllowed(r *http.Request) bool {
	allowed, _, _ := s.checkRequestOrigin(r)
	return allowed
}

func (s *Server) checkRequestOrigin(r *http.Request) (allowed bool, allowCredentials bool, wildcard bool) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true, false, false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false, false, false
	}
	if strings.EqualFold(u.Host, r.Host) || (s.trustProxy && strings.EqualFold(u.Host, requestHostPortFor(r, true))) {
		return true, true, false
	}
	if s.publicBaseURL != "" {
		if pub, pubErr := url.Parse(s.publicBaseURL); pubErr == nil && strings.EqualFold(u.Host, pub.Host) {
			return true, true, false
		}
	}
	hasWildcard := false
	for _, entry := range s.allowedOrigins {
		if entry == "*" {
			hasWildcard = true
			continue
		}
		if strings.EqualFold(entry, origin) {
			return true, true, false
		}
	}
	if hasWildcard {
		return true, false, true
	}
	return false, false, false
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		originAllowed, allowCreds, isWildcard := s.checkRequestOrigin(r)
		if origin != "" && originAllowed {
			if isWildcard {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				if allowCreds {
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				}
				w.Header().Add("Vary", "Origin")
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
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
		isAuthMutation := r.URL.Path == "/api/auth/login" || r.URL.Path == "/api/auth/logout"
		if isAdminAPI || isAuthMutation {
			// Block cross-site state mutations & reads from untrusted browser Origins even without token auth
			if origin != "" && !originAllowed {
				writeJSON(w, http.StatusForbidden, model.APIResponse{Success: false, Error: "cross-origin request blocked"})
				return
			}
		}
		if isAdminAPI {
			if !s.isAuthenticated(r) {
				errMsg := "unauthorized: admin token required"
				if s.requireAdminToken && s.adminToken == "" {
					errMsg = "服务已对外暴露，必须配置 SMS_HUB_ADMIN_TOKEN（或仅绑定 127.0.0.1）才能访问管理接口"
				}
				writeJSON(w, http.StatusUnauthorized, model.APIResponse{Success: false, Error: errMsg})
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
