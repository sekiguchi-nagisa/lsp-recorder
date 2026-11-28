package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"

	"github.com/alecthomas/kong"
)

type CLIRecord struct {
	Log       string   `optional:"" default:"./lsp-recorder.log" help:"Log file path"`
	Format    string   `optional:"" enum:"text,json,json-gzip" default:"json" help:"Log file format ('text' or 'json' or 'json-gzip')"`
	Bin       string   `arg:"" required:"" help:"Language Server executable path"`
	Args      []string `arg:"" optional:"" help:"Additional options/arguments of Language Server"`
	RecordEnv bool     `optional:"" help:"Record environment variables"`
}

type CLIPrint struct {
	Log string `arg:"" required:"" help:"Log file path"`
}

var CLI struct {
	Record CLIRecord `cmd:"" help:"Run and record Language Server"`

	Print CLIPrint `cmd:"" help:"Pretty print log"`

	Version kong.VersionFlag `short:"v" help:"Show version information"`
}

var version = "" // for version embedding (specified like "-X main.version=v0.1.0")

func getVersion() string {
	info, ok := debug.ReadBuildInfo()
	if ok {
		rev := "unknown"
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				rev = setting.Value
				break
			}
		}
		var v = info.Main.Version
		if version != "" { // set by "-X main.version=v0.1.0"
			v = version
		}
		return fmt.Sprintf("%s (%s)", v, rev)
	} else {
		return "(unknown)"
	}
}

// logSink is the destination of the log writer. It guards the writer against a record
// that is written after the log has been closed: the stdin relay may still be running
// when the recorder shuts down, and writing to a closed gzip stream panics.
type logSink struct {
	mu     sync.Mutex
	buf    *bufio.Writer
	gzip   *gzip.Writer
	closed bool
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return len(p), nil // the shutdown is over: drop what can no longer be flushed
	}
	if s.gzip != nil {
		return s.gzip.Write(p)
	}
	return s.buf.Write(p)
}

func (s *logSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.gzip != nil {
		if err := s.gzip.Close(); err != nil {
			_ = s.buf.Flush()
			return err
		}
	}
	return s.buf.Flush()
}

func (r *CLIRecord) Run() error {
	logFile, err := os.Create(r.Log)
	if err != nil {
		return fmt.Errorf("cannot open log file: %s, caused by %s\n", r.Log, err.Error())
	}
	defer func() { _ = logFile.Close() }()

	sink := &logSink{buf: bufio.NewWriter(logFile)}
	var handler slog.Handler
	switch r.Format {
	case "text":
		handler = slog.NewTextHandler(sink, nil)
	case "json":
		handler = slog.NewJSONHandler(sink, nil)
	case "json-gzip":
		sink.gzip = gzip.NewWriter(sink.buf)
		handler = slog.NewJSONHandler(sink, nil)
	default:
		return fmt.Errorf("unknown format: %s", r.Format)
	}
	status := RunAndRecord(r.Bin, r.Args, r.RecordEnv, slog.New(handler))
	if err := sink.Close(); err != nil {
		return fmt.Errorf("cannot close log file: %s, caused by %s\n", r.Log, err.Error())
	}
	if status != 0 {
		os.Exit(status)
	}
	return nil
}

func (p *CLIPrint) Run() error {
	file, err := os.Open(p.Log)
	if err != nil {
		return fmt.Errorf("cannot open log file: %s, caused by %s\n", p.Log, err.Error())
	}
	defer func() { _ = file.Close() }()

	bufReader := bufio.NewReader(file)
	var reader io.Reader = bufReader
	// detect the format by its content, not by the file name
	if magic, err := bufReader.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		r, err := gzip.NewReader(bufReader)
		if err != nil {
			return fmt.Errorf("cannot open log file: %s, caused by %s\n", p.Log, err.Error())
		}
		defer func() { _ = r.Close() }()
		reader = r
	}
	err = Print(reader, os.Stdout)
	if err != nil {
		return fmt.Errorf("cannot print log: %s, caused by %s\n", p.Log, err.Error())
	}
	return nil
}

func main() {
	ctx := kong.Parse(&CLI, kong.UsageOnError(), kong.Vars{"version": getVersion()})
	err := ctx.Run()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}
