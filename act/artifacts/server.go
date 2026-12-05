// Copyright 2023 The Gitea Authors. All rights reserved.
// Copyright 2021 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package artifacts

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitea.com/gitea/runner/act/common"
)

type FileContainerResourceURL struct {
	FileContainerResourceURL string `json:"fileContainerResourceUrl"`
}

type NamedFileContainerResourceURL struct {
	Name                     string `json:"name"`
	FileContainerResourceURL string `json:"fileContainerResourceUrl"`
}

type NamedFileContainerResourceURLResponse struct {
	Count int                             `json:"count"`
	Value []NamedFileContainerResourceURL `json:"value"`
}

type ContainerItem struct {
	Path            string `json:"path"`
	ItemType        string `json:"itemType"`
	ContentLocation string `json:"contentLocation"`
}

type ContainerItemResponse struct {
	Value []ContainerItem `json:"value"`
}

type ResponseMessage struct {
	Message string `json:"message"`
}

var gzipExtension = ".gz__"

func artifactPath(name string) string {
	return filepath.Join(".", filepath.Clean(string(os.PathSeparator)+name))
}

func writeJSON(w http.ResponseWriter, value any) {
	if err := json.MarshalWrite(w, value); err != nil {
		panic(err)
	}
}

func uploads(router *http.ServeMux, root *os.Root, runID string) {
	router.HandleFunc("POST /_apis/pipelines/workflows/"+runID+"/artifacts", func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, FileContainerResourceURL{
			FileContainerResourceURL: fmt.Sprintf("http://%s/upload/%s", req.Host, runID),
		})
	})

	router.HandleFunc("PUT /upload/"+runID, func(w http.ResponseWriter, req *http.Request) {
		itemPath := req.URL.Query().Get("itemPath")

		if req.Header.Get("Content-Encoding") == "gzip" {
			itemPath += gzipExtension
		}

		safePath := artifactPath(itemPath)

		var start int64
		if contentRange := req.Header.Get("Content-Range"); contentRange != "" {
			if _, err := fmt.Sscanf(contentRange, "bytes %d-", &start); err != nil || start < 0 {
				http.Error(w, "invalid content range", http.StatusBadRequest)
				return
			}
		}
		flags := os.O_CREATE | os.O_WRONLY
		if start == 0 {
			flags |= os.O_TRUNC
		}
		if err := root.MkdirAll(filepath.Dir(safePath), os.ModePerm); err != nil {
			http.Error(w, "cannot create artifact directory", http.StatusBadRequest)
			return
		}
		file, err := root.OpenFile(safePath, flags, 0o644)
		if err != nil {
			http.Error(w, "cannot open artifact", http.StatusBadRequest)
			return
		}
		defer file.Close()
		if _, err := io.Copy(io.NewOffsetWriter(file, start), req.Body); err != nil {
			panic(err)
		}

		writeJSON(w, ResponseMessage{
			Message: "success",
		})
	})

	router.HandleFunc("PATCH /_apis/pipelines/workflows/"+runID+"/artifacts", func(w http.ResponseWriter, _req *http.Request) {
		writeJSON(w, ResponseMessage{
			Message: "success",
		})
	})
}

func downloads(router *http.ServeMux, root *os.Root, runID string) {
	router.HandleFunc("GET /_apis/pipelines/workflows/"+runID+"/artifacts", func(w http.ResponseWriter, req *http.Request) {
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil && !os.IsNotExist(err) {
			http.NotFound(w, req)
			return
		}

		var list []NamedFileContainerResourceURL
		for _, entry := range entries {
			list = append(list, NamedFileContainerResourceURL{
				Name:                     entry.Name(),
				FileContainerResourceURL: fmt.Sprintf("http://%s/download/%s", req.Host, runID),
			})
		}

		writeJSON(w, NamedFileContainerResourceURLResponse{
			Count: len(list),
			Value: list,
		})
	})

	router.HandleFunc("GET /download/"+runID, func(w http.ResponseWriter, req *http.Request) {
		itemPath := req.URL.Query().Get("itemPath")
		safePath := artifactPath(itemPath)

		var files []ContainerItem
		err := fs.WalkDir(root.FS(), filepath.ToSlash(safePath), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				rel, err := filepath.Rel(safePath, path)
				if err != nil {
					panic(err)
				}

				// if it was upload as gzip
				rel = strings.TrimSuffix(rel, gzipExtension)

				files = append(files, ContainerItem{
					Path:            filepath.ToSlash(filepath.Join(itemPath, rel)),
					ItemType:        "file",
					ContentLocation: "http://" + req.Host + "/artifact/" + runID + "/" + (&url.URL{Path: itemPath + "/" + filepath.ToSlash(rel)}).EscapedPath(),
				})
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			http.NotFound(w, req)
			return
		}

		writeJSON(w, ContainerItemResponse{
			Value: files,
		})
	})

	router.HandleFunc("GET /artifact/"+runID+"/{path...}", func(w http.ResponseWriter, req *http.Request) {
		safePath := artifactPath(req.PathValue("path"))

		file, err := root.Open(safePath)
		if err != nil {
			// try gzip file
			file, err = root.Open(safePath + gzipExtension)
			if err != nil {
				http.NotFound(w, req)
				return
			}
			w.Header().Add("Content-Encoding", "gzip")
		}
		defer file.Close()

		_, err = io.Copy(w, file)
		if err != nil {
			panic(err)
		}
	})
}

type Server struct {
	Port        string
	storage, v4 *os.Root
	handlers    sync.Map
	lastID      atomic.Int64
}

func backendID(token string) string {
	_, payload, _ := strings.Cut(token, ".")
	payload, _, _ = strings.Cut(payload, ".")
	data, _ := base64.RawURLEncoding.DecodeString(payload)
	var claims struct {
		Scp string `json:"scp"`
	}
	if json.Unmarshal(data, &claims) == nil {
		for scope := range strings.FieldsSeq(claims.Scp) {
			if ids, ok := strings.CutPrefix(scope, "Actions.Results:"); ok {
				id, _, _ := strings.Cut(ids, ":")
				return id
			}
		}
	}
	return ""
}

func openDir(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	entry, _ := parent.Lstat(name)
	pinned, _ := root.Stat(".")
	if !os.SameFile(entry, pinned) {
		root.Close()
		return nil, fmt.Errorf("artifact directory %q is a link or has changed", name)
	}
	return root, nil
}

func (s *Server) WithRun(runID, workflowRun, token string, lifetime time.Duration, execute func(token string) error) error {
	id := fileName(workflowRun)
	if token == "" {
		token = LocalRuntimeToken(workflowRun, lifetime)
	}
	files, err := openDir(s.storage, id)
	if err != nil {
		return err
	}
	defer files.Close()
	blobs, err := openDir(s.v4, fileName(id))
	if err != nil {
		return err
	}
	defer blobs.Close()
	api := http.NewServeMux()
	segment := strings.ReplaceAll(url.PathEscape(runID), ".", "%2e")
	uploads(api, files, segment)
	downloads(api, files, segment)
	v4 := &serverV4{root: blobs, blobPath: "/blobs/" + id, key: cryptorand.Text(), lastID: &s.lastID, backendID: backendID(token)}
	twirp(api, v4, "CreateArtifact", v4.createArtifact)
	twirp(api, v4, "FinalizeArtifact", v4.finalizeArtifact)
	twirp(api, v4, "ListArtifacts", v4.listArtifacts)
	twirp(api, v4, "GetSignedArtifactURL", v4.getSignedArtifactURL)
	twirp(api, v4, "DeleteArtifact", v4.deleteArtifact)
	if _, exists := s.handlers.LoadOrStore(v4.blobPath, http.HandlerFunc(v4.serveBlob)); exists {
		return errors.New("duplicate artifact run")
	}
	defer s.handlers.Delete(v4.blobPath)
	if _, exists := s.handlers.LoadOrStore("Bearer "+token, api); exists {
		return errors.New("duplicate artifact bearer")
	}
	defer s.handlers.Delete("Bearer " + token)
	return execute(token)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Path
	if !strings.HasPrefix(key, "/blobs/") {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		key = ""
		if strings.EqualFold(scheme, "Bearer") {
			key = "Bearer " + token
		}
	}
	handler, _ := s.handlers.Load(key)
	if handler, ok := handler.(http.Handler); ok {
		handler.ServeHTTP(w, r)
	} else {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]string{"code": "unauthenticated", "msg": "unknown bearer token"})
	}
}

func Serve(ctx context.Context, artifactPath, addr, port string, execute func(*Server) error) error {
	if artifactPath == "" {
		return execute(nil)
	}
	if err := os.MkdirAll(artifactPath, 0o755); err != nil {
		return err
	}
	storage, err := os.OpenRoot(artifactPath)
	if err != nil {
		return err
	}
	defer storage.Close()
	v4, err := openDir(storage, "v4")
	if err != nil {
		return err
	}
	defer v4.Close()
	listener, err := net.Listen("tcp", net.JoinHostPort(addr, port))
	if err != nil {
		return err
	}
	defer listener.Close()
	_, port, _ = net.SplitHostPort(listener.Addr().String())
	artifacts := &Server{Port: port, storage: storage, v4: v4}
	artifacts.lastID.Store(rand.Int64N(1 << 52))
	server := &http.Server{Handler: artifacts, ReadHeaderTimeout: 2 * time.Second}
	logger := common.Logger(ctx)
	logger.Debugf("Artifacts base path '%s'", artifactPath)
	go func() {
		logger.Infof("Start server on http://%s", listener.Addr())
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(err)
		}
	}()
	defer server.Close()
	defer context.AfterFunc(ctx, func() { server.Close() })()
	return execute(artifacts)
}
