package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/store"
	"sms-forwarding/server/api/internal/vowifi"
)

func redactVoWiFiConfig(cfg model.VoWiFiConfig) model.VoWiFiConfig {
	raw := strings.TrimSpace(cfg.ProxyURL)
	if raw == "" {
		return cfg
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return cfg
	}
	if _, hasPass := u.User.Password(); hasPass {
		cfg.HasProxyPassword = true
		u.User = url.UserPassword(u.User.Username(), "***")
		cfg.ProxyURL = u.String()
	}
	return cfg
}

func redactVoWiFiConfigs(items []model.VoWiFiConfig) []model.VoWiFiConfig {
	out := make([]model.VoWiFiConfig, len(items))
	for i, item := range items {
		out[i] = redactVoWiFiConfig(item)
	}
	return out
}

func (s *Server) vowifiOverview(w http.ResponseWriter, _ *http.Request) {
	states := []model.VoWiFiStateSnapshot{}
	if s.vowifi != nil {
		if list := s.vowifi.States(); list != nil {
			states = list
		}
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]interface{}{
		"configs": redactVoWiFiConfigs(s.store.VoWiFiConfigs()),
		"states":  states,
	}})
}

func (s *Server) updateVoWiFiConfig(w http.ResponseWriter, r *http.Request) {
	var req model.VoWiFiConfig
	if !decodeJSON(w, r, &req) {
		return
	}
	req.DeviceID = strings.TrimSpace(r.PathValue("deviceId"))
	if s.vowifi == nil {
		saved, err := s.store.UpsertVoWiFiConfig(req)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]interface{}{"config": redactVoWiFiConfig(saved)}})
		return
	}
	saved, state, err := s.vowifi.UpdateConfig(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.events.Publish("vowifi.state_updated", state)
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]interface{}{
		"config": redactVoWiFiConfig(saved),
		"state":  state,
	}})
}

func parseOptionalVoWiFiActionICCID(r *http.Request) (string, error) {
	iccid := strings.TrimSpace(r.URL.Query().Get("iccid"))
	if r.Body == nil || r.ContentLength == 0 {
		return iccid, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return iccid, nil
	}
	var payload model.VoWiFiActionRequest
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.ICCID) != "" {
		iccid = strings.TrimSpace(payload.ICCID)
	}
	return iccid, nil
}

func (s *Server) connectVoWiFi(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "VoWiFi 引擎未初始化"})
		return
	}
	iccid, parseErr := parseOptionalVoWiFiActionICCID(r)
	if parseErr != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "invalid JSON body"})
		return
	}
	state, err := s.vowifi.ConnectLine(r.Context(), strings.TrimSpace(r.PathValue("deviceId")), iccid)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	s.events.Publish("vowifi.state_updated", state)
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: state})
}

func (s *Server) disconnectVoWiFi(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "VoWiFi 引擎未初始化"})
		return
	}
	iccid, parseErr := parseOptionalVoWiFiActionICCID(r)
	if parseErr != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "invalid JSON body"})
		return
	}
	state, err := s.vowifi.DisconnectLine(r.Context(), strings.TrimSpace(r.PathValue("deviceId")), iccid)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	s.events.Publish("vowifi.state_updated", state)
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: state})
}

func (s *Server) listCalls(w http.ResponseWriter, r *http.Request) {
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	if s.vowifi != nil {
		writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.vowifi.Calls(deviceID)})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.CallRecords(deviceID)})
}

func (s *Server) dialCall(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "通话引擎未就绪"})
		return
	}
	var req model.DialCallRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	rec, err := s.vowifi.Dial(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: rec})
}

func (s *Server) answerCall(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "通话引擎未就绪"})
		return
	}
	rec, err := s.vowifi.Answer(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: rec})
}

func (s *Server) hangupCall(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "通话引擎未就绪"})
		return
	}
	rec, err := s.vowifi.Hangup(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: rec})
}

func (s *Server) sendCallDTMF(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "通话引擎未就绪"})
		return
	}
	var req model.CallDTMFRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.vowifi.SendDTMF(r.Context(), strings.TrimSpace(r.PathValue("id")), req.Digits); err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "sent"}})
}

func (s *Server) muteCall(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "通话引擎未就绪"})
		return
	}
	var req struct {
		Muted bool `json:"muted"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	rec, err := s.vowifi.SetMute(strings.TrimSpace(r.PathValue("id")), req.Muted)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: rec})
}

func (s *Server) translateCall(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "通话引擎未就绪"})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	rec, err := s.vowifi.SetCallTranslation(strings.TrimSpace(r.PathValue("id")), req.Enabled)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: rec})
}

func redactCallTranslationConfig(cfg model.CallTranslationConfig) model.CallTranslationConfig {
	if strings.TrimSpace(cfg.OpenAIAPIKey) != "" {
		cfg.HasOpenAIAPIKey = true
		cfg.OpenAIAPIKey = ""
	}
	if strings.TrimSpace(cfg.ChatAPIKey) != "" {
		cfg.HasChatAPIKey = true
		cfg.ChatAPIKey = ""
	}
	if strings.TrimSpace(cfg.GeminiAPIKey) != "" {
		cfg.HasGeminiAPIKey = true
		cfg.GeminiAPIKey = ""
	}
	if raw := strings.TrimSpace(cfg.ProxyURL); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				cfg.HasProxyPassword = true
				u.User = url.UserPassword(u.User.Username(), "***")
				cfg.ProxyURL = u.String()
			}
		}
	}
	return cfg
}

func (s *Server) getCallTranslationConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data:    redactCallTranslationConfig(s.store.CallTranslationConfig()),
	})
}

func (s *Server) updateCallTranslationConfig(w http.ResponseWriter, r *http.Request) {
	var req model.CallTranslationConfig
	if !decodeJSON(w, r, &req) {
		return
	}
	saved, err := s.store.UpdateCallTranslationConfig(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data:    redactCallTranslationConfig(saved),
	})
}

func (s *Server) testCallTranslationConfig(w http.ResponseWriter, r *http.Request) {
	existing := s.store.CallTranslationConfig()
	cfg := existing
	if r.ContentLength != 0 {
		var req model.CallTranslationConfig
		if !decodeJSON(w, r, &req) {
			return
		}
		cfg = store.ResolveCallTranslationConfig(req, existing)
	}
	if err := store.ValidateCallTranslationURLs(cfg); err != nil {
		writeJSON(w, http.StatusOK, model.APIResponse{
			Success: true,
			Data: model.CallTranslationTestResult{
				OK:       false,
				Provider: cfg.Provider,
				Detail:   err.Error(),
			},
		})
		return
	}
	result := vowifi.TestCallTranslationConfig(r.Context(), cfg)
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: result})
}

func (s *Server) deleteCall(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var err error
	if s.vowifi != nil {
		err = s.vowifi.DeleteCall(id)
	} else {
		err = s.store.DeleteCallRecord(id)
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) streamCallAudio(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		http.Error(w, "vowifi engine unavailable", http.StatusServiceUnavailable)
		return
	}
	callID := strings.TrimSpace(r.URL.Query().Get("callId"))
	speakerCh, pushMic, detach, err := s.vowifi.AttachAudio(callID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer detach()

	ws, err := s.upgradeWebSocket(w, r)
	if err != nil {
		return
	}
	defer ws.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			op, payload, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}
			if op == wsOpBinary && len(payload) > 0 {
				pushMic(payload)
			}
		}
	}()

	// Keep WebSocket read deadline alive even when browser is muted or listen-only (no mic frames sent)
	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-done:
			return
		case <-pingTicker.C:
			if pingErr := ws.Ping(); pingErr != nil {
				return
			}
		case frame, ok := <-speakerCh:
			if !ok {
				return
			}
			if writeErr := ws.WriteBinary(frame); writeErr != nil {
				return
			}
		}
	}
}

func (s *Server) sendUSSD(w http.ResponseWriter, r *http.Request) {
	if s.vowifi == nil {
		writeJSON(w, http.StatusServiceUnavailable, model.APIResponse{Success: false, Error: "USSD 引擎未就绪"})
		return
	}
	var req model.USSDRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	resp, err := s.vowifi.SendUSSD(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: resp})
}
