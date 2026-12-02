package store

import (
	"strings"
	"testing"

	"sms-forwarding/server/api/internal/model"
)

func TestNotificationServiceTimeoutAndSecretPreservation(t *testing.T) {
	s := newEsimTaskTestStore(t)
	service, err := s.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type:                 "hermes",
		Name:                 "Hermes",
		BaseURL:              "http://hermes.local:8644/",
		Config:               map[string]string{"secret": "my-hermes-secret"},
		NotifyTimeoutSeconds: 30,
		Enabled:              true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if service.Type != "hermes" || service.BaseURL != "http://hermes.local:8644" || service.NotifyTimeoutSeconds != 30 {
		t.Fatalf("service = %+v", service)
	}
	if service.Config["secret"] != "my-hermes-secret" {
		t.Fatalf("secret = %q, want preserved", service.Config["secret"])
	}

	// Updating without re-sending secret must preserve the stored secret and clamp 0 timeout to default 15s
	updated, err := s.UpdateAppriseService(service.ID, model.UpdateAppriseServiceRequest{
		Type:                 "hermes",
		Name:                 "Hermes",
		BaseURL:              "http://hermes.local:8644",
		Config:               map[string]string{"secret": ""},
		NotifyTimeoutSeconds: 0,
		Enabled:              true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.NotifyTimeoutSeconds != 15 {
		t.Fatalf("default timeout = %d, want 15", updated.NotifyTimeoutSeconds)
	}
	if updated.Config["secret"] != "my-hermes-secret" {
		t.Fatalf("secret lost on update: %+v", updated.Config)
	}
}

func TestNotificationServiceRejectsUnsupportedProvider(t *testing.T) {
	s := newEsimTaskTestStore(t)
	_, err := s.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type:    "legacy_removed",
		Name:    "Old",
		BaseURL: "http://example.local",
		Enabled: true,
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported notification provider") {
		t.Fatalf("error = %v, want unsupported provider error", err)
	}
}

func TestHermesTargetConfigAndSummary(t *testing.T) {
	s := newEsimTaskTestStore(t)
	service, err := s.CreateAppriseService(model.CreateAppriseServiceRequest{
		Type:    "hermes",
		Name:    "Hermes 主机",
		BaseURL: "http://hermes.local:8644",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	target, err := s.CreateAppriseTarget(model.CreateAppriseTargetRequest{
		ServiceID: service.ID,
		Name:      "QQBot 通知",
		Config:    map[string]string{"route": "smshub", "recipient": "qq-123"},
		Enabled:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if target.Config["route"] != "smshub" || target.Config["recipient"] != "qq-123" {
		t.Fatalf("target.Config = %+v", target.Config)
	}
	if !strings.Contains(target.Description, "/webhooks/smshub") || !strings.Contains(target.Description, "qq-123") {
		t.Fatalf("description = %q", target.Description)
	}
}

func TestNormalizeNotifyTimeoutBounds(t *testing.T) {
	cases := map[int]int{0: 15, 1: 3, 3: 3, 15: 15, 120: 120, 121: 120}
	for input, wanted := range cases {
		if got := normalizeNotifyTimeout(input); got != wanted {
			t.Errorf("normalizeNotifyTimeout(%d) = %d, want %d", input, got, wanted)
		}
	}
}
