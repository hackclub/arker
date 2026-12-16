package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// RobotsTxt keeps crawlers off URLs that are expensive to serve or private.
// /git/ clone URLs each unpack a whole repository onto disk, so a crawler
// walking them can fill the server's disk. Archived pages themselves stay
// crawlable.
const RobotsTxt = `User-agent: *
Disallow: /git/
Disallow: /admin/
Disallow: /queue
Disallow: /login
`

// ServeRobotsTxt serves RobotsTxt.
func ServeRobotsTxt(c *gin.Context) {
	c.Header("Cache-Control", "public, max-age=3600")
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(RobotsTxt))
}
