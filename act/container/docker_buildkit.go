// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !(WITHOUT_DOCKER || !(linux || darwin || windows || netbsd || freebsd))

package container

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"io"
	"iter"
	"net"
	"net/http"
	"strings"
	"sync"

	"gitea.com/gitea/runner/act/common"

	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	buildCredentialsMethod = "/moby.filesync.v1.Auth/Credentials"
	grpcUnimplemented      = "12"
	grpcHeaderSize         = 5
)

func startBuildSession(ctx context.Context, cli client.APIClient) (string, io.Closer, error) {
	sessionID := rand.Text()
	conn, err := cli.DialHijack(ctx, "/session", "h2c", map[string][]string{
		"X-Docker-Expose-Session-Uuid":        {sessionID},
		"X-Docker-Expose-Session-Grpc-Method": {buildCredentialsMethod},
	})
	if err != nil {
		return "", nil, err
	}
	authConfigs := sync.OnceValue(func() map[string]registry.AuthConfig { return LoadDockerAuthConfigs(ctx) })
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Protocols: &protocols,
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			serveBuildSession(writer, request, authConfigs)
		}),
	}
	go func() { _ = server.Serve(&connListener{conn: struct{ net.Conn }{conn}}) }() // hides a *tls.Conn, on which net/http refuses h2c
	return sessionID, conn, nil
}

func serveBuildSession(writer http.ResponseWriter, request *http.Request, authConfigs func() map[string]registry.AuthConfig) {
	writer.Header().Set("Content-Type", "application/grpc")
	var reply []byte
	switch request.URL.Path {
	case "/grpc.health.v1.Health/Check":
		reply = protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1)
	case buildCredentialsMethod:
		var host string
		body, _ := io.ReadAll(http.MaxBytesReader(writer, request.Body, 64*1024))
		for number, value := range protoFields(body[min(len(body), grpcHeaderSize):]) {
			if number == 1 {
				host = string(value)
			}
		}
		if host == "registry-1.docker.io" {
			host = "docker.io"
		}
		auth := findRegistryAuth(authConfigs(), registryAuthConfigKey(host))
		if auth.IdentityToken != "" {
			auth.Username = "" // tells BuildKit the secret is a token
		}
		reply = protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), auth.Username)
		reply = protowire.AppendString(protowire.AppendTag(reply, 2, protowire.BytesType), cmp.Or(auth.IdentityToken, auth.Password))
	default:
		writer.Header().Set("Grpc-Status", grpcUnimplemented)
		return
	}
	_, _ = writer.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(reply))), reply...))
	writer.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

type connListener struct{ conn net.Conn }

func (l *connListener) Accept() (net.Conn, error) {
	conn := l.conn
	if conn == nil {
		return nil, net.ErrClosed
	}
	l.conn = nil
	return conn, nil
}

func (*connListener) Close() error { return nil } // the accepted connection outlives Serve

func (*connListener) Addr() net.Addr { return &net.UnixAddr{} }

// buildTrace prints BuildKit's status messages like docker build --progress=plain.
type buildTrace struct {
	log   func(string, ...any)
	steps map[string]*buildStep
}

type buildStep struct {
	number  int
	cached  bool
	streams map[string]io.Writer
}

func (t *buildTrace) print(status []byte) {
	for kind, record := range protoFields(status) {
		var digest, name, stream string
		var message []byte
		var started, cached bool
		for number, value := range protoFields(record) {
			switch {
			case number == 1:
				digest = string(value)
			case kind == 1 && number == 3:
				name = string(value)
			case kind == 1 && number == 4:
				cached = string(value) == "\x01"
			case kind == 1 && number == 5:
				started = true
			case kind == 3 && number == 3:
				stream = string(value)
			case kind == 3 && number == 4:
				message = value
			}
		}
		step := t.steps[digest]
		if step == nil {
			if !started {
				continue
			}
			step = &buildStep{number: len(t.steps) + 1, streams: map[string]io.Writer{}}
			t.steps[digest] = step
			t.log("#%d %s\n", step.number, name)
		}
		if cached && !step.cached {
			step.cached = true
			t.log("#%d CACHED\n", step.number)
		}
		if len(message) > 0 {
			if step.streams[stream] == nil { // whole lines only, output printed in between must not split a masked value
				step.streams[stream] = common.NewLineWriter(func(line string) bool {
					t.log("#%d %s\n", step.number, strings.TrimSuffix(line, "\n"))
					return true
				})
			}
			_, _ = step.streams[stream].Write(message)
		}
	}
}

func (t *buildTrace) flush() {
	for _, step := range t.steps {
		for _, stream := range step.streams {
			common.FlushWriter(stream)
		}
	}
}

func protoFields(message []byte) iter.Seq2[protowire.Number, []byte] {
	return func(yield func(protowire.Number, []byte) bool) {
		for len(message) > 0 {
			number, kind, size := protowire.ConsumeTag(message)
			if size < 0 {
				return
			}
			message = message[size:]
			if size = protowire.ConsumeFieldValue(number, kind, message); size < 0 {
				return
			}
			value := message[:size]
			if kind == protowire.BytesType {
				value, _ = protowire.ConsumeBytes(value)
			}
			if !yield(number, value) {
				return
			}
			message = message[size:]
		}
	}
}
