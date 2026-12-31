package service

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// ---------------------------------------------------------------------------
// MCP server (3.4.0, Zefira parity): the tools an AI agent (Claude and
// friends) may call against this panel. Read tools answer from the same
// services the UI uses; write tools are the small safe set (templates,
// shop plans) — destructive VPN-user operations stay in the panel UI/API
// where their confirmation flows live. Scope-gated by the controller:
// a read-scope token cannot call a write tool.
// ---------------------------------------------------------------------------

// McpTool is one tool's descriptor (subset of the MCP schema).
type McpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Write       bool           `json:"-"`
}

var mcpTools = []McpTool{
	{"panel_stats", "Panel overview: inbound/client counts and panel version.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"list_inbounds", "List inbounds with protocol, port and enable state.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"list_clients", "List clients (emails) across all inbounds, with their inbound id.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"list_tunnels", "List BackPack tunnels with status and the Iran/Kharej ends.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"check_tunnel", "Probe a BackPack tunnel's Iran side now.", map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}, "required": []string{"id"}}, false},
	{"list_nodes", "List registered federation nodes.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"list_templates", "List client templates.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"create_template", "Create a client template (name, totalGb bytes, expiryDays, limitIp).", map[string]any{"type": "object", "properties": map[string]any{
		"name": map[string]any{"type": "string"}, "totalGb": map[string]any{"type": "integer"},
		"expiryDays": map[string]any{"type": "integer"}, "limitIp": map[string]any{"type": "integer"}}, "required": []string{"name"}}, true},
	{"list_shop_plans", "List Telegram shop plans.", map[string]any{"type": "object", "properties": map[string]any{}}, false},
	{"audit_tail", "The most recent audit-log rows.", map[string]any{"type": "object", "properties": map[string]any{"limit": map[string]any{"type": "integer"}}}, false},
	{"get_settings", "Non-secret panel settings summary (features on/off).", map[string]any{"type": "object", "properties": map[string]any{}}, false},
}

// McpToolList returns the descriptors.
func McpToolList() []McpTool { return mcpTools }

// McpToolIsWrite reports whether a tool mutates.
func McpToolIsWrite(name string) bool {
	for _, t := range mcpTools {
		if t.Name == name {
			return t.Write
		}
	}
	return false
}

// McpCall runs one tool and returns its JSON-able result.
func McpCall(name string, args json.RawMessage) (any, error) {
	switch name {
	case "panel_stats":
		inbounds, err := (&InboundService{}).GetAllInbounds()
		if err != nil {
			return nil, err
		}
		clients := 0
		for _, ib := range inbounds {
			if cs, err := (&InboundService{}).GetClients(ib); err == nil {
				clients += len(cs)
			}
		}
		return map[string]any{"inbounds": len(inbounds), "clients": clients}, nil
	case "list_inbounds":
		inbounds, err := (&InboundService{}).GetAllInbounds()
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(inbounds))
		for _, ib := range inbounds {
			out = append(out, map[string]any{
				"id": ib.Id, "remark": ib.Remark, "protocol": ib.Protocol,
				"port": ib.Port, "enable": ib.Enable,
			})
		}
		return out, nil
	case "list_clients":
		inbounds, err := (&InboundService{}).GetAllInbounds()
		if err != nil {
			return nil, err
		}
		out := []map[string]any{}
		for _, ib := range inbounds {
			cs, err := (&InboundService{}).GetClients(ib)
			if err != nil {
				continue
			}
			for _, cl := range cs {
				out = append(out, map[string]any{
					"email": cl.Email, "inboundId": ib.Id, "enable": cl.Enable,
					"totalGb": cl.TotalGB, "expiryTime": cl.ExpiryTime,
				})
			}
		}
		return out, nil
	case "list_tunnels":
		return (&BackpackService{}).List()
	case "check_tunnel":
		var a struct {
			Id int `json:"id"`
		}
		if err := json.Unmarshal(args, &a); err != nil || a.Id <= 0 {
			return nil, errors.New("id is required")
		}
		return (&BackpackService{}).Check(a.Id)
	case "list_nodes":
		return (&NodeService{}).List()
	case "list_templates":
		return (&ClientTemplateService{}).List()
	case "create_template":
		var t model.ClientTemplate
		if err := json.Unmarshal(args, &t); err != nil {
			return nil, err
		}
		t.Enable = true
		return (&ClientTemplateService{}).Save(&t)
	case "list_shop_plans":
		return (&ShopPlanService{}).List()
	case "audit_tail":
		var a struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(args, &a)
		return (&AuditService{}).List(a.Limit, "")
	case "get_settings":
		st, err := (&SettingService{}).GetAllSetting()
		if err != nil {
			return nil, err
		}
		// Summary only: no secrets ever leave through MCP.
		return map[string]any{
			"brandName": st.BrandName, "aiEnable": st.AiEnable, "aiProvider": st.AiProvider,
			"discordEnable": st.DiscordEnable, "smtpEnable": st.SmtpEnable,
			"tgShopEnable": st.TgShopEnable, "pornBlockEnable": st.PornBlockEnable,
			"subBalancerEnable": st.SubBalancerEnable, "happLinkEnable": st.HappLinkEnable,
			"mcpEnable": st.McpEnable,
		}, nil
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}
