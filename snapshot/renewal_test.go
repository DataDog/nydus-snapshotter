/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package snapshot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	dockerconfig "github.com/docker/cli/cli/config"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nydus-snapshotter/config"
	"github.com/containerd/nydus-snapshotter/config/daemonconfig"
	"github.com/containerd/nydus-snapshotter/pkg/auth"
	"github.com/containerd/nydus-snapshotter/pkg/daemon"
	"github.com/containerd/nydus-snapshotter/pkg/daemon/types"
	mgr "github.com/containerd/nydus-snapshotter/pkg/manager"
	"github.com/containerd/nydus-snapshotter/pkg/rafs"
	"github.com/containerd/nydus-snapshotter/pkg/store"
)

// TestStartCredentialRenewalLifecycle verifies that the renewal goroutine
// starts, ticks, and stops cleanly on context cancellation. The managers
// list is empty so reconcile is a no-op each tick.
func TestStartCredentialRenewalLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())

	startCredentialRenewal(ctx, 30*time.Millisecond, []*mgr.Manager{}, nil)

	// Let it tick a few times without error.
	time.Sleep(100 * time.Millisecond)

	cancel()
	// Give goroutine time to observe cancellation.
	time.Sleep(60 * time.Millisecond)
}

type fakeNydusd struct {
	mu    sync.Mutex
	auths []string
}

func (f *fakeNydusd) pushed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.auths)
}

func startFakeNydusd(t *testing.T, m *mgr.Manager, id, ref string) *fakeNydusd {
	t.Helper()
	dir := t.TempDir()
	fuseConfig := daemonconfig.FuseDaemonConfig{Device: &daemonconfig.DeviceConfig{}, Mode: "direct"}
	fuseConfig.Device.Backend.BackendType = "registry"
	data, err := json.Marshal(fuseConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600))

	fake := &fakeNydusd{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(types.DaemonInfo{ID: id, State: types.DaemonStateRunning})
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		fake.mu.Lock()
		fake.auths = append(fake.auths, body["registry_auth"])
		fake.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	sock := filepath.Join(dir, "api.sock")
	listener, err := net.Listen("unix", sock)
	require.NoError(t, err)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	d := &daemon.Daemon{States: daemon.ConfigState{
		ID:         id,
		ConfigDir:  dir,
		FsDriver:   config.FsDriverFusedev,
		DaemonMode: config.DaemonModeDedicated,
		APISocket:  sock,
	}, RafsCache: rafs.NewRafsCache()}
	d.RafsCache.Add(&rafs.Rafs{ImageID: ref, SnapshotID: id + "-snapshot"})
	_, err = d.GetState()
	require.NoError(t, err)
	require.NoError(t, m.AddDaemon(d))
	return fake
}

func writeDockerAuth(t *testing.T, dir, host, password string) string {
	t.Helper()
	auth := base64.StdEncoding.EncodeToString([]byte("user:" + password))
	data := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, auth)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(data), 0o600))
	return auth
}

func TestReconcileCredentialsReloadsEveryInstanceOfARef(t *testing.T) {
	dockerDir := t.TempDir()
	previousDir := dockerconfig.Dir()
	dockerconfig.SetDir(dockerDir)
	t.Cleanup(func() { dockerconfig.SetDir(previousDir) })
	const ref = "registry.example.com/app@sha256:3eb5434eb0dd90e41442ac25e37d3bfe8da62bef7a88bbe0484276d4b43a2ddd"
	first := writeDockerAuth(t, dockerDir, "registry.example.com", "first")

	root := t.TempDir()
	require.NoError(t, config.ProcessConfigurations(&config.SnapshotterConfig{
		Root:         root,
		DaemonMode:   string(config.DaemonModeDedicated),
		DaemonConfig: config.DaemonConfig{FsDriver: config.FsDriverFusedev},
	}))
	db, err := store.NewDatabase(root)
	require.NoError(t, err)
	m, err := mgr.NewManager(mgr.Opt{Database: db, RootDir: root, FsDriver: config.FsDriverFusedev, RecoverPolicy: config.RecoverPolicyNone})
	require.NoError(t, err)
	instanceA := startFakeNydusd(t, m, "daemon-a", ref)
	instanceB := startFakeNydusd(t, m, "daemon-b", ref)

	auth.InitCredentialStore(time.Minute)
	applied := appliedCredentials{}
	reconcileCredentials(t.Context(), []*mgr.Manager{m}, nil, applied)
	require.Equal(t, []string{first}, instanceA.pushed())
	require.Equal(t, []string{first}, instanceB.pushed())

	second := writeDockerAuth(t, dockerDir, "registry.example.com", "second")
	reconcileCredentials(t.Context(), []*mgr.Manager{m}, nil, applied)
	require.Equal(t, []string{first, second}, instanceA.pushed())
	require.Equal(t, []string{first, second}, instanceB.pushed())

	reconcileCredentials(t.Context(), []*mgr.Manager{m}, nil, applied)
	require.Len(t, instanceA.pushed(), 2)
	require.Len(t, instanceB.pushed(), 2)
}
