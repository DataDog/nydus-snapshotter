/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	snpkg "github.com/containerd/containerd/v2/pkg/snapshotters"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/pkg/filesystem"
	"github.com/containerd/nydus-snapshotter/pkg/index"
	"github.com/containerd/nydus-snapshotter/pkg/label"
)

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
		label.SnapshotDiffID:        "sha256:5f70bf18a086007016e948b04aed3b82103a36bea41755b6cddfaf10ace3c6ef",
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

func TestChooseProcessorIndexDetectionError(t *testing.T) {
	var registryRequests atomic.Int32
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		registryRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(registry.Close)
	ref := strings.TrimPrefix(registry.URL, "https://") + "/merged:1"

	s := newReleaseTestSnapshotter(t)
	require.NoError(t, filesystem.WithIndexManager(index.NewManager(true))(s.fs))
	logger := logrus.NewEntry(logrus.New())
	layer := storage.Snapshot{ID: "1"}

	for _, tc := range []struct {
		name         string
		labels       map[string]string
		wantLookedUp bool
	}{
		{"registry error", map[string]string{label.TargetSnapshotRef: "chain-1"}, true},
		{"empty layer", map[string]string{
			label.TargetSnapshotRef: "chain-2",
			label.SnapshotDiffID:    "sha256:5f70bf18a086007016e948b04aed3b82103a36bea41755b6cddfaf10ace3c6ef",
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registryRequests.Store(0)
			handler, _, commitLabels, err := chooseProcessor(context.Background(), logger, s, layer, "extract-"+tc.name, "",
				imageLabels(ref, tc.labels), func() string { return "" })
			require.NoError(t, err)
			require.NotNil(t, handler)
			require.NotContains(t, commitLabels, label.NydusIndexAlternative)
			require.Equal(t, tc.wantLookedUp, registryRequests.Load() > 0)
		})
	}
}
