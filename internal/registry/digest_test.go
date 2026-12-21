package registry

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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

func TestDigestUsesDockerCredentials(t *testing.T) {
	image, want := manifestRegistry(t, true)
	backend, _, _ := strings.Cut(image, "/")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "me" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="dcum test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: backend}).ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	private := strings.TrimPrefix(proxy.URL, "http://")

	auth := base64.StdEncoding.EncodeToString([]byte("me:secret"))
	dockerConfig(t, fmt.Sprintf(`{"auths": {%q: {"auth": %q}}}`, private, auth))
	if got, err := Digest(private+"/team/app", "1.1.0"); err != nil || got != want {
		t.Errorf("with credentials: got %q and error %v, want %s", got, err, want)
	}

	dockerConfig(t, `{}`)
	if got, err := Digest(private+"/team/app", "1.1.0"); err == nil {
		t.Errorf("without credentials: got %s, want an error", got)
	}
}

func TestDigestOfInvalidImage(t *testing.T) {
	for _, tc := range []struct{ image, tag string }{
		{"Team/App", "1.1.0"},
		{"team/app", "not a tag"},
	} {
		if got, err := Digest(tc.image, tc.tag); err == nil || !strings.Contains(err.Error(), "parsing image name") {
			t.Errorf("%s:%s: got %q and error %v, want one about the image name", tc.image, tc.tag, got, err)
		}
	}
}
