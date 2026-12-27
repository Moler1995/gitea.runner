// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/internal/pkg/ver"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"gitea.dev/actionslib/ping/v1/pingv1connect"
	"gitea.dev/actionslib/pkg/protocol"
	"gitea.dev/actionslib/runner/v1/runnerv1connect"
)

func NewTransport(endpoint string, tlsConfig *tls.Config) *http.Transport {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 10, // All requests go to one host; default is 2 which causes frequent reconnects.
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	if strings.HasPrefix(endpoint, "https://") {
		transport.TLSClientConfig = tlsConfig
	}
	return transport
}

// New returns a new runner client. timeout bounds every RPC: without it a
// stalled connection parks the reporter for the whole job context, so logs and
// heartbeats stop together and the task is reaped as a zombie.
func New(endpoint string, tlsConfig *tls.Config, uuid, token string, timeout time.Duration, extraHeaders map[string]string, opts ...connecthttp.Option) *HTTPClient {
	baseURL := strings.TrimRight(endpoint, "/") + "/api/actions"

	opts = append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)
	httpClient := &http.Client{Transport: NewTransport(endpoint, tlsConfig), Timeout: timeout, CheckRedirect: common.CheckCredentialRedirect}
	rpcClient := connect.NewClient(connecthttp.NewTransport(httpClient, baseURL, opts...), func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			info, _ := connect.CallInfoForClientContext(ctx)
			for name, value := range extraHeaders {
				if info.RequestHeader().Get(name) == "" {
					info.RequestHeader().Set(name, value)
				}
			}
			info.RequestHeader().Set("User-Agent", "gitea-runner/"+ver.Version())
			if uuid != "" {
				info.RequestHeader().Set(protocol.UUIDHeader, uuid)
			}
			if token != "" {
				info.RequestHeader().Set(protocol.TokenHeader, token)
			}
			return next(ctx, spec)
		}
	})

	return &HTTPClient{
		PingServiceClient:   pingv1connect.NewPingServiceClient(rpcClient),
		RunnerServiceClient: runnerv1connect.NewRunnerServiceClient(rpcClient),
		endpoint:            endpoint,
	}
}

func (c *HTTPClient) Address() string {
	return c.endpoint
}

var _ Client = (*HTTPClient)(nil)

// An HTTPClient manages communication with the runner API.
type HTTPClient struct {
	pingv1connect.PingServiceClient
	runnerv1connect.RunnerServiceClient
	endpoint string
}
