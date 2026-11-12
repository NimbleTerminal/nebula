// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// DefaultWatchInterval is the default polling cadence for WatchSpecFile.
const DefaultWatchInterval = 150 * time.Millisecond

// WatchOptions configures WatchSpecFile.
type WatchOptions struct {
	// Interval sets the file polling period; <= 0 defaults to DefaultWatchInterval.
	Interval time.Duration

	// InitialBytes seeds the initial SHA-256 digest from the bytes already loaded
	// into Engine so the first poll tick does not trigger a redundant no-op reload.
	InitialBytes []byte

	// OnReload is called after each successful hot reload triggered by a file edit.
	OnReload func(ReloadReport)

	// OnError is called once per distinct parse, validation, capability, or I/O
	// failure while keeping the existing Engine graph running.
	OnError func(error)
}

// WatchSpecFile polls path for content changes (following atomic editor
// save-via-rename cleanly across platforms) and hot-reloads eng via Engine.Reload
// until ctx is canceled or eng stops.
//
// Invalid edits are reported through opts.OnError without stopping the running
// graph; subsequent valid saves recover automatically.
func WatchSpecFile(ctx context.Context, eng *Engine, path string, opts WatchOptions) error {
	if eng == nil {
		return fmt.Errorf("%w: nil engine", nodegraph.ErrInvalidSpec)
	}
	cleanPath := filepath.Clean(path)
	interval := opts.Interval
	if interval <= 0 {
		interval = DefaultWatchInterval
	}

	var (
		hasHash     bool
		lastHash    [sha256.Size]byte
		lastReadErr string
	)
	if len(opts.InitialBytes) > 0 {
		lastHash = sha256.Sum256(opts.InitialBytes)
		hasHash = true
	} else if initData, err := readBoundedSpecFile(cleanPath); err == nil {
		lastHash = sha256.Sum256(initData)
		hasHash = true
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-eng.stopCh:
			return nil
		case <-ticker.C:
			raw, err := readBoundedSpecFile(cleanPath)
			if err != nil {
				msg := err.Error()
				if msg != lastReadErr {
					lastReadErr = msg
					if opts.OnError != nil {
						opts.OnError(fmt.Errorf("watch %s: %w", cleanPath, err))
					}
				}
				continue
			}
			lastReadErr = ""

			sum := sha256.Sum256(raw)
			if hasHash && sum == lastHash {
				continue
			}
			lastHash = sum
			hasHash = true

			nextSpec, err := nodegraph.Parse(raw)
			if err != nil {
				if opts.OnError != nil {
					opts.OnError(fmt.Errorf("watch %s: %w", cleanPath, err))
				}
				continue
			}

			rep, err := eng.Reload(ctx, nextSpec)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, ErrEngineStopped) {
					return nil
				}
				if opts.OnError != nil {
					opts.OnError(fmt.Errorf("watch %s: %w", cleanPath, err))
				}
				continue
			}
			if opts.OnReload != nil {
				opts.OnReload(rep)
			}
		}
	}
}

func readBoundedSpecFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	maxBytes := int64(nodegraph.DefaultMaxSpecBytes) + 1
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, err
	}
	if len(data) > nodegraph.DefaultMaxSpecBytes {
		return nil, fmt.Errorf("%w: file exceeds %d-byte limit", nodegraph.ErrSpecTooLarge, nodegraph.DefaultMaxSpecBytes)
	}
	return data, nil
}
