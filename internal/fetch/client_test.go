package fetch

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// client is Client with p's policy.
func client(p *retry) *http.Client { return &http.Client{Transport: transport{p}} }

// An API's bad moment is asked again as a download's is, and what the server said last is the
// answer when it lasts: the caller reads the status and the body it would have without retries.
func TestAnAPIsBadMomentIsAskedAgain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		method  string
		answers []http.HandlerFunc
		status  int
		body    string
		asked   int32
		waits   []time.Duration
		said    string
	}{
		{name: "a bad gateway, then the answer", method: http.MethodGet, answers: []http.HandlerFunc{status(502), body("ok")},
			status: 200, body: "ok", asked: 2, waits: []time.Duration{4 * time.Second},
			said: "GET http://127.0.0.1"},
		{name: "a HEAD, as a GET", method: http.MethodHead, answers: []http.HandlerFunc{status(503), status(200)},
			status: 200, asked: 2, waits: []time.Duration{4 * time.Second}},
		{name: "unavailable throughout", method: http.MethodGet, answers: []http.HandlerFunc{status(500), func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Server Error", http.StatusBadGateway)
		}},
			status: 502, body: "Server Error\n", asked: 5,
			waits: []time.Duration{4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second},
			said:  "answered 502 Bad Gateway, trying again in 32s (attempt 5/5)"},
		{name: "rate limited for as long as the server says", method: http.MethodGet, answers: []http.HandlerFunc{status(429, "Retry-After", "20"), body("ok")},
			status: 200, body: "ok", asked: 2, waits: []time.Duration{20 * time.Second}},
		{name: "a refusal is the answer", method: http.MethodGet, answers: []http.HandlerFunc{status(403)}, status: 403, asked: 1},
		{name: "so is a page that is not there", method: http.MethodGet, answers: []http.HandlerFunc{http.NotFound}, status: 404, body: "404 page not found\n", asked: 1},
		// A POST that got no answer may have been done: it is sent once, whatever came back.
		{name: "a POST is sent once", method: http.MethodPost, answers: []http.HandlerFunc{status(502), body("ok")}, status: 502, asked: 1},
		{name: "a PATCH is sent once", method: http.MethodPatch, answers: []http.HandlerFunc{status(503), body("ok")}, status: 503, asked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, asked := answers(t, tc.answers...)
			p, waits, said := waiting()
			req, err := http.NewRequestWithContext(t.Context(), tc.method, srv.URL, nil)
			require.NoError(t, err)
			resp, err := client(&p).Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, tc.body, string(got))
			assert.Equal(t, tc.asked, asked.Load(), "requests")
			assert.Equal(t, tc.waits, *waits, "waits")
			assert.Contains(t, said.String(), tc.said)
		})
	}
}

// No connection at all is asked again the whole budget, and then is the error.
func TestAnAPIThatDoesNotAnswerIsAskedAgain(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	p, waits, _ := waiting()
	resp, err := client(&p).Get("http://" + addr + "/")
	if err == nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
	assert.ErrorContains(t, err, "(tried 5 times)")
	assert.Len(t, *waits, 4)

	// A malformed answer is not the network's moment: it is not asked again.
	srv, asked := answers(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			panic(err)
		}
		_, _ = buf.WriteString("not http\r\n\r\n")
		_ = buf.Flush()
		_ = conn.Close()
	})
	p, waits, _ = waiting()
	resp, err = client(&p).Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "tried")
	assert.Equal(t, int32(1), asked.Load())
	assert.Empty(t, *waits)
}

// A caller that gives up is told so, not handed the bad moment it gave up waiting out.
func TestAnAPICallerThatGivesUpIsToldSo(t *testing.T) {
	srv, asked := answers(t, status(503))
	ctx, cancel := context.WithCancelCause(t.Context())
	gaveUp := context.Canceled
	p := standard
	p.log = io.Discard
	p.sleep = func(ctx context.Context, d time.Duration) error {
		cancel(gaveUp)
		return sleep(ctx, d)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := client(&p).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, gaveUp)
	assert.Equal(t, int32(1), asked.Load())
}

// Hurried takes the waits away for the test that asks, and gives them back after it.
func TestHurriedIsOnlyForTheTestThatAsks(t *testing.T) {
	t.Run("hurried", func(t *testing.T) {
		Hurried(t)
		srv, asked := answers(t, status(502), body("ok"))
		start := time.Now()
		resp, err := Client.Get(srv.URL)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, int32(2), asked.Load())
		assert.Less(t, time.Since(start), time.Second)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, standard.sleep(ctx, time.Hour), context.Canceled, "a caller that gave up is not kept")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, standard.sleep(ctx, time.Hour), context.DeadlineExceeded, "the wait is back")
}

// The token is the environment's, GITHUB_TOKEN first, and gh's login when it holds none; with
// neither there is none, and the API is asked anonymously.
func TestTheTokenIsTheEnvironmentsThenGHs(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\n[ \"$*\" = \"auth token\" ] && echo ' from-gh '\n"), 0o700)) //nolint:gosec // a program the test runs
	t.Setenv("PATH", bin)
	for _, tc := range []struct{ github, gh, want string }{
		{github: "a", gh: "b", want: "a"},
		{gh: "b", want: "b"},
		{want: "from-gh"},
	} {
		t.Setenv("GITHUB_TOKEN", tc.github)
		t.Setenv("GH_TOKEN", tc.gh)
		assert.Equal(t, tc.want, Token(t.Context()))
	}
	t.Setenv("PATH", t.TempDir())
	assert.Empty(t, Token(t.Context()), "no gh")
}
