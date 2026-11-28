package main_test

// The e2e tests in this file treat lsp-recorder as a black box: they build the command and only
// rely on its CLI surface (arguments, exit status, stdin/stdout/stderr and the log it writes).
// They are meant to survive a rewrite of the internals, so they must not reference any internal
// type, function or constant. Unit tests for the internals live in header_parser_test.go.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// e2eTimeout is how long a single lsp-recorder run may take. Every test finishes in well
	// under a second when the command behaves; a broken build hangs, so the limit must be short.
	e2eTimeout = 5 * time.Second
)

// recorderBin is the lsp-recorder command built once for all e2e tests.
var recorderBin string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "lsp-recorder-e2e-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot create a temporary directory: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	recorderBin = filepath.Join(dir, "lsp-recorder")
	build := buildRecorder(recorderBin)
	build.Stdout = os.Stderr
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "cannot build lsp-recorder for the e2e tests: %v\n", err)
		return 1
	}
	return m.Run()
}

// buildRecorder returns the command that builds lsp-recorder for the e2e tests.
//
// The command has to be built by the toolchain that compiled this test binary. A go command
// taken from PATH may belong to another installation: an IDE that runs the tests with a
// selected SDK exports GOROOT for that SDK but leaves PATH alone, so a newer go command ends
// up driving the compile tool of the SDK and fails with
// `compile: version "go1.x" does not match go tool version "go1.y"`.
// The go command inside this binary's GOROOT is the one that built it, so use that one and keep
// GOROOT aligned with it.
func buildRecorder(output string) *exec.Cmd {
	goroot := runtime.GOROOT()
	goBin := filepath.Join(goroot, "bin", "go")
	if _, err := os.Stat(goBin); err != nil {
		// GOROOT may be unknown or stripped of bin/go: fall back to PATH, but then the go
		// command must resolve its own GOROOT, otherwise the mismatch above comes back.
		cmd := exec.Command("go", "build", "-o", output, ".")
		cmd.Env = unsetEnv(os.Environ(), "GOROOT")
		return cmd
	}
	cmd := exec.Command(goBin, "build", "-o", output, ".")
	cmd.Env = setEnv(os.Environ(), "GOROOT", goroot)
	return cmd
}

// setEnv returns env with name set to value, replacing any existing value.
func setEnv(env []string, name, value string) []string {
	return append(unsetEnv(env, name), name+"="+value)
}

// unsetEnv returns env without the variable name.
func unsetEnv(env []string, name string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if key, _, ok := strings.Cut(entry, "="); ok && key == name {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func TestE2EForwardsMessagesVerbatim(t *testing.T) {
	inputs := map[string][]byte{
		"single message": lspFrames(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`),
		"pipelined":      lspFrames(`{"id":1}`, `{"id":2}`, `{"id":3}`),
		"extra header":   []byte("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\n" + string(lspFrames(`{"id":1}`))),
		"large payload":  lspFrames(fmt.Sprintf(`{"pad":%q}`, strings.Repeat("x", 100*1024))),
		"empty input":    {},
	}

	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			// cat is a language server that echoes every message back
			res := runRecorder(t, input, "record", "--log="+filepath.Join(t.TempDir(), "out.log"), "--", "cat")
			assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
			assert.Equal(t, string(input), string(res.stdout),
				"the traffic of the language server must be relayed unchanged")
		})
	}
}

func TestE2EServerReceivesEOFWhenStdinCloses(t *testing.T) {
	dir := t.TempDir()
	script := fmt.Sprintf("cat > %s; echo EOF_ON_STDIN", filepath.Join(dir, "drained"))

	res := runRecorder(t, []byte("hello\n"), "record", "--log="+filepath.Join(dir, "out.log"), "--", "sh", "-c", script)
	require.Equal(t, 0, res.exitCode, "the command must exit once stdin is exhausted: %s", res.stderr)
	assert.Contains(t, string(res.stdout), "EOF_ON_STDIN",
		"EOF of the recorder's stdin must reach the language server")

	drained, err := os.ReadFile(filepath.Join(dir, "drained"))
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(drained), "the data written to the language server must not be lost")
}

func TestE2EPropagatesExitCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		bin  []string
		want int
	}{
		{"exit 3", []string{"sh", "-c", "exit 3"}, 3},
		{"exit 0", []string{"sh", "-c", "exit 0"}, 0},
		{"exit 1", []string{"sh", "-c", "exit 1"}, 1},
		{"missing binary", []string{"/no/such/lsp-recorder-bin"}, 1},
		{"killed by SIGTERM", []string{"sh", "-c", "kill -TERM $$"}, 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"record", "--log=" + filepath.Join(t.TempDir(), "out.log"), "--"}, tc.bin...)
			res := runRecorder(t, nil, args...)
			assert.Equal(t, tc.want, res.exitCode,
				"the exit status of the language server must be propagated (stderr: %s)", res.stderr)
		})
	}
}

func TestE2ERecordedLogIsPrintable(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "out.log")
	input := lspFrames(`{"jsonrpc":"2.0","id":1}`, `{"jsonrpc":"2.0","id":2}`, `{"jsonrpc":"2.0","id":3}`)

	// no --format: the default log must be usable with `print`
	res := runRecorder(t, input, "record", "--log="+logPath, "--", "cat")
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
	require.Equal(t, string(input), string(res.stdout))

	printed := runRecorder(t, nil, "print", logPath)
	require.Equal(t, 0, printed.exitCode, "the log written with the default options must be printable: %s", printed.stderr)

	out := string(printed.stdout)
	// the printed form may indent the JSON, so look for the payloads without their braces
	first := strings.Index(out, `"id": 1`)
	second := strings.Index(out, `"id": 2`)
	third := strings.Index(out, `"id": 3`)
	require.True(t, first >= 0 && second >= 0 && third >= 0, "every recorded message must be printed:\n%s", out)
	assert.True(t, first < second && second < third, "the printed messages must keep their order:\n%s", out)
}

func TestE2EKeepsEveryRecordOnFlood(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "out.log")

	// a flood fast enough to still be queued when the language server exits
	const messages = 200
	// the payload is 1008 bytes long: the declared length has to match it, otherwise
	// the stream desynchronises and the framing can no longer be parsed
	script := fmt.Sprintf(`i=0; while [ $i -lt %d ]; do printf 'Content-Length: 1008\r\n\r\n{"a":"'; printf '%%01000d' $i; printf '"}'; i=$((i+1)); done`, messages)

	res := runRecorder(t, nil, "record", "--format=json", "--log="+logPath, "--", "sh", "-c", script)
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, messages, bytes.Count(data, []byte(`"payload":"json"`)),
		"the records queued at shutdown must not be dropped")
}

func TestE2EGzipLogIsReadable(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "out.log")

	const messages = 200
	// the payload is 1008 bytes long: the declared length has to match it, otherwise
	// the stream desynchronises and the framing can no longer be parsed
	script := fmt.Sprintf(`i=0; while [ $i -lt %d ]; do printf 'Content-Length: 1008\r\n\r\n{"a":"'; printf '%%01000d' $i; printf '"}'; i=$((i+1)); done`, messages)

	res := runRecorder(t, nil, "record", "--format=json-gzip", "--log="+logPath, "--", "sh", "-c", script)
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

	file, err := os.Open(logPath)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()

	reader, err := gzip.NewReader(file)
	require.NoError(t, err, "the log must still be a valid gzip stream")
	data, err := io.ReadAll(reader)
	require.NoError(t, err, "the gzip stream must not be truncated")

	assert.Equal(t, messages, bytes.Count(data, []byte(`"payload":"json"`)), "no record may be lost")
}

func TestE2EForwardsStderr(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "out.log")

	res := runRecorder(t, nil, "record", "--format=json", "--log="+logPath, "--", "sh", "-c", "echo server-log-line >&2")
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
	assert.Contains(t, res.stderr, "server-log-line", "the stderr of the language server must be relayed")

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "server-log-line", "the stderr of the language server must be recorded")
	assert.Contains(t, string(data), `"payload":"raw"`, "stderr must be recorded as raw text")
}

func TestE2EPrintPassesThroughOldTextLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.log")
	oldTextLine := "time=2024-01-02T03:04:05.000+09:00 level=INFO msg=hello"
	jsonRecord := `{"timestamp":"2024-01-02T03:04:05Z","type":"<stdout>","payload":"json","msg":"{\"marker\":\"json-record-marker\"}"}`
	require.NoError(t, os.WriteFile(path, []byte(oldTextLine+"\n"+jsonRecord+"\n"), 0o644))

	res := runRecorder(t, nil, "print", path)
	require.Equal(t, 0, res.exitCode, "a line in an unknown format must not abort printing: %s", res.stderr)
	assert.Contains(t, string(res.stdout), oldTextLine, "a line that cannot be parsed must be printed as is")
	assert.Contains(t, string(res.stdout), "json-record-marker", "the remaining records must still be printed")
}

func TestE2EPrintDetectsCompressionByContent(t *testing.T) {
	dir := t.TempDir()
	record := `{"timestamp":"2024-01-02T03:04:05Z","type":"<stdout>","payload":"json","msg":"{\"marker\":\"compressed-marker\"}"}`

	// the same content must be printed regardless of the file name
	gzipPath := filepath.Join(dir, "gzip-inside.log")
	writeGzip(t, gzipPath, record+"\n")
	jsonPath := filepath.Join(dir, "json-inside.gz")
	require.NoError(t, os.WriteFile(jsonPath, []byte(record+"\n"), 0o644))

	for _, path := range []string{gzipPath, jsonPath} {
		res := runRecorder(t, nil, "print", path)
		assert.Equal(t, 0, res.exitCode, "%s: %s", filepath.Base(path), res.stderr)
		assert.Contains(t, string(res.stdout), "compressed-marker", filepath.Base(path))
	}
}

func TestE2EEnvironmentIsOptIn(t *testing.T) {
	dir := t.TempDir()
	const secretName = "LSP_RECORDER_E2E_SECRET"

	t.Run("not recorded by default", func(t *testing.T) {
		logPath := filepath.Join(dir, "default.log")
		res := runRecorderEnv(t, nil, []string{secretName + "=do-not-log-me"},
			"record", "--format=json", "--log="+logPath, "--", "sh", "-c", "exit 0")
		require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		data, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.False(t, strings.Contains(string(data), "do-not-log-me"),
			"the environment of the language server must not be recorded unless requested")
	})

	t.Run("recorded with --record-env", func(t *testing.T) {
		logPath := filepath.Join(dir, "opt-in.log")
		res := runRecorderEnv(t, nil, []string{secretName + "=do-log-me"},
			"record", "--record-env", "--format=json", "--log="+logPath, "--", "sh", "-c", "exit 0")
		require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		data, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.Contains(t, string(data), "do-log-me", "--record-env must record the environment")
	})
}

func TestE2ESignalIsForwardedToServer(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "server.pid")
	markerFile := filepath.Join(dir, "term.marker")

	script := fmt.Sprintf(`echo $$ > %s; trap 'echo got-term > %s; exit 0' TERM; while :; do sleep 0.05; done`,
		pidFile, markerFile)

	// the recorder runs until it is signalled, so its stderr must go to a file: reading a
	// shared buffer while the child process is still writing into it is a data race
	stderrPath := filepath.Join(dir, "recorder.stderr")
	stderrFile, err := os.Create(stderrPath)
	require.NoError(t, err)
	defer func() { _ = stderrFile.Close() }()

	cmd := exec.Command(recorderBin, "record", "--log="+filepath.Join(dir, "out.log"), "--", "sh", "-c", script)
	cmd.Stdin = bytes.NewReader(nil)
	cmd.Stderr = stderrFile
	require.NoError(t, cmd.Start())

	pid := waitForServerPID(t, pidFile)
	t.Cleanup(func() {
		// never leave the stand-in server behind, even when the recorder fails to relay the signal.
		// The recorder is expected to run the server in its own process group, so try the group
		// first and fall back to the single process.
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		_ = cmd.Process.Kill()
	})

	require.NoError(t, cmd.Process.Signal(syscall.SIGINT))

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(e2eTimeout):
		// the recorder is still running here, so only the error is reported; the stderr file is
		// read by the cleanup (which runs after the process is killed)
		t.Fatalf("lsp-recorder did not exit after SIGINT")
	}

	assert.Eventually(t, func() bool {
		_, err := os.Stat(markerFile)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond,
		"the signal must be relayed to the language server so that it can shut down gracefully")
}

// The tests below pass against the current implementation. They pin down the behaviour that
// already works, so that the rewrite does not silently regress it. Every assertion here was
// verified to hold on 26fd898 before being written.

func TestE2EUsageAndErrors(t *testing.T) {
	t.Run("version", func(t *testing.T) {
		res := runRecorder(t, nil, "--version")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.NotEmpty(t, strings.TrimSpace(string(res.stdout)), "the version must be printed")
	})

	t.Run("help", func(t *testing.T) {
		res := runRecorder(t, nil, "--help")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		out := string(res.stdout) + res.stderr
		assert.Contains(t, out, "record", "the help must list the record command")
		assert.Contains(t, out, "print", "the help must list the print command")
	})

	t.Run("unknown command is a usage error", func(t *testing.T) {
		res := runRecorder(t, nil, "bogus")
		assert.NotEqual(t, 0, res.exitCode, "an unknown command must not be reported as success")
	})

	t.Run("record without a binary is a usage error", func(t *testing.T) {
		res := runRecorder(t, nil, "record")
		assert.NotEqual(t, 0, res.exitCode, "a missing <bin> argument must be rejected")
	})
}

func TestE2EServerOutputIsRelayedToStdout(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "out.log")
	message := `{"a":1}`
	frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(message), message)

	// the server writes one complete message and exits, so this does not depend on shutdown
	res := runRecorder(t, nil, "record", "--format=json", "--log="+logPath, "--",
		"sh", "-c", fmt.Sprintf(`printf 'Content-Length: %d\r\n\r\n%s'; exit 0`, len(message), message))
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
	assert.Equal(t, frame, string(res.stdout), "the message of the server must be relayed to stdout")

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, 1, bytes.Count(data, []byte(`"payload":"json"`)), "the message must be recorded once")
}

func TestE2ENonLSPOutputIsRelayedAsIs(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "out.log")

	res := runRecorder(t, nil, "record", "--format=json", "--log="+logPath, "--",
		"sh", "-c", `echo "plain text, not lsp"; exit 0`)
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
	assert.Equal(t, "plain text, not lsp\n", string(res.stdout),
		"output that is not a framed message must still reach stdout")
}

func TestE2EArgumentsAreForwarded(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")

	res := runRecorder(t, nil, "record", "--format=json", "--log="+filepath.Join(dir, "out.log"), "--",
		"sh", "-c", `for a in "$@"; do echo "$a"; done > `+argsFile+`; exit 0`, "--", "alpha", "beta")
	require.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

	data, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, "alpha\nbeta\n", string(data),
		"the arguments after -- must be passed to the language server")
}

func TestE2EUnwritableLogIsReported(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "no-such-directory", "out.log")

	res := runRecorder(t, nil, "record", "--log="+logPath, "--", "sh", "-c", "exit 0")
	assert.NotEqual(t, 0, res.exitCode, "failing to open the log must be an error")
	assert.Contains(t, res.stderr, "log file", "the reason must be reported on stderr")
}

func TestE2EPrintReadsJSONAndGzipLogs(t *testing.T) {
	dir := t.TempDir()
	record := `{"timestamp":"2024-01-02T03:04:05Z","type":"<stdout>","payload":"json","msg":"{\"marker\":\"print-marker\"}"}`

	jsonPath := filepath.Join(dir, "out.log")
	require.NoError(t, os.WriteFile(jsonPath, []byte(record+"\n"), 0o644))
	gzipPath := filepath.Join(dir, "out.log.gz")
	writeGzip(t, gzipPath, record+"\n")

	for _, path := range []string{jsonPath, gzipPath} {
		res := runRecorder(t, nil, "print", path)
		require.Equal(t, 0, res.exitCode, "%s: %s", filepath.Base(path), res.stderr)
		out := string(res.stdout)
		assert.Contains(t, out, "print-marker", "the payload must be printed for %s", filepath.Base(path))
		assert.Contains(t, out, "<stdout>", "the stream must be printed for %s", filepath.Base(path))
	}
}

func TestE2EPrintOfMissingFileFails(t *testing.T) {
	res := runRecorder(t, nil, "print", filepath.Join(t.TempDir(), "missing.log"))
	assert.NotEqual(t, 0, res.exitCode, "an unreadable log must be an error")
	assert.NotEmpty(t, res.stderr, "the reason must be reported on stderr")
}

func TestE2EPrintOfEmptyLogSucceeds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.log")
	require.NoError(t, os.WriteFile(path, nil, 0o644))

	res := runRecorder(t, nil, "print", path)
	assert.Equal(t, 0, res.exitCode, "an empty log is not an error: %s", res.stderr)
	assert.Empty(t, strings.TrimSpace(string(res.stdout)), "an empty log must print nothing")
}

// recorderResult is the outcome of a single lsp-recorder run.
type recorderResult struct {
	exitCode int
	stdout   []byte
	stderr   string
}

// runRecorder runs the built command with the given stdin and arguments.
func runRecorder(t *testing.T, stdin []byte, args ...string) recorderResult {
	t.Helper()
	return runRecorderEnv(t, stdin, nil, args...)
}

// runRecorderEnv runs the built command with the given stdin and extra environment variables.
func runRecorderEnv(t *testing.T, stdin []byte, env []string, args ...string) recorderResult {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), e2eTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, recorderBin, args...)
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%v did not finish within %s (stderr: %s)", args, e2eTimeout, stderr.String())
	}

	res := recorderResult{stdout: stdout.Bytes(), stderr: stderr.String()}
	if err == nil {
		return res
	}
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "cannot run %v: %v", args, err)
	res.exitCode = exitErr.ExitCode()
	return res
}

// lspFrames encodes payloads into a single LSP stream.
func lspFrames(payloads ...string) []byte {
	buf := &bytes.Buffer{}
	for _, payload := range payloads {
		fmt.Fprintf(buf, "Content-Length: %d\r\n\r\n%s", len(payload), payload)
	}
	return buf.Bytes()
}

// waitForServerPID waits until the stand-in server recorded its process id.
func waitForServerPID(t *testing.T, path string) int {
	t.Helper()

	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		_, err = fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid)
		return err == nil && pid > 0
	}, e2eTimeout, 20*time.Millisecond, "the language server did not start")
	return pid
}

func writeGzip(t *testing.T, path, content string) {
	t.Helper()

	file, err := os.Create(path)
	require.NoError(t, err)
	writer := gzip.NewWriter(file)
	_, err = writer.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, file.Close())
}
