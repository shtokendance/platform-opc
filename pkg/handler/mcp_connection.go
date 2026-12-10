package handler

import (
	"context"
	"net/url"
	"path"
	"strconv"
	"strings"
)

func (h *MCPHandler) addMCPConnection(ctx context.Context, tenant string, service map[string]interface{}) {
	delete(service, "connection")
	id, _ := service["service_id"].(string)
	if !validResourceID(id) {
		return
	}
	if owner, ok := service["source_tenant_id"].(string); ok && owner != "" {
		tenant = owner
	}
	tenantID, err := strconv.ParseUint(tenant, 10, 64)
	if err != nil || tenantID == 0 {
		return
	}
	stored, err := h.storage.GetMCPServiceByID(ctx, tenantID, id)
	if err != nil || !stored.Enabled || stored.URL == nil || (stored.TransportType != "http-streamable" && stored.TransportType != "sse") {
		return
	}
	raw := strings.TrimSpace(*stored.URL)
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return
	}
	service["connection"] = map[string]interface{}{
		"url":            raw,
		"transport_type": stored.TransportType,
		"work_bearer":    workMCPGatewayEndpoint(endpoint, h.cfg.Admin.Nav.MCPGatewayURL),
	}
}

func workMCPGatewayEndpoint(endpoint *url.URL, gatewayURL string) bool {
	gateway, err := url.Parse(strings.TrimSpace(gatewayURL))
	if err != nil || gateway.Scheme != "https" || gateway.Hostname() == "" || !strings.EqualFold(endpoint.Host, gateway.Host) {
		return false
	}
	base := path.Clean("/" + strings.TrimPrefix(gateway.Path, "/"))
	target := path.Clean("/" + strings.TrimPrefix(endpoint.Path, "/"))
	return base == "/" || target == base || strings.HasPrefix(target, base+"/")
}
