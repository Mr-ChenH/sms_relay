package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"sms-forwarding/server/api/internal/model"
	"sms-forwarding/server/api/internal/notify"
	"sms-forwarding/server/api/internal/store"
)

func (s *Server) sms(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: s.store.SMSFiltered(query, deviceID, category, page, pageSize)})
}

func (s *Server) deleteSMS(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteSMS(strings.TrimSpace(r.PathValue("id"))); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{Success: true, Data: map[string]string{"status": "deleted"}})
}

func (s *Server) sendSMS(w http.ResponseWriter, r *http.Request) {
	var req model.SendSMSRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.DeviceID) == "" || strings.TrimSpace(req.Phone) == "" || strings.TrimSpace(req.Body) == "" {
		writeJSON(w, http.StatusBadRequest, model.APIResponse{Success: false, Error: "deviceId, phone and body are required"})
		return
	}
	result, err := s.store.CreateSendSMSTask(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, model.APIResponse{Success: true, Data: result})
}

func (s *Server) dispatchSMS(parent context.Context, sms model.SMSMessage) {
	targets := s.store.RoutedAppriseTargets(sms)
	if len(targets) == 0 {
		s.store.UpdateSMSDeliveryStatus(sms.ID, "success", "已入库")
		return
	}

	select {
	case s.smsNotifySem <- struct{}{}:
		defer func() { <-s.smsNotifySem }()
	case <-parent.Done():
		return
	}

	type outcome struct {
		targetName string
		ok         bool
		msg        string
	}
	outcomes := make([]outcome, 0, len(targets))
	var outMu sync.Mutex
	var wg sync.WaitGroup

	for _, target := range targets {
		service, ok := s.store.FindAppriseService(target.ServiceID)
		if !ok || !service.Enabled {
			continue
		}
		wg.Add(1)
		go func(svc model.AppriseService, tgt model.AppriseTarget) {
			defer wg.Done()
			title, body, _ := store.RenderAppriseMessage(tgt, sms)
			smsCtx := &notify.SMSContext{
				ID:         sms.ID,
				DeviceID:   sms.DeviceID,
				DeviceName: sms.DeviceName,
				Sender:     sms.Sender,
				Recipient:  sms.Recipient,
				Body:       sms.Body,
				Tag:        sms.Tag,
				Timestamp:  sms.Timestamp.In(time.Local).Format(time.RFC3339),
			}
			res := s.notifyTargetWithEvent(parent, svc, tgt, title, body, "sms.received", smsCtx)
			status := "success"
			if !res.OK {
				status = "failed"
			}
			s.store.UpdateAppriseTargetStatus(tgt.ID, status, res.Message)
			outMu.Lock()
			outcomes = append(outcomes, outcome{targetName: tgt.Name, ok: res.OK, msg: res.Message})
			outMu.Unlock()
		}(service, target)
	}
	wg.Wait()

	if len(outcomes) == 0 {
		s.store.UpdateSMSDeliveryStatus(sms.ID, "success", "已入库（通知服务未启用）")
		return
	}
	succeeded := 0
	firstErr := ""
	for _, item := range outcomes {
		if item.ok {
			succeeded++
		} else if firstErr == "" {
			firstErr = fmt.Sprintf("%s: %s", item.targetName, item.msg)
		}
	}
	if succeeded == len(outcomes) {
		s.store.UpdateSMSDeliveryStatus(sms.ID, "success", fmt.Sprintf("已转发 (%d/%d 通道)", succeeded, len(outcomes)))
		return
	}
	s.store.UpdateSMSDeliveryStatus(sms.ID, "failed", fmt.Sprintf("转发异常 (%d/%d 成功) · %s", succeeded, len(outcomes), firstErr))
}
