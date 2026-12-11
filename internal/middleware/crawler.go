package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
)

// CrawlerMark recognises Mitch's own monitoring crawler (MM232,
// analyticsemit.IsMMCrawler: an MMCrawler user agent, or `mm_crawler=1` as a
// cookie or query parameter) and tells the analytics emitter to mark every
// server-truth event of that request's visitor as the crawler's.
//
// IT CHANGES NOTHING ELSE. It never aborts, never sets a header, and runs no
// lookup: rate limits, quotas, usage counters, job processing and the access
// log treat a crawler request exactly like any other (TestCrawlerMarkLeavesQuotaAlone).
// A nil or disabled emitter makes it a pass-through.
func CrawlerMark(emitter *analyticsemit.Emitter) gin.HandlerFunc {
	return func(c *gin.Context) {
		if emitter.Enabled() {
			emitter.MarkCrawlerRequest(c.Request, strings.TrimSpace(c.GetHeader(headerVisitorID)))
		}
		c.Next()
	}
}
