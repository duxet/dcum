package registry

import (
	"context"
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Digest returns the digest that a tag of an image points to in its
// registry, such as sha256:… for redis and 7.2.4. For an image with several
// platforms, it's the digest of the list of them, as docker pull reports it.
func Digest(imageName, tag string) (string, error) {
	ref, err := name.NewTag(imageName + ":" + tag)
	if err != nil {
		return "", fmt.Errorf("parsing image name: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(dockerKeychain{})}

	desc, err := remote.Head(ref, opts...)
	if err != nil {
		// Some registries don't answer HEAD requests for manifests, or leave
		// out the digest. Fetching the manifest works with all of them.
		got, getErr := remote.Get(ref, opts...)
		if getErr != nil {
			return "", getErr
		}
		return got.Digest.String(), nil
	}
	return desc.Digest.String(), nil
}

// SourceLabel is the image label that names the repository an image is
// built from, such as https://github.com/traefik/traefik.
const SourceLabel = "org.opencontainers.image.source"

// Labels returns the labels in the configuration of a tag of an image, such
// as SourceLabel. For an image with several platforms, they're those of the
// linux/amd64 image.
func Labels(imageName, tag string) (map[string]string, error) {
	ref, err := name.NewTag(imageName + ":" + tag)
	if err != nil {
		return nil, fmt.Errorf("parsing image name: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(dockerKeychain{}))
	if err != nil {
		return nil, err
	}
	config, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	return config.Config.Labels, nil
}
