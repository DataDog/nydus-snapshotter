/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"context"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/log"
	"github.com/pkg/errors"

	"github.com/containerd/nydus-snapshotter/pkg/auth"
	"github.com/containerd/nydus-snapshotter/pkg/errdefs"
	"github.com/containerd/nydus-snapshotter/pkg/filesystem"
	"github.com/containerd/nydus-snapshotter/pkg/rafs"
)

// referencedRafsInstances returns the keys of the RAFS instances that an active or view snapshot may use.
func (o *snapshotter) referencedRafsInstances(ctx context.Context) (map[string]struct{}, error) {
	ctx, t, err := o.ms.TransactionContext(ctx, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := t.Rollback(); err != nil {
			log.L.WithError(err).Warn("failed to rollback transaction")
		}
	}()

	referenced := make(map[string]struct{})
	err = storage.WalkInfo(ctx, func(ctx context.Context, info snapshots.Info) error {
		if info.Kind != snapshots.KindActive && info.Kind != snapshots.KindView {
			return nil
		}
		s, err := storage.GetSnapshot(ctx, info.Name)
		if err != nil {
			return errors.Wrapf(err, "get snapshot %s", info.Name)
		}
		// Matching every ancestor covers meta layers, Docker init layers and the OCI layers of
		// index and referrer detection, without asking a registry.
		for _, id := range append([]string{s.ID}, s.ParentIDs...) {
			referenced[id] = struct{}{}
			if key, err := filesystem.RafsInstanceID(id, info.Labels); err == nil {
				referenced[key] = struct{}{}
			}
		}
		return nil
	})
	// The metastore has no bucket before the first snapshot.
	if errdefs.IsNotFound(err) {
		return referenced, nil
	}
	return referenced, err
}

// releaseUnreferencedInstances unmounts the RAFS instances selected by release that no active or
// view snapshot uses.
func (o *snapshotter) releaseUnreferencedInstances(ctx context.Context, release func(*rafs.Rafs) bool) {
	referenced, err := o.referencedRafsInstances(ctx)
	if err != nil {
		log.G(ctx).WithError(err).Warn("failed to find referenced RAFS instances")
		return
	}
	for key, instance := range rafs.RafsGlobalCache.List() {
		if _, ok := referenced[key]; ok || !release(instance) {
			continue
		}
		if err := o.releaseInstance(ctx, instance); err != nil {
			log.G(ctx).WithError(err).WithField("rafs", key).Warn("failed to release unreferenced RAFS instance")
		}
	}
}

func (o *snapshotter) releaseInstance(ctx context.Context, instance *rafs.Rafs) error {
	unlock := o.fs.LockSnapshot(instance.SnapshotID)
	defer unlock()
	// A Prepare that committed its snapshot before the lock mounts this instance after it.
	referenced, err := o.referencedRafsInstances(ctx)
	if err != nil {
		return err
	}
	if _, ok := referenced[instance.SnapshotID]; ok || rafs.RafsGlobalCache.Get(instance.SnapshotID) == nil {
		return nil
	}

	log.G(ctx).WithField("rafs", instance.SnapshotID).WithField("image", instance.ImageID).Info("release unreferenced RAFS instance")
	if err := o.fs.UmountRafsInstance(instance.SnapshotID); err != nil {
		return err
	}
	for _, other := range rafs.RafsGlobalCache.List() {
		if other.ImageID == instance.ImageID {
			return nil
		}
	}
	// The next Mount must fetch credentials for the pod that uses the image then.
	auth.ForgetCredential(instance.ImageID)
	return nil
}

func isPerPodInstance(instance *rafs.Rafs) bool {
	return instance.SourceSnapshotID != ""
}
