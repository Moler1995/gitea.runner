// Copyright 2020 The Gitea Authors. All rights reserved.
// Copyright 2020 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"bytes"
	"io"
	"sync"
)

// LineHandler is a callback function for handling a line
type LineHandler func(line string) bool

// Flusher is implemented by writers that buffer a trailing, not-yet-terminated
// line. Callers should flush once the underlying stream has reached EOF so the
// final line (when it is not newline-terminated) is not lost.
type Flusher interface {
	Flush()
}

type BoundedBuffer struct {
	data       []byte
	Limit      int
	Overflowed bool
}

func (b *BoundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.Limit-len(b.data) {
		b.Overflowed = true
	} else if !b.Overflowed {
		b.data = append(b.data, p...)
	}
	return len(p), nil
}

func (b *BoundedBuffer) String() string { return string(b.data) }

type lineWriter struct {
	buffer   BoundedBuffer
	handlers []LineHandler
	mu       *sync.Mutex
}

func newLineWriter(handlers []LineHandler, mu *sync.Mutex) io.Writer {
	return &lineWriter{buffer: BoundedBuffer{Limit: MaxLineSize}, handlers: handlers, mu: mu}
}

func NewLineWriter(handlers ...LineHandler) io.Writer {
	return newLineWriter(handlers, new(sync.Mutex))
}

func NewLineWriters(handlers ...LineHandler) (stdout, stderr io.Writer) {
	mu := new(sync.Mutex)
	return newLineWriter(handlers, mu), newLineWriter(handlers, mu)
}

// FlushWriter flushes w if it implements Flusher. It is a no-op otherwise, so
// callers can flush an io.Writer without knowing its concrete type.
func FlushWriter(w io.Writer) {
	if f, ok := w.(Flusher); ok {
		f.Flush()
	}
}

const MaxLineSize = 16 << 20

func (lw *lineWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	for line := range bytes.Lines(p) {
		_, _ = lw.buffer.Write(line)
		if line[len(line)-1] == '\n' {
			lw.flush()
		}
	}
	return len(p), nil
}

func (lw *lineWriter) Flush() {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	lw.flush()
}

func (lw *lineWriter) flush() {
	if lw.buffer.Overflowed {
		lw.buffer.data = append(lw.buffer.data[:0], "[output line longer than 16 MiB omitted]\n"...) // partial output could expose a masked value
		lw.buffer.Overflowed = false
	} else if len(lw.buffer.data) == 0 {
		return
	}
	line := lw.buffer.String()
	for _, handler := range lw.handlers {
		if !handler(line) {
			break
		}
	}
	lw.buffer.data = lw.buffer.data[:0]
}
