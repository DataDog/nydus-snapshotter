/*
 * Copyright (c) 2025. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package index

import (
	"context"
	"time"

	"github.com/containerd/log"
	"github.com/golang/groupcache/lru"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"golang.org/x/sync/singleflight"

	"github.com/containerd/nydus-snapshotter/pkg/auth"
)

var ErrNoNydusAlternative = errors.New("no alternative nydus descriptor found in index")

const transientFailureTTL = time.Minute

type Manager struct {
	insecure bool
	cache    *lru.Cache
	sg       singleflight.Group
	now      func() time.Time
}

type transientFailure struct {
	err   error
	until time.Time
}

func NewManager(insecure bool) *Manager {
	manager := Manager{
		insecure: insecure,
		cache:    lru.New(500),
		sg:       singleflight.Group{},
		now:      time.Now,
	}

	return &manager
}

// CheckIndexAlternative attempts to find a nydus alternative manifest
// within an OCI index manifest for the specified manifest digest.
// An error that wraps ErrNoNydusAlternative is final and cached; any other error is returned again,
// without a registry request, for the next minute.
func (manager *Manager) CheckIndexAlternative(ctx context.Context, ref string, manifestDigest digest.Digest) (*ocispec.Descriptor, error) {
	nydusDesc, err, _ := manager.sg.Do(manifestDigest.String(), func() (interface{}, error) {
		if cached, ok := manager.cache.Get(manifestDigest); ok {
			switch v := cached.(type) {
			case ocispec.Descriptor:
				return &v, nil
			case transientFailure:
				if manager.now().Before(v.until) {
					return nil, v.err
				}
				manager.cache.Remove(manifestDigest)
			default:
				return nil, ErrNoNydusAlternative
			}
		}

		keyChain, err := auth.GetKeyChainByRef(ref, nil)
		if err != nil {
			return nil, errors.Wrap(err, "get key chain")
		}

		// No LRU cache found, try to detect nydus alternative in index manifest.
		detector := newDetector(keyChain, manager.insecure)
		metaLayer, err := detector.checkIndexAlternative(ctx, ref, manifestDigest)
		if errors.Is(err, ErrNoNydusAlternative) {
			manager.cache.Add(manifestDigest, nil)
			return nil, errors.Wrap(err, "check index alternative")
		}
		if err != nil {
			err = errors.Wrap(err, "check index alternative")
			log.G(ctx).WithField("ref", ref).WithField("digest", manifestDigest.String()).WithError(err).Warn("index detection failed")
			manager.cache.Add(manifestDigest, transientFailure{err: err, until: manager.now().Add(transientFailureTTL)})
			return nil, err
		}

		// Cache the result for future use
		manager.cache.Add(manifestDigest, *metaLayer)

		return metaLayer, nil
	})

	if err != nil {
		return nil, err
	}

	return nydusDesc.(*ocispec.Descriptor), nil
}

// TryFetchMetadata try to fetch and unpack nydus metadata file to specified path.
func (manager *Manager) TryFetchMetadata(ctx context.Context, ref string, manifestDigest digest.Digest, metadataPath string) error {
	metaLayer, err := manager.CheckIndexAlternative(ctx, ref, manifestDigest)
	if err != nil {
		return errors.Wrap(err, "check index alternative")
	}

	keyChain, err := auth.GetKeyChainByRef(ref, nil)
	if err != nil {
		return errors.Wrap(err, "get key chain")
	}

	detector := newDetector(keyChain, manager.insecure)
	return detector.fetchMetadata(ctx, ref, *metaLayer, metadataPath)
}
