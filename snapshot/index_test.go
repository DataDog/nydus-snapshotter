/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	snpkg "github.com/containerd/containerd/v2/pkg/snapshotters"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/pkg/converter"
	"github.com/containerd/nydus-snapshotter/pkg/filesystem"
	"github.com/containerd/nydus-snapshotter/pkg/index"
	"github.com/containerd/nydus-snapshotter/pkg/label"
)

const emptyLayerDiffID = "sha256:5f70bf18a086007016e948b04aed3b82103a36bea41755b6cddfaf10ace3c6ef"

func imageLabels(ref string, extra map[string]string) map[string]string {
	labels := map[string]string{
		snpkg.TargetRefLabel:            ref,
		snpkg.TargetManifestDigestLabel: digest.FromString(ref).String(),
	}
	maps.Copy(labels, extra)
	return labels
}

func TestFindIndexAlternativeLayer(t *testing.T) {
	var registryRequests atomic.Int32
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		registryRequests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(registry.Close)
	host := strings.TrimPrefix(registry.URL, "https://")

	s := newReleaseTestSnapshotter(t)
	require.NoError(t, filesystem.WithIndexManager(index.NewManager(true))(s.fs))

	alternative := map[string]string{label.NydusIndexAlternative: "true"}
	emptyLayer := map[string]string{
		label.NydusIndexAlternative: "true",
		label.SnapshotDiffID:        emptyLayerDiffID,
	}
	commitTestSnapshot(t, s, "empty", "", imageLabels(host+"/merged:1", emptyLayer))
	mergedTop := commitTestSnapshot(t, s, "merged-top", "empty", imageLabels(host+"/merged:1", alternative))
	commitTestSnapshot(t, s, "oci-top", "empty", imageLabels(host+"/oci:1", nil))
	createTestSnapshot(t, s, snapshots.KindActive, "merged-container", "merged-top", nil)
	createTestSnapshot(t, s, snapshots.KindActive, "oci-container", "oci-top", nil)

	id, _, err := s.findIndexAlternativeLayer(context.Background(), "merged-container")
	require.NoError(t, err)
	require.Equal(t, mergedTop, id)

	_, _, err = s.findIndexAlternativeLayer(context.Background(), "oci-container")
	require.ErrorIs(t, err, errdefs.ErrNotFound)
	require.Zero(t, registryRequests.Load())
}

type indexRegistry struct {
	server         *httptest.Server
	failing        atomic.Bool
	requests       atomic.Int32
	manifestDigest digest.Digest
	manifests      map[string]ocispec.Descriptor
	blobs          map[digest.Digest][]byte
}

func newIndexRegistry(t *testing.T) *indexRegistry {
	t.Helper()
	r := &indexRegistry{manifests: map[string]ocispec.Descriptor{}, blobs: map[digest.Digest][]byte{}}
	original := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("original"),
		Platform:  &ocispec.Platform{OS: "linux", Architecture: "amd64"},
	}
	r.manifestDigest = original.Digest
	nydus := r.add(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Layers: []ocispec.Descriptor{{
			MediaType:   ocispec.MediaTypeImageLayerGzip,
			Digest:      digest.FromString("bootstrap"),
			Annotations: map[string]string{label.NydusMetaLayer: "true"},
		}},
	})
	nydus.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64", OSFeatures: []string{converter.ManifestOSFeatureNydus}}
	r.manifests["1"] = r.add(ocispec.MediaTypeImageIndex, ocispec.Index{
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{original, nydus},
	})
	r.server = httptest.NewTLSServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.server.Close)
	return r
}

func (r *indexRegistry) add(mediaType string, v any) ocispec.Descriptor {
	data, _ := json.Marshal(v)
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	r.blobs[desc.Digest] = data
	r.manifests[desc.Digest.String()] = desc
	return desc
}

func (r *indexRegistry) serve(w http.ResponseWriter, req *http.Request) {
	r.requests.Add(1)
	if r.failing.Load() {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_, ref, found := strings.Cut(req.URL.Path, "/manifests/")
	if !found {
		w.WriteHeader(http.StatusOK)
		return
	}
	desc, ok := r.manifests[ref]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Docker-Content-Digest", desc.Digest.String())
	w.Header().Set("Content-Length", strconv.FormatInt(desc.Size, 10))
	if req.Method == http.MethodGet {
		_, _ = w.Write(r.blobs[desc.Digest])
	}
}

func (r *indexRegistry) labels(extra map[string]string) map[string]string {
	labels := imageLabels(strings.TrimPrefix(r.server.URL, "https://")+"/repo:1", extra)
	labels[snpkg.TargetManifestDigestLabel] = r.manifestDigest.String()
	return labels
}

var errDetectionExpired = fmt.Errorf("%w: registry unavailable", index.ErrDetectionUnavailable)

func newIndexDetectSnapshotter(t *testing.T) *snapshotter {
	t.Helper()
	s := newReleaseTestSnapshotter(t)
	require.NoError(t, filesystem.WithIndexManager(index.NewManager(true))(s.fs))
	return s
}

func commitMergedImage(t *testing.T, s *snapshotter) {
	t.Helper()
	ref := "registry.example.com/merged:1"
	commitTestSnapshot(t, s, "empty", "", imageLabels(ref, map[string]string{
		label.NydusIndexAlternative: "true",
		label.SnapshotDiffID:        emptyLayerDiffID,
	}))
	alternative := map[string]string{label.NydusIndexAlternative: "true"}
	commitTestSnapshot(t, s, "merged-base", "empty", imageLabels(ref, alternative))
	commitTestSnapshot(t, s, "merged-top", "merged-base", imageLabels(ref, alternative))
}

func prepareLayer(s *snapshotter, key, parent string, labels map[string]string) (func() (bool, []mount.Mount, error), map[string]string, error) {
	handler, _, commitLabels, err := chooseProcessor(context.Background(), logrus.NewEntry(logrus.New()), s,
		storage.Snapshot{ID: key}, key, parent, labels, func() string { return "" })
	return handler, commitLabels, err
}

func TestChooseProcessorIndexDetectionError(t *testing.T) {
	registry := newIndexRegistry(t)
	registry.failing.Store(true)
	s := newIndexDetectSnapshotter(t)

	t.Run("registry error within the window", func(t *testing.T) {
		for attempt := range 3 {
			registry.requests.Store(0)
			_, _, err := prepareLayer(s, "extract-1", "", registry.labels(map[string]string{label.TargetSnapshotRef: "chain-1"}))
			require.Error(t, err, "attempt %d", attempt)
			require.NotErrorIs(t, err, index.ErrDetectionUnavailable)
			require.Positive(t, registry.requests.Load(), "attempt %d", attempt)
		}
	})

	t.Run("registry error after the window", func(t *testing.T) {
		require.NoError(t, s.tolerateDetectionError(context.Background(), "", errDetectionExpired))
	})

	t.Run("empty layer", func(t *testing.T) {
		registry.requests.Store(0)
		handler, commitLabels, err := prepareLayer(s, "extract-2", "", registry.labels(map[string]string{
			label.TargetSnapshotRef: "chain-2",
			label.SnapshotDiffID:    emptyLayerDiffID,
		}))
		require.NoError(t, err)
		require.NotNil(t, handler)
		require.NotContains(t, commitLabels, label.NydusIndexAlternative)
		require.Zero(t, registry.requests.Load())
	})
}

func TestChooseProcessorIndexDetectionRecovery(t *testing.T) {
	registry := newIndexRegistry(t)
	registry.failing.Store(true)
	s := newIndexDetectSnapshotter(t)
	labels := map[string]string{label.TargetSnapshotRef: "chain-1"}

	_, _, err := prepareLayer(s, "extract-1", "", registry.labels(labels))
	require.Error(t, err)

	registry.failing.Store(false)
	handler, commitLabels, err := prepareLayer(s, "extract-1", "", registry.labels(labels))
	require.NoError(t, err)
	require.Equal(t, "true", commitLabels[label.NydusIndexAlternative])
	skip, _, err := handler()
	require.NoError(t, err)
	require.True(t, skip)
}

func TestIndexDetectionErrorSharedEmptyLayer(t *testing.T) {
	registry := newIndexRegistry(t)
	registry.failing.Store(true)
	s := newIndexDetectSnapshotter(t)
	commitMergedImage(t, s)

	_, _, err := prepareLayer(s, "extract-oci-base", "empty", registry.labels(map[string]string{label.TargetSnapshotRef: "oci-base"}))
	require.Error(t, err)

	require.NoError(t, s.tolerateDetectionError(context.Background(), "empty", errDetectionExpired))
	commitTestSnapshot(t, s, "oci-base", "empty", registry.labels(nil))
	require.NoError(t, s.tolerateDetectionError(context.Background(), "oci-base", errDetectionExpired))
	commitTestSnapshot(t, s, "oci-top", "oci-base", registry.labels(nil))
	createTestSnapshot(t, s, snapshots.KindActive, "oci-container", "oci-top", nil)

	_, _, err = s.findIndexAlternativeLayer(context.Background(), "oci-container")
	require.ErrorIs(t, err, errdefs.ErrNotFound)
}

func TestIndexDetectionErrorSharedAlternativeParent(t *testing.T) {
	registry := newIndexRegistry(t)
	registry.failing.Store(true)
	s := newIndexDetectSnapshotter(t)
	commitMergedImage(t, s)

	_, _, err := prepareLayer(s, "extract-oci-top", "merged-base", registry.labels(map[string]string{label.TargetSnapshotRef: "oci-top"}))
	require.Error(t, err)

	err = s.tolerateDetectionError(context.Background(), "merged-base", errDetectionExpired)
	require.ErrorIs(t, err, index.ErrDetectionUnavailable)
}
