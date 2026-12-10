package main

import (
	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/mcpspike"
)

// skipAccessLog tells gin's stdout request line to skip requests whose URL
// carries a secret: the MCP spike endpoint (its path holds the connector
// token, MM184) and the app waitlist's confirm and unsubscribe links (their
// query string holds a one-use token, MM180). mm_api_requests never stores a
// query string (only its hash), so the database needs no such rule.
func skipAccessLog(c *gin.Context) bool {
	return mcpspike.SkipLog(c) || handlers.IsWaitlistTokenPath(c.Request.URL.Path)
}
