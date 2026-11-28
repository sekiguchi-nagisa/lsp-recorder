package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

type StreamType int

const (
	STDIN StreamType = iota
	STDOUT
	STDERR
)

func (s StreamType) String() string {
	switch s {
	case STDIN:
		return "<stdin>"
	case STDOUT:
		return "<stdout>"
	case STDERR:
		return "<stderr>"
	default:
		return ""
	}
}

func (s *StreamType) UnmarshalJSON(i []byte) error {
	switch string(i) {
	case `"<stdin>"`:
		*s = STDIN
	case `"<stdout>"`:
		*s = STDOUT
	case `"<stderr>"`:
		*s = STDERR
	default:
		return errors.New("invalid stream type: " + string(i))
	}
	return nil
}

type PayloadType int

const (
	Invalid PayloadType = iota // for invalid LSP message
	Json
	Raw
	RawStart
	RawEnd
	Error // for an error of the recorder itself
)

func (t PayloadType) String() string {
	switch t {
	case Invalid:
		return "invalid"
	case Json:
		return "json"
	case Raw:
		return "raw"
	case RawStart:
		return "start"
	case RawEnd:
		return "end"
	case Error:
		return "error"
	default:
		return ""
	}
}

func (t *PayloadType) UnmarshalJSON(i []byte) error {
	switch string(i) {
	case `"invalid"`:
		*t = Invalid
	case `"json"`:
		*t = Json
	case `"raw"`:
		*t = Raw
	case `"start"`:
		*t = RawStart
	case `"end"`:
		*t = RawEnd
	case `"error"`:
		*t = Error
	default:
		return errors.New("invalid payload type: " + string(i))
	}
	return nil
}

type LogData struct {
	Timestamp   time.Time   `json:"timestamp"`
	StreamType  StreamType  `json:"type"`
	PayloadType PayloadType `json:"payload"`
	Payload     string      `json:"msg"`
}

func (l *LogData) String() string {
	builder := strings.Builder{}
	builder.WriteString(l.Timestamp.Format("2006-01-02 15:04:05.000-07"))
	builder.WriteString(" ")
	builder.WriteString(l.StreamType.String())
	builder.WriteString(" ")
	builder.WriteString(l.PayloadType.String())
	builder.WriteString(": ")
	if l.PayloadType == Json {
		buf := bytes.NewBuffer(nil)
		if err := json.Indent(buf, []byte(l.Payload), "", "  "); err == nil {
			builder.WriteString("\n")
			builder.Write(buf.Bytes())
		} else {
			builder.WriteString(l.Payload) // a record must never be swallowed
		}
	} else {
		builder.WriteString(l.Payload)
	}
	return builder.String()
}

func logError(logger *slog.Logger, err error) {
	logger.Error(err.Error(), "timestamp", time.Now().Format(time.RFC3339Nano),
		"type", STDERR.String(), "payload", Error.String())
	_, _ = fmt.Fprintln(os.Stderr, err.Error())
}

func logMessage(logger *slog.Logger, t StreamType, p PayloadType, value string) {
	logger.Info(value, "timestamp", time.Now().Format(time.RFC3339Nano),
		"type", t.String(), "payload", p.String())
}
