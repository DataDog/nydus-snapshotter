/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package collector

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/pkg/daemon/types"
	"github.com/containerd/nydus-snapshotter/pkg/metrics/registry"
)

func TestDaemonsOfTheSameImage(t *testing.T) {
	newFsMetrics := func() *types.FsMetrics {
		return &types.FsMetrics{
			FopHits:         make([]uint64, 64),
			FopErrors:       make([]uint64, 64),
			BlockCountRead:  make([]uint64, 8),
			ReadLatencyDist: make([]uint64, 8),
		}
	}
	const image = "registry.example.com/app@sha256:0123"
	fs := NewFsMetricsVecCollector()
	fs.MetricsVec = []FsMetricsCollector{
		{Metrics: newFsMetrics(), ImageRef: image, DaemonID: "image-daemon"},
		{Metrics: newFsMetrics(), ImageRef: image, DaemonID: "per-pod-daemon"},
	}
	fs.Collect()
	cache := NewCacheMetricsVecCollector()
	cache.MetricsVec = []CacheMetricsCollector{
		{Metrics: &types.CacheMetrics{}, ImageRef: image, DaemonID: "image-daemon"},
		{Metrics: &types.CacheMetrics{}, ImageRef: image, DaemonID: "per-pod-daemon"},
	}
	cache.Collect()

	families, err := registry.Registry.Gather()
	require.NoError(t, err)
	series := map[string]int{}
	for _, family := range families {
		series[family.GetName()] = len(family.GetMetric())
	}
	for _, name := range []string{"nydusd_read_latency_microseconds", "nydusd_total_read_bytes", "nydusd_cache_total_requests"} {
		require.Equal(t, 2, series[name], name)
	}
}
