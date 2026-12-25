package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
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

// IsNotFound reports whether err, from Digest, says that the registry
// doesn't have the image or the tag.
func IsNotFound(err error) bool {
	var te *transport.Error
	return errors.As(err, &te) && te.StatusCode == http.StatusNotFound
}
