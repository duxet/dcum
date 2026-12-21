package breaking

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestHTMLText(t *testing.T) {
	page := `<!DOCTYPE html>
<html><head><title>Release notes</title><style>p { color: red }</style></head>
<body>
<nav><a href="/">Home</a> <a href="/docs">Docs</a></nav>
<header><h1>PostgreSQL 17 &amp; you</h1></header>
<script>alert("hi")</script>
<p>Version   17
  changes the
  <a href="migration.html#dump">data format</a>.</p>
<ul><li>Removed <code>--old-flag</code></li><li>See <a href="mailto:a@b.c">us</a></li></ul>
<pre>
  docker run \
    postgres
</pre>
<footer>© 2026</footer>
</body></html>`
	base, _ := url.Parse("https://www.postgresql.org/docs/17/release.html")
	want := "# PostgreSQL 17 & you\n\n" +
		"Version 17 changes the [data format](https://www.postgresql.org/docs/17/migration.html).\n\n" +
		"- Removed --old-flag\n" +
		"- See us\n\n" +
		"  docker run \\\n    postgres"
	if got := htmlText([]byte(page), base); got != want {
		t.Errorf("unexpected text:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":              true,
		"2606:4700::1111":      true,
		"127.0.0.1":            false,
		"10.1.2.3":             false,
		"172.16.0.1":           false,
		"192.168.1.10":         false,
		"169.254.169.254":      false,
		"100.100.1.1":          false,
		"0.0.0.0":              false,
		"0.1.2.3":              false,
		"::1":                  false,
		"fd00::1":              false,
		"fe80::1":              false,
		"::ffff:192.168.1.1":   false,
		"224.0.0.1":            false,
		"::ffff:93.184.215.14": true,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestPublicHost(t *testing.T) {
	for raw, want := range map[string]error{
		"http://127.0.0.1:8080/":     errPrivate,
		"http://localhost/":          errPrivate,
		"http://dcum.localhost/":     errPrivate,
		"http://[::1]/":              errPrivate,
		"http://192.168.1.1/admin":   errPrivate,
		"http://169.254.169.254/":    errPrivate,
		"https://93.184.215.14/page": nil,
	} {
		u, _ := url.Parse(raw)
		if err := publicHost(context.Background(), u); !errors.Is(err, want) {
			t.Errorf("publicHost(%s) = %v, want %v", raw, err, want)
		}
	}
	u, _ := url.Parse("file:///etc/passwd")
	if err := publicHost(context.Background(), u); err == nil {
		t.Error("expected file URLs to be refused")
	}
}

func TestReadPageRefusesPrivateNetworks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "internal")
	}))
	defer srv.Close()
	// The test server is on localhost, where pages aren't read.
	if _, err := readPage(context.Background(), srv.URL); !errors.Is(err, errPrivate) {
		t.Errorf("expected the page on localhost to be refused, got %v", err)
	}
}

func TestReadPageChecksRedirects(t *testing.T) {
	old := checkHost
	checkHost = func(_ context.Context, u *url.URL) error {
		if u.Path == "/internal" {
			return errPrivate
		}
		return nil
	}
	defer func() { checkHost = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/internal", http.StatusFound)
	}))
	defer srv.Close()
	if _, err := readPage(context.Background(), srv.URL+"/start"); !errors.Is(err, errPrivate) {
		t.Errorf("expected the redirect to be checked, got %v", err)
	}
}

func TestReadPageKinds(t *testing.T) {
	allowLocalPages(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/image":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "\x89PNG")
		case "/long":
			w.Header().Set("Content-Type", "text/markdown")
			fmt.Fprint(w, strings.Repeat("é", maxPageLength))
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"tag_name": "v3.0.0"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if _, err := readPage(context.Background(), srv.URL+"/image"); err == nil || !strings.Contains(err.Error(), "image/png, not text") {
		t.Errorf("expected images to be refused, got %v", err)
	}
	if _, err := readPage(context.Background(), srv.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("expected the 404 in the error, got %v", err)
	}
	text, err := readPage(context.Background(), srv.URL+"/long")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(text, "[The rest of this page was left out.]") || len(text) > maxPageLength+100 || !strings.HasPrefix(text, "éé") {
		t.Errorf("expected the page to be cut, got %d bytes ending %q", len(text), text[len(text)-40:])
	}
	if text, err := readPage(context.Background(), srv.URL+"/json"); err != nil || text != `{"tag_name": "v3.0.0"}` {
		t.Errorf("expected the JSON as it is, got %q, %v", text, err)
	}
}

func TestPageFetcherReadsOnlyLinkedPages(t *testing.T) {
	p := newPageFetcher()
	p.remember("See https://example.com/notes/, and (https://Example.com/upgrade#v3). Also [docs](https://example.com/docs).")
	for _, raw := range []string{"https://example.com/notes", "https://example.com/upgrade", "https://example.com/docs"} {
		if !p.allowed[raw] {
			t.Errorf("expected %s to be allowed, got %v", raw, p.allowed)
		}
	}
	if len(p.allowed) != 3 {
		t.Errorf("expected 3 allowed pages, got %v", p.allowed)
	}

	for raw, want := range map[string]string{
		"https://example.com/other":         "You can only read URLs that appear in this conversation",
		"https://example.com/notes?d=proxy": "You can only read URLs that appear in this conversation",
		"https://evil.example/notes":        "You can only read URLs that appear in this conversation",
		"file:///etc/passwd":                "isn't the URL of a web page",
		"example.com/notes":                 "isn't the URL of a web page",
	} {
		if got := p.fetch(context.Background(), raw); !strings.Contains(got, want) {
			t.Errorf("fetch(%s) = %q, want %q", raw, got, want)
		}
	}
	if p.fetches != 0 {
		t.Errorf("expected nothing to be read, got %d pages", p.fetches)
	}

	p.fetches = maxFetches
	if got := p.fetch(context.Background(), "https://example.com/notes"); !strings.Contains(got, "as many pages as one check allows") {
		t.Errorf("expected the limit of pages, got %q", got)
	}
}
