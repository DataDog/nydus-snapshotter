/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package nbd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSys points sysfs at a temporary directory holding the given NBD devices; the configured
// ones expose a pid like the kernel does.
func fakeSys(t *testing.T, devices []string, configured []string) {
	t.Helper()
	old := sysBlockDir
	sysBlockDir = t.TempDir()
	t.Cleanup(func() { sysBlockDir = old })
	for _, d := range devices {
		require.NoError(t, os.MkdirAll(filepath.Join(sysBlockDir, d, "queue"), 0o755))
	}
	for _, d := range configured {
		require.NoError(t, os.WriteFile(filepath.Join(sysBlockDir, d, "pid"), []byte("1"), 0o644))
	}
}

func TestAllocate(t *testing.T) {
	tests := []struct {
		Name       string
		Devices    []string
		Configured []string
		InUse      []string
		Want       string
		WantErr    bool
	}{
		{Name: "FirstDevice", Devices: []string{"nbd0", "nbd1"}, Want: "/dev/nbd0"},
		{Name: "NumericOrder", Devices: []string{"nbd10", "nbd2"}, Want: "/dev/nbd2"},
		{Name: "SkipsConfigured", Devices: []string{"nbd0", "nbd1"}, Configured: []string{"nbd0"}, Want: "/dev/nbd1"},
		{Name: "SkipsInUse", Devices: []string{"nbd0", "nbd1"}, InUse: []string{"/dev/nbd0"}, Want: "/dev/nbd1"},
		// Regression: a missing device cannot be connected.
		{Name: "SkipsMissingDevice", Devices: []string{"nbd1"}, Want: "/dev/nbd1"},
		{Name: "AllBusy", Devices: []string{"nbd0", "nbd1"}, Configured: []string{"nbd0"}, InUse: []string{"/dev/nbd1"}, WantErr: true},
		{Name: "NoModuleLoaded", WantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			fakeSys(t, tt.Devices, tt.Configured)
			inUse := map[string]bool{}
			for _, d := range tt.InUse {
				inUse[d] = true
			}

			device, err := Allocate(inUse)
			if tt.WantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.Want, device)
		})
	}
}

func TestIsConfigured(t *testing.T) {
	fakeSys(t, []string{"nbd0", "nbd1"}, []string{"nbd0"})
	assert.True(t, IsConfigured("/dev/nbd0"), "device with pid file is configured")
	assert.False(t, IsConfigured("/dev/nbd1"), "device without pid file is not configured")
	assert.False(t, IsConfigured("/dev/nbd99"), "unknown device is not configured")
}

// The ioctl values are _IO(0xab, nr) from include/uapi/linux/nbd.h. A wrong
// nr silently targets a different ioctl — the kernel matches the full
// encoded value — so pin them explicitly.
func TestIoctlValues(t *testing.T) {
	assert.Equal(t, uintptr(0xab08), nbdDisconnect, "NBD_DISCONNECT is _IO(0xab, 8)")
	assert.Equal(t, uintptr(0xab04), nbdClearSock, "NBD_CLEAR_SOCK is _IO(0xab, 4)")
}
