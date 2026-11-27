package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Unit tests for the internals. Anything that can be observed through the command line is
// covered by the e2e tests in e2e_test.go instead, so that it survives a rewrite of these
// internals.

func TestParserSuccess(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   int
	}{
		{"Content-Length: 123\r\n\r\n", 123},
		{"content-length: 123\r\n\r\n", 123},
		{"CONTENT-LENGTH: 123\r\n\r\n", 123},
		{"Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: 123\r\n\r\n", 123},
		{"Content-Length: 123\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n", 123},
		{"Content-Length: 0\r\n\r\n", 0},
		{"garbage\r\nContent-Length: 123\r\n\r\n", 123},
	} {
		parser := NewContentHeaderParser()
		buf := bytes.Buffer{}
		var n int
		var e error
		for i := 0; i < len(tc.header); i++ {
			buf.WriteByte(tc.header[i])
			n, e = parser.Parse(&buf)
			if i < len(tc.header)-1 {
				assert.Equal(t, -1, n, fmt.Sprintf("%q: failed at: %d (%c)", tc.header, i, tc.header[i]))
				assert.ErrorIs(t, e, io.EOF, fmt.Sprintf("%q: failed at: %d (%c)", tc.header, i, tc.header[i]))
			}
		}
		assert.Equal(t, tc.want, n, "%q", tc.header)
		assert.NoError(t, e, "%q", tc.header)
	}
}

func TestParserFailure(t *testing.T) {
	for _, header := range []string{
		"Content-Length: abc\r\n\r\n",
		"Content-Length: -1\r\n\r\n",
		"Content-Length: \r\n\r\n",
		"X-Foo: 1\r\n\r\n",
	} {
		parser := NewContentHeaderParser()
		_, err := parser.Parse(bytes.NewBufferString(header))
		assert.Error(t, err, "%q must be rejected", header)
	}
}

func TestParserRejectsHugeContentLength(t *testing.T) {
	parser := NewContentHeaderParser()
	_, err := parser.Parse(bytes.NewBufferString("Content-Length: 1000000000\r\n\r\n"))
	require.Error(t, err, "the declared size must be bounded instead of allocated")
}

func TestInterceptStopsOnEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // stop a spinning intercept when this test fails

	done := make(chan struct{})
	go func() {
		defer close(done)
		intercept(ctx, STDIN, strings.NewReader(""), io.Discard, make(chan LogData, 8))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("intercept did not return on EOF (it must stop instead of spinning)")
	}
}

func TestInterceptForwardsBytesUnchanged(t *testing.T) {
	for _, input := range []string{
		"Content-Length: 2\r\n\r\n{}",
		"Content-Length: 2\r\n\r\n{}Content-Length: 3\r\n\r\n[1]",
		"Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: 2\r\n\r\n{}",
		"Content-Length: 2\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}",
		"content-length: 2\r\n\r\n{}",
		"Content-Length: 0\r\n\r\n",
		"Content-Length: 10\r\n\r\n{}", // truncated: the stream must still be forwarded as is
		"garbage\r\nContent-Length: 2\r\n\r\n{}",
		"garbage without newline",
		"",
	} {
		out, _ := interceptForTest(t, STDIN, strings.NewReader(input))
		assert.Equal(t, input, out, "the input must be forwarded verbatim: %q", input)
	}
}

func TestInterceptForwardsStderr(t *testing.T) {
	out, records := interceptForTest(t, STDERR, strings.NewReader("plain text\n"))
	assert.Equal(t, "plain text\n", out)
	require.Len(t, records, 1)
	assert.Equal(t, Raw, records[0].PayloadType)
}

func TestInterceptRecordsAllMessages(t *testing.T) {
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
			out, records := interceptForTest(t, STDIN, reader)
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

func TestInterceptRecordsTruncatedPayload(t *testing.T) {
	input := "Content-Length: 10\r\n\r\n{}"
	out, records := interceptForTest(t, STDIN, strings.NewReader(input))
	assert.Equal(t, input, out, "the truncated stream must be forwarded verbatim")

	require.Len(t, records, 1)
	assert.Equal(t, Invalid, records[0].PayloadType)
	assert.NotEmpty(t, records[0].Payload, "the reason of the truncation must be recorded")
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
	for _, p := range []PayloadType{Invalid, Json, Raw, RawStart, RawEnd} {
		var got PayloadType
		require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf("%q", p.String())), &got), p.String())
		assert.Equal(t, p, got)
	}

	// the payload type of logError must be readable by print
	var got PayloadType
	require.NoError(t, json.Unmarshal([]byte(`"error"`), &got))
	assert.Equal(t, "error", got.String())
}

// interceptForTest runs intercept on the input and returns the forwarded bytes and the records.
// It always fails instead of hanging: broken EOF handling makes intercept spin forever.
func interceptForTest(t *testing.T, stream StreamType, reader io.Reader) (string, []LogData) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // do not leave a broken intercept spinning after the test

	out := &bytes.Buffer{}
	ch := make(chan LogData, 128)
	done := make(chan struct{})
	go func() {
		defer close(done)
		intercept(ctx, stream, reader, out, ch)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// unblock (and so finish) a broken intercept instead of leaking it into other tests
		go func() {
			for range ch {
			}
		}()
		t.Fatal("intercept did not stop after the input was exhausted (EOF is not handled)")
	}

	close(ch)
	records := make([]LogData, 0, len(ch))
	for v := range ch {
		records = append(records, v)
	}
	return out.String(), records
}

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
