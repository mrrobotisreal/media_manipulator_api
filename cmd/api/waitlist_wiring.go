package main

import (
	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/connector"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
)

// skipAccessLog tells gin's stdout request line to skip requests whose URL
// carries a secret: the connector's sign-in continuation (its path holds a
// session id, MM208) and the app waitlist's confirm and unsubscribe links
// (their query string holds a one-use token, MM180). mm_api_requests never
// stores a query string (only its hash), so the database needs no such rule.
func skipAccessLog(c *gin.Context) bool {
	return connector.SkipLog(c) || handlers.IsWaitlistTokenPath(c.Request.URL.Path)
}
