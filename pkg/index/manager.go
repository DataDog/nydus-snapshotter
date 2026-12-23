/*
 * Copyright (c) 2025. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package index

import (
	"context"
	"fmt"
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

// ErrDetectionUnavailable wraps the registry error once the first failure to detect the manifest is older than a minute.
var ErrDetectionUnavailable = errors.New("index detection unavailable")

const retryWindow = time.Minute

type Manager struct {
	insecure bool
	cache    *lru.Cache
	sg       singleflight.Group
	now      func() time.Time
}

type transientFailure struct {
	since         time.Time
	expiredWarned bool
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
// An error that wraps ErrNoNydusAlternative is final and cached. Any other error means the registry
// could not answer, and every call queries it again.
func (manager *Manager) CheckIndexAlternative(ctx context.Context, ref string, manifestDigest digest.Digest) (*ocispec.Descriptor, error) {
	nydusDesc, err, _ := manager.sg.Do(manifestDigest.String(), func() (interface{}, error) {
		var failure *transientFailure
		if cached, ok := manager.cache.Get(manifestDigest); ok {
			switch v := cached.(type) {
			case ocispec.Descriptor:
				return &v, nil
			case transientFailure:
				failure = &v
			default:
				return nil, ErrNoNydusAlternative
			}
		}

		keyChain, err := auth.GetKeyChainByRef(ref, nil)
		if err != nil {
			return nil, errors.Wrap(err, "get key chain")
		}

		detector := newDetector(keyChain, manager.insecure)
		metaLayer, err := detector.checkIndexAlternative(ctx, ref, manifestDigest)
		if errors.Is(err, ErrNoNydusAlternative) {
			manager.cache.Add(manifestDigest, nil)
			return nil, errors.Wrap(err, "check index alternative")
		}
		if err != nil {
			return nil, manager.recordFailure(ctx, ref, manifestDigest, failure, errors.Wrap(err, "check index alternative"))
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

func (manager *Manager) recordFailure(ctx context.Context, ref string, manifestDigest digest.Digest, failure *transientFailure, err error) error {
	logger := log.G(ctx).WithField("ref", ref).WithField("digest", manifestDigest.String()).WithError(err)
	now := manager.now()
	if failure == nil {
		logger.Warnf("index detection failed, retrying for %s", retryWindow)
		manager.cache.Add(manifestDigest, transientFailure{since: now})
		return err
	}
	if now.Before(failure.since.Add(retryWindow)) {
		logger.Debug("index detection failed")
		return err
	}
	if failure.expiredWarned {
		logger.Debug("index detection unavailable")
	} else {
		logger.Warnf("index detection still failing after %s", retryWindow)
		failure.expiredWarned = true
		manager.cache.Add(manifestDigest, *failure)
	}
	return fmt.Errorf("%w: %w", ErrDetectionUnavailable, err)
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
