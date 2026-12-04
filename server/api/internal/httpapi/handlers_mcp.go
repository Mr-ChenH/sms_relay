package httpapi

import (
	"net"
	"net/http"
	"net/url"

	"sms-forwarding/server/api/internal/mcpserver"
	"sms-forwarding/server/api/internal/model"
)

type mcpSettingsResponse struct {
	Enabled        bool                 `json:"enabled"`
	AllowWrite     bool                 `json:"allowWrite"`
	Token          string               `json:"token"`
	HasToken       bool                 `json:"hasToken"`
	EndpointURL    string               `json:"endpointUrl"`
	LANEndpointURL string               `json:"lanEndpointUrl,omitempty"`
	Tools          []mcpserver.ToolInfo `json:"tools"`
}

func firstLANIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var fallback string
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
			continue
		}
		v4 := ipNet.IP.To4()
		if v4 == nil {
			continue
		}
		if v4.IsPrivate() {
			return v4.String()
		}
		if fallback == "" {
			fallback = v4.String()
		}
	}
	return fallback
}

func resolveLANEndpointURL(endpointURL string) string {
	parsed, err := url.Parse(endpointURL)
	if err != nil {
		return endpointURL
	}
	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return endpointURL
	}
	lanIP := firstLANIPv4()
	if lanIP == "" {
		return endpointURL
	}
	if port := parsed.Port(); port != "" {
		parsed.Host = net.JoinHostPort(lanIP, port)
	} else {
		parsed.Host = lanIP
	}
	return parsed.String()
}

func (s *Server) mcpSettingsView(r *http.Request, cfg model.MCPSettings) mcpSettingsResponse {
	baseURL := s.publicBaseURL
	if baseURL == "" {
		baseURL = s.inferredBaseURL(r)
	}
	endpoint := baseURL + "/mcp"
	return mcpSettingsResponse{
		Enabled:        cfg.Enabled,
		AllowWrite:     cfg.AllowWrite,
		Token:          cfg.Token,
		HasToken:       cfg.Token != "",
		EndpointURL:    endpoint,
		LANEndpointURL: resolveLANEndpointURL(endpoint),
		Tools:          mcpserver.ToolCatalog(),
	}
}

func (s *Server) mcpSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data:    s.mcpSettingsView(r, s.store.MCPSettings()),
	})
}

func (s *Server) updateMCPSettings(w http.ResponseWriter, r *http.Request) {
	var req model.UpdateMCPSettingsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	updated, err := s.store.UpdateMCPSettings(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.APIResponse{
		Success: true,
		Data:    s.mcpSettingsView(r, updated),
	})
}
