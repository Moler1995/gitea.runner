// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package artifacts

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type serverV4 struct { // the subset of Gitea's v4 artifact service that the toolkit uses
	root                     *os.Root
	blobPath, key, backendID string
	lastID                   *atomic.Int64
	artifacts                sync.Map
}

type artifactState struct {
	sync.RWMutex
	created bool
}

const (
	zipMimeType   = "application/zip"
	maxTwirpBytes = 1 << 20
)

type twirpError struct {
	status int
	code   string
	msg    string
}

func (e *twirpError) Error() string { return e.msg }

func notFound(name string) error {
	return &twirpError{http.StatusNotFound, "not_found", fmt.Sprintf("artifact %q not found", name)}
}

func badRequest(format string, args ...any) error {
	return &twirpError{http.StatusBadRequest, "invalid_argument", fmt.Sprintf(format, args...)}
}

func twirp[Resp any](router *http.ServeMux, server *serverV4, method string, handle func(*http.Request, artifactRequest) (Resp, error)) {
	router.HandleFunc("POST "+artifactServicePath+"/"+method, func(w http.ResponseWriter, r *http.Request) {
		var req artifactRequest
		var resp Resp
		err := json.UnmarshalRead(io.LimitReader(r.Body, maxTwirpBytes), &req, json.MatchCaseInsensitiveNames(true)) // also matches the toolkit's proto field names
		switch {
		case err != nil:
			err = badRequest("malformed request: %v", err)
		case server.backendID == "" || req.WorkflowRunBackendID != server.backendID:
			err = &twirpError{http.StatusForbidden, "permission_denied", "token belongs to another workflow run"}
		case method != "ListArtifacts":
			entry, ok := server.artifacts.Load(req.Name)
			if !ok && method != "CreateArtifact" {
				if _, statErr := server.root.Lstat(filepath.Join(fileName(req.Name), "meta.json")); statErr != nil {
					err = notFound(req.Name)
					break
				}
			}
			if !ok {
				entry, _ = server.artifacts.LoadOrStore(req.Name, new(artifactState))
			}
			req.state, _ = entry.(*artifactState)
			var lock sync.Locker = req.state
			if method == "GetSignedArtifactURL" {
				lock = req.state.RLocker()
			}
			lock.Lock()
			defer lock.Unlock()
		}
		if err == nil {
			resp, err = handle(r, req)
		}
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			terr := &twirpError{http.StatusInternalServerError, "internal", err.Error()}
			errors.As(err, &terr)
			w.WriteHeader(terr.status)
			_ = json.MarshalWrite(w, map[string]string{"code": terr.code, "msg": terr.msg})
			return
		}
		_ = json.MarshalWrite(w, resp)
	})
}

func fileName(name string) string { // safe on any filesystem for any client-chosen name, case-insensitive ones included
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

func (s *serverV4) readMeta(dir string) (*monolithArtifact, error) {
	data, err := s.root.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var meta monolithArtifact
	return &meta, json.Unmarshal(data, &meta)
}

func (s *serverV4) writeMeta(dir string, meta *monolithArtifact) error {
	return s.replaceFile(filepath.Join(dir, "meta.json"), 0o644, func(out io.Writer) error { return json.MarshalWrite(out, meta) })
}

func (s *serverV4) signature(method string, id int64) string {
	mac := hmac.New(sha256.New, []byte(s.key))
	fmt.Fprintf(mac, "%s:%d", method, id)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *serverV4) blobURL(r *http.Request, method string, meta *monolithArtifact) string {
	return "http://" + r.Host + s.blobPath + "?" + url.Values{"name": {meta.Name}, "sig": {s.signature(method, meta.DatabaseID)}}.Encode()
}

func (s *serverV4) serveBlob(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	dir := fileName(query.Get("name"))
	entry, _ := s.artifacts.Load(query.Get("name"))
	artifact, _ := entry.(*artifactState)
	if artifact == nil {
		http.Error(w, "invalid artifact signature", http.StatusUnauthorized)
		return
	}
	lock := artifact.RLocker()
	if r.Method == http.MethodPut && query.Get("comp") != "block" {
		lock = artifact
	}
	lock.Lock()
	defer lock.Unlock()
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	meta, err := s.readMeta(dir)
	switch {
	case err != nil || !hmac.Equal([]byte(query.Get("sig")), []byte(s.signature(method, meta.DatabaseID))):
		http.Error(w, "invalid artifact signature", http.StatusUnauthorized)
	case r.Method == http.MethodPut && meta.Digest == "":
		s.uploadArtifact(w, r, dir, query)
	case method == http.MethodGet && meta.Digest != "":
		s.downloadArtifact(w, r, dir, meta)
	default:
		http.NotFound(w, r)
	}
}

func (s *serverV4) createArtifact(r *http.Request, req artifactRequest) (createArtifactResponse, error) {
	dir := fileName(req.Name)
	if req.state.created {
		return createArtifactResponse{}, &twirpError{http.StatusConflict, "already_exists", "an artifact with this name already exists on the workflow run"}
	}
	if err := s.root.RemoveAll(dir); err != nil {
		return createArtifactResponse{}, err
	}
	if err := s.root.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		return createArtifactResponse{}, err
	}
	meta := &monolithArtifact{
		WorkflowRunBackendID: req.WorkflowRunBackendID,
		DatabaseID:           s.lastID.Add(1),
		Name:                 req.Name,
		CreatedAt:            time.Now().UTC().Truncate(time.Second),
	}
	if err := s.writeMeta(dir, meta); err != nil {
		return createArtifactResponse{}, err
	}
	req.state.created = true
	return createArtifactResponse{Ok: true, SignedUploadURL: s.blobURL(r, http.MethodPut, meta)}, nil
}

type blockList struct {
	Blocks []string `xml:",any"` // Latest, Committed and Uncommitted all name a staged block
}

func (s *serverV4) uploadArtifact(w http.ResponseWriter, r *http.Request, dir string, query url.Values) {
	name, mode := filepath.Join(dir, "blob"), os.FileMode(0o600)
	write := func(out io.Writer) error {
		_, err := io.Copy(out, r.Body)
		return err
	}
	comp := query.Get("comp")
	switch comp {
	case "block":
		name, mode = filepath.Join(dir, "blocks", fileName(query.Get("blockid"))), 0o644
	case "blocklist":
		write = func(out io.Writer) error { return s.joinBlocks(out, dir, r.Body) }
	case "": // Put Blob, which docker/build-push-action uses
	default:
		http.Error(w, "unsupported comp "+comp, http.StatusBadRequest)
		return
	}
	err := s.replaceFile(name, mode, write)
	if err == nil && comp != "block" {
		err = s.root.WriteFile(filepath.Join(dir, "content-type"), []byte(r.Header.Get("x-ms-blob-content-type")), 0o644)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *serverV4) replaceFile(name string, mode os.FileMode, write func(io.Writer) error) error {
	temp := filepath.Join(filepath.Dir(name), rand.Text())
	out, err := s.root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if err = errors.Join(write(out), out.Close()); err == nil {
		err = s.root.Rename(temp, name)
	}
	if err != nil {
		return errors.Join(err, s.root.Remove(temp))
	}
	return nil
}

func (s *serverV4) joinBlocks(out io.Writer, dir string, body io.Reader) error { // keeps the blocks for finalizeArtifact, so that a retried commit can join them again
	var list blockList
	if err := xml.NewDecoder(io.LimitReader(body, maxTwirpBytes)).Decode(&list); err != nil {
		return err
	}
	for _, id := range list.Blocks {
		if err := s.appendBlock(out, filepath.Join(dir, "blocks", fileName(id))); err != nil {
			return err
		}
	}
	return nil
}

func (s *serverV4) appendBlock(out io.Writer, name string) error {
	in, err := s.root.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(out, in)
	return err
}

func (s *serverV4) finalizeArtifact(_ *http.Request, req artifactRequest) (finalizeArtifactResponse, error) {
	dir := fileName(req.Name)
	meta, err := s.readMeta(dir)
	if err != nil {
		return finalizeArtifactResponse{}, notFound(req.Name)
	} else if meta.Digest != "" {
		return finalizeArtifactResponse{Ok: true, ArtifactID: meta.DatabaseID}, nil
	}
	blob, err := s.root.Open(filepath.Join(dir, "blob"))
	if err != nil {
		return finalizeArtifactResponse{}, badRequest("artifact %q has no upload", req.Name)
	}
	defer blob.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, blob)
	if err != nil {
		return finalizeArtifactResponse{}, err
	}
	digest := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	if size != req.Size {
		return finalizeArtifactResponse{}, badRequest("size %d does not match the %d bytes uploaded", req.Size, size)
	}
	if req.Hash != "" && req.Hash != digest {
		return finalizeArtifactResponse{}, badRequest("hash %s does not match the uploaded %s", req.Hash, digest)
	}
	meta.Size, meta.Digest = size, digest
	if err := s.writeMeta(dir, meta); err != nil {
		return finalizeArtifactResponse{}, err
	}
	return finalizeArtifactResponse{Ok: true, ArtifactID: meta.DatabaseID}, s.root.RemoveAll(filepath.Join(dir, "blocks"))
}

func (s *serverV4) listArtifacts(_ *http.Request, req artifactRequest) (listArtifactsResponse, error) {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return listArtifactsResponse{}, err
	}
	var resp listArtifactsResponse
	for _, entry := range entries {
		meta, err := s.readMeta(entry.Name())
		if err != nil || meta.Digest == "" ||
			req.NameFilter != "" && req.NameFilter != meta.Name || req.IDFilter != 0 && req.IDFilter != meta.DatabaseID {
			continue
		}
		meta.WorkflowRunBackendID = req.WorkflowRunBackendID
		resp.Artifacts = append(resp.Artifacts, *meta)
	}
	slices.SortFunc(resp.Artifacts, func(left, right monolithArtifact) int { return cmp.Compare(left.DatabaseID, right.DatabaseID) })
	return resp, nil
}

func (s *serverV4) getSignedArtifactURL(r *http.Request, req artifactRequest) (getSignedArtifactURLResponse, error) {
	meta, err := s.readMeta(fileName(req.Name))
	if err != nil || meta.Digest == "" {
		return getSignedArtifactURLResponse{}, notFound(req.Name)
	}
	return getSignedArtifactURLResponse{SignedURL: s.blobURL(r, http.MethodGet, meta)}, nil
}

func (s *serverV4) downloadArtifact(w http.ResponseWriter, r *http.Request, dir string, meta *monolithArtifact) {
	blob, err := s.root.Open(filepath.Join(dir, "blob"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer blob.Close()
	data, _ := s.root.ReadFile(filepath.Join(dir, "content-type"))
	contentType, filename := string(data), meta.Name
	if !strings.Contains(contentType, "/") {
		contentType = zipMimeType
	}
	if contentType == zipMimeType && !strings.HasSuffix(filename, ".zip") {
		filename += ".zip"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+strings.ReplaceAll(url.QueryEscape(filename), "+", "%20")) // RFC 5987 attr-chars only, which the toolkit and mime.ParseMediaType both accept
	http.ServeContent(w, r, "", meta.CreatedAt, blob)
}

func (s *serverV4) deleteArtifact(_ *http.Request, req artifactRequest) (deleteArtifactResponse, error) {
	dir := fileName(req.Name)
	meta, err := s.readMeta(dir)
	if err != nil {
		return deleteArtifactResponse{}, notFound(req.Name)
	}
	if err := s.root.RemoveAll(dir); err != nil {
		return deleteArtifactResponse{}, err
	}
	req.state.created = false
	return deleteArtifactResponse{Ok: true, ArtifactID: meta.DatabaseID}, nil
}
