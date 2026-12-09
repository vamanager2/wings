package router

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/relay"
)

// RelayService is the node's relay manager (see package relay). Set by the node at
// startup; nil when the relay is unavailable.
type RelayService interface {
	Status() relay.Status
	Configure(provider string, pangolin *relay.PangolinCredentials) error
	LinkPlayit() (string, error)
	UnlinkPlayit() error
}

var Relay RelayService

func relayOrAbort(c *gin.Context) RelayService {
	if Relay == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "The relay is not available on this node."})
	}
	return Relay
}

// GET /api/relay
func getRelay(c *gin.Context) {
	if r := relayOrAbort(c); r != nil {
		c.JSON(http.StatusOK, r.Status())
	}
}

// PUT /api/relay {provider, pangolin?: {endpoint, site_id, secret}}
func putRelay(c *gin.Context) {
	r := relayOrAbort(c)
	if r == nil {
		return
	}
	var req struct {
		Provider string                     `json:"provider"`
		Pangolin *relay.PangolinCredentials `json:"pangolin"`
	}
	if err := c.BindJSON(&req); err != nil {
		return
	}
	if err := r.Configure(req.Provider, req.Pangolin); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, relay.ErrInvalid) {
			status = http.StatusUnprocessableEntity
		}
		c.AbortWithStatusJSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, r.Status())
}

// POST /api/relay/playit/link -> {claim_url}
func postRelayPlayitLink(c *gin.Context) {
	r := relayOrAbort(c)
	if r == nil {
		return
	}
	u, err := r.LinkPlayit()
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"claim_url": u})
}

// DELETE /api/relay/playit
func deleteRelayPlayit(c *gin.Context) {
	r := relayOrAbort(c)
	if r == nil {
		return
	}
	if err := r.UnlinkPlayit(); err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.AbortWithStatus(http.StatusNoContent)
}
