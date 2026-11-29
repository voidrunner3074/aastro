package aastro

import (
	"bytes"
	"errors"
	"io"
	"os"
)

var errBodyTooLarge = errors.New("request body too large")

// requestBody is a client request body, read once and replayable for every
// upstream call and retry attempt.
type requestBody interface {
	// NewReader returns an independent reader positioned at the start.
	NewReader() io.Reader
	Len() int64
	// Close releases what backs the body. It must be called once every
	// reader is done.
	Close() error
}

// memoryBody is a requestBody held in memory.
type memoryBody []byte

func (b memoryBody) NewReader() io.Reader { return bytes.NewReader(b) }
func (b memoryBody) Len() int64           { return int64(len(b)) }
func (memoryBody) Close() error           { return nil }

// diskBody is a requestBody held in a temporary file.
type diskBody struct {
	file *os.File
	size int64
}

// NewReader reads through ReadAt (pread), which is safe for concurrent use,
// so parallel upstream calls need no locking.
func (b *diskBody) NewReader() io.Reader { return io.NewSectionReader(b.file, 0, b.size) }
func (b *diskBody) Len() int64           { return b.size }

// Close closes and removes the temporary file.
func (b *diskBody) Close() error {
	return errors.Join(b.file.Close(), os.Remove(b.file.Name()))
}

// readRequestBody reads body, failing with errBodyTooLarge once it goes past
// limits.maxSize. Bodies over limits.memoryLimit are written to a temporary
// file in limits.tempDir; a zero memoryLimit keeps every body in memory.
// contentLength is the declared length, -1 if unknown. A nil body reads as
// empty. Closing body is left to the caller.
func readRequestBody(body io.Reader, contentLength int64, limits requestBodyLimits) (requestBody, error) {
	if body == nil {
		return memoryBody(nil), nil
	}

	if contentLength > limits.maxSize {
		return nil, errBodyTooLarge
	}

	if limits.memoryLimit <= 0 {
		return readToMemory(body, limits.maxSize)
	}

	if contentLength > limits.memoryLimit {
		return spillToDisk(body, limits.maxSize, limits.tempDir)
	}

	// Length unknown (chunked) or small: read one byte past memoryLimit to
	// tell "fits in memory" from "has to go to disk".
	head, err := io.ReadAll(io.LimitReader(body, limits.memoryLimit+1))
	if err != nil {
		return nil, err
	}

	if int64(len(head)) <= limits.memoryLimit {
		return memoryBody(head), nil
	}

	return spillToDisk(io.MultiReader(bytes.NewReader(head), body), limits.maxSize, limits.tempDir)
}

func readToMemory(body io.Reader, maxSize int64) (requestBody, error) {
	// Read one byte past the limit: LimitReader stops at the limit with
	// io.EOF, so the extra byte is the only way to tell "ended exactly at
	// the limit" from "was cut off".
	data, err := io.ReadAll(io.LimitReader(body, maxSize+1))
	if err != nil {
		return nil, err
	}

	if int64(len(data)) > maxSize {
		return nil, errBodyTooLarge
	}

	return memoryBody(data), nil
}

// spillToDisk copies body into a new temporary file in dir (os.TempDir() if
// empty). The file is removed on any failure.
func spillToDisk(body io.Reader, maxSize int64, dir string) (_ requestBody, err error) {
	f, err := os.CreateTemp(dir, "aastro-body-*")
	if err != nil {
		return nil, err
	}

	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()

	n, err := io.Copy(f, io.LimitReader(body, maxSize+1))
	if err != nil {
		return nil, err
	}

	if n > maxSize {
		return nil, errBodyTooLarge
	}

	return &diskBody{file: f, size: n}, nil
}
