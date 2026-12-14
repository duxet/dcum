package registry

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// manifestRegistry serves a manifest list for team/app:1.1.0 and returns
// the image's name and the manifest's digest. With headDigest false, HEAD
// requests leave out the digest, like some registries do.
func manifestRegistry(t *testing.T, headDigest bool) (image, digest string) {
	t.Helper()
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	digest = fmt.Sprintf("sha256:%x", sha256.Sum256(manifest))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
		case "/v2/team/app/manifests/1.1.0":
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			if r.Method == http.MethodGet || headDigest {
				w.Header().Set("Docker-Content-Digest", digest)
			}
			if r.Method == http.MethodGet {
				_, _ = w.Write(manifest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://") + "/team/app", digest
}

func TestDigest(t *testing.T) {
	dockerConfig(t, `{}`)
	for _, headDigest := range []bool{true, false} {
		image, want := manifestRegistry(t, headDigest)
		got, err := Digest(image, "1.1.0")
		if err != nil {
			t.Fatalf("headDigest %v: %v", headDigest, err)
		}
		if got != want {
			t.Errorf("headDigest %v: got %s, want %s", headDigest, got, want)
		}
	}
}

func TestDigestOfMissingTag(t *testing.T) {
	dockerConfig(t, `{}`)
	image, _ := manifestRegistry(t, true)
	if got, err := Digest(image, "9.9.9"); err == nil {
		t.Errorf("got %s, want an error", got)
	}
}
