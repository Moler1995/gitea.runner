// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var ErrCredentialRedirect = errors.New("refusing to send credentials")

func CheckCredentialRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 { // a custom CheckRedirect replaces net/http's own limit
		return errors.New("stopped after 10 redirects")
	}
	from, to := via[0].URL, req.URL
	if !strings.EqualFold(from.Hostname(), to.Hostname()) || from.Scheme == "https" && to.Scheme != "https" {
		return fmt.Errorf("%w to %s://%s, redirected from %s://%s: configure the final URL instead", ErrCredentialRedirect, to.Scheme, to.Host, from.Scheme, from.Host)
	}
	return nil
}
