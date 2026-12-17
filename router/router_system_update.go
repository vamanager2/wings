package router

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/internal/nodeupdate"
)

// nodeUpdater updates a Windows node from its Panel; nil on nodes that update with
// their installer or install script.
var nodeUpdater *nodeupdate.Updater

// SetNodeUpdater turns on POST /api/system/update.
func SetNodeUpdater(u *nodeupdate.Updater) { nodeUpdater = u }

// getSystemUpdate returns the progress of the node's update.
func getSystemUpdate(c *gin.Context) {
	if nodeUpdater == nil {
		c.JSON(http.StatusOK, gin.H{"state": "unsupported"})
		return
	}
	c.JSON(http.StatusOK, nodeUpdater.Status())
}

// postSystemUpdate starts an update to a signed release. The node checks the release
// before it answers; downloading, warning the players and installing happen after.
func postSystemUpdate(c *gin.Context) {
	if nodeUpdater == nil {
		c.AbortWithStatusJSON(http.StatusNotImplemented, gin.H{
			"error": "This node cannot update itself from the Panel. Run its installer again to update it.",
		})
		return
	}
	var data struct {
		Release     nodeupdate.Signed `json:"release"`
		WarnSeconds *int              `json:"warn_seconds"`
	}
	if err := c.BindJSON(&data); err != nil {
		return
	}
	warning := time.Minute
	if data.WarnSeconds != nil {
		warning = time.Duration(*data.WarnSeconds) * time.Second
	}
	rel, err := nodeUpdater.Start(data.Release, warning)
	switch {
	case errors.Is(err, nodeupdate.ErrBusy):
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	case err != nil:
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"version": rel.Version})
}
