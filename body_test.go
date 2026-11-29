package aastro

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadRequestBody(t *testing.T) {
	t.Run("accepts a body exactly at the limit", func(t *testing.T) {
		body, err := readRequestBody(strings.NewReader("12345"), -1, memLimits(5))
		require.NoError(t, err)
		assert.Equal(t, int64(5), body.Len())
	})

	t.Run("rejects a body one byte over the limit", func(t *testing.T) {
		_, err := readRequestBody(strings.NewReader("123456"), -1, memLimits(5))
		assert.ErrorIs(t, err, errBodyTooLarge)
	})

	t.Run("reads a nil body as empty", func(t *testing.T) {
		body, err := readRequestBody(nil, -1, memLimits(5))
		require.NoError(t, err)
		assert.Equal(t, int64(0), body.Len())
	})

	t.Run("passes read errors through", func(t *testing.T) {
		readErr := errors.New("connection reset")
		_, err := readRequestBody(io.MultiReader(strings.NewReader("12"), errReader{readErr}), -1, memLimits(5))
		assert.ErrorIs(t, err, readErr)
	})

	t.Run("every reader starts from the beginning", func(t *testing.T) {
		body, err := readRequestBody(strings.NewReader("hello"), -1, memLimits(5))
		require.NoError(t, err)

		for range 2 {
			got, readErr := io.ReadAll(body.NewReader())
			require.NoError(t, readErr)
			assert.Equal(t, "hello", string(got))
		}
	})
}

func TestReadRequestBody_Disk(t *testing.T) {
	diskLimits := func(t *testing.T) requestBodyLimits {
		return requestBodyLimits{maxSize: 10, memoryLimit: 4, tempDir: t.TempDir()}
	}

	t.Run("a body at memory_limit stays in memory", func(t *testing.T) {
		limits := diskLimits(t)

		body, err := readRequestBody(strings.NewReader("1234"), -1, limits)
		require.NoError(t, err)
		assert.IsType(t, memoryBody(nil), body)
		assertNoTempFiles(t, limits.tempDir)
	})

	t.Run("a chunked body past memory_limit goes to disk mid-read", func(t *testing.T) {
		limits := diskLimits(t)

		body, err := readRequestBody(strings.NewReader("12345"), -1, limits)
		require.NoError(t, err)
		require.IsType(t, &diskBody{}, body)
		assert.Equal(t, int64(5), body.Len())

		got, err := io.ReadAll(body.NewReader())
		require.NoError(t, err)
		assert.Equal(t, "12345", string(got))

		require.NoError(t, body.Close())
		assertNoTempFiles(t, limits.tempDir)
	})

	t.Run("a declared length past memory_limit goes straight to disk", func(t *testing.T) {
		limits := diskLimits(t)

		body, err := readRequestBody(strings.NewReader("12345"), 5, limits)
		require.NoError(t, err)
		require.IsType(t, &diskBody{}, body)
		require.NoError(t, body.Close())
	})

	t.Run("a declared length past max_size is rejected before reading", func(t *testing.T) {
		limits := diskLimits(t)

		_, err := readRequestBody(strings.NewReader("12345678901"), 11, limits)
		require.ErrorIs(t, err, errBodyTooLarge)
		assertNoTempFiles(t, limits.tempDir)
	})

	t.Run("going past max_size removes the partial file", func(t *testing.T) {
		limits := diskLimits(t)

		_, err := readRequestBody(strings.NewReader("12345678901"), -1, limits)
		require.ErrorIs(t, err, errBodyTooLarge)
		assertNoTempFiles(t, limits.tempDir)
	})

	t.Run("a read error removes the partial file", func(t *testing.T) {
		limits := diskLimits(t)
		readErr := errors.New("connection reset")

		_, err := readRequestBody(io.MultiReader(strings.NewReader("123456"), errReader{readErr}), -1, limits)
		require.ErrorIs(t, err, readErr)
		assertNoTempFiles(t, limits.tempDir)
	})

	t.Run("concurrent readers see the same content", func(t *testing.T) {
		limits := diskLimits(t)

		body, err := readRequestBody(strings.NewReader("0123456789"), -1, limits)
		require.NoError(t, err)
		defer body.Close()

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				got, readErr := io.ReadAll(body.NewReader())
				require.NoError(t, readErr)
				assert.Equal(t, "0123456789", string(got))
			})
		}
		wg.Wait()
	})
}

//nolint:unparam // for tests
func memLimits(maxSize int64) requestBodyLimits {
	return requestBodyLimits{maxSize: maxSize}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestSetRequestBody(t *testing.T) {
	t.Run("sets length and a replayable GetBody", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		setRequestBody(req, memoryBody("hello"))

		assert.Equal(t, int64(5), req.ContentLength)

		for range 2 {
			rc, err := req.GetBody()
			require.NoError(t, err)

			got, _ := io.ReadAll(rc)
			assert.Equal(t, "hello", string(got))
		}
	})

	t.Run("treats nil and empty bodies as no body", func(t *testing.T) {
		for _, body := range []requestBody{nil, memoryBody(nil)} {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			setRequestBody(req, body)

			assert.Equal(t, int64(0), req.ContentLength)
			assert.Equal(t, http.NoBody, req.Body)
		}
	})
}

// The body is read from the client once but sent to the upstream on every
// attempt, so each attempt must see all of it.
func TestRequestBody_Replay(t *testing.T) {
	t.Run("every retry attempt gets the full body", func(t *testing.T) {
		var (
			mu     sync.Mutex
			bodies []string
		)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)

			mu.Lock()
			bodies = append(bodies, string(b))
			n := len(bodies)
			mu.Unlock()

			if n < 3 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		f := newTestFlow([]upstream{
			newTestUpstream(server.URL, withMethod(http.MethodPut), withPolicy(upstreamPolicy{
				retry: retryPolicy{
					maxRetries:      3,
					retryOnStatuses: []int{http.StatusInternalServerError},
					backoffDelay:    time.Millisecond,
				},
			})),
		})

		req := httptest.NewRequest(http.MethodPut, "/", bytes.NewBufferString("payload"))
		results := newTestScatter().scatter(f, req)

		require.Len(t, results, 1)
		require.Nil(t, results[0].err)
		assert.Equal(t, []string{"payload", "payload", "payload"}, bodies)
	})

	t.Run("a 307 redirect replays the body", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/final" {
				http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
				return
			}

			_, _ = io.Copy(w, r.Body)
		}))
		defer server.Close()

		up := newTestUpstream(server.URL, withMethod(http.MethodPost))
		up.client = &http.Client{} // follows redirects, like follow_redirects: true

		f := newTestFlow([]upstream{up})

		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString("payload"))
		resp, ok := newTestScatter().call(f, req)

		require.True(t, ok)
		require.Nil(t, resp.err)
		assert.Equal(t, "payload", string(resp.body))
	})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }
