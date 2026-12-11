package installers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// maxResumes is how often a download is resumed after its connection drops.
const maxResumes = 8

// resumingReader reads a download, reconnecting with a Range request from
// where it stopped when the connection drops (CDNs cut long downloads).
type resumingReader struct {
	ctx     context.Context
	c       *Context
	url     string
	body    io.ReadCloser
	n       int64
	resumes int
}

// open starts a resumable download.
func (c *Context) open(ctx context.Context, url string) (io.ReadCloser, error) {
	resp, err := c.get(ctx, url)
	if err != nil {
		return nil, err
	}
	return &resumingReader{ctx: ctx, c: c, url: url, body: resp.Body}, nil
}

func (r *resumingReader) reconnect() error {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", r.n))
	resp, err := r.c.client().Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return fmt.Errorf("the download cannot be resumed (%s)", resp.Status)
	}
	r.body = resp.Body
	return nil
}

func (r *resumingReader) Read(p []byte) (int, error) {
	for {
		if r.body == nil {
			if err := r.reconnect(); err != nil {
				return 0, err
			}
		}
		k, err := r.body.Read(p)
		r.n += int64(k)
		if err == nil || errors.Is(err, io.EOF) {
			return k, err
		}
		// The connection dropped: resume on the next read.
		r.body.Close()
		r.body = nil
		if r.ctx.Err() != nil {
			return k, r.ctx.Err()
		}
		r.resumes++
		if r.resumes > maxResumes {
			return k, err
		}
		r.c.log("The connection dropped; resuming the download")
		if k > 0 {
			return k, nil
		}
		select {
		case <-time.After(time.Duration(r.resumes) * time.Second):
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
}

func (r *resumingReader) Close() error {
	if r.body == nil {
		return nil
	}
	return r.body.Close()
}
