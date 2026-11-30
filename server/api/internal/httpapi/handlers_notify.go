package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
)

func (s *Server) appriseServices(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: redactAppriseServices(s.store.AppriseServices())})
}

func (s *Server) createAppriseService(w http.ResponseWriter, r *http.Request) {
	var req model.CreateAppriseServiceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	service, err := s.store.CreateAppriseService(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: redactAppriseService(service)})
}

func (s *Server) updateAppriseService(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req model.UpdateAppriseServiceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	service, err := s.store.UpdateAppriseService(id, req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: redactAppriseService(service)})
}

func (s *Server) deleteAppriseService(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.store.DeleteAppriseService(id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) testAppriseService(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServiceID string `json:"serviceId"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	service, ok := s.store.FindAppriseService(req.ServiceID)
	if !ok {
		writeJSON(w, http.StatusNotFound, model.APIResponse{Success: false, Error: "apprise service not found"})
		return
	}
	result := s.notifier.Check(r.Context(), service.BaseURL)
	status := "success"
	if !result.OK {
		status = "failed"
	}
	updated, _ := s.store.UpdateAppriseServiceStatus(service.ID, status, result.Message)
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]interface{}{"service": redactAppriseService(updated), "result": result}})
}

func (s *Server) appriseTargets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.redactAppriseTargets(s.store.AppriseTargets())})
}

func (s *Server) createAppriseTarget(w http.ResponseWriter, r *http.Request) {
	var req model.CreateAppriseTargetRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	target, err := s.store.CreateAppriseTarget(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: s.redactAppriseTarget(target)})
}

func (s *Server) updateAppriseTarget(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req model.CreateAppriseTargetRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	target, err := s.store.UpdateAppriseTarget(id, req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.redactAppriseTarget(target)})
}

func (s *Server) deleteAppriseTarget(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.store.DeleteAppriseTarget(id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) notifyTest(w http.ResponseWriter, r *http.Request) {
	var req model.NotifyTestRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	target, ok := s.store.FindAppriseTarget(req.TargetID)
	if !ok {
		writeJSON(w, http.StatusNotFound, model.APIResponse{Success: false, Error: "apprise target not found"})
		return
	}
	service, ok := s.store.FindAppriseService(target.ServiceID)
	if !ok {
		writeJSON(w, http.StatusNotFound, model.APIResponse{Success: false, Error: "apprise service not found"})
		return
	}
	if !service.Enabled {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "apprise service is disabled"})
		return
	}
	body := firstNonEmpty(req.Body, "SMS Hub Apprise test")
	title := firstNonEmpty(req.Title, "SMS Hub 测试通知")
	result := s.notifyTarget(r.Context(), service, target, title, body, strings.Join(target.Tags, ","))
	status := "success"
	if !result.OK {
		status = "failed"
	}
	s.store.UpdateAppriseTargetStatus(target.ID, status, result.Message)
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: model.NotifyResult{TargetID: target.ID, TargetName: target.Name, OK: result.OK, StatusCode: result.StatusCode, Message: result.Message}})
}

func (s *Server) rules(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.Rules()})
}

func (s *Server) createRule(w http.ResponseWriter, r *http.Request) {
	var req model.CreateRoutingRuleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	rule, err := s.store.CreateRoutingRule(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: rule})
}

func (s *Server) updateRule(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req model.UpdateRoutingRuleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	rule, err := s.store.UpdateRoutingRule(id, req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: rule})
}

func (s *Server) deleteRule(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.store.DeleteRoutingRule(id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) notifyTarget(ctx context.Context, service model.AppriseService, target model.AppriseTarget, title, body, tag string) notify.Result {
	message := notify.Message{Key: target.ConfigKey, Recipient: target.Recipient, Tag: tag, Title: title, Body: body, Type: "info"}
	timeout := time.Duration(service.NotifyTimeoutSeconds) * time.Second
	if strings.EqualFold(service.Type, "openilink") {
		return s.notifier.NotifyOpenILinkAt(ctx, service.BaseURL, timeout, message)
	}
	return s.notifier.NotifyAt(ctx, service.BaseURL, timeout, message)
}
