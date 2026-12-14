package logging

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Entry represents a structured log line stored in the in-memory ring buffer.
type Entry struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Source    string `json:"source"`
	Message   string `json:"message"`
}

// Logger writes formatted logs to stdout, an optional log file, and an in-memory ring buffer
// so both Hub and Agent logs can be inspected from the Web Dashboard.
type Logger struct {
	mu       sync.RWMutex
	source   string
	maxItems int
	entries  []Entry
	file     *os.File
	std      *log.Logger
}

func New(source, logFile string, maxItems int) (*Logger, error) {
	if maxItems <= 0 {
		maxItems = 500
	}
	writers := []io.Writer{os.Stdout}
	var f *os.File
	if logFile != "" {
		if err := os.MkdirAll(filepath.Dir(logFile), 0755); err != nil {
			return nil, fmt.Errorf("create log dir: %w", err)
		}
		var err error
		f, err = os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return nil, fmt.Errorf("open log file %q: %w", logFile, err)
		}
		writers = append(writers, f)
	}
	return &Logger{
		source:   source,
		maxItems: maxItems,
		entries:  make([]Entry, 0, maxItems),
		file:     f,
		std:      log.New(io.MultiWriter(writers...), "", 0),
	}, nil
}

func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}

func (l *Logger) Infof(format string, args ...any)  { l.logf("INFO", format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.logf("WARN", format, args...) }
func (l *Logger) Errorf(format string, args ...any) { l.logf("ERROR", format, args...) }

func (l *Logger) logf(level, format string, args ...any) {
	if l == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	ts := time.Now().UTC().Format(time.RFC3339)
	entry := Entry{
		Timestamp: ts,
		Level:     level,
		Source:    l.source,
		Message:   msg,
	}

	l.mu.Lock()
	if len(l.entries) >= l.maxItems {
		copy(l.entries, l.entries[1:])
		l.entries[len(l.entries)-1] = entry
	} else {
		l.entries = append(l.entries, entry)
	}
	l.mu.Unlock()

	l.std.Printf("%s [%s] [%s] %s", ts, level, l.source, msg)
}

// Tail returns up to the last n log entries in chronological order.
func (l *Logger) Tail(n int) []Entry {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if n <= 0 || n > len(l.entries) {
		n = len(l.entries)
	}
	start := len(l.entries) - n
	out := make([]Entry, n)
	copy(out, l.entries[start:])
	return out
}
