package router

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/relay"
)

type fakeRelay struct {
	provider string
	pangolin *relay.PangolinCredentials
	unlinked bool
	err      error
}

func (f *fakeRelay) Status() relay.Status {
	return relay.Status{Provider: f.provider, State: relay.StateOK}
}
func (f *fakeRelay) Configure(p string, c *relay.PangolinCredentials) error {
	if f.err != nil {
		return f.err
	}
	f.provider, f.pangolin = p, c
	return nil
}
func (f *fakeRelay) LinkPlayit() (string, error) { return "https://playit.gg/claim/abc", f.err }
func (f *fakeRelay) UnlinkPlayit() error         { f.unlinked = true; return f.err }

func relayRequest(t *testing.T, h gin.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, "/api/relay", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h(c)
	return rec
}

func TestRelayEndpoints(t *testing.T) {
	f := &fakeRelay{provider: relay.ProviderDirect}
	Relay = f
	defer func() { Relay = nil }()

	if rec := relayRequest(t, getRelay, "GET", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"provider":"direct"`) {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	rec := relayRequest(t, putRelay, "PUT", `{"provider":"pangolin","pangolin":{"endpoint":"https://p.example.com","site_id":"a","secret":"b"}}`)
	if rec.Code != 200 || f.provider != "pangolin" || f.pangolin == nil || f.pangolin.Secret != "b" {
		t.Fatalf("PUT: %d %s %+v", rec.Code, rec.Body, f)
	}
	if rec := relayRequest(t, postRelayPlayitLink, "POST", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "playit.gg/claim/abc") {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	if rec := relayRequest(t, deleteRelayPlayit, "DELETE", ""); rec.Code != 204 || !f.unlinked {
		t.Fatalf("unlink: %d", rec.Code)
	}

	f.err = relay.ErrUnknownProvider
	if rec := relayRequest(t, putRelay, "PUT", `{"provider":"ngrok"}`); rec.Code != 422 {
		t.Fatalf("invalid provider: %d", rec.Code)
	}
	f.err = errors.New("disk full")
	if rec := relayRequest(t, putRelay, "PUT", `{"provider":"direct"}`); rec.Code != 500 {
		t.Fatalf("save error: %d", rec.Code)
	}
}

func TestRelayUnavailable(t *testing.T) {
	Relay = nil
	if rec := relayRequest(t, getRelay, "GET", ""); rec.Code != 503 {
		t.Fatalf("code = %d", rec.Code)
	}
}
