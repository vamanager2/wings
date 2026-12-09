package tunnel

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ErrCloudflareBlocked means Cloudflare answered instead of the Panel: Bot Fight Mode, a
// WAF/managed challenge or Cloudflare Access stopped the node. Retrying will not help
// until the Panel's Cloudflare settings let node traffic through.
var ErrCloudflareBlocked = errors.New("blocked by Cloudflare")

// CloudflareBlockError explains the block and how to fix it.
type CloudflareBlockError struct {
	Host   string
	Reason string
}

func (e *CloudflareBlockError) Error() string {
	return fmt.Sprintf("Cloudflare blocked this node's request to %s (%s). In the Cloudflare dashboard for that domain, "+
		"add a WAF custom rule \"URI Path starts with /api/node/\" with action Skip (all remaining custom rules, "+
		"Super Bot Fight Mode and managed rules), and if Cloudflare Access protects the Panel, add a Bypass policy for /api/node/",
		e.Host, e.Reason)
}

func (e *CloudflareBlockError) Unwrap() error { return ErrCloudflareBlocked }

// CloudflareBlock returns a *CloudflareBlockError if resp is Cloudflare refusing the
// request rather than the Panel answering, and nil otherwise.
func CloudflareBlock(resp *http.Response) error {
	if resp == nil {
		return nil
	}
	host := ""
	if resp.Request != nil && resp.Request.URL != nil {
		host = resp.Request.URL.Host
	}
	if m := resp.Header.Get("Cf-Mitigated"); m != "" {
		return &CloudflareBlockError{Host: host, Reason: "security " + m}
	}
	// Cloudflare Access redirects to its login page (followed by net/http, not by the
	// websocket dialer).
	if loc := resp.Header.Get("Location"); strings.Contains(loc, ".cloudflareaccess.com") ||
		strings.HasSuffix(host, ".cloudflareaccess.com") {
		return &CloudflareBlockError{Host: host, Reason: "Cloudflare Access login required"}
	}
	fromCloudflare := strings.EqualFold(resp.Header.Get("Server"), "cloudflare")
	html := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html")
	if fromCloudflare && html && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests) {
		return &CloudflareBlockError{Host: host, Reason: fmt.Sprintf("HTTP %d challenge page", resp.StatusCode)}
	}
	return nil
}
