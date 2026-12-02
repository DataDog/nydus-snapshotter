/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/config"
	"github.com/containerd/nydus-snapshotter/pkg/rafs"
)

func TestIdleTrackerExpired(t *testing.T) {
	instance := func(key, driver, source string) *rafs.Rafs {
		return &rafs.Rafs{SnapshotID: key, FsDriver: driver, SourceSnapshotID: source}
	}
	instances := map[string]*rafs.Rafs{
		"idle":      instance("idle", config.FsDriverFusedev, ""),
		"used":      instance("used", config.FsDriverFusedev, ""),
		"per-pod":   instance("per-pod", config.FsDriverFusedev, "idle"),
		"tarfs":     instance("tarfs", config.FsDriverBlockdev, ""),
		"come-back": instance("come-back", config.FsDriverFusedev, ""),
	}
	referenced := map[string]struct{}{"used": {}}
	tracker := &idleTracker{timeout: time.Minute, idleSince: make(map[string]time.Time)}
	start := time.Now()

	assert.Empty(t, tracker.expired(start, instances, referenced))
	assert.Empty(t, tracker.expired(start.Add(30*time.Second), instances, referenced))

	referenced["come-back"] = struct{}{}
	expired := tracker.expired(start.Add(time.Minute), instances, referenced)
	require.Len(t, expired, 1)
	assert.Equal(t, "idle", expired[0].SnapshotID)

	delete(referenced, "come-back")
	delete(instances, "idle")
	assert.Empty(t, tracker.expired(start.Add(90*time.Second), instances, referenced))
	assert.Equal(t, map[string]time.Time{"come-back": start.Add(90 * time.Second)}, tracker.idleSince)
}
