//go:build integration

package integration

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Limits of the /memory-body and /disk-body flows in testdata/gateway.yaml.tmpl.
const (
	bodyMaxSize     = 1 << 20 // max_size: 1MiB
	bodyMemoryLimit = 1 << 10 // memory_limit: 1KiB (/disk-body only)

	spillCleanupTimeout = 2 * time.Second
)

// TestRequestBody checks where the gateway buffers a request body: in memory
// up to request_body.memory_limit, in a temp_dir file past it. Every body is
// random, so the upstream can tell its own body's file from those of cases
// running in parallel (see postResponse.OnDisk).
func TestRequestBody(t *testing.T) {
	t.Parallel()

	runCases(t, []tc{
		bodyCase("no memory_limit keeps a body in memory", "/memory-body", 1000, true, false),
		bodyCase("no memory_limit keeps a chunked body in memory", "/memory-body", 64<<10, false, false),
		bodyCase("body under memory_limit stays in memory", "/disk-body", 512, true, false),
		bodyCase("chunked body exactly at memory_limit stays in memory", "/disk-body", bodyMemoryLimit, false, false),
		bodyCase("chunked body one byte past memory_limit goes to disk", "/disk-body", bodyMemoryLimit+1, false, true),
		bodyCase("body with Content-Length past memory_limit goes to disk", "/disk-body", 64<<10, true, true),
		bodyCase("chunked body past memory_limit goes to disk", "/disk-body", 64<<10, false, true),
		bodyCase("body exactly at max_size goes to disk", "/disk-body", bodyMaxSize, true, true),
		{
			name:    "body with Content-Length past max_size is rejected",
			path:    "/disk-body?echo_body=1",
			method:  http.MethodPost,
			reqBody: bytes.NewReader(randomBytes(bodyMaxSize + 1)),
			want: expect{
				status: http.StatusRequestEntityTooLarge,
			},
		},
		// Unknown length: the gateway only finds out mid-copy, with the
		// file already on disk, and has to remove it.
		{
			name:    "chunked body past max_size is rejected and its file removed",
			path:    "/disk-body?echo_body=1",
			method:  http.MethodPost,
			reqBody: chunked(randomBytes(bodyMaxSize + 1)),
			want: expect{
				status:    http.StatusRequestEntityTooLarge,
				validator: spillRemoved(func(data []byte) bool { return len(data) > bodyMaxSize }),
			},
		},
	})
}

// bodyCase posts size random bytes to path through the echo_body upstream and
// expects the upstream to receive them intact, from a temp file if onDisk.
// withLength sends Content-Length, otherwise the body goes out chunked.
// The file, if any, must be gone once the response is in.
func bodyCase(name, path string, size int, withLength, onDisk bool) tc {
	data := randomBytes(size)
	hex := sha256Hex(data)

	var reqBody io.Reader = bytes.NewReader(data)
	if !withLength {
		reqBody = chunked(data)
	}

	return tc{
		name:    name,
		path:    path + "?echo_body=1",
		method:  http.MethodPost,
		reqBody: reqBody,
		want: expect{
			status: http.StatusCreated,
			json: j{
				"hex":     hex,
				"on_disk": strconv.FormatBool(onDisk),
			},
			validator: spillRemoved(func(data []byte) bool { return sha256Hex(data) == hex }),
		},
	}
}

// spillRemoved returns a validator waiting for every temp_dir file matching
// match to go away. The gateway removes the file after the upstream call,
// which may land a moment after the client has its response.
func spillRemoved(match func([]byte) bool) func() bool {
	return func() bool {
		deadline := time.Now().Add(spillCleanupTimeout)

		for spilled(match) {
			if time.Now().After(deadline) {
				return false
			}

			time.Sleep(20 * time.Millisecond)
		}

		return true
	}
}

// spilled reports whether the gateway's temp_dir holds a request body file
// whose contents satisfy match. Files vanishing mid-scan are skipped: other
// cases create and remove theirs concurrently.
func spilled(match func([]byte) bool) bool {
	paths, _ := filepath.Glob(filepath.Join(env.tempDir, "aastro-body-*"))

	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err == nil && match(data) {
			return true
		}
	}

	return false
}

// chunked hides data's length from http.NewRequest, so the client sends it
// with Transfer-Encoding: chunked and the gateway sees ContentLength -1.
func chunked(data []byte) io.Reader {
	return io.MultiReader(bytes.NewReader(data))
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return b
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}
