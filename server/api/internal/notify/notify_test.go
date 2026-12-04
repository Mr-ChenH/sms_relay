package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHermesSendAllowsSlowUpstreamWithinConfiguredTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	client := NewClient()
	result := client.Send(context.Background(), "hermes", server.URL, 250*time.Millisecond, nil, map[string]string{"route": "smshub"}, Message{Body: "hello"})
	if !result.OK || result.StatusCode != http.StatusAccepted {
		t.Fatalf("Send() = %+v", result)
	}
}

func TestHermesSendStopsAtConfiguredTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewClient()
	result := client.Send(context.Background(), "hermes", server.URL, 30*time.Millisecond, nil, map[string]string{"route": "smshub"}, Message{Body: "hello"})
	if result.OK || result.Message == "" {
		t.Fatalf("Send() = %+v, want timeout failure", result)
	}
}

func TestHermesSendIncludesHMACGitlabTokenAndSMSContext(t *testing.T) {
	secret := "hermes-super-secret"
	var gotPayload HermesPayload
	var gotBody []byte
	var gotHubSig, gotWebhookSig, gotGitlabToken, gotEvent, gotReqID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/webhooks/smshub" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		gotHubSig = r.Header.Get("X-Hub-Signature-256")
		gotWebhookSig = r.Header.Get("X-Webhook-Signature")
		gotGitlabToken = r.Header.Get("X-Gitlab-Token")
		gotEvent = r.Header.Get("X-Webhook-Event")
		gotReqID = r.Header.Get("X-Request-ID")
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(gotBody, &gotPayload); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	result := NewClient().Send(
		context.Background(),
		"hermes",
		server.URL,
		time.Second,
		map[string]string{"secret": secret},
		map[string]string{"route": "smshub", "recipient": "qq-openid-123"},
		Message{
			Event:     "sms.received",
			RequestID: "sms-42-tgt-1",
			Title:     "短信来自 10086",
			Body:      "您的验证码是 654321",
			SMS: &SMSContext{
				ID:         "sms-42",
				DeviceID:   "dev-1",
				DeviceName: "槽1",
				Sender:     "10086",
				Body:       "您的验证码是 654321",
			},
		},
	)
	if !result.OK || result.StatusCode != http.StatusAccepted {
		t.Fatalf("Send() = %+v", result)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(gotBody)
	expectedSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotHubSig != expectedSig || gotWebhookSig != expectedSig || gotGitlabToken != secret {
		t.Fatalf("signatures mismatch: hub=%q webhook=%q gitlab=%q wantSig=%q wantSecret=%q", gotHubSig, gotWebhookSig, gotGitlabToken, expectedSig, secret)
	}
	if gotEvent != "sms.received" || gotReqID != "sms-42-tgt-1" {
		t.Fatalf("headers mismatch: event=%q reqId=%q", gotEvent, gotReqID)
	}
	if gotPayload.Source != "sms-hub" || gotPayload.Recipient != "qq-openid-123" || gotPayload.SMS == nil || gotPayload.SMS.Sender != "10086" {
		t.Fatalf("payload = %+v", gotPayload)
	}
}

func TestHermesCheckProbesHealthEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/health" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","platform":"webhook"}`))
	}))
	defer server.Close()

	res := NewClient().CheckService(context.Background(), "hermes", server.URL, nil)
	if !res.OK || res.StatusCode != http.StatusOK {
		t.Fatalf("CheckService() = %+v", res)
	}
}

type mockCustomProvider struct {
	sentBody string
}

func (m *mockCustomProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Type:         "custom_demo",
		Name:         "Custom Demo",
		BaseURLLabel: "Endpoint",
	}
}
func (m *mockCustomProvider) ValidateService(string, map[string]string) error { return nil }
func (m *mockCustomProvider) ValidateTarget(map[string]string) error          { return nil }
func (m *mockCustomProvider) FormatTargetSummary(name string, _ map[string]string) string {
	return name + " / custom"
}
func (m *mockCustomProvider) Check(context.Context, *http.Client, string, map[string]string) Result {
	return Result{OK: true, StatusCode: 200, Message: "ok"}
}
func (m *mockCustomProvider) Send(_ context.Context, _ *http.Client, _ string, _ time.Duration, _, _ map[string]string, msg Message) Result {
	m.sentBody = msg.Body
	return Result{OK: true, StatusCode: 200, Message: "sent"}
}

func TestClientSupportsPluggableProviderRegistration(t *testing.T) {
	client := NewClient()
	custom := &mockCustomProvider{}
	client.Register(custom)

	if len(client.Providers()) < 2 {
		t.Fatalf("Providers() = %+v, want >= 2", client.Providers())
	}
	res := client.Send(context.Background(), "custom_demo", "http://demo.local", time.Second, nil, nil, Message{Body: "extensible!"})
	if !res.OK || custom.sentBody != "extensible!" {
		t.Fatalf("custom provider send failed: res=%+v body=%q", res, custom.sentBody)
	}
	unknown := client.Send(context.Background(), "unknown_type", "http://demo.local", time.Second, nil, nil, Message{Body: "x"})
	if unknown.OK {
		t.Fatalf("expected unknown provider failure, got %+v", unknown)
	}
}

func TestHermesSendDoesNotFollowRedirectOrLeakSecret(t *testing.T) {
	var leakedSecret string
	evilSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedSecret = r.Header.Get("X-Gitlab-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSink.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSink.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	res := NewClient().Send(
		context.Background(),
		"hermes",
		redirector.URL,
		time.Second,
		map[string]string{"secret": "never-leak-this-secret"},
		map[string]string{"route": "smshub"},
		Message{Body: "secret test"},
	)
	if leakedSecret != "" {
		t.Fatalf("webhook secret leaked across redirect: %q", leakedSecret)
	}
	if res.OK || res.StatusCode != http.StatusFound {
		t.Fatalf("expected non-followed 302 result, got %+v", res)
	}
}
