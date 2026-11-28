package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// shutdownGrace bounds how long the recorder waits for the remaining output once the
// language server has been reaped. A server may leave a helper process behind that
// inherits stdout/stderr and keeps the pipes open forever, so the wait must be bounded
// instead of waiting for the writes to stop.
const shutdownGrace = 100 * time.Millisecond

func formatEnv() string {
	sb := strings.Builder{}
	sb.Grow(1024)
	for i, env := range os.Environ() {
		if i > 0 {
			sb.WriteRune('\n')
		}
		sb.WriteString(env)
	}
	return sb.String()
}

type Message struct {
	raw     []byte // every byte read for this message: the relays forward exactly these
	payload []byte // the LSP payload, for the log
}

const maxHeaderLen = 4096
const maxPayloadLen = 32 * 1024 * 1024

// readMessage reads one LSP message. The bytes that were read are always returned in
// raw, even when an error is reported: a broken frame has to be forwarded as it arrived
// instead of being dropped or re-framed with a Content-Length it does not have.
func readMessage(r *bufio.Reader) (Message, error) {
	var message Message
	for {
		data, err := r.ReadBytes('\n')
		message.raw = append(message.raw, data...)
		if len(message.raw) > maxHeaderLen {
			return message, errors.New("header too long")
		}
		if err != nil {
			return message, err
		}
		if len(bytes.TrimSpace(data)) == 0 { // \r\n
			break
		}
		// A header line always ends with \r\n. Anything else is output of the server
		// that is not a message: stop here so that the next message starts at the next
		// line instead of being swallowed by garbage that precedes it.
		if !bytes.HasSuffix(data, []byte("\r\n")) {
			return message, errors.New("invalid message header")
		}
	}
	payloadSize := -1
	for line := range strings.SplitSeq(string(message.raw), "\r\n") {
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return message, fmt.Errorf("failed to parse Content-Length: %v", err)
			}
			if n < 0 || n > maxPayloadLen {
				return message, fmt.Errorf("invalid Content-Length: %v", n)
			}
			payloadSize = n
		}
	}
	if payloadSize == -1 {
		return message, errors.New("failed to find Content-Length")
	}
	if payloadSize == 0 {
		return message, nil
	}
	message.payload = make([]byte, payloadSize)
	n, err := io.ReadFull(r, message.payload)
	message.payload = message.payload[:n]
	message.raw = append(message.raw, message.payload...)
	if err != nil {
		return message, fmt.Errorf("failed to read payload: %w", err)
	}
	return message, nil
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// transport relays one stream of the language server. The bytes are forwarded whatever
// happens to them: a stream that stops being relayed would make the language server die
// with SIGPIPE, so only a write error (the other side is gone) stops the relay.
func transport(t StreamType, reader io.Reader, writer io.Writer, logger *slog.Logger) {
	bufReader := bufio.NewReader(reader)
	for {
		if t == STDERR {
			if !relayStderrLine(bufReader, writer, logger) {
				return
			}
			continue
		}
		if !relayMessage(t, bufReader, writer, logger) {
			return
		}
	}
}

// relayStderrLine relays one line of stderr and reports whether the relay can continue.
func relayStderrLine(reader *bufio.Reader, writer io.Writer, logger *slog.Logger) bool {
	line, err := reader.ReadBytes('\n')
	if len(line) != 0 {
		logMessage(logger, STDERR, Raw, strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r"))
		if writeErr := writeAll(writer, line); writeErr != nil {
			if !errors.Is(writeErr, fs.ErrClosed) {
				logError(logger, fmt.Errorf("failed to write stderr line: %v", writeErr))
			}
			return false
		}
	}
	switch {
	case err == nil:
		return true
	case errors.Is(err, io.EOF), errors.Is(err, fs.ErrClosed):
		// the last line of stderr need not be terminated by a newline
		return false
	default:
		logError(logger, fmt.Errorf("failed to read stderr line: %v", err))
		return false
	}
}

// relayMessage relays one LSP message and reports whether the relay can continue.
func relayMessage(t StreamType, reader *bufio.Reader, writer io.Writer, logger *slog.Logger) bool {
	message, readErr := readMessage(reader)
	if len(message.raw) == 0 {
		// nothing was read: the stream ended or broke
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, fs.ErrClosed) {
			logError(logger, fmt.Errorf("failed to read message: %v", readErr))
		}
		return false
	}
	if len(message.payload) != 0 || readErr == nil {
		p := Json
		if readErr != nil {
			p = Invalid
		}
		logMessage(logger, t, p, string(message.payload))
	}
	if writeErr := writeAll(writer, message.raw); writeErr != nil {
		if !errors.Is(writeErr, fs.ErrClosed) {
			logError(logger, fmt.Errorf("failed to write message: %v", writeErr))
		}
		return false
	}
	switch {
	case readErr == nil:
		return true
	case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF), errors.Is(readErr, fs.ErrClosed):
		return false
	default:
		// the frame was malformed but its bytes were forwarded: resynchronize with it
		logMessage(logger, t, Invalid, readErr.Error())
		return true
	}
}

// exitStatus returns the status to report for the language server. ok is false when the
// command did not terminate with an exit status (a failure to wait for it).
func exitStatus(cmd *exec.Cmd, waitErr error) (code int, message string, ok bool) {
	if waitErr == nil {
		return 0, fmt.Sprintf("command exited with: %d", cmd.ProcessState.ExitCode()), true
	}
	exitErr, isExit := errors.AsType[*exec.ExitError](waitErr)
	if !isExit {
		return 1, "", false
	}
	if status, isStatus := exitErr.Sys().(syscall.WaitStatus); isStatus && status.Signaled() {
		return 128 + int(status.Signal()), fmt.Sprintf("command exited with signal: %s", status.Signal().String()), true
	}
	return exitErr.ExitCode(), fmt.Sprintf("command exited with: %d", exitErr.ExitCode()), true
}

func RunAndRecord(name string, args []string, recordEnv bool, logger *slog.Logger) int {
	logMessage(logger, STDERR, RawStart, fmt.Sprintf("run: %s %s", name, args))
	if recordEnv {
		logMessage(logger, STDERR, Raw, formatEnv())
	}

	// The pipes are created here instead of with cmd.StdoutPipe so that cmd.Wait does
	// not close them: the output that is still buffered in a pipe has to be recorded
	// and relayed after the server has exited.
	childStdin, ourStdin, err := os.Pipe()
	if err != nil {
		logError(logger, fmt.Errorf("failed to open stdin pipe: %v", err))
		return 1
	}
	defer func() { _ = ourStdin.Close() }()
	ourStdout, childStdout, err := os.Pipe()
	if err != nil {
		logError(logger, fmt.Errorf("failed to open stdout pipe: %v", err))
		return 1
	}
	defer func() { _ = ourStdout.Close() }()
	ourStderr, childStderr, err := os.Pipe()
	if err != nil {
		logError(logger, fmt.Errorf("failed to open stderr pipe: %v", err))
		return 1
	}
	defer func() { _ = ourStderr.Close() }()

	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = childStdin
	cmd.Stdout = childStdout
	cmd.Stderr = childStderr
	if err := cmd.Start(); err != nil {
		logError(logger, fmt.Errorf("failed to start command: %v", err))
		return 1
	}
	// the child has its own copies of these: keeping ours open would hide EOF from the relays
	_ = childStdin.Close()
	_ = childStdout.Close()
	_ = childStderr.Close()

	var output sync.WaitGroup
	output.Go(func() { transport(STDOUT, ourStdout, os.Stdout, logger) })
	output.Go(func() { transport(STDERR, ourStderr, os.Stderr, logger) })
	go func() { // stdin may stay open for the whole session, so it is not joined here
		transport(STDIN, os.Stdin, ourStdin, logger)
		_ = ourStdin.Close() // deliver EOF to the language server
	}()

	// Relay the shutdown signals. The first one asks the language server to stop and a
	// following one forces it: reading a single signal would leave the recorder
	// unkillable as soon as the server ignored the first one.
	var stopped atomic.Bool
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		shutdown := 0
		for range sigCh {
			if stopped.Load() {
				return
			}
			shutdown++
			sig := syscall.SIGTERM
			if shutdown > 1 {
				sig = syscall.SIGKILL
			}
			// The child may be reaped while the signal is being handled, and its id
			// may be reused: never signal after the shutdown has started.
			if stopped.Load() {
				return
			}
			// Signal the whole process group so that the children of the language
			// server stop too, and use SIGTERM even for SIGINT: SIGTERM is the signal
			// servers handle to shut down gracefully.
			if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
				_ = cmd.Process.Signal(sig)
			}
		}
	}()

	waitErr := cmd.Wait()
	stopped.Store(true)
	signal.Stop(sigCh)
	close(sigCh)
	_ = ourStdin.Close() // the server is gone: stop feeding it

	// Collect the remaining output. The relays end by themselves at EOF, but a process
	// that inherited the pipes never closes them, so give up after a bounded wait
	// instead of blocking the user's shutdown on a process we do not own.
	outputDone := make(chan struct{})
	go func() { output.Wait(); close(outputDone) }()
	drained := true
	select {
	case <-outputDone:
	case <-time.After(shutdownGrace):
		drained = false
		// closing our ends unblocks the relays that are still waiting for data
		_ = ourStdout.Close()
		_ = ourStderr.Close()
		<-outputDone
	}

	code, message, ok := exitStatus(cmd, waitErr)
	if !drained {
		// the stdin relay may still be writing to the log sink: do not add a record
		return code
	}
	if !ok {
		logError(logger, fmt.Errorf("failed to wait command: %v", waitErr))
		return 1
	}
	logMessage(logger, STDERR, RawEnd, message)
	return code
}
