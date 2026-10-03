package aastro

import (
	"bytes"
	"errors"
	"io"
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

// readRequestBody reads body, failing with errBodyTooLarge once it goes past
// maxSize. A nil body reads as empty. Closing body is left to the caller.
func readRequestBody(body io.Reader, maxSize int64) (requestBody, error) {
	if body == nil {
		return memoryBody(nil), nil
	}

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
