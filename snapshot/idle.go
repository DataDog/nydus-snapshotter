/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"context"
	"time"

	"github.com/containerd/log"

	"github.com/containerd/nydus-snapshotter/config"
	"github.com/containerd/nydus-snapshotter/pkg/rafs"
)

type idleTracker struct {
	timeout   time.Duration
	idleSince map[string]time.Time
}

func (t *idleTracker) expired(now time.Time, instances map[string]*rafs.Rafs, referenced map[string]struct{}) []*rafs.Rafs {
	var expired []*rafs.Rafs
	for key := range t.idleSince {
		if _, ok := instances[key]; !ok {
			delete(t.idleSince, key)
		}
	}
	for key, instance := range instances {
		// Per-pod instances are released by Cleanup. Other drivers do not run a nydusd per image.
		if _, ok := referenced[key]; ok || isPerPodInstance(instance) || instance.GetFsDriver() != config.FsDriverFusedev {
			delete(t.idleSince, key)
			continue
		}
		since, ok := t.idleSince[key]
		if !ok {
			t.idleSince[key] = now
			continue
		}
		if now.Sub(since) >= t.timeout {
			expired = append(expired, instance)
			delete(t.idleSince, key)
		}
	}
	return expired
}

func (o *snapshotter) stopIdleDaemons(ctx context.Context, timeout time.Duration) {
	tracker := &idleTracker{timeout: timeout, idleSince: make(map[string]time.Time)}
	ticker := time.NewTicker(timeout / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			referenced, err := o.referencedRafsInstances(ctx)
			if err != nil {
				log.G(ctx).WithError(err).Warn("failed to find referenced RAFS instances")
				continue
			}
			for _, instance := range tracker.expired(now, rafs.RafsGlobalCache.List(), referenced) {
				if err := o.releaseInstance(ctx, instance); err != nil {
					log.G(ctx).WithError(err).WithField("rafs", instance.SnapshotID).Warn("failed to stop idle nydusd")
				}
			}
		}
	}
}
