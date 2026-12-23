/*
 * Copyright (c) 2025. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package index

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/pkg/label"
)

func TestCheckIndexAlternative(t *testing.T) {
	manifestDigest := digest.FromString("test-manifest")
	ref := "registry.example.com/test/repo:latest"

	expectedDesc := &ocispec.Descriptor{
		Digest: digest.FromString("meta-layer"),
	}

	t.Run("cache hit, nydus present", func(t *testing.T) {
		manager := NewManager(false)
		manager.cache.Add(manifestDigest, *expectedDesc)

		result, err := manager.CheckIndexAlternative(context.Background(), ref, manifestDigest)

		assert.NoError(t, err)
		assert.Equal(t, expectedDesc, result)
	})

	t.Run("cache hit, no nydus", func(t *testing.T) {
		manager := NewManager(false)
		manager.cache.Add(manifestDigest, nil)

		_, err := manager.CheckIndexAlternative(context.Background(), ref, manifestDigest)

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no alternative nydus descriptor found in index")
	})
}

type fakeRegistry struct {
	server      *httptest.Server
	manifests   map[string]ocispec.Descriptor
	blobs       map[digest.Digest][]byte
	failHeads   atomic.Int32
	requests    atomic.Int32
	manifestDig digest.Digest
}

func newFakeRegistry(t *testing.T, withNydus bool) *fakeRegistry {
	t.Helper()
	r := &fakeRegistry{manifests: map[string]ocispec.Descriptor{}, blobs: map[digest.Digest][]byte{}}
	platform := &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	original := r.add(ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest})
	original.Platform = platform
	r.manifestDig = original.Digest
	index := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{original}}
	if withNydus {
		bootstrap := ocispec.Descriptor{
			MediaType:   ocispec.MediaTypeImageLayerGzip,
			Digest:      digest.FromString("bootstrap"),
			Annotations: map[string]string{label.NydusMetaLayer: "true"},
		}
		nydus := r.add(ocispec.MediaTypeImageManifest, ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Layers:    []ocispec.Descriptor{bootstrap},
		})
		nydus.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64", OSFeatures: []string{"nydus.remoteimage.v1"}}
		index.Manifests = append(index.Manifests, nydus)
	}
	r.manifests["latest"] = r.add(ocispec.MediaTypeImageIndex, index)

	r.server = httptest.NewTLSServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.server.Close)
	return r
}

func (r *fakeRegistry) add(mediaType string, v any) ocispec.Descriptor {
	data, _ := json.Marshal(v)
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	r.blobs[desc.Digest] = data
	r.manifests[desc.Digest.String()] = desc
	return desc
}

func (r *fakeRegistry) ref() string {
	return strings.TrimPrefix(r.server.URL, "https://") + "/repo:latest"
}

func (r *fakeRegistry) serve(w http.ResponseWriter, req *http.Request) {
	r.requests.Add(1)
	_, ref, found := strings.Cut(req.URL.Path, "/manifests/")
	if !found {
		w.WriteHeader(http.StatusOK)
		return
	}
	if req.Method == http.MethodHead && r.failHeads.Load() > 0 {
		r.failHeads.Add(-1)
		w.WriteHeader(http.StatusInternalServerError)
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

func TestCheckIndexAlternativeRegistry(t *testing.T) {
	t.Run("transient errors query the registry within the window", func(t *testing.T) {
		registry := newFakeRegistry(t, true)
		registry.failHeads.Store(math.MaxInt32)
		manager := NewManager(true)
		now := time.Now()
		manager.now = func() time.Time { return now }

		for range 3 {
			requests := registry.requests.Load()
			_, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrNoNydusAlternative)
			require.NotErrorIs(t, err, ErrDetectionUnavailable)
			require.Greater(t, registry.requests.Load(), requests)
			now = now.Add(retryWindow / 4)
		}
	})

	t.Run("success within the window clears the failure", func(t *testing.T) {
		registry := newFakeRegistry(t, true)
		registry.failHeads.Store(1)
		manager := NewManager(true)
		now := time.Now()
		manager.now = func() time.Time { return now }

		_, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
		require.Error(t, err)

		now = now.Add(retryWindow / 2)
		desc, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
		require.NoError(t, err)
		require.Equal(t, digest.FromString("bootstrap"), desc.Digest)

		requests := registry.requests.Load()
		now = now.Add(retryWindow)
		desc, err = manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
		require.NoError(t, err)
		require.Equal(t, digest.FromString("bootstrap"), desc.Digest)
		require.Equal(t, requests, registry.requests.Load())
	})

	t.Run("window expires from the first failure", func(t *testing.T) {
		registry := newFakeRegistry(t, true)
		registry.failHeads.Store(math.MaxInt32)
		manager := NewManager(true)
		start := time.Now()
		now := start
		manager.now = func() time.Time { return now }

		for _, elapsed := range []time.Duration{0, retryWindow / 2, retryWindow - time.Second} {
			now = start.Add(elapsed)
			_, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrDetectionUnavailable, "elapsed %s", elapsed)
		}

		for _, elapsed := range []time.Duration{retryWindow, 2 * retryWindow} {
			now = start.Add(elapsed)
			requests := registry.requests.Load()
			_, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
			require.ErrorIs(t, err, ErrDetectionUnavailable, "elapsed %s", elapsed)
			require.NotErrorIs(t, err, ErrNoNydusAlternative)
			require.Greater(t, registry.requests.Load(), requests)
		}

		registry.failHeads.Store(0)
		desc, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
		require.NoError(t, err)
		require.Equal(t, digest.FromString("bootstrap"), desc.Digest)
	})

	t.Run("missing alternative is cached", func(t *testing.T) {
		registry := newFakeRegistry(t, false)
		manager := NewManager(true)

		_, err := manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
		require.ErrorIs(t, err, ErrNoNydusAlternative)
		requests := registry.requests.Load()

		_, err = manager.CheckIndexAlternative(context.Background(), registry.ref(), registry.manifestDig)
		require.ErrorIs(t, err, ErrNoNydusAlternative)
		require.Equal(t, requests, registry.requests.Load())
	})
}
