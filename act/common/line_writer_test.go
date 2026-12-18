// Copyright 2020 The Gitea Authors. All rights reserved.
// Copyright 2020 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLineWriterBuffersAndFlushesLines(t *testing.T) {
	var lines []string
	stdout, stderr := NewLineWriters(func(s string) bool {
		lines = append(lines, s)
		return true
	})

	assert := assert.New(t)
	write := func(s string) {
		n, err := stdout.Write([]byte(s))
		require.NoError(t, err)
		assert.Equal(len(s), n, s)
	}

	write("")
	write("hello")
	write(" ")
	write("world!!\nextra")
	write(" line\n and another\nlast")
	write(" line\n")
	write("progress\r")
	write("no newline here...")

	expected := []string{"hello world!!\n", "extra line\n", " and another\n", "last line\n"}
	assert.Equal(expected, lines)

	FlushWriter(stdout)
	expected = append(expected, "progress\rno newline here...")
	assert.Equal(expected, lines)

	FlushWriter(stdout)
	assert.Equal(expected, lines)

	write(strings.Repeat("x", MaxLineSize+1) + "\nnext\n")
	assert.Equal([]string{"[output line longer than 16 MiB omitted]\n", "next\n"}, lines[len(lines)-2:])

	write("out")
	_, _ = io.WriteString(stderr, "err")
	var writers sync.WaitGroup
	writers.Go(func() { _, _ = io.WriteString(stderr, "\n") })
	write("\n")
	writers.Wait()
	assert.ElementsMatch([]string{"out\n", "err\n"}, lines[len(lines)-2:])
}

func TestFlushWriterIgnoresNonFlusher(t *testing.T) {
	assert.NotPanics(t, func() { FlushWriter(io.Discard) })
}
