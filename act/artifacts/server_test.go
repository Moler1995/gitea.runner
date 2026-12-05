// Copyright 2023 The Gitea Authors. All rights reserved.
// Copyright 2021 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package artifacts

import (
	"bytes"
	"compress/gzip"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestArtifactFlow(t *testing.T) {
	artifactPath := t.TempDir()
	const workflowRun = "1/test.yml/1"

	require.ErrorIs(t, Serve(t.Context(), "", "", "", func(server *Server) error {
		require.Nil(t, server)
		return io.EOF
	}), io.EOF)
	require.NoError(t, Serve(t.Context(), artifactPath, "127.0.0.1", "0", func(server *Server) error {
		return server.WithRun("1", workflowRun, LocalRuntimeToken("explicit", time.Hour), time.Hour, func(token string) error {
			return server.WithRun("2", "2/test.yml/1", "", time.Hour, func(otherToken string) error {
				require.Equal(t, fileName("2/test.yml/1"), backendID(otherToken))
				testArtifactFlow(t, server, artifactPath, workflowRun, token, otherToken)
				return nil
			})
		})
	}))
}

func testArtifactFlow(t *testing.T, server *Server, artifactPath, workflowRun, token, otherToken string) {
	const runID = "1"
	runDir := filepath.Join(artifactPath, fileName(workflowRun))
	baseURL := "http://127.0.0.1:" + server.Port
	client := &http.Client{Timeout: 5 * time.Second}

	request := func(t *testing.T, method, rawURL string, body io.Reader, header http.Header) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, rawURL, body)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		maps.Copy(req.Header, header)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}

	t.Run("no-artifacts", func(t *testing.T) {
		status, data := request(t, http.MethodGet, baseURL+"/_apis/pipelines/workflows/1/artifacts", nil, nil)
		require.Equal(t, http.StatusOK, status, string(data))
		var list NamedFileContainerResourceURLResponse
		require.NoError(t, json.Unmarshal(data, &list))
		for auth, want := range map[string]int{"": http.StatusUnauthorized, "Basic " + token: http.StatusUnauthorized, "Bearer " + otherToken: http.StatusNotFound} {
			status, _ := request(t, http.MethodGet, baseURL+"/_apis/pipelines/workflows/1/artifacts", nil, http.Header{"Authorization": {auth}})
			require.Equal(t, want, status)
		}
		require.Zero(t, list.Count)
		require.Empty(t, list.Value)
	})

	t.Run("upload-and-download", func(t *testing.T) {
		const item, content = "my-artifact/data#1%25.txt", "hello artifact\n"
		status, data := request(t, http.MethodPost, baseURL+"/_apis/pipelines/workflows/"+runID+"/artifacts", nil, nil)
		require.Equal(t, http.StatusOK, status, string(data))
		var prep FileContainerResourceURL
		require.NoError(t, json.Unmarshal(data, &prep))
		require.Equal(t, baseURL+"/upload/"+runID, prep.FileContainerResourceURL)

		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		_, err := io.WriteString(writer, content)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		status, data = request(t, http.MethodPut, prep.FileContainerResourceURL+"?itemPath="+url.QueryEscape(item), &compressed, http.Header{"Content-Encoding": {"gzip"}})
		require.Equal(t, http.StatusOK, status, string(data))
		var msg ResponseMessage
		require.NoError(t, json.Unmarshal(data, &msg))
		require.Equal(t, "success", msg.Message)

		status, data = request(t, http.MethodPatch, baseURL+"/_apis/pipelines/workflows/"+runID+"/artifacts", nil, nil)
		require.Equal(t, http.StatusOK, status, string(data))
		require.NoError(t, json.Unmarshal(data, &msg))
		require.Equal(t, "success", msg.Message)

		status, data = request(t, http.MethodGet, baseURL+"/_apis/pipelines/workflows/"+runID+"/artifacts", nil, nil)
		require.Equal(t, http.StatusOK, status, string(data))
		var list NamedFileContainerResourceURLResponse
		require.NoError(t, json.Unmarshal(data, &list))
		require.Equal(t, 1, list.Count)
		require.Equal(t, "my-artifact", list.Value[0].Name)

		status, data = request(t, http.MethodGet, list.Value[0].FileContainerResourceURL+"?itemPath=my-artifact", nil, nil)
		require.Equal(t, http.StatusOK, status, string(data))
		var items ContainerItemResponse
		require.NoError(t, json.Unmarshal(data, &items))
		require.Len(t, items.Value, 1)
		require.Equal(t, "file", items.Value[0].ItemType)
		require.Equal(t, item, items.Value[0].Path)

		status, data = request(t, http.MethodGet, items.Value[0].ContentLocation, nil, nil)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, content, string(data))

		require.FileExists(t, filepath.Join(runDir, filepath.FromSlash(item)+gzipExtension))
	})

	t.Run("content-range", func(t *testing.T) {
		const rawURL = "/upload/1?itemPath=chunks.txt"
		status, data := request(t, http.MethodPut, baseURL+rawURL, strings.NewReader("first"),
			http.Header{"Content-Range": []string{"bytes 0-4/12"}})
		require.Equal(t, http.StatusOK, status, string(data))

		for range 2 {
			status, data = request(t, http.MethodPut, baseURL+rawURL, strings.NewReader("-second"),
				http.Header{"Content-Range": []string{"bytes 5-11/12"}})
			require.Equal(t, http.StatusOK, status, string(data))
		}

		stored, err := os.ReadFile(filepath.Join(runDir, "chunks.txt"))
		require.NoError(t, err)
		require.Equal(t, "first-second", string(stored))

		status, data = request(t, http.MethodPut, baseURL+rawURL, strings.NewReader(""),
			http.Header{"Content-Range": []string{"bytes 0--1/0"}})
		require.Equal(t, http.StatusOK, status, string(data))
		stored, err = os.ReadFile(filepath.Join(runDir, "chunks.txt"))
		require.NoError(t, err)
		require.Empty(t, stored)
	})

	t.Run("GHSL-2023-004", func(t *testing.T) {
		const content = "contained\n"

		status, data := request(t, http.MethodPut, baseURL+"/upload/"+runID+"?itemPath="+url.QueryEscape("../../escape.txt"),
			strings.NewReader(content), nil)
		require.Equal(t, http.StatusOK, status, string(data))

		stored, err := os.ReadFile(filepath.Join(runDir, "escape.txt"))
		require.NoError(t, err)
		require.Equal(t, content, string(stored))

		_, err = os.Stat(filepath.Join(filepath.Dir(artifactPath), "escape.txt"))
		require.True(t, os.IsNotExist(err), "upload escaped the artifact root")

		status, data = request(t, http.MethodGet, baseURL+"/artifact/"+runID+"/escape.txt", nil, nil)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, content, string(data))
	})

	t.Run("linked directory", func(t *testing.T) {
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "file"), []byte("original"), 0o600))
		require.NoError(t, os.Symlink(outside, filepath.Join(runDir, "link")))
		status, _ := request(t, http.MethodPut, baseURL+"/upload/1?itemPath=link/file", strings.NewReader("replacement"), nil)
		require.Equal(t, http.StatusBadRequest, status)
		status, _ = request(t, http.MethodGet, baseURL+"/artifact/1/link/file", nil, nil)
		require.Equal(t, http.StatusNotFound, status)
		data, err := os.ReadFile(filepath.Join(outside, "file"))
		require.NoError(t, err)
		require.Equal(t, "original", string(data))

		require.NoError(t, os.Symlink(runDir, filepath.Join(artifactPath, fileName("3/test.yml/1"))))
		require.Error(t, server.WithRun("3", "3/test.yml/1", "linked", time.Hour, func(_token string) error { return nil }))
	})

	t.Run("v4", func(t *testing.T) {
		backendID := fileName("explicit")
		artifactRef := `"workflow_run_backend_id":"` + backendID + `","name":"50% art@v1"`
		call := func(method, body string) (int, map[string]any) {
			status, data := request(t, http.MethodPost, baseURL+artifactServicePath+"/"+method, strings.NewReader(body), nil)
			var out map[string]any
			require.NoError(t, json.Unmarshal(data, &out), string(data))
			return status, out
		}
		put := func(rawURL, body string) int {
			status, _ := request(t, http.MethodPut, rawURL, strings.NewReader(body), http.Header{"Authorization": nil})
			return status
		}
		download := func() (string, http.Header) {
			status, signed := call("GetSignedArtifactURL", "{"+artifactRef+"}")
			require.Equal(t, http.StatusOK, status, signed)
			resp, err := client.Get(signed["signedUrl"].(string))
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			return string(body), resp.Header
		}

		status, created := call("CreateArtifact", "{"+artifactRef+"}")
		require.Equal(t, http.StatusOK, status, created)
		upload := created["signedUploadUrl"].(string)
		parsed, err := url.Parse(upload)
		require.NoError(t, err)
		for key, value := range map[string]string{"sig": "", "name": "other"} {
			query := parsed.Query()
			query.Set(key, value)
			require.Equal(t, http.StatusUnauthorized, put(baseURL+parsed.Path+"?"+query.Encode(), ""), key)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			status, _ = request(t, method, upload, nil, nil)
			require.Equal(t, http.StatusUnauthorized, status)
		}
		status, _ = call("ListArtifacts", `{"workflowRunBackendId":"another"}`)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, http.StatusCreated, put(upload+"&comp=block&blockid=Yg", "world"))
		require.Equal(t, http.StatusCreated, put(upload+"&comp=block&blockid=YQ", "hello "))
		for attempt := range 2 {
			require.Equal(t, http.StatusCreated, put(upload+"&comp=blocklist", `<?xml version="1.0"?><BlockList><Latest>YQ</Latest><Latest>Yg</Latest></BlockList>`), "commit attempt %d", attempt)
		}

		digest := "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"
		status, _ = call("FinalizeArtifact", "{"+artifactRef+`,"size":"10"}`)
		require.Equal(t, http.StatusBadRequest, status)
		status, finalized := call("FinalizeArtifact", "{"+artifactRef+`,"size":"11","hash":"`+digest+`"}`)
		require.Equal(t, http.StatusOK, status, finalized)
		id := finalized["artifactId"].(string)
		status, refinalized := call("FinalizeArtifact", "{"+artifactRef+`,"size":"10"}`)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, id, refinalized["artifactId"])
		status, conflict := call("CreateArtifact", "{"+artifactRef+"}")
		require.Equal(t, http.StatusConflict, status)
		require.Equal(t, "already_exists", conflict["code"])

		status, listed := call("ListArtifacts", `{"workflowRunBackendId":"`+backendID+`","idFilter":"`+id+`"}`)
		require.Equal(t, http.StatusOK, status)
		artifacts := listed["artifacts"].([]any)
		require.Len(t, artifacts, 1)
		artifact := artifacts[0].(map[string]any)
		require.Regexp(t, `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`, artifact["createdAt"])
		delete(artifact, "createdAt")
		require.Equal(t, map[string]any{"workflowRunBackendId": backendID, "name": "50% art@v1", "size": "11", "digest": digest, "databaseId": id}, artifact)

		body, header := download()
		require.Equal(t, "hello world", body)
		require.Equal(t, "application/zip", header.Get("Content-Type"))
		require.Equal(t, "attachment; filename*=UTF-8''50%25%20art%40v1.zip", header.Get("Content-Disposition"))

		status, _ = call("DeleteArtifact", "{"+artifactRef+"}")
		require.Equal(t, http.StatusOK, status)
		status, missing := call("GetSignedArtifactURL", "{"+artifactRef+"}")
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, "not_found", missing["code"])

		status, created = call("CreateArtifact", "{"+artifactRef+"}")
		require.Equal(t, http.StatusOK, status, created)
		require.Equal(t, http.StatusUnauthorized, put(upload, "stale"))
		status, _ = request(t, http.MethodPut, created["signedUploadUrl"].(string), strings.NewReader("gz"), http.Header{"X-Ms-Blob-Content-Type": {"application/gzip"}})
		require.Equal(t, http.StatusCreated, status)
		status, _ = call("FinalizeArtifact", "{"+artifactRef+`,"size":"2"}`)
		require.Equal(t, http.StatusOK, status)

		blob := filepath.Join(artifactPath, "v4", fileName(fileName(workflowRun)), fileName("50% art@v1"), "blob")
		outside := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.Rename(blob, outside))
		require.NoError(t, os.Symlink(outside, blob))
		status, signed := call("GetSignedArtifactURL", "{"+artifactRef+"}")
		require.Equal(t, http.StatusOK, status)
		signedURL := signed["signedUrl"].(string)
		status, _ = request(t, http.MethodGet, signedURL, nil, nil)
		require.Equal(t, http.StatusInternalServerError, status)
		require.NoError(t, os.Rename(outside, blob))
		status, _ = request(t, http.MethodHead, signedURL, nil, http.Header{"Authorization": nil})
		require.Equal(t, http.StatusOK, status)

		require.NoError(t, Serve(t.Context(), artifactPath, "127.0.0.1", "0", func(rerun *Server) error {
			return rerun.WithRun(runID, workflowRun, LocalRuntimeToken("explicit", time.Hour), time.Hour, func(freshToken string) error {
				oldURL := strings.TrimPrefix(signedURL, baseURL)
				baseURL = "http://127.0.0.1:" + rerun.Port
				status, _ = call("ListArtifacts", "{"+artifactRef+"}")
				require.Equal(t, http.StatusUnauthorized, status)
				token = freshToken
				body, header := download()
				require.Equal(t, "gz", body)
				require.Equal(t, "application/gzip", header.Get("Content-Type"))
				require.Equal(t, "attachment; filename*=UTF-8''50%25%20art%40v1", header.Get("Content-Disposition"))
				status, _ = request(t, http.MethodGet, baseURL+oldURL, nil, nil)
				require.Equal(t, http.StatusUnauthorized, status)
				status, _ = call("CreateArtifact", "{"+artifactRef+"}")
				require.Equal(t, http.StatusOK, status)
				return nil
			})
		}))
	})
}

func TestArtifactPath(t *testing.T) {
	for name, want := range map[string]string{"": ".", "/": ".", "/root": "root", "nested/file": "nested/file", "a/../../b": "b", "../../parent": "parent"} {
		require.Equal(t, filepath.FromSlash(want), artifactPath(name), name)
	}
}
