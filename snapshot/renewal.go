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

	"github.com/containerd/nydus-snapshotter/pkg/auth"
	"github.com/containerd/nydus-snapshotter/pkg/daemon"
	"github.com/containerd/nydus-snapshotter/pkg/daemon/types"
	mgr "github.com/containerd/nydus-snapshotter/pkg/manager"
)

// startCredentialRenewal initializes the credential store, runs an initial
// reconciliation, and starts a background goroutine that periodically
// renews credentials and hot-reloads running nydusd daemons.
// With referenced set, it renews only the RAFS instances that referenced returns.
func startCredentialRenewal(ctx context.Context, interval time.Duration, managers []*mgr.Manager, referenced referencedFunc) {
	auth.InitCredentialStore(interval)
	applied := appliedCredentials{}
	reconcileCredentials(ctx, managers, referenced, applied)

	log.G(ctx).WithField("interval", interval).Info("credential renewal initialized")
	go credentialRenewalLoop(ctx, interval, managers, referenced, applied)
}

type referencedFunc func(context.Context) (map[string]struct{}, error)

type appliedCredentials map[string]string

type renewal struct{ before, after *auth.PassKeyChain }

// credentialRenewalLoop is the background goroutine that periodically
// reconciles and renews credentials.
func credentialRenewalLoop(ctx context.Context, interval time.Duration, managers []*mgr.Manager, referenced referencedFunc, applied appliedCredentials) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconcileCredentials(ctx, managers, referenced, applied)
		}
	}
}

// reconcileCredentials reconciles the credential store against the live RAFS
// instances by walking managers -> daemons -> rafs, and renews all entries
// that should be active. Stale store entries (refs no longer backed by a
// running rafs) are evicted.
// 4 different situations are possible for each live ref:
// - entry in store, live in RAFS: renew + hot-reload (fusedev only)
// - entry not in store, live in RAFS: add + hot-reload (fusedev only)
// - entry not in store, not live in RAFS: nothing
// - entry in store, not live in RAFS: evict
func reconcileCredentials(ctx context.Context, managers []*mgr.Manager, referenced referencedFunc, applied appliedCredentials) {
	live := make(map[string]struct{})
	var renew map[string]struct{}
	if referenced != nil {
		var err error
		if renew, err = referenced(ctx); err != nil {
			log.G(ctx).WithError(err).Warn("failed to find referenced RAFS instances, renewing all credentials")
		}
	}

	renewed := make(map[string]renewal)
	seen := make(map[string]struct{})
	for _, m := range managers {
		for _, d := range m.ListDaemons() {
			if d.State() != types.DaemonStateRunning {
				continue
			}

			for _, r := range d.RafsCache.List() {
				if r.ImageID == "" {
					continue
				}
				if _, ok := renew[r.SnapshotID]; renew != nil && !ok {
					continue
				}

				live[r.ImageID] = struct{}{}
				instance := d.ID() + "/" + r.SnapshotID
				seen[instance] = struct{}{}

				// Several instances can share a ref, so renew each ref once per tick.
				rn, ok := renewed[r.ImageID]
				if !ok {
					log.L.WithField("ref", r.ImageID).Debug("renewing credential entry")
					rn.before = auth.GetStoredCredential(r.ImageID)
					rn.after = auth.RenewCredential(r.ImageID)
					renewed[r.ImageID] = rn
				}
				if rn.after != nil {
					reloadCredential(ctx, d, r.SnapshotID, instance, rn, applied)
				}
			}
		}
	}

	for instance := range applied {
		if _, ok := seen[instance]; !ok {
			delete(applied, instance)
		}
	}
	auth.EvictStaleCredentials(live)
}

func reloadCredential(ctx context.Context, d *daemon.Daemon, snapshotID, instance string, rn renewal, applied appliedCredentials) {
	last, ok := applied[instance]
	if !ok && rn.before != nil {
		// The instance was mounted with the stored credential.
		last = rn.before.ToBase64()
	}
	if last == rn.after.ToBase64() {
		applied[instance] = last
		return
	}

	if err := d.UpdateAuthConfig(snapshotID, rn.after); err != nil {
		log.G(ctx).WithError(err).WithField("daemon", d.ID()).Warn("failed to hot-reload auth config")
		applied[instance] = "" // retry on the next tick
		return
	}
	applied[instance] = rn.after.ToBase64()
}
