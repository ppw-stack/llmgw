package protocol

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// maxSSELineBytes caps a single SSE line so a runaway upstream cannot
	// exhaust gateway memory while still accommodating large tool payloads.
	maxSSELineBytes = 16 << 20
)

// SSEFrame is one Server-Sent Event delimited by a blank line.
type SSEFrame struct {
	Event string
	Data  []byte
}

// SSEReader parses an HTTP SSE body into discrete frames with an optional
// per-read idle timeout.
type SSEReader struct {
	body      io.ReadCloser
	reader    *bufio.Reader
	idle      time.Duration
	idleTimer *time.Timer
	eof       bool
}

// NewSSEReader wraps body with a buffered SSE frame reader. Call Close when
// finished to stop any idle timer.
func NewSSEReader(body io.ReadCloser, idle time.Duration) *SSEReader {
	r := &SSEReader{
		body:   body,
		reader: bufio.NewReaderSize(body, 32<<10),
		idle:   idle,
	}
	if idle > 0 {
		r.idleTimer = time.AfterFunc(idle, func() { _ = body.Close() })
	}
	return r
}

// Close releases the idle timer without closing the underlying body (the
// caller owns body.Close).
func (r *SSEReader) Close() {
	if r.idleTimer != nil {
		r.idleTimer.Stop()
	}
}

// Next returns the next non-empty SSE frame, or io.EOF when the stream ends.
func (r *SSEReader) Next() (SSEFrame, error) {
	if r.eof {
		return SSEFrame{}, io.EOF
	}
	var (
		eventName string
		dataBuf   bytes.Buffer
		hasData   bool
	)
	for {
		line, err := r.readLine()
		if len(line) > 0 {
			if r.idleTimer != nil {
				r.idleTimer.Reset(r.idle)
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return SSEFrame{}, err
		}

		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			if hasData {
				cp := make([]byte, dataBuf.Len())
				copy(cp, dataBuf.Bytes())
				if errors.Is(err, io.EOF) {
					r.eof = true
				}
				return SSEFrame{Event: eventName, Data: cp}, nil
			}
			eventName = ""
			if errors.Is(err, io.EOF) {
				r.eof = true
				return SSEFrame{}, io.EOF
			}
			continue
		}

		// Ignore SSE comment lines.
		if trimmed[0] != ':' {
			field, value := splitSSEField(trimmed)
			switch field {
			case "event":
				eventName = string(value)
			case "data":
				if hasData {
					dataBuf.WriteByte('\n')
				}
				dataBuf.Write(value)
				hasData = true
			}
		}

		if errors.Is(err, io.EOF) {
			r.eof = true
			if hasData {
				cp := make([]byte, dataBuf.Len())
				copy(cp, dataBuf.Bytes())
				return SSEFrame{Event: eventName, Data: cp}, nil
			}
			return SSEFrame{}, io.EOF
		}
	}
}

func (r *SSEReader) readLine() ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.reader.ReadSlice('\n')
		if len(buf)+len(frag) > maxSSELineBytes {
			return nil, fmt.Errorf("SSE line exceeded %d bytes", maxSSELineBytes)
		}
		buf = append(buf, frag...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf, err
		}
	}
}

func splitSSEField(line []byte) (string, []byte) {
	idx := bytes.IndexByte(line, ':')
	if idx < 0 {
		return string(line), nil
	}
	field := string(line[:idx])
	val := line[idx+1:]
	if len(val) > 0 && val[0] == ' ' {
		val = val[1:]
	}
	return field, val
}
