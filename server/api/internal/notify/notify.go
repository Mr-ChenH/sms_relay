package notify

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultRequestTimeout = 15 * time.Second
	defaultCheckTimeout   = 5 * time.Second
)

// Client manages registered notification Providers and dispatches health checks & deliveries.
type Client struct {
	http          *http.Client
	mu            sync.RWMutex
	providers     map[string]Provider
	providerOrder []string
}

var (
	defaultRegistryOnce sync.Once
	defaultRegistry     *Client
)

// DefaultClient returns a shared registry instance with all built-in providers registered.
func DefaultClient() *Client {
	defaultRegistryOnce.Do(func() {
		defaultRegistry = NewClient()
	})
	return defaultRegistry
}

func NewClient() *Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	c := &Client{
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > 0 && via[0].Method != http.MethodGet && via[0].Method != http.MethodHead {
					return http.ErrUseLastResponse
				}
				if len(via) >= 3 {
					return http.ErrUseLastResponse
				}
				if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
					req.Header.Del("Authorization")
					req.Header.Del("X-Gitlab-Token")
					req.Header.Del("X-Hub-Signature-256")
					req.Header.Del("X-Webhook-Signature")
				}
				return nil
			},
		},
		providers: make(map[string]Provider),
	}

	// Built-in notification providers.
	// To add a new provider in the future (e.g. Webhook, Bark, Telegram, Feishu, DingTalk, Email),
	// implement Provider in provider_<name>.go and register it here.
	c.Register(NewHermesProvider())
	return c
}

// Register adds or replaces a notification provider by its canonical type key.
func (c *Client) Register(provider Provider) {
	if provider == nil {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(provider.Spec().Type))
	if kind == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.providers[kind]; !exists {
		c.providerOrder = append(c.providerOrder, kind)
	}
	c.providers[kind] = provider
}

// Provider looks up a registered provider by type.
func (c *Client) Provider(kind string) (Provider, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.providers[strings.ToLower(strings.TrimSpace(kind))]
	return p, ok
}

// Providers returns metadata & form schemas for all registered providers in registration order.
func (c *Client) Providers() []ProviderSpec {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]ProviderSpec, 0, len(c.providerOrder))
	for _, kind := range c.providerOrder {
		if p, ok := c.providers[kind]; ok {
			out = append(out, p.Spec())
		}
	}
	return out
}

// DefaultProviderType returns the first registered provider type (currently "hermes").
func (c *Client) DefaultProviderType() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.providerOrder) == 0 {
		return ""
	}
	return c.providerOrder[0]
}

// CheckService runs the provider's connectivity check for a configured service.
func (c *Client) CheckService(ctx context.Context, serviceType, baseURL string, serviceConfig map[string]string) Result {
	provider, ok := c.Provider(serviceType)
	if !ok {
		return Result{OK: false, Message: fmt.Sprintf("unsupported notification provider: %s", serviceType)}
	}
	return provider.Check(ctx, c.http, baseURL, serviceConfig)
}

// Send dispatches a notification through the registered provider matching serviceType.
func (c *Client) Send(ctx context.Context, serviceType, baseURL string, timeout time.Duration, serviceConfig, targetConfig map[string]string, msg Message) Result {
	provider, ok := c.Provider(serviceType)
	if !ok {
		return Result{OK: false, Message: fmt.Sprintf("unsupported notification provider: %s", serviceType)}
	}
	return provider.Send(ctx, c.http, baseURL, timeout, serviceConfig, targetConfig, msg)
}

func normalizeBaseURL(baseURL string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/")
}
