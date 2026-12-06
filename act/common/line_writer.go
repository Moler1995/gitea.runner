// Copyright 2020 The Gitea Authors. All rights reserved.
// Copyright 2020 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"bytes"
	"io"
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
}

// NewLineWriter creates a new instance of a line writer
func NewLineWriter(handlers ...LineHandler) io.Writer {
	return &lineWriter{buffer: BoundedBuffer{Limit: MaxLineSize}, handlers: handlers}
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
	for line := range bytes.Lines(p) {
		_, _ = lw.buffer.Write(line)
		if line[len(line)-1] == '\n' {
			lw.Flush()
		}
	}
	return len(p), nil
}

// Flush emits any buffered, not-yet-newline-terminated content as a final line.
// It is safe to call multiple times; subsequent calls with an empty buffer are
// no-ops.
func (lw *lineWriter) Flush() {
	if lw.buffer.Overflowed {
		lw.buffer.data = append(lw.buffer.data[:0], "[output line longer than 16 MiB omitted]\n"...) // partial output could expose a masked value
		lw.buffer.Overflowed = false
	} else if len(lw.buffer.data) == 0 {
		return
	}
	line := lw.buffer.String()
	for _, h := range lw.handlers {
		if !h(line) {
			break
		}
	}
	lw.buffer.data = lw.buffer.data[:0]
}
