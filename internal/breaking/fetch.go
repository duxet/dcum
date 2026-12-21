package breaking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Limits of reading a page for a model that can't read pages itself.
const (
	maxPageBytes  = 2 << 20
	maxPageLength = 100_000
	maxRedirects  = 5
)

var (
	// checkHost returns an error if a URL is on a private network. Tests,
	// which serve pages on localhost, replace it.
	checkHost = publicHost

	pageClient = &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			return checkHost(req.Context(), req.URL)
		},
	}
)

// pageFetcher reads web pages for a model, but only those that appear in
// its conversation: in the prompt, or on pages it read. Like the web fetch
// tool of the Claude API, this keeps instructions planted in release notes
// or pages from sending the service's definition to a URL the model makes
// up.
type pageFetcher struct {
	allowed map[string]bool
	fetches int
}

func newPageFetcher() *pageFetcher {
	return &pageFetcher{allowed: map[string]bool{}}
}

var urlPattern = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `()\[\]{}|\\^]+`)

// remember allows reading the URLs in text.
func (p *pageFetcher) remember(text string) {
	for _, u := range urlPattern.FindAllString(text, -1) {
		if key, ok := pageKey(strings.TrimRight(u, ".,;:!?*_")); ok {
			p.allowed[key] = true
		}
	}
}

// pageKey returns the URL of a page without its fragment and a trailing
// slash, so that links to the same page match.
func pageKey(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment, u.RawFragment = "", ""
	u.Path, u.RawPath = strings.TrimSuffix(u.Path, "/"), ""
	return u.String(), true
}

// fetch returns the text of a page, or what kept it from being read, for
// the model.
func (p *pageFetcher) fetch(ctx context.Context, raw string) string {
	raw = strings.TrimSpace(raw)
	key, ok := pageKey(raw)
	switch {
	case !ok:
		return fmt.Sprintf("%q isn't the URL of a web page. Use an http or https URL.", raw)
	case !p.allowed[key]:
		return fmt.Sprintf("You can only read URLs that appear in this conversation, and %s doesn't. Use a link from the release notes or from a page you read.", raw)
	case p.fetches >= maxFetches:
		return "You've read as many pages as one check allows. Call the report tool with what you found."
	}
	p.fetches++
	text, err := readPage(ctx, raw)
	if err != nil {
		return fmt.Sprintf("Couldn't read %s: %v", raw, err)
	}
	p.remember(text)
	return text
}

// readPage returns the text of a page, with the links of an HTML page
// written like [text](url).
func readPage(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if err := checkHost(ctx, u); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "dcum")
	req.Header.Set("Accept", "text/html, text/markdown, text/plain, application/json;q=0.9, */*;q=0.1")
	resp, err := pageClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the server answered %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	if err != nil {
		return "", err
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var text string
	switch {
	case mediaType == "text/html" || mediaType == "application/xhtml+xml":
		text = htmlText(data, resp.Request.URL)
	case mediaType == "" || strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		text = string(data)
	default:
		return "", fmt.Errorf("it's %s, not text", mediaType)
	}
	text = strings.ToValidUTF8(text, "")
	if len(text) > maxPageLength {
		cut := maxPageLength
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n\n[The rest of this page was left out.]"
	}
	return text, nil
}

var errPrivate = errors.New("dcum doesn't read pages on private networks")

// publicHost returns errPrivate if the host of u is on a private network,
// or the machine dcum runs on.
func publicHost(ctx context.Context, u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("dcum doesn't read %s URLs", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		if !publicAddr(addr) {
			return errPrivate
		}
		return nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errPrivate
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		// Behind a proxy, which looks up names itself, a name may not be
		// found here.
		if proxy, perr := http.ProxyFromEnvironment(&http.Request{URL: u}); perr == nil && proxy != nil {
			return nil
		}
		return fmt.Errorf("couldn't find %s: %w", host, err)
	}
	for _, addr := range addrs {
		if !publicAddr(addr) {
			return errPrivate
		}
	}
	return nil
}

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// publicAddr reports whether addr is on the internet: not on a private
// network, the loopback interface, a link-local network, or one that
// carrier-grade NAT or a VPN like Tailscale uses.
func publicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.Is4() && addr.As4()[0] == 0 {
		return false
	}
	return addr.IsGlobalUnicast() && !addr.IsPrivate() && !sharedAddressSpace.Contains(addr)
}

// Elements whose text htmlText leaves out.
var skippedElements = map[string]bool{
	"head": true, "script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "nav": true, "footer": true, "form": true, "button": true,
	"iframe": true, "select": true, "dialog": true,
}

// Elements that htmlText starts a new paragraph for.
var blockElements = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "main": true,
	"header": true, "aside": true, "table": true, "tr": true, "ul": true,
	"ol": true, "dl": true, "dt": true, "dd": true, "blockquote": true,
	"pre": true, "hr": true, "figure": true, "details": true, "summary": true,
}

var spaces = regexp.MustCompile(`\s+`)

// htmlText returns the text of an HTML page, with headings marked with #,
// list items with -, and links written like [text](url), resolved against
// base.
func htmlText(data []byte, base *url.URL) string {
	z := html.NewTokenizer(bytes.NewReader(data))
	var b strings.Builder
	skipping, inPre := 0, 0
	link := ""
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return tidyText(b.String())
		case html.TextToken:
			if skipping > 0 {
				continue
			}
			text := string(z.Text())
			if inPre == 0 {
				text = spaces.ReplaceAllString(text, " ")
				if s := b.String(); s == "" || strings.ContainsRune("\n [", rune(s[len(s)-1])) {
					text = strings.TrimLeft(text, " ")
				}
			}
			b.WriteString(text)
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := string(name)
			if skippedElements[tag] {
				if tt == html.StartTagToken {
					skipping++
				}
				continue
			}
			if skipping > 0 {
				continue
			}
			switch {
			case tag == "br":
				b.WriteString("\n")
			case tag == "li":
				b.WriteString("\n- ")
			case len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6':
				b.WriteString("\n\n" + strings.Repeat("#", int(tag[1]-'0')) + " ")
			case tag == "a" && hasAttr:
				link = ""
				for {
					key, val, more := z.TagAttr()
					if string(key) == "href" {
						if ref, err := base.Parse(strings.TrimSpace(string(val))); err == nil && (ref.Scheme == "http" || ref.Scheme == "https") {
							ref.Fragment = ""
							link = ref.String()
						}
					}
					if !more {
						break
					}
				}
				if link != "" {
					b.WriteString("[")
				}
			case blockElements[tag]:
				if tag == "pre" {
					inPre++
				}
				b.WriteString("\n\n")
			case tag == "td" || tag == "th":
				b.WriteString(" ")
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if skippedElements[tag] {
				if skipping > 0 {
					skipping--
				}
				continue
			}
			if skipping > 0 {
				continue
			}
			switch {
			case tag == "a" && link != "":
				b.WriteString("](" + link + ")")
				link = ""
			case blockElements[tag] || (len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6'):
				if tag == "pre" && inPre > 0 {
					inPre--
				}
				b.WriteString("\n\n")
			}
		}
	}
}

var blankLines = regexp.MustCompile(`\n{3,}`)

// tidyText trims the lines of text and leaves at most one blank line
// between paragraphs.
func tidyText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
		if strings.TrimSpace(lines[i]) == "" {
			lines[i] = ""
		}
	}
	return strings.TrimSpace(blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}
