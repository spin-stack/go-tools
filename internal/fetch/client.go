package fetch

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Client is how a tool here asks an API: a GET or a HEAD rides out a server's bad moment as a
// download does, with the same policy, and what the server answered when the attempts ran out is
// the answer. Any other method is sent once, since one that got no answer may still have been
// done. GitHub's API answers 502 for a request it answers a minute later (2026-12-03 failed
// spin's main three times in a row at proven base).
var Client = &http.Client{Transport: transport{&standard}}

type transport struct{ p *retry }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := cmp.Or(http.DefaultClient.Transport, http.DefaultTransport)
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return base.RoundTrip(req)
	}
	var resp *http.Response
	err := t.p.loop(req.Context(), func() error {
		resp = nil
		r, err := base.RoundTrip(req)
		if err != nil {
			if transient(err) {
				return &again{err: err}
			}
			return err
		}
		if !passing(r.StatusCode) {
			resp = r
			return nil
		}
		// Read now, so the connection is free while the wait lasts, and kept: it is the answer when
		// no later attempt gives a better one.
		said, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10)) // mutate-exempt: a bound on an error's body, which GitHub keeps to a line
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(said))
		resp = r
		return &again{err: fmt.Errorf("%s %s answered %s", req.Method, req.URL.Redacted(), r.Status), after: retryAfter(r.Header.Get("Retry-After"))}
	})
	if req.Context().Err() != nil {
		return nil, context.Cause(req.Context())
	}
	if err != nil && resp == nil {
		return nil, err
	}
	return resp, nil
}

// Hurried waits none of the waits of Client and of the downloads here until the test that calls
// it ends: a caller's test of a server's bad moment, without sitting out the backoff. A test that
// calls it is not parallel, as the policy is the process's.
func Hurried(t interface{ Cleanup(func()) }) {
	was := standard.sleep
	standard.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	t.Cleanup(func() { standard.sleep = was })
}
