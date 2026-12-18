/*
 * Copyright (c) 2025. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package filesystem

import (
	"context"
	"fmt"
	"os"

	snpkg "github.com/containerd/containerd/v2/pkg/snapshotters"
	"github.com/containerd/log"
	"github.com/containerd/nydus-snapshotter/pkg/index"
	"github.com/opencontainers/go-digest"
	"github.com/pkg/errors"
)

func (fs *Filesystem) IndexDetectEnabled() bool {
	return fs.indexMgr != nil
}

// CheckIndexAlternative reports whether the image in labels has a nydus alternative in its OCI index.
// An error means the registry could not answer: the caller must not treat it as "no alternative".
func (fs *Filesystem) CheckIndexAlternative(ctx context.Context, labels map[string]string) (bool, error) {
	if !fs.IndexDetectEnabled() {
		return false, nil
	}

	ref, ok := labels[snpkg.TargetRefLabel]
	if !ok {
		return false, nil
	}

	manifestDigest := digest.Digest(labels[snpkg.TargetManifestDigestLabel])
	if validDigest := manifestDigest.Validate() == nil; !validDigest {
		return false, nil
	}

	log.G(ctx).WithField("ref", ref).WithField("digest", manifestDigest.String()).Debug("attempting index-based nydus detection")
	_, err := fs.indexMgr.CheckIndexAlternative(ctx, ref, manifestDigest)
	if errors.Is(err, index.ErrNoNydusAlternative) {
		return false, nil
	}
	return err == nil, err
}

// TryFetchMetadataFromIndex attempts to fetch metadata from the nydus index alternative
func (fs *Filesystem) TryFetchMetadataFromIndex(ctx context.Context, labels map[string]string, metadataPath string) error {
	ref, ok := labels[snpkg.TargetRefLabel]
	if !ok {
		return fmt.Errorf("empty label %s", snpkg.TargetRefLabel)
	}

	manifestDigest := digest.Digest(labels[snpkg.TargetManifestDigestLabel])
	if err := manifestDigest.Validate(); err != nil {
		return fmt.Errorf("invalid label %s=%s", snpkg.TargetManifestDigestLabel, manifestDigest)
	}

	// Early exit if the file already exists
	if _, err := os.Stat(metadataPath); err == nil {
		log.G(ctx).WithField("ref", ref).WithField("digest", manifestDigest.String()).WithField("metadataPath", metadataPath).Debugf("metadata file already exists")
		return nil
	}

	if err := fs.indexMgr.TryFetchMetadata(ctx, ref, manifestDigest, metadataPath); err != nil {
		return errors.Wrap(err, "try fetch metadata")
	}

	return nil
}
