// Package client wraps go.mau.fi/whatsmeow and persists messages to the local
// message cache in internal/store. All logs are written to stderr.
package client

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/sealjay/mcp-whatsapp/internal/security"
)

var (
	logColors = map[string]string{
		"INFO":  "\033[36m",
		"WARN":  "\033[33m",
		"ERROR": "\033[31m",
	}
	logLevelToInt = map[string]int{
		"":      -1,
		"DEBUG": 0,
		"INFO":  1,
		"WARN":  2,
		"ERROR": 3,
	}
)

// stderrLogger is a copy of whatsmeow's stdout logger that writes to an
// io.Writer (typically os.Stderr) instead of os.Stdout.
type stderrLogger struct {
	out   io.Writer
	mod   string
	color bool
	min   int
}

// NewStderrLogger returns a waLog.Logger that writes to os.Stderr. The API
// mirrors waLog.Stdout so callers can substitute it freely.
func NewStderrLogger(module string, level string, colorful bool) waLog.Logger {
	return &stderrLogger{
		out:   os.Stderr,
		mod:   module,
		color: colorful,
		min:   logLevelToInt[strings.ToUpper(level)],
	}
}

func (s *stderrLogger) outputf(level, msg string, args ...interface{}) {
	if logLevelToInt[level] < s.min {
		return
	}
	var colorStart, colorReset string
	if s.color {
		colorStart = logColors[level]
		if colorStart != "" {
			colorReset = "\033[0m"
		}
	}
	fmt.Fprintf(s.out, "%s%s [%s %s] %s%s\n",
		time.Now().Format("15:04:05.000"),
		colorStart, s.mod, level, fmt.Sprintf(msg, args...), colorReset,
	)
}

func (s *stderrLogger) Errorf(msg string, args ...interface{}) { s.outputf("ERROR", msg, args...) }
func (s *stderrLogger) Warnf(msg string, args ...interface{})  { s.outputf("WARN", msg, args...) }
func (s *stderrLogger) Infof(msg string, args ...interface{})  { s.outputf("INFO", msg, args...) }
func (s *stderrLogger) Debugf(msg string, args ...interface{}) { s.outputf("DEBUG", msg, args...) }

func (s *stderrLogger) Sub(mod string) waLog.Logger {
	return &stderrLogger{
		out:   s.out,
		mod:   fmt.Sprintf("%s/%s", s.mod, mod),
		color: s.color,
		min:   s.min,
	}
}

// redactingLogger passes every line through Redactor.Line before handing it to
// the wrapped logger. Our own log lines redact at the call site; whatsmeow's do
// not (it logs full sender and chat JIDs, some at WARN), so the loggers given
// to whatsmeow are wrapped in one.
type redactingLogger struct {
	inner    waLog.Logger
	redactor *security.Redactor
}

func (l redactingLogger) line(msg string, args []interface{}) string {
	return l.redactor.Line(fmt.Sprintf(msg, args...))
}

func (l redactingLogger) Errorf(msg string, args ...interface{}) {
	l.inner.Errorf("%s", l.line(msg, args))
}
func (l redactingLogger) Warnf(msg string, args ...interface{}) {
	// whatsmeow prints the message ID and raw placeholder type before
	// dispatch. The event handler logs the same warning without either.
	switch {
	case strings.HasPrefix(msg, "Unavailable message "):
		return
	case strings.Contains(msg, "item #%d of response to %s"):
		// Malformed phone responses include the request ID and parser details.
		msg, args = "Invalid phone resend response", nil
	case strings.HasPrefix(msg, "Failed to send acknowledgement for ") && len(args) > 1:
		// Both message and peer acknowledgements end with the failure reason.
		msg, args = "Failed to send acknowledgement: %v", args[len(args)-1:]
	}
	l.inner.Warnf("%s", l.line(msg, args))
}
func (l redactingLogger) Infof(msg string, args ...interface{}) {
	l.inner.Infof("%s", l.line(msg, args))
}
func (l redactingLogger) Debugf(msg string, args ...interface{}) {
	l.inner.Debugf("%s", l.line(msg, args))
}

func (l redactingLogger) Sub(mod string) waLog.Logger {
	return redactingLogger{inner: l.inner.Sub(mod), redactor: l.redactor}
}
