// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package lock

import (
	"context"
	"sync"
)

// Keyed serializes the work done under one key while letting different keys run in
// parallel. Its zero value is ready to use.
type Keyed[K comparable] struct{ mutexes sync.Map }

// Lock locks the mutex for key and returns its unlock function.
func (kl *Keyed[K]) Lock(key K) func() {
	unlock, _ := kl.LockContext(context.Background(), key)
	return unlock
}

func (kl *Keyed[K]) LockContext(ctx context.Context, key K) (func(), error) {
	release := make(chan struct{})
	for ctx.Err() == nil {
		held, loaded := kl.mutexes.LoadOrStore(key, release)
		if !loaded {
			return func() { kl.mutexes.CompareAndDelete(key, release); close(release) }, nil
		}
		wait, _ := held.(chan struct{})
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	return nil, ctx.Err()
}
