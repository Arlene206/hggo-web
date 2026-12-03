package gateway

import (
	"context"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxPlaylistBytes = 4 << 20

var uriAttribute = regexp.MustCompile(`URI="([^"]+)"`)

var defaultAllowedDomains = []string{
	"huangguoai.com",
	"huangguoai.ai",
	"hgai16.com",
	"huangguoai.pages.dev",
	"huang-guo.pages.dev",
	"drleao.cn",
	"oicawahgq.cc",
	"xxslfswu.cc",
	"bmikbxhi.cc",
	"fvlelaqt.cc",
	"psmvjggyd.cc",
	"ixgukkejj.cc",
	"qdzsjtzsb.cc",
	"qxeylvrkf.cc",
	"uvtpxsjs.cc",
	"srbvjljyd.cc",
	"cloudfront.net",
	"tjyyjk.cn",
	"qnlycc.cn",
	"api.github.com",
	"cdn.jsdelivr.net",
	"raw.githubusercontent.com",
}

type Proxy struct {
	allowedDomains []string
	client         *http.Client
	resolver       *net.Resolver
	debug          bool
}

func New(allowedDomains []string) *Proxy {
	domains := normalizeDomains(allowedDomains)
	if len(domains) == 0 {
		domains = normalizeDomains(defaultAllowedDomains)
	}

	p := &Proxy{
		allowedDomains: domains,
		resolver:       net.DefaultResolver,
		debug:          strings.EqualFold(strings.TrimSpace(getenv("HGGO_DEBUG")), "1") || strings.EqualFold(strings.TrimSpace(getenv("HGGO_DEBUG")), "true"),
	}
	transport := &http.Transport{
		Proxy:                 nil, // Use N1's normal routing table/transparent PassWall rules.
		DialContext:           p.dialPublic,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: 35 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	p.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many upstream redirects")
			}
			return p.validateTarget(req.Context(), req.URL)
		},
	}
	return p
}

func NewFromEnvironment() *Proxy {
	raw := strings.TrimSpace(getenv("HG_PROXY_ALLOWED_DOMAINS"))
	if raw == "" {
		return New(nil)
	}
	// Custom domains extend the built-in Dramora source/CDN allow-list.
	domains := append([]string(nil), defaultAllowedDomains...)
	domains = append(domains, strings.Split(raw, ",")...)
	return New(domains)
}

var getenv = os.Getenv

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		r.Method != http.MethodPost && r.Method != http.MethodPatch &&
		r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	targetRaw := r.URL.Query().Get("url")
	if targetRaw == "" || len(targetRaw) > 8192 {
		w.Header().Set("X-Hggo-Proxy-Error", "missing or oversized target URL")
		http.Error(w, "missing or oversized target URL", http.StatusBadRequest)
		return
	}
	target, err := url.Parse(targetRaw)
	if err != nil {
		w.Header().Set("X-Hggo-Proxy-Error", "invalid target URL")
		p.debugf("invalid target URL: %v", err)
		http.Error(w, "invalid target URL", http.StatusBadRequest)
		return
	}
	w.Header().Set("X-Hggo-Upstream-Host", target.Hostname())
	if err := p.validateTarget(r.Context(), target); err != nil {
		w.Header().Set("X-Hggo-Proxy-Error", err.Error())
		p.debugf("blocked target host=%q reason=%v", target.Host, err)
		http.Error(w, "upstream host is not allowed: "+err.Error(), http.StatusForbidden)
		return
	}

	upstreamRequest, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), r.Body)
	if err != nil {
		w.Header().Set("X-Hggo-Proxy-Error", "invalid upstream request")
		p.debugf("build upstream request failed host=%q: %v", target.Host, err)
		http.Error(w, "invalid upstream request", http.StatusBadRequest)
		return
	}
	copyRequestHeaders(upstreamRequest.Header, r.Header)
	normalizeImageRequestHeaders(upstreamRequest.Header, target)
	upstreamRequest.Header.Set("Accept-Encoding", "identity")
	upstreamRequest.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	upstreamRequest.Header.Set("Referer", target.Scheme+"://"+target.Host+"/")
	upstreamRequest.ContentLength = r.ContentLength

	response, err := p.doWithRetry(upstreamRequest)
	if err != nil {
		w.Header().Set("X-Hggo-Proxy-Error", "upstream connection failed")
		p.debugf("upstream request failed host=%q: %v", target.Host, err)
		http.Error(w, "upstream request failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	w.Header().Set("X-Hggo-Upstream-Status", strconv.Itoa(response.StatusCode))
	p.debugf("upstream response host=%q status=%d content_type=%q content_length=%d", response.Request.URL.Host, response.StatusCode, response.Header.Get("Content-Type"), response.ContentLength)

	if r.Method == http.MethodHead || response.StatusCode == http.StatusNoContent || response.StatusCode == http.StatusNotModified {
		copyResponseHeaders(w.Header(), response.Header)
		normalizeImageResponseHeaders(w.Header(), effectiveResponseURL(response, target))
		w.WriteHeader(response.StatusCode)
		return
	}

	if response.StatusCode >= 200 && response.StatusCode < 300 && isPlaylist(target, response.Header) {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxPlaylistBytes+1))
		if readErr != nil {
			p.debugf("read playlist failed host=%q: %v", target.Host, readErr)
			http.Error(w, "unable to read upstream playlist", http.StatusBadGateway)
			return
		}
		if len(body) > maxPlaylistBytes {
			p.debugf("playlist too large host=%q bytes=%d", target.Host, len(body))
			http.Error(w, "upstream playlist exceeds the rewrite size limit", http.StatusBadGateway)
			return
		}
		base := target
		if response.Request != nil && response.Request.URL != nil {
			base = response.Request.URL
		}
		rewritten, rewriteErr := p.rewritePlaylist(r, base, body)
		if rewriteErr != nil {
			w.Header().Set("X-Hggo-Proxy-Error", "playlist rewrite failed")
			p.debugf("playlist rewrite failed host=%q: %v", target.Host, rewriteErr)
			http.Error(w, "playlist rewrite failed: "+rewriteErr.Error(), http.StatusBadGateway)
			return
		}
		copyResponseHeaders(w.Header(), response.Header)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Del("Content-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(rewritten)
		return
	}

	copyResponseHeaders(w.Header(), response.Header)
	normalizeImageResponseHeaders(w.Header(), effectiveResponseURL(response, target))
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}


func (p *Proxy) doWithRetry(request *http.Request) (*http.Response, error) {
	attempts := 1
	if request.Method == http.MethodGet || request.Method == http.MethodHead {
		attempts = 3
	}
	var response *http.Response
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		outgoing := request
		if attempt > 0 {
			outgoing = request.Clone(request.Context())
			outgoing.Header = request.Header.Clone()
		}
		response, err = p.client.Do(outgoing)
		retry := err != nil || (response != nil && retryableUpstreamStatus(response.StatusCode))
		if !retry || attempt == attempts-1 || request.Context().Err() != nil {
			return response, err
		}
		if response != nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			response = nil
		}
		timer := time.NewTimer(time.Duration(150*(attempt+1)) * time.Millisecond)
		select {
		case <-request.Context().Done():
			timer.Stop()
			return nil, request.Context().Err()
		case <-timer.C:
		}
	}
	return response, err
}

func retryableUpstreamStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// effectiveResponseURL returns the final URL after any allowed redirects.
func effectiveResponseURL(response *http.Response, fallback *url.URL) *url.URL {
	if response != nil && response.Request != nil && response.Request.URL != nil {
		return response.Request.URL
	}
	return fallback
}

// normalizeImageResponseHeaders compensates for CDNs that label image files as
// generic binary downloads. Browsers may refuse these in <img>, especially
// when Content-Disposition is also set to attachment.
func normalizeImageResponseHeaders(headers http.Header, target *url.URL) {
	if target == nil {
		return
	}
	extension := strings.ToLower(path.Ext(target.Path))
	if !isImageExtension(extension) {
		return
	}

	contentType := strings.ToLower(strings.TrimSpace(strings.Split(headers.Get("Content-Type"), ";")[0]))
	if contentType == "" || contentType == "application/octet-stream" ||
		contentType == "binary/octet-stream" || contentType == "application/download" {
		detected := mime.TypeByExtension(extension)
		if detected == "" {
			switch extension {
			case ".jpg", ".jpeg":
				detected = "image/jpeg"
			case ".png":
				detected = "image/png"
			case ".webp":
				detected = "image/webp"
			case ".gif":
				detected = "image/gif"
			case ".avif":
				detected = "image/avif"
			case ".svg":
				detected = "image/svg+xml"
			}
		}
		if detected != "" {
			headers.Set("Content-Type", detected)
		}
	}
	headers.Del("Content-Disposition")
}


func normalizeImageRequestHeaders(headers http.Header, target *url.URL) {
	if target == nil {
		return
	}
	extension := strings.ToLower(path.Ext(target.Path))
	if isImageExtension(extension) {
		// A poster is not a seekable media stream. Ask the CDN for the complete
		// image so a forwarded Range header cannot leave <img> with a partial file.
		headers.Del("Range")
		headers.Del("If-Range")
	}
}

func isImageExtension(extension string) bool {
	switch extension {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".svg", ".bmp", ".ico":
		return true
	default:
		return false
	}
}

func (p *Proxy) debugf(format string, args ...any) {
	if p.debug {
		log.Printf("DEBUG proxy: "+format, args...)
	}
}

func (p *Proxy) rewritePlaylist(request *http.Request, base *url.URL, body []byte) ([]byte, error) {
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		trimmed := strings.TrimRight(line, "\r")
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			var rewriteErr error
			lines[i] = uriAttribute.ReplaceAllStringFunc(trimmed, func(attribute string) string {
				parts := uriAttribute.FindStringSubmatch(attribute)
				if len(parts) != 2 {
					return attribute
				}
				rewritten, err := p.rewriteMediaURI(request, base, parts[1])
				if err != nil {
					rewriteErr = err
					return attribute
				}
				return `URI="` + rewritten + `"`
			})
			if rewriteErr != nil {
				return nil, rewriteErr
			}
			continue
		}
		rewritten, err := p.rewriteMediaURI(request, base, strings.TrimSpace(trimmed))
		if err != nil {
			return nil, err
		}
		lines[i] = rewritten
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func (p *Proxy) rewriteMediaURI(request *http.Request, base *url.URL, reference string) (string, error) {
	parsed, err := url.Parse(reference)
	if err != nil {
		return "", err
	}
	resolved := base.ResolveReference(parsed)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return reference, nil
	}
	if err := p.validateTarget(request.Context(), resolved); err != nil {
		return "", err
	}
	proxyURL := &url.URL{Path: "/__proxy", RawQuery: url.Values{"url": {resolved.String()}}.Encode()}
	return proxyURL.String(), nil
}

func (p *Proxy) validateTarget(ctx context.Context, target *url.URL) error {
	if target == nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return fmt.Errorf("only HTTP(S) targets are accepted")
	}
	if target.User != nil || target.Fragment != "" {
		return fmt.Errorf("userinfo and fragments are not accepted")
	}
	port := target.Port()
	if port != "" && !((target.Scheme == "http" && port == "80") || (target.Scheme == "https" && port == "443")) {
		return fmt.Errorf("non-standard upstream port is not allowed")
	}
	host := strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")
	if !p.allowedHost(host) {
		return fmt.Errorf("host is not in the allow list")
	}
	if ip := net.ParseIP(host); ip != nil && !isPublicIP(ip) {
		return fmt.Errorf("private IP targets are not allowed")
	}
	return nil
}

func (p *Proxy) allowedHost(host string) bool {
	for _, domain := range p.allowedDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func (p *Proxy) dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if parsed := net.ParseIP(host); parsed != nil {
		ips = []net.IP{parsed}
	} else {
		resolved, lookupErr := p.resolver.LookupIPAddr(ctx, host)
		if lookupErr != nil {
			return nil, lookupErr
		}
		for _, item := range resolved {
			ips = append(ips, item.IP)
		}
	}

	dialer := &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range ips {
		if !isPublicIP(ip) {
			continue
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("upstream DNS did not resolve to a public address")
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		first, second := ipv4[0], ipv4[1]
		if first == 0 || first == 10 || first == 127 ||
			(first == 100 && second >= 64 && second <= 127) ||
			(first == 169 && second == 254) ||
			(first == 172 && second >= 16 && second <= 31) ||
			(first == 192 && (second == 0 || second == 168)) ||
			(first == 198 && (second == 18 || second == 19)) || first >= 224 {
			return false
		}
	}
	return true
}

func isPlaylist(target *url.URL, headers http.Header) bool {
	if target != nil && strings.HasSuffix(strings.ToLower(target.Path), ".m3u8") {
		return true
	}
	contentType := strings.ToLower(headers.Get("Content-Type"))
	return strings.Contains(contentType, "mpegurl") || strings.Contains(contentType, "vnd.apple.mpegurl")
}

func normalizeDomains(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		domain := strings.ToLower(strings.TrimSpace(value))
		domain = strings.TrimPrefix(domain, "*.")
		domain = strings.TrimPrefix(domain, ".")
		domain = strings.TrimSuffix(domain, ".")
		if domain == "" {
			continue
		}
		if _, exists := seen[domain]; exists {
			continue
		}
		seen[domain] = struct{}{}
		result = append(result, domain)
	}
	return result
}

func copyRequestHeaders(dst, src http.Header) {
	for _, key := range []string{"Accept", "Accept-Language", "Content-Type", "Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
		if value := src.Values(key); len(value) > 0 {
			dst[key] = append([]string(nil), value...)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for _, key := range []string{
		"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges",
		"Content-Disposition", "Last-Modified", "ETag", "Cache-Control", "Expires",
	} {
		if value := src.Values(key); len(value) > 0 {
			dst[key] = append([]string(nil), value...)
		}
	}
}
