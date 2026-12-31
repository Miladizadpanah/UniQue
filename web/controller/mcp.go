package controller

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// McpController is the MCP endpoint (3.4.0, Zefira parity): JSON-RPC 2.0
// over POST /mcp, authenticated with a scoped API token (Bearer or
// X-Node-Token) — the same credentials the node API accepts. Disabled
// until the operator turns MCP on in Settings; a read-scope token can
// list/read but never call a write tool.
type McpController struct {
	tokenSvc   service.ApiTokenService
	settingSvc service.SettingService
}

// NewMcpController wires the route.
func NewMcpController(g *gin.RouterGroup) *McpController {
	a := &McpController{}
	g.POST("/mcp", a.handle)
	return a
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	Id      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func mcpReply(c *gin.Context, id json.RawMessage, result any, rpcErr string) {
	out := gin.H{"jsonrpc": "2.0", "id": json.RawMessage("null")}
	if len(id) > 0 {
		out["id"] = id
	}
	if rpcErr != "" {
		out["error"] = gin.H{"code": -32000, "message": rpcErr}
	} else {
		out["result"] = result
	}
	c.JSON(http.StatusOK, out)
}

func (a *McpController) handle(c *gin.Context) {
	settings, err := a.settingSvc.GetAllSetting()
	if err != nil || !settings.McpEnable {
		c.JSON(http.StatusNotFound, gin.H{"error": "MCP is disabled"})
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
	if token == "" {
		token = c.GetHeader("X-Node-Token")
	}
	scope, ok := a.tokenSvc.ResolveScope(token)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
		return
	}
	var req mcpRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		mcpReply(c, nil, nil, "invalid request")
		return
	}
	switch req.Method {
	case "initialize":
		mcpReply(c, req.Id, gin.H{
			"protocolVersion": "2024-11-05",
			"capabilities":    gin.H{"tools": gin.H{}},
			"serverInfo":      gin.H{"name": "unique-panel", "version": "3.4.0"},
		}, "")
	case "tools/list":
		mcpReply(c, req.Id, gin.H{"tools": service.McpToolList()}, "")
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			mcpReply(c, req.Id, nil, "invalid params")
			return
		}
		if service.McpToolIsWrite(params.Name) && scope&model.ScopeNodeWrite == 0 {
			mcpReply(c, req.Id, nil, "this token's scope does not allow write tools")
			return
		}
		result, err := service.McpCall(params.Name, params.Arguments)
		if err != nil {
			mcpReply(c, req.Id, nil, err.Error())
			return
		}
		raw, _ := json.Marshal(result)
		mcpReply(c, req.Id, gin.H{
			"content": []gin.H{{"type": "text", "text": string(raw)}},
		}, "")
	default:
		mcpReply(c, req.Id, nil, "method not supported: "+req.Method)
	}
}
