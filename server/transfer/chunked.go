package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Sending a transfer in chunks; the destination's side, and why, is described in
// router/router_transfer_sessions.go.

// maxChunk is the largest chunk sent, whatever the destination allows.
const maxChunk int64 = 48 << 20

// chunkAttempts is how many times one request is tried before the transfer fails.
const chunkAttempts = 6

// errNoSessions means the destination node predates chunked transfers.
var errNoSessions = errors.New("the destination node does not take transfers in chunks")

// retryDelay is how long to wait before trying a request again; a variable for tests.
var retryDelay = func(attempt int) time.Duration {
	return min(time.Duration(1<<attempt)*time.Second, 30*time.Second)
}

// finalError is a failure that trying again will not fix.
type finalError struct{ error }

func (e finalError) Unwrap() error { return e.error }

type sessionReply struct {
	ID        string `json:"id"`
	ChunkSize int64  `json:"chunk_size"`
	Received  *int64 `json:"received"`
	Error     string `json:"error"`
}

func readReply(res *http.Response) sessionReply {
	var v sessionReply
	_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&v)
	return v
}

func describe(res *http.Response, v sessionReply) string {
	if v.Error != "" {
		return fmt.Sprintf("%d: %s", res.StatusCode, v.Error)
	}
	return strconv.Itoa(res.StatusCode)
}

// pushChunked sends the archive to the destination in chunks. It returns errNoSessions,
// before reading any of the archive, if the destination cannot take it that way.
func (t *Transfer) pushChunked(ctx context.Context, url, token string, a *Archive) ([]byte, error) {
	client := &http.Client{}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/session", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to reach the destination node: %w", err)
	}
	sess := readReply(res)
	res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed:
		return nil, errNoSessions
	case res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the destination node refused the transfer (%s)", describe(res, sess))
	case sess.ID == "":
		return nil, errors.New("the destination node did not start the transfer")
	}
	sessURL := url + "/session/" + sess.ID

	chunk := maxChunk
	if sess.ChunkSize > 0 && sess.ChunkSize < chunk {
		chunk = max(sess.ChunkSize, 1<<20)
	}

	sent, sum, err := t.sendChunks(ctx, client, sessURL, chunk, a)
	if err == nil {
		var v []byte
		v, err = t.completeSession(ctx, client, sessURL, sent, sum)
		if err == nil {
			return v, nil
		}
	}
	t.abortSession(client, sessURL)
	return nil, err
}

// sendChunks streams the archive into chunks and sends them in order, returning how
// many bytes were sent and their checksum.
func (t *Transfer) sendChunks(ctx context.Context, client *http.Client, sessURL string, chunk int64, a *Archive) (int64, string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	pr, pw := io.Pipe()
	defer pr.Close() // stops the archive if sending fails
	streamed := make(chan error, 1)
	go func() {
		err := a.Stream(ctx, pw)
		_ = pw.CloseWithError(err)
		streamed <- err
	}()

	h := sha256.New()
	buf := make([]byte, chunk)
	var offset int64
	for {
		n, rerr := io.ReadFull(pr, buf)
		if n > 0 {
			h.Write(buf[:n])
			if err := t.putChunk(ctx, client, sessURL, offset, buf[:n]); err != nil {
				return 0, "", err
			}
			offset += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return 0, "", ctx.Err()
			}
			return 0, "", fmt.Errorf("failed to archive the server: %w", rerr)
		}
	}
	if err := <-streamed; err != nil {
		return 0, "", fmt.Errorf("failed to archive the server: %w", err)
	}
	return offset, hex.EncodeToString(h.Sum(nil)), nil
}

// retry runs one request until it succeeds, fails for good, or has been tried
// chunkAttempts times.
func (t *Transfer) retry(ctx context.Context, what string, try func(attempt int) error) error {
	for attempt := 0; ; attempt++ {
		err := try(attempt)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var final finalError
		if errors.As(err, &final) || attempt+1 >= chunkAttempts {
			return err
		}
		t.Log().WithError(err).Warn("failed to " + what + "; trying again")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryDelay(attempt)):
		}
	}
}

func (t *Transfer) putChunk(ctx context.Context, client *http.Client, sessURL string, offset int64, data []byte) error {
	end := offset + int64(len(data))
	return t.retry(ctx, "send part of the archive", func(int) error {
		// Generous for a slow connection: 48 MiB at 1 Mbit/s takes under seven minutes.
		rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		req, err := http.NewRequestWithContext(rctx, http.MethodPut, sessURL+"?offset="+strconv.FormatInt(offset, 10), bytes.NewReader(data))
		if err != nil {
			return finalError{err}
		}
		req.ContentLength = int64(len(data))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Accept", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		v := readReply(res)
		res.Body.Close()

		switch res.StatusCode {
		case http.StatusOK:
			if v.Received != nil && *v.Received != end {
				return finalError{fmt.Errorf("the destination node has %d bytes of the archive, expected %d", *v.Received, end)}
			}
			return nil
		case http.StatusConflict:
			switch {
			case v.Received != nil && *v.Received == end:
				return nil // an earlier try arrived, but its answer did not
			case v.Received != nil && *v.Received == offset:
				return fmt.Errorf("the destination node is busy (%s)", describe(res, v))
			}
			return finalError{fmt.Errorf("the destination node stopped the transfer (%s)", describe(res, v))}
		case http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnauthorized, http.StatusForbidden:
			return finalError{fmt.Errorf("the destination node refused part of the archive (%s)", describe(res, v))}
		}
		return fmt.Errorf("the destination node did not take part of the archive (%s)", describe(res, v))
	})
}

func (t *Transfer) completeSession(ctx context.Context, client *http.Client, sessURL string, size int64, sum string) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{"size": size, "checksum": sum})
	var reply []byte
	err := t.retry(ctx, "finish the transfer", func(attempt int) error {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		req, err := http.NewRequestWithContext(rctx, http.MethodPost, sessURL+"/complete", bytes.NewReader(body))
		if err != nil {
			return finalError{err}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		var v sessionReply
		_ = json.Unmarshal(raw, &v)

		switch {
		case res.StatusCode == http.StatusAccepted || res.StatusCode == http.StatusOK:
			reply = raw
			return nil
		case res.StatusCode == http.StatusConflict && attempt > 0:
			// An earlier try arrived, but its answer did not. Had the destination given up
			// instead, it has told the Panel so itself.
			reply = raw
			return nil
		case res.StatusCode >= 500:
			return fmt.Errorf("the destination node could not finish the transfer (%s)", describe(res, v))
		}
		return finalError{fmt.Errorf("the destination node did not accept the archive (%s)", describe(res, v))}
	})
	return reply, err
}

// abortSession tells the destination to discard what it received; it would give up on
// its own after a while anyway.
func (t *Transfer) abortSession(client *http.Client, sessURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sessURL+"/abort", nil)
	if err != nil {
		return
	}
	if res, err := client.Do(req); err == nil {
		res.Body.Close()
	}
}
