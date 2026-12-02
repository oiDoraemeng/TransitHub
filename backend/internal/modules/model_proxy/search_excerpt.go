package model_proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/sync/errgroup"
)

// Fetch only cited pages, never the whole search result list. No browser,
// JavaScript, PDF renderer, model, cookies or API credentials are involved.
const maxSearchExcerptBytes = 256 << 10

var searchExcerptSlots = make(chan struct{}, 4)

func validSearchExcerptURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 4096 && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && (u.Port() == "" || u.Port() == "443")
}

func publicSearchAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, network := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32"} {
		if netip.MustParsePrefix(network).Contains(ip) {
			return false
		}
	}
	return true
}

var searchExcerptHTTP = &http.Client{
	Timeout: 5 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !validSearchExcerptURL(req.URL.String()) {
			return fmt.Errorf("unsupported search source redirect")
		}
		return nil
	},
	Transport: &http.Transport{
		Proxy: nil, DisableCompression: true, MaxConnsPerHost: 2, MaxIdleConns: 8, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 4 * time.Second, MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil || port != "443" {
				return nil, fmt.Errorf("unsupported search source address")
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("search source resolution failed")
			}
			// Resolve and pin public destinations at dial time, including every
			// redirect. Reject mixed public/private DNS answers too.
			for _, ip := range ips {
				if !publicSearchAddress(ip) {
					return nil, fmt.Errorf("search source is not public")
				}
			}
			var last error
			for _, ip := range ips {
				connection, err := (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 15 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return connection, nil
				}
				last = err
			}
			return nil, last
		},
	},
}

func searchExcerptText(raw []byte, contentType string) string {
	normalize := func(value string) string { return strings.Join(strings.Fields(value), " ") }
	if strings.HasPrefix(strings.ToLower(contentType), "text/plain") {
		return normalize(string(raw))
	}
	z := html.NewTokenizer(strings.NewReader(string(raw)))
	skip, paragraph := 0, 0
	var description string
	var paragraphs strings.Builder
	for {
		switch z.Next() {
		case html.ErrorToken:
			if description != "" {
				return normalize(description)
			}
			return normalize(paragraphs.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			token := z.Token()
			if token.Data == "script" || token.Data == "style" || token.Data == "noscript" {
				skip++
			}
			if token.Data == "p" {
				paragraph++
			}
			if token.Data == "meta" {
				name, value := "", ""
				for _, attr := range token.Attr {
					if attr.Key == "name" || attr.Key == "property" {
						name = strings.ToLower(attr.Val)
					}
					if attr.Key == "content" {
						value = attr.Val
					}
				}
				if (name == "description" || name == "og:description") && len(normalize(value)) >= 20 {
					description = value
				}
			}
		case html.EndTagToken:
			token := z.Token()
			if (token.Data == "script" || token.Data == "style" || token.Data == "noscript") && skip > 0 {
				skip--
			}
			if token.Data == "p" && paragraph > 0 {
				paragraph--
				paragraphs.WriteByte(' ')
			}
		case html.TextToken:
			if skip == 0 && paragraph > 0 && paragraphs.Len() < 16<<10 {
				paragraphs.Write(z.Text())
				paragraphs.WriteByte(' ')
			}
		}
	}
}

func fetchPublicSearchExcerpt(ctx context.Context, rawURL string) (string, error) {
	if !validSearchExcerptURL(rawURL) {
		return "", fmt.Errorf("unsupported source URL")
	}
	select {
	case searchExcerptSlots <- struct{}{}:
		defer func() { <-searchExcerptSlots }()
	default:
		return "", fmt.Errorf("source excerpt capacity reached")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "TransitHub-Search-Source/1.0")
	req.Header.Set("Accept", "text/html, text/plain")
	req.Header.Set("Accept-Encoding", "identity")
	response, err := searchExcerptHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	kind := strings.ToLower(response.Header.Get("Content-Type"))
	if response.StatusCode != 200 || (!strings.HasPrefix(kind, "text/html") && !strings.HasPrefix(kind, "text/plain")) || response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity" {
		return "", fmt.Errorf("source page is unavailable as text")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxSearchExcerptBytes))
	if err != nil {
		return "", err
	}
	text := searchExcerptText(raw, kind)
	if text == "" {
		return "", fmt.Errorf("source has no available excerpt")
	}
	return text, nil
}

func shortSearchExcerpt(text string) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > 150 {
		runes = runes[:150]
	}
	return string(runes)
}

func (c *mappedToolCodec) prepareSearchExcerpts(output, annotations []any) error {
	c.excerpts = map[string]string{}
	provided := map[string]string{}
	for _, entry := range output {
		item, _ := entry.(map[string]any)
		if item["type"] != "web_search_call" {
			continue
		}
		action, _ := item["action"].(map[string]any)
		sources, _ := action["sources"].([]any)
		for _, entry := range sources {
			source, _ := entry.(map[string]any)
			if text := firstString(source, "snippet", "excerpt"); text != "" {
				provided[firstString(source, "url")] = text
			}
		}
	}
	var urls []string
	seen := map[string]bool{}
	for _, entry := range annotations {
		citation, _ := entry.(map[string]any)
		if citation["type"] != "url_citation" {
			continue
		}
		value := firstString(citation, "url")
		if value != "" && !seen[value] {
			seen[value] = true
			urls = append(urls, value)
		}
	}
	if len(urls) > 8 {
		return &mappedToolUnavailableError{"mapped search has too many cited sources for bounded excerpt retrieval"}
	}
	ctx := c.context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	values := make([]string, len(urls))
	for index, value := range urls {
		group.Go(func() error {
			text := provided[value]
			if text == "" {
				if c.sourceExcerpt == nil {
					return fmt.Errorf("source excerpt unavailable")
				}
				var err error
				text, err = c.sourceExcerpt(ctx, value)
				if err != nil {
					return err
				}
			}
			values[index] = shortSearchExcerpt(text)
			if values[index] == "" {
				return fmt.Errorf("empty source excerpt")
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return &mappedToolUnavailableError{"mapped search cannot supply an actual source excerpt for its citation"}
	}
	for index, value := range urls {
		c.excerpts[value] = values[index]
	}
	return nil
}
