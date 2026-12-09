package pairing

import (
	"context"
	"crypto/ed25519"
	"errors"
	"time"

	"github.com/pterodactyl/wings/tunnel"
)

// Claim is what a node receives once its code has been claimed in the Panel.
type Claim struct {
	NodeUUID      string
	Configuration string
}

// Pairer requests a code, reports it, and waits until it is claimed, fetching a fresh code
// whenever one expires. It retries network errors forever (until ctx ends).
type Pairer struct {
	API    *API
	Key    ed25519.PrivateKey
	System SystemInfo

	// OnCode is called for every new code (show it to the person).
	OnCode func(Code)
	// OnError is called for transient errors (log them).
	OnError func(error)

	PollWait   time.Duration // long-poll duration, default 25s
	MinBackoff time.Duration // default 2s
	MaxBackoff time.Duration // default 60s
}

func (p *Pairer) defaults() {
	if p.PollWait <= 0 {
		p.PollWait = 25 * time.Second
	}
	if p.MinBackoff <= 0 {
		p.MinBackoff = 2 * time.Second
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = 60 * time.Second
	}
}

func (p *Pairer) fail(err error) {
	if p.OnError != nil && err != nil {
		p.OnError(err)
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Run blocks until the node is claimed or ctx ends.
func (p *Pairer) Run(ctx context.Context) (Claim, error) {
	p.defaults()
	attempt := 0
	for {
		code, err := p.API.RequestCode(ctx, p.Key, p.System)
		if err != nil {
			if ctx.Err() != nil {
				return Claim{}, ctx.Err()
			}
			p.fail(err)
			if err := sleep(ctx, tunnel.Backoff(attempt, p.MinBackoff, p.MaxBackoff)); err != nil {
				return Claim{}, err
			}
			attempt++
			continue
		}
		attempt = 0
		if p.OnCode != nil {
			p.OnCode(code)
		}

		claim, err := p.wait(ctx, code)
		if err == nil {
			return claim, nil
		}
		if ctx.Err() != nil {
			return Claim{}, ctx.Err()
		}
		// errCodeExpired: loop round for a fresh code.
	}
}

var errCodeExpired = errors.New("pairing code expired")

func (p *Pairer) wait(ctx context.Context, code Code) (Claim, error) {
	errs := 0
	for {
		// The Panel decides when a code has expired (it says so in the poll answer); the
		// local check only guards against a Panel that never does, and leaves room for a
		// claim made just before expiry.
		if !code.ExpiresAt.IsZero() && time.Now().After(code.ExpiresAt.Add(time.Minute)) {
			return Claim{}, errCodeExpired
		}
		started := time.Now()
		res, err := p.API.Poll(ctx, code, p.PollWait)
		if err != nil {
			if ctx.Err() != nil {
				return Claim{}, ctx.Err()
			}
			p.fail(err)
			if err := sleep(ctx, tunnel.Backoff(errs, p.MinBackoff, p.MaxBackoff/2)); err != nil {
				return Claim{}, err
			}
			errs++
			continue
		}
		errs = 0
		switch res.Status {
		case "claimed":
			if res.NodeUUID == "" || res.Configuration == "" {
				p.fail(errors.New("panel reported the code as claimed without a configuration"))
				if err := sleep(ctx, p.MinBackoff); err != nil {
					return Claim{}, err
				}
				continue
			}
			return Claim{NodeUUID: res.NodeUUID, Configuration: res.Configuration}, nil
		case "expired":
			return Claim{}, errCodeExpired
		}
		// pending: the Panel normally holds the request open; if it answered at once, pace
		// the loop so a misbehaving proxy cannot turn this into a busy loop.
		if time.Since(started) < time.Second {
			if err := sleep(ctx, time.Second); err != nil {
				return Claim{}, err
			}
		}
	}
}
