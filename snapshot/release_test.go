/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/config"
	"github.com/containerd/nydus-snapshotter/pkg/cache"
	"github.com/containerd/nydus-snapshotter/pkg/filesystem"
	"github.com/containerd/nydus-snapshotter/pkg/label"
	"github.com/containerd/nydus-snapshotter/pkg/manager"
	"github.com/containerd/nydus-snapshotter/pkg/rafs"
	"github.com/containerd/nydus-snapshotter/pkg/store"
)

var userns100000 = map[string]string{
	label.SnapshotUIDMapping: "0:100000:65536",
	label.SnapshotGIDMapping: "0:100000:65536",
}

func newReleaseTestSnapshotter(t *testing.T) *snapshotter {
	t.Helper()
	originalInstances := rafs.RafsGlobalCache.List()
	rafs.RafsGlobalCache.SetIntances(make(map[string]*rafs.Rafs))
	t.Cleanup(func() {
		rafs.RafsGlobalCache.SetIntances(originalInstances)
	})

	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "snapshots"), 0o700))
	ms, err := storage.NewMetaStore(filepath.Join(root, "metadata.db"))
	require.NoError(t, err)
	db, err := store.NewDatabase(root)
	require.NoError(t, err)
	fusedev, err := manager.NewManager(manager.Opt{
		Database:      db,
		RootDir:       root,
		FsDriver:      config.FsDriverFusedev,
		RecoverPolicy: config.RecoverPolicyNone,
	})
	require.NoError(t, err)
	cacheMgr, err := cache.NewManager(cache.Opt{CacheDir: filepath.Join(root, "cache")})
	require.NoError(t, err)
	nydusFs, err := filesystem.NewFileSystem(context.Background(),
		filesystem.WithManagers([]*manager.Manager{fusedev}), filesystem.WithCacheManager(cacheMgr))
	require.NoError(t, err)
	return &snapshotter{root: root, ms: ms, db: db, fs: nydusFs}
}

func createTestSnapshot(t *testing.T, s *snapshotter, kind snapshots.Kind, key, parent string, labels map[string]string) {
	t.Helper()
	ctx, trans, err := s.ms.TransactionContext(context.Background(), true)
	require.NoError(t, err)
	_, err = storage.CreateSnapshot(ctx, kind, key, parent, snapshots.WithLabels(labels))
	require.NoError(t, err)
	require.NoError(t, trans.Commit())
}

func commitTestSnapshot(t *testing.T, s *snapshotter, name, parent string, labels map[string]string) string {
	t.Helper()
	ctx, trans, err := s.ms.TransactionContext(context.Background(), true)
	require.NoError(t, err)
	_, err = storage.CreateSnapshot(ctx, snapshots.KindActive, name+"-active", parent)
	require.NoError(t, err)
	id, err := storage.CommitActive(ctx, name+"-active", name, snapshots.Usage{}, snapshots.WithLabels(labels))
	require.NoError(t, err)
	require.NoError(t, trans.Commit())
	return id
}

func TestReferencedRafsInstances(t *testing.T) {
	s := newReleaseTestSnapshotter(t)
	ociLayer := commitTestSnapshot(t, s, "oci-layer", "", nil)
	meta := commitTestSnapshot(t, s, "meta", "", map[string]string{label.NydusMetaLayer: "true"})
	unusedMeta := commitTestSnapshot(t, s, "unused-meta", "", map[string]string{label.NydusMetaLayer: "true"})
	dockerInit := commitTestSnapshot(t, s, "init", "meta", nil)

	createTestSnapshot(t, s, snapshots.KindActive, "docker-container", "init", nil)
	createTestSnapshot(t, s, snapshots.KindActive, "userns-container", "meta", userns100000)
	createTestSnapshot(t, s, snapshots.KindView, "index-detect-view", "oci-layer", nil)

	referenced, err := s.referencedRafsInstances(context.Background())
	require.NoError(t, err)
	for _, key := range []string{meta, dockerInit, ociLayer, label.RafsInstanceID(meta, &label.IDMapping{External: 100000})} {
		assert.Contains(t, referenced, key)
	}
	assert.NotContains(t, referenced, unusedMeta)
	assert.NotContains(t, referenced, label.RafsInstanceID(meta, &label.IDMapping{External: 200000}))
}

func TestReleaseUnreferencedPerPodInstances(t *testing.T) {
	s := newReleaseTestSnapshotter(t)
	meta := commitTestSnapshot(t, s, "meta", "", map[string]string{label.NydusMetaLayer: "true"})
	createTestSnapshot(t, s, snapshots.KindActive, "sibling-container", "meta", userns100000)

	usedPerPod := label.RafsInstanceID(meta, &label.IDMapping{External: 100000})
	removedPerPod := label.RafsInstanceID(meta, &label.IDMapping{External: 200000})
	for _, key := range []string{meta, usedPerPod, removedPerPod} {
		instance := &rafs.Rafs{SnapshotID: key, ImageID: "registry.example.com/app:v1", FsDriver: config.FsDriverFusedev}
		if key != meta {
			instance.SourceSnapshotID = meta
		}
		rafs.RafsGlobalCache.Add(instance)
	}

	s.releaseUnreferencedInstances(context.Background(), isPerPodInstance)

	assert.NotNil(t, rafs.RafsGlobalCache.Get(meta))
	assert.NotNil(t, rafs.RafsGlobalCache.Get(usedPerPod))
	assert.Nil(t, rafs.RafsGlobalCache.Get(removedPerPod))
}

func TestViewIsRecordedBeforeMount(t *testing.T) {
	s := newReleaseTestSnapshotter(t)
	meta := commitTestSnapshot(t, s, "meta", "", map[string]string{label.NydusMetaLayer: "true"})
	require.NoError(t, os.MkdirAll(s.upperPath(meta), 0o755))

	_, err := s.View(context.Background(), "view", "meta")
	require.ErrorContains(t, err, "mount rafs")

	referenced, err := s.referencedRafsInstances(context.Background())
	require.NoError(t, err)
	assert.Contains(t, referenced, meta)
}

func TestReferencedRafsInstancesWithoutSnapshots(t *testing.T) {
	s := newReleaseTestSnapshotter(t)

	referenced, err := s.referencedRafsInstances(context.Background())
	require.NoError(t, err)
	assert.Empty(t, referenced)
}

func TestReferencedRafsInstancesSkipsRafsOfOtherImages(t *testing.T) {
	s := newReleaseTestSnapshotter(t)
	alternative := map[string]string{label.NydusIndexAlternative: "true"}
	emptyLayer := commitTestSnapshot(t, s, "empty", "", map[string]string{
		label.NydusIndexAlternative: "true",
		label.SnapshotDiffID:        "sha256:5f70bf18a086007016e948b04aed3b82103a36bea41755b6cddfaf10ace3c6ef",
	})
	baseTop := commitTestSnapshot(t, s, "base-top", "empty", alternative)
	derivedTop := commitTestSnapshot(t, s, "derived-top", "base-top", alternative)
	ociTop := commitTestSnapshot(t, s, "oci-top", "empty", nil)

	createTestSnapshot(t, s, snapshots.KindActive, "derived-container", "derived-top", nil)
	createTestSnapshot(t, s, snapshots.KindActive, "oci-container", "oci-top", nil)

	referenced, err := s.referencedRafsInstances(context.Background())
	require.NoError(t, err)
	assert.Contains(t, referenced, derivedTop)
	assert.Contains(t, referenced, ociTop)
	assert.NotContains(t, referenced, baseTop)
	assert.NotContains(t, referenced, emptyLayer)
}
