package controller

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
)

// AuditMiddleware records every mutating panel-API action in the audit
// log (3.4.0, Zefira parity): who (session admin), what (method + path),
// from where, and whether the handler answered success. It writes AFTER
// the handler ran so the status is known; reads (GET) are not audited —
// the log answers "who changed what", not "who looked".
func AuditMiddleware() gin.HandlerFunc {
	svc := &service.AuditService{}
	return func(c *gin.Context) {
		if c.Request.Method == "GET" || c.Request.Method == "HEAD" {
			c.Next()
			return
		}
		path := c.FullPath()
		if path == "" {
			path = c.Request.URL.Path
		}
		// Only panel API mutations are admin actions; sub/node-API and
		// static traffic would bury the log.
		if !strings.Contains(path, "/panel/api/") && !strings.Contains(path, "/panel/") {
			c.Next()
			return
		}
		if strings.Contains(path, "/panel/api/audit") {
			c.Next()
			return
		}
		c.Next()
		user := session.GetLoginUser(c)
		admin := ""
		if user != nil {
			admin = user.Username
		}
		if admin == "" {
			admin = "anonymous"
		}
		svc.Record(admin, c.Request.Method+" "+path, "", c.ClientIP(),
			c.Writer.Status() < 400)
	}
}
