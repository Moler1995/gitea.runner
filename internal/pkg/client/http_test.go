// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/internal/pkg/ver"

	pingv1 "gitea.dev/actionslib/ping/v1"
	"gitea.dev/actionslib/pkg/protocol"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestNewTransport(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:8080")
	tlsConfig := &tls.Config{}
	require.Same(t, tlsConfig, NewTransport("https://gitea.example.com", tlsConfig).TLSClientConfig)
	transport := NewTransport("http://gitea.example.com", tlsConfig)
	require.Nil(t, transport.TLSClientConfig)

	req, err := http.NewRequest(http.MethodGet, "http://gitea.example.com/api/actions/ping", nil)
	require.NoError(t, err)

	proxyURL, err := transport.Proxy(req)
	require.NoError(t, err)
	require.Equal(t, "http://proxy.example.com:8080", proxyURL.String())
}

func TestNewSetsBaseURLAndHeaders(t *testing.T) {
	var gotPath string
	gotHeaders := make(http.Header)
	data := strings.Repeat("x", 4<<20)
	body, err := proto.Marshal(&pingv1.PingResponse{Data: data})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	// trailing slash must be trimmed before "/api/actions" is appended
	c := New(server.URL+"/", nil, "the-uuid", "the-token", time.Minute, map[string]string{
		"X-Proxy-Token":      "proxy-token",
		protocol.UUIDHeader:  "other-uuid",
		protocol.TokenHeader: "other-token",
		"Content-Type":       "text/plain",
	})
	// Address returns the endpoint as supplied (untrimmed)
	require.Equal(t, server.URL+"/", c.Address())

	resp, err := c.Ping(t.Context(), &pingv1.PingRequest{Data: "hi"})
	require.NoError(t, err)
	require.Equal(t, data, resp.Data)

	require.True(t, strings.HasPrefix(gotPath, "/api/actions/"), "unexpected path %q", gotPath)
	require.Equal(t, "the-uuid", gotHeaders.Get(protocol.UUIDHeader))
	require.Equal(t, "the-token", gotHeaders.Get(protocol.TokenHeader))
	require.Equal(t, "proxy-token", gotHeaders.Get("X-Proxy-Token"))
	require.Equal(t, "application/proto", gotHeaders.Get("Content-Type"))
	require.Equal(t, "gitea-runner/"+ver.Version(), gotHeaders.Get("User-Agent"))
	require.Equal(t, "1", gotHeaders.Get("Connect-Protocol-Version"))
	require.Equal(t, "gzip", gotHeaders.Get("Accept-Encoding"))
	require.Empty(t, gotHeaders.Get("Content-Encoding"))
}

func TestNewOmitsEmptyHeaders(t *testing.T) {
	gotHeaders := make(http.Header)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c := New(server.URL, nil, "", "", time.Minute, nil)
	_, _ = c.Ping(t.Context(), &pingv1.PingRequest{Data: "hi"})

	require.Empty(t, gotHeaders.Get(protocol.UUIDHeader))
	require.Empty(t, gotHeaders.Get(protocol.TokenHeader))
}

func TestNewStopsRedirectLoop(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	c := New(server.URL, nil, "", "", time.Minute, nil)
	_, err := c.Ping(t.Context(), &pingv1.PingRequest{Data: "hi"})
	require.ErrorContains(t, err, "stopped after 10 redirects")
}

func TestNewRedirectsOnlyWithinHost(t *testing.T) {
	var gotHeaders http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer target.Close()

	for _, tc := range []struct {
		newOrigin func(http.Handler) *httptest.Server
		url       string
		followed  bool
	}{
		{httptest.NewServer, target.URL, true},
		{httptest.NewServer, strings.Replace(target.URL, "127.0.0.1", "localhost", 1), false},
		{httptest.NewTLSServer, target.URL, false},
	} {
		gotHeaders = nil
		origin := tc.newOrigin(http.RedirectHandler(tc.url, http.StatusPermanentRedirect))
		c := New(origin.URL, &tls.Config{InsecureSkipVerify: true}, "the-uuid", "the-token", time.Minute, map[string]string{"X-Proxy-Token": "proxy-token"})
		_, err := c.Ping(t.Context(), &pingv1.PingRequest{Data: "hi"})
		origin.Close()

		if tc.followed {
			require.Equal(t, "the-token", gotHeaders.Get(protocol.TokenHeader), origin.URL)
			require.Equal(t, "proxy-token", gotHeaders.Get("X-Proxy-Token"), origin.URL)
		} else {
			require.ErrorIs(t, err, common.ErrCredentialRedirect, origin.URL)
			require.ErrorContains(t, err, tc.url, origin.URL)
			require.Nil(t, gotHeaders, origin.URL)
		}
	}
}
