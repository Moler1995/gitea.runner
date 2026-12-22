// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !(WITHOUT_DOCKER || !(linux || darwin || windows || netbsd || freebsd))

package container

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestDockerBuildLabelsImageWithItsTagAndReportsDaemonError(t *testing.T) {
	var labels, version string
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("API-Version", "1.47")
		writer.Header().Set("Builder-Version", "2")
		if strings.HasSuffix(request.URL.Path, "/build") {
			labels, version = request.URL.Query().Get("labels"), request.URL.Query().Get("version")
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(writer, `{"message":"build rejected"}`)
		}
	}))
	t.Cleanup(daemon.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+daemon.Listener.Addr().String())
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("DOCKER_AUTH_CONFIG", "")

	require.ErrorContains(t, NewDockerBuildExecutor(NewDockerBuildExecutorInput{
		ImageTag: "action:test", Dockerfile: "Dockerfile", BuildContext: strings.NewReader(""), Stdout: io.Discard,
	})(t.Context()), "build rejected")
	require.JSONEq(t, `{"com.gitea.runner.image":"action:test"}`, labels)
	require.Empty(t, version)
}

func TestDockerBuildUsesBuildKit(t *testing.T) {
	message := func(fields ...any) (encoded []byte) {
		for index := 0; index < len(fields); index += 2 {
			number := protowire.Number(fields[index].(int))
			switch value := fields[index+1].(type) {
			case string:
				encoded = protowire.AppendString(protowire.AppendTag(encoded, number, protowire.BytesType), value)
			case int:
				encoded = protowire.AppendVarint(protowire.AppendTag(encoded, number, protowire.VarintType), uint64(value))
			}
		}
		return encoded
	}
	step := func(fields ...any) string { return string(message(fields...)) }
	grpcFrame := func(body []byte) []byte { return append([]byte{0, 0, 0, 0, byte(len(body))}, body...) }

	var sessionID string
	var query url.Values
	sessionDone := make(chan struct{})
	daemon := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("API-Version", "1.47")
		writer.Header().Set("Builder-Version", "2")
		switch path.Base(request.URL.Path) {
		case "session":
			defer close(sessionDone)
			sessionID = request.Header.Get("X-Docker-Expose-Session-Uuid")
			conn, _, err := http.NewResponseController(writer).Hijack()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
			var protocols http.Protocols
			protocols.SetUnencryptedHTTP2(true)
			session := http.Client{Transport: &http.Transport{Protocols: &protocols, DialContext: func(context.Context, string, string) (net.Conn, error) { return struct{ net.Conn }{conn}, nil }}}
			for _, call := range []struct{ method, host, reply string }{
				{buildCredentialsMethod, "registry-1.docker.io", string(grpcFrame(message(1, "user", 2, "pass"))) + "0"},
				{buildCredentialsMethod, "mirror", string(grpcFrame(message(1, "", 2, ""))) + "0"},
				{"/moby.filesync.v1.Auth/GetTokenAuthority", "registry-1.docker.io", grpcUnimplemented},
			} {
				response, err := session.Post("http://session"+call.method, "application/grpc", bytes.NewReader(grpcFrame(message(1, call.host))))
				if !assert.NoError(t, err) {
					continue
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				assert.Equal(t, call.reply, string(body)+response.Header.Get("Grpc-Status")+response.Trailer.Get("Grpc-Status"), "%s %s", call.method, call.host)
			}
		case "build":
			query = request.URL.Query()
			if query.Has("session") {
				<-sessionDone
			}
			encoder := json.NewEncoder(writer)
			for _, status := range [][]byte{
				message(1, step(1, "a", 3, "[1/2] RUN one", 5, ""), 1, step(1, "b", 3, "[2/2] RUN two", 5, "", 4, 1), 1, step(1, "c", 3, "never started")),
				message(3, step(1, "a", 3, 1, 4, "top sec")),
				message(3, step(1, "a", 3, 2, 4, "warning\n"), 3, step(1, "b", 3, 1, 4, "other\n")),
				message(3, step(1, "a", 3, 1, 4, "ret\nunfinished")),
			} {
				_ = encoder.Encode(map[string]any{"id": "moby.buildkit.trace", "aux": status})
			}
			_ = encoder.Encode(map[string]string{"error": "exit code: 7"})
		}
	}))
	t.Cleanup(daemon.Close)
	certificates := t.TempDir()
	key, err := x509.MarshalPKCS8PrivateKey(daemon.TLS.Certificates[0].PrivateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(certificates, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: daemon.Certificate().Raw}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(certificates, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", certificates)
	t.Setenv("DOCKER_HOST", "tcp://"+daemon.Listener.Addr().String())
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("DOCKER_AUTH_CONFIG", `{"auths":{"https://index.docker.io/v1/":{"auth":"dXNlcjpwYXNz"}}}`)

	var output bytes.Buffer
	require.EqualError(t, NewDockerBuildExecutor(NewDockerBuildExecutorInput{
		ImageTag: "action:test", Dockerfile: "Dockerfile", BuildContext: strings.NewReader(""), Stdout: &output,
	})(t.Context()), "exit code: 7")
	require.Equal(t, "2", query.Get("version"))
	require.NotEmpty(t, sessionID)
	require.Equal(t, sessionID, query.Get("session"))
	require.Equal(t, "#1 [1/2] RUN one\n#2 [2/2] RUN two\n#2 CACHED\n#1 warning\n#2 other\n#1 top secret\n#1 unfinished\nexit code: 7", output.String())
}

func TestCreateBuildContextFollowsDockerignoreAndSymlinkedRootButKeepsDockerfile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "build"), 0o755))
	for name, content := range map[string]string{
		".dockerignore": "*.log\nbuild\n!build/keep.txt\nDockerfile", "Dockerfile": "FROM scratch", "a.txt": "a",
		"a.log": "log", "build/drop.txt": "drop", "build/keep.txt": "keep",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "empty"), 0o755))

	contexts := []string{dir}
	if link := filepath.Join(t.TempDir(), "link"); os.Symlink(dir, link) == nil {
		contexts = append(contexts, link, link+string(filepath.Separator))
	}

	for _, contextDir := range contexts {
		buildContext, err := createBuildContext(t.Context(), contextDir, "Dockerfile")
		require.NoError(t, err)
		var names []string
		for reader := tar.NewReader(buildContext); ; {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			names = append(names, header.Name)
		}
		require.NoError(t, buildContext.Close())
		require.Equal(t, []string{".dockerignore", "a.txt", "build/keep.txt", "empty/", "Dockerfile"}, names, contextDir)
	}
}

func TestFilterBuildContextAppliesDockerignoreAndMaterializesHardlinksToExcludedFiles(t *testing.T) {
	const dockerignore = "*.log\nbuild\n!build/keep.txt\nActionfile\n.dockerignore\n"
	for _, prefix := range []string{"", "./"} {
		var archive bytes.Buffer
		writer := tar.NewWriter(&archive)
		for _, entry := range []struct {
			name, body, link string
			typeflag         byte
		}{
			{"Actionfile", "FROM scratch", "", tar.TypeReg},
			{"output.log", "log", "", tar.TypeReg},
			{"build/", "", "", tar.TypeDir},
			{"build/drop.txt", "drop", "", tar.TypeReg},
			{"build/keep.txt", "keep", "", tar.TypeReg},
			{"entrypoint", "", prefix + "output.log", tar.TypeLink},
			{"other-entrypoint", "", prefix + "output.log", tar.TypeLink},
			{".dockerignore", dockerignore, "", tar.TypeReg},
		} {
			require.NoError(t, writer.WriteHeader(&tar.Header{Name: prefix + entry.name, Linkname: entry.link, Typeflag: entry.typeflag, Size: int64(len(entry.body)), Mode: 0o644}))
			_, err := io.WriteString(writer, entry.body)
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())

		unfiltered, err := filterBuildContext(bytes.NewReader(archive.Bytes()), nil, "Actionfile")
		require.NoError(t, err)
		passedThrough, err := io.ReadAll(unfiltered)
		require.NoError(t, err)
		require.Equal(t, archive.Bytes(), passedThrough)

		filtered, err := filterBuildContext(bytes.NewReader(archive.Bytes()), []byte(dockerignore), "Actionfile")
		require.NoError(t, err)
		var entries []string
		for reader := tar.NewReader(filtered); ; {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			entries = append(entries, fmt.Sprintf("%s %c %s %s", strings.TrimPrefix(header.Name, prefix), header.Typeflag, strings.TrimPrefix(header.Linkname, prefix), body))
		}
		require.Equal(t, []string{
			"Actionfile 0  FROM scratch",
			"build/keep.txt 0  keep",
			"entrypoint 0  log",
			"other-entrypoint 1 entrypoint ",
			".dockerignore 0  " + dockerignore,
		}, entries, prefix)
	}
}
