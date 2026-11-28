package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Unit tests for the internals. Anything that can be observed through the command line is
// covered by the e2e tests in e2e_test.go instead, so that it survives a rewrite of these
// internals.

func TestReadMessageReturnsPayload(t *testing.T) {
	for _, tc := range []struct {
		input   string
		payload string
	}{
		{"Content-Length: 2\r\n\r\n{}", "{}"},
		{"content-length: 3\r\n\r\n[1]", "[1]"},
		{"CONTENT-LENGTH: 3\r\n\r\n[1]", "[1]"},
		{"Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: 2\r\n\r\n{}", "{}"},
		{"Content-Length: 2\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}", "{}"},
		{"Content-Length: 0\r\n\r\n", ""},
	} {
		message, err := readMessage(bufio.NewReader(strings.NewReader(tc.input)))
		require.NoError(t, err, "%q", tc.input)
		assert.Equal(t, tc.payload, string(message.payload), "%q", tc.input)
		assert.Equal(t, tc.input, string(message.raw), "the read bytes must be kept verbatim")
	}
}

// Every byte has to be forwarded, whatever the frame looks like: the relay must never
// re-frame a message or drop a partial one.
func TestReadMessageForwardsVerbatim(t *testing.T) {
	for _, input := range []string{
		"Content-Length: 2\r\n\r\n{}",
		"Content-Length: 2\r\n\r\n{}Content-Length: 3\r\n\r\n[1]",
		"content-length: 2\r\n\r\n{}",
		"Content-Length: 10\r\n\r\n{}", // truncated: the stream is forwarded as is
		"garbage\r\nContent-Length: 2\r\n\r\n{}",
		"garbage without newline",
		"",
	} {
		reader := bufio.NewReader(strings.NewReader(input))
		out := &bytes.Buffer{}
		for {
			message, err := readMessage(reader)
			require.NoError(t, writeAll(out, message.raw), "%q", input)
			if err != nil {
				break
			}
		}
		assert.Equal(t, input, out.String(), "the input must be forwarded verbatim: %q", input)
	}
}

func TestReadMessageRejectsInvalidLength(t *testing.T) {
	for _, header := range []string{
		"Content-Length: abc\r\n\r\n",
		"Content-Length: -1\r\n\r\n",
		"Content-Length: \r\n\r\n",
		"X-Foo: 1\r\n\r\n",
	} {
		message, err := readMessage(bufio.NewReader(strings.NewReader(header)))
		assert.Error(t, err, "%q must be rejected", header)
		assert.Equal(t, header, string(message.raw), "%q: the bytes must be kept for forwarding", header)
	}
}

func TestReadMessageRejectsHugeContentLength(t *testing.T) {
	message, err := readMessage(bufio.NewReader(strings.NewReader("Content-Length: 1000000000\r\n\r\n")))
	require.Error(t, err, "the declared size must be bounded instead of allocated")
	assert.Empty(t, message.payload, "nothing may be allocated for a rejected size")
}

func TestReadMessageRejectsHugeHeader(t *testing.T) {
	_, err := readMessage(bufio.NewReader(strings.NewReader(strings.Repeat("X-Foo: bar\r\n", 1024))))
	require.Error(t, err, "an endless header must be rejected")
}

// The relay stops when the input ends, not by spinning on it.
func TestTransportStopsOnEOF(t *testing.T) {
	for _, stream := range []StreamType{STDIN, STDOUT, STDERR} {
		out, records := transportForTest(t, stream, strings.NewReader(""))
		assert.Empty(t, out)
		assert.Empty(t, records)
	}
}

func TestTransportForwardsBytesUnchanged(t *testing.T) {
	for _, input := range []string{
		"Content-Length: 2\r\n\r\n{}",
		"Content-Length: 2\r\n\r\n{}Content-Length: 3\r\n\r\n[1]",
		"Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: 2\r\n\r\n{}",
		"content-length: 2\r\n\r\n{}",
		"Content-Length: 0\r\n\r\n",
		"Content-Length: 10\r\n\r\n{}", // truncated
		"garbage\r\nContent-Length: 2\r\n\r\n{}",
		"garbage without newline",
		"",
	} {
		out, _ := transportForTest(t, STDIN, strings.NewReader(input))
		assert.Equal(t, input, out, "the input must be forwarded verbatim: %q", input)
	}
}

// A frame that follows non-framed output must still be forwarded and recorded: a single
// malformed frame used to end the relay and make the language server die of SIGPIPE.
func TestTransportResynchronisesAfterGarbage(t *testing.T) {
	const garbage = "plain text, not lsp\n"
	message := "Content-Length: 2\r\n\r\n{}"

	out, records := transportForTest(t, STDOUT, strings.NewReader(garbage+message))
	assert.Equal(t, garbage+message, out, "the frame after the garbage must reach the client")

	var payloads []string
	for _, v := range records {
		if v.PayloadType == Json {
			payloads = append(payloads, v.Payload)
		}
	}
	assert.Equal(t, []string{"{}"}, payloads, "the message after the garbage must be recorded")
}

func TestTransportForwardsStderr(t *testing.T) {
	out, records := transportForTest(t, STDERR, strings.NewReader("plain text\n"))
	assert.Equal(t, "plain text\n", out)
	require.Len(t, records, 1)
	assert.Equal(t, Raw, records[0].PayloadType)
}

// The last stderr line of a server needs no trailing newline; it is not an error.
func TestTransportForwardsUnterminatedStderr(t *testing.T) {
	out, records := transportForTest(t, STDERR, strings.NewReader("no newline"))
	assert.Equal(t, "no newline", out)
	require.Len(t, records, 1)
	assert.Equal(t, Raw, records[0].PayloadType)
	assert.Equal(t, "no newline", records[0].Payload)
}

func TestTransportRecordsAllMessages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		chunk  int // 0 means: feed the whole input at once
		expect []string
	}{
		{"single message", "Content-Length: 2\r\n\r\n{}", 0, []string{"{}"}},
		{"pipelined messages", "Content-Length: 2\r\n\r\n{}Content-Length: 3\r\n\r\n[1]", 0, []string{"{}", "[1]"}},
		{"split across reads", "Content-Length: 2\r\n\r\n{}Content-Length: 3\r\n\r\n[1]", 7, []string{"{}", "[1]"}},
		{"trailing message at EOF", "Content-Length: 2\r\n\r\n{}", 1, []string{"{}"}},
		{"extra header first", "Content-Type: application/vscode-jsonrpc\r\nContent-Length: 2\r\n\r\n{}", 5, []string{"{}"}},
		{"lower case header", "content-length: 2\r\n\r\n{}", 3, []string{"{}"}},
		{"zero length payload", "Content-Length: 0\r\n\r\n", 0, []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reader io.Reader = strings.NewReader(tc.input)
			if tc.chunk > 0 {
				reader = &chunkedReader{data: []byte(tc.input), size: tc.chunk}
			}
			out, records := transportForTest(t, STDIN, reader)
			assert.Equal(t, tc.input, out, "the input must be forwarded verbatim")

			var payloads []string
			for _, v := range records {
				if v.PayloadType == Json {
					payloads = append(payloads, v.Payload)
				}
			}
			assert.Equal(t, tc.expect, payloads, "every complete message must be recorded exactly once")
		})
	}
}

func TestTransportRecordsTruncatedPayload(t *testing.T) {
	input := "Content-Length: 10\r\n\r\n{}"
	out, records := transportForTest(t, STDIN, strings.NewReader(input))
	assert.Equal(t, input, out, "the truncated stream must be forwarded verbatim")

	require.Len(t, records, 1)
	assert.Equal(t, Invalid, records[0].PayloadType)
	assert.Equal(t, "{}", records[0].Payload)
}

func TestLogDataStringKeepsBrokenJSON(t *testing.T) {
	for _, tc := range []struct {
		record LogData
		expect string
	}{
		{LogData{PayloadType: Json, Payload: `{"id":1}`}, `"id": 1`},
		{LogData{PayloadType: Json, Payload: `{"id":`}, `{"id":`},
		{LogData{PayloadType: Raw, Payload: "plain text"}, "plain text"},
	} {
		assert.Contains(t, tc.record.String(), tc.expect, "a record must never be swallowed")
	}
}

func TestLogErrorRecordsTimestampAndErrorPayload(t *testing.T) {
	orgStderr := os.Stderr
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	os.Stderr = devNull
	defer func() {
		os.Stderr = orgStderr
		_ = devNull.Close()
	}()

	handler := &capturingHandler{}
	logError(slog.New(handler), errors.New("boom"))

	require.Len(t, handler.records, 1)
	attrs := map[string]string{}
	handler.records[0].Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	assert.Equal(t, "boom", handler.records[0].Message)
	assert.Equal(t, "error", attrs["payload"], "logError must use the error payload type")
	assert.NotEmpty(t, attrs["timestamp"], "logError must record a timestamp like other records")
}

func TestPayloadTypeUnmarshal(t *testing.T) {
	for _, p := range []PayloadType{Invalid, Json, Raw, RawStart, RawEnd, Error} {
		var got PayloadType
		require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf("%q", p.String())), &got), p.String())
		assert.Equal(t, p, got)
	}

	// the payload type of logError must be readable by print
	var got PayloadType
	require.NoError(t, json.Unmarshal([]byte(`"error"`), &got))
	assert.Equal(t, "error", got.String())
}

// transportForTest runs transport on the input and returns the forwarded bytes and the
// records. It fails instead of hanging when the relay does not stop at the end of input.
func transportForTest(t *testing.T, stream StreamType, reader io.Reader) (string, []LogData) {
	t.Helper()

	out := &bytes.Buffer{}
	handler := &logDataHandler{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		transport(stream, reader, out, slog.New(handler))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("transport did not stop after the input was exhausted")
	}

	return out.String(), handler.entries
}

// logDataHandler turns the logged records back into LogData for inspection.
type logDataHandler struct {
	mu      sync.Mutex
	entries []LogData
}

func (h *logDataHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *logDataHandler) Handle(_ context.Context, r slog.Record) error {
	entry := LogData{Payload: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "type":
			_ = entry.StreamType.UnmarshalJSON([]byte(fmt.Sprintf("%q", a.Value.String())))
		case "payload":
			_ = entry.PayloadType.UnmarshalJSON([]byte(fmt.Sprintf("%q", a.Value.String())))
		}
		return true
	})
	h.mu.Lock()
	h.entries = append(h.entries, entry)
	h.mu.Unlock()
	return nil
}

func (h *logDataHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *logDataHandler) WithGroup(string) slog.Handler { return h }

// chunkedReader returns at most size bytes per Read to force arbitrary byte boundaries.
type chunkedReader struct {
	data []byte
	size int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(r.size, len(r.data), len(p))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// capturingHandler keeps the records for inspection.
type capturingHandler struct {
	records []slog.Record
}

func (h *capturingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingHandler) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record.Clone())
	return nil
}

func (h *capturingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *capturingHandler) WithGroup(string) slog.Handler { return h }
