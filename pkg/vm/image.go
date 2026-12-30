//go:build darwin

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// guestPlatform is the only platform a VM runs: Apple silicon guests are
// linux/arm64.
var guestPlatform = v1.Platform{OS: "linux", Architecture: "arm64"}

// engineImage is what a VM boots: its initramfs and the config its engine
// command line comes from.
type engineImage struct {
	Digest v1.Hash
	Config v1.Config
	// Initramfs is the cached initramfs path.
	Initramfs string
}

// resolveEngineImage pulls reference for linux/arm64 (or reads it from
// ociLayout, when set) and returns its cached initramfs. When the registry
// cannot be reached, the image last resolved for reference is used if its
// initramfs is still cached.
func resolveEngineImage(ctx context.Context, imageStore, reference, ociLayout string,
	guestInit []byte) (*engineImage, error) {
	img, err := fetchEngineImage(ctx, reference, ociLayout)
	if err != nil {
		cached, cacheErr := cachedEngineImage(imageStore, reference, guestInit)
		if cacheErr != nil {
			return nil, err
		}
		return cached, nil
	}
	digest, err := img.Digest()
	if err != nil {
		return nil, fmt.Errorf("image digest: %w", err)
	}
	configFile, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("image config: %w", err)
	}
	if configFile.OS != "" &&
		(configFile.OS != guestPlatform.OS || configFile.Architecture != guestPlatform.Architecture) {
		return nil, fmt.Errorf("image %s is %s/%s; a VM runs %s/%s", reference,
			configFile.OS, configFile.Architecture, guestPlatform.OS, guestPlatform.Architecture)
	}
	initramfs, err := ensureInitramfs(imageStore, img, guestInit)
	if err != nil {
		return nil, fmt.Errorf("build initramfs for %s: %w", reference, err)
	}
	if err := recordResolvedImage(imageStore, reference, digest, configFile.Config); err != nil {
		return nil, err
	}
	return &engineImage{Digest: digest, Config: configFile.Config, Initramfs: initramfs}, nil
}

func fetchEngineImage(ctx context.Context, reference, ociLayout string) (v1.Image, error) {
	if ociLayout != "" {
		return imageFromLayout(ociLayout)
	}
	ref, err := name.ParseReference(reference)
	if err != nil {
		return nil, fmt.Errorf("image reference %q: %w", reference, err)
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithPlatform(guestPlatform),
		remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", reference, err)
	}
	return img, nil
}

// imageFromLayout is the linux/arm64 image in the OCI layout at dir.
func imageFromLayout(dir string) (v1.Image, error) {
	index, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return nil, fmt.Errorf("OCI layout %s: %w", dir, err)
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("OCI layout %s: %w", dir, err)
	}
	for _, descriptor := range manifest.Manifests {
		if descriptor.MediaType.IsIndex() {
			child, err := index.ImageIndex(descriptor.Digest)
			if err != nil {
				return nil, err
			}
			childManifest, err := child.IndexManifest()
			if err != nil {
				return nil, err
			}
			for _, platformDescriptor := range childManifest.Manifests {
				if platformDescriptor.Platform != nil && platformDescriptor.Platform.Satisfies(guestPlatform) {
					return child.Image(platformDescriptor.Digest)
				}
			}
			continue
		}
		if descriptor.MediaType.IsImage() && (descriptor.Platform == nil || descriptor.Platform.Satisfies(guestPlatform)) {
			return index.Image(descriptor.Digest)
		}
	}
	return nil, fmt.Errorf("OCI layout %s has no %s/%s image", dir, guestPlatform.OS, guestPlatform.Architecture)
}

// resolvedImageRecord is the image a reference last resolved to.
type resolvedImageRecord struct {
	Digest string    `json:"digest"`
	Config v1.Config `json:"config"`
}

func resolvedImageRecordPath(imageStore, reference string) string {
	sum := sha256.Sum256([]byte(reference))
	return filepath.Join(imageStore, "references", hex.EncodeToString(sum[:])+".json")
}

func recordResolvedImage(imageStore, reference string, digest v1.Hash, config v1.Config) error {
	recordPath := resolvedImageRecordPath(imageStore, reference)
	if err := os.MkdirAll(filepath.Dir(recordPath), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(resolvedImageRecord{Digest: digest.String(), Config: config})
	if err != nil {
		return err
	}
	tmp := recordPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, recordPath)
}

func cachedEngineImage(imageStore, reference string, guestInit []byte) (*engineImage, error) {
	raw, err := os.ReadFile(resolvedImageRecordPath(imageStore, reference))
	if err != nil {
		return nil, err
	}
	var record resolvedImageRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	digest, err := v1.NewHash(record.Digest)
	if err != nil {
		return nil, err
	}
	initSum := sha256.Sum256(guestInit)
	initramfs := initramfsPath(imageStore, digest, hex.EncodeToString(initSum[:]))
	if _, err := os.Stat(initramfs); err != nil {
		return nil, err
	}
	return &engineImage{Digest: digest, Config: record.Config, Initramfs: initramfs}, nil
}
