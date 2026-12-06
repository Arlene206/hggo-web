package gateway

import (
	"context"
	"encoding/json"
	"crypto/aes"
	"crypto/cipher"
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
	"sync"
	"time"
)

const maxPlaylistBytes = 4 << 20
const maxImageBytes = 20 << 20
const maxSourceManifestBytes = 64 << 10
const sourceManifestURL = "https://raw.githubusercontent.com/DearLicy/Dramora/main/assets/data/source_manifest.json"

// Dramora cover protocol: AES-128-CBC with PKCS#7 padding (legacy unpadded payloads tolerated).
const imageCipherKey = "f5d965df75336270"
const imageCipherIV = "97b60394abc2fbe1"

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
	"eanfog.cn",
	"zdmhyg.cn",
	"tuafjz.cn",
	"api.github.com",
	"cdn.jsdelivr.net",
	"raw.githubusercontent.com",
}

type Proxy struct {
	allowedDomainsMu sync.RWMutex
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
	var proxy *Proxy
	if raw == "" {
		proxy = New(nil)
	} else {
		// Custom domains extend the built-in Dramora source/CDN allow-list.
		domains := append([]string(nil), defaultAllowedDomains...)
		domains = append(domains, strings.Split(raw, ",")...)
		proxy = New(domains)
	}
	return proxy
}

// StartSourceManifestRefresh starts background refreshes of the trusted source list.
func (p *Proxy) StartSourceManifestRefresh() {
	go p.refreshSourceManifestLoop()
}

// refreshSourceManifestLoop keeps newly published official API sources usable
// without rebuilding the gateway. The manifest URL is fixed to the upstream
// repository; only HTTPS origin hosts are admitted, and dialPublic still
// rejects private/reserved DNS results.
func (p *Proxy) refreshSourceManifestLoop() {
	p.refreshSourceManifest()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		p.refreshSourceManifest()
	}
}

func (p *Proxy) refreshSourceManifest() {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceManifestURL, nil)
	if err != nil {
		log.Printf("source manifest: create request failed: %v", err)
		return
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "hggo-web")
	client := &http.Client{Timeout: 12 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		log.Printf("source manifest: fetch failed: %v", err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		log.Printf("source manifest: upstream returned HTTP %d", response.StatusCode)
		return
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxSourceManifestBytes+1))
	if err != nil || len(body) > maxSourceManifestBytes {
		log.Printf("source manifest: response invalid or too large")
		return
	}
	var manifest struct {
		Version int      `json:"version"`
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil || manifest.Version <= 0 || len(manifest.Sources) == 0 || len(manifest.Sources) > 64 {
		log.Printf("source manifest: invalid manifest")
		return
	}
	var discovered []string
	for _, raw := range manifest.Sources {
		target, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || target == nil || target.Scheme != "https" || target.Hostname() == "" ||
			target.User != nil || target.RawQuery != "" || target.Fragment != "" ||
			(target.Path != "" && target.Path != "/") || target.Port() != "" && target.Port() != "443" {
			continue
		}
		host := strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")
		if net.ParseIP(host) != nil || strings.Contains(host, "..") || strings.ContainsAny(host, " /\\\\") {
			continue
		}
		discovered = append(discovered, host)
	}
	if len(discovered) == 0 {
		log.Printf("source manifest: no valid source hosts")
		return
	}
	p.allowedDomainsMu.Lock()
	p.allowedDomains = normalizeDomains(append(p.allowedDomains, discovered...))
	count := len(p.allowedDomains)
	p.allowedDomainsMu.Unlock()
	log.Printf("source manifest: loaded version=%d sources=%d allowed_domains=%d", manifest.Version, len(discovered), count)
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


	if r.Method == http.MethodGet && isEncryptedImageTarget(target) {
		imageStarted := time.Now()
		upstreamType := response.Header.Get("Content-Type")
		w.Header().Set("X-Hggo-Image-Upstream-Status", strconv.Itoa(response.StatusCode))
		w.Header().Set("X-Hggo-Image-Upstream-Type", upstreamType)

		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			copyResponseHeaders(w.Header(), response.Header)
			w.Header().Set("X-Hggo-Image-Decode", "skipped")
			w.Header().Set("X-Hggo-Proxy-Error", fmt.Sprintf("upstream image HTTP %d", response.StatusCode))
			logImageResult(target, response.StatusCode, upstreamType, int(response.ContentLength), "upstream_http_error", imageStarted)
			w.WriteHeader(response.StatusCode)
			_, _ = io.Copy(w, response.Body)
			return
		}

		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxImageBytes+1))
		if readErr != nil {
			w.Header().Set("X-Hggo-Proxy-Error", "unable to read image response")
			w.Header().Set("X-Hggo-Image-Decode", "failed")
			logImageResult(target, response.StatusCode, upstreamType, 0, "read_failed", imageStarted)
			http.Error(w, "unable to read upstream image", http.StatusBadGateway)
			return
		}
		w.Header().Set("X-Hggo-Image-Upstream-Bytes", strconv.Itoa(len(body)))
		if len(body) > maxImageBytes {
			w.Header().Set("X-Hggo-Proxy-Error", "image exceeds size limit")
			w.Header().Set("X-Hggo-Image-Decode", "failed")
			logImageResult(target, response.StatusCode, upstreamType, len(body), "image_too_large", imageStarted)
			http.Error(w, "upstream image exceeds the size limit", http.StatusBadGateway)
			return
		}
		imageBody, imageType, transformed, decodeErr := prepareImageBody(target, body)
		if decodeErr != nil {
			w.Header().Set("X-Hggo-Proxy-Error", "image decrypt failed: "+decodeErr.Error())
			w.Header().Set("X-Hggo-Image-Decode", "failed")
			logImageResult(target, response.StatusCode, upstreamType, len(body), "decode_failed: "+decodeErr.Error(), imageStarted)
			http.Error(w, "upstream image decrypt failed: "+decodeErr.Error(), http.StatusBadGateway)
			return
		}
		copyResponseHeaders(w.Header(), response.Header)
		normalizeImageResponseHeaders(w.Header(), effectiveResponseURL(response, target))
		w.Header().Set("Content-Type", imageType)
		w.Header().Set("Content-Length", strconv.Itoa(len(imageBody)))
		w.Header().Del("Content-Range")
		w.Header().Del("Accept-Ranges")
		w.Header().Set("X-Hggo-Image-Decode", map[bool]string{true: "aes-128-cbc", false: "plain"}[transformed])
		w.Header().Set("X-Hggo-Image-Format", imageType)
		if transformed {
			w.Header().Set("X-Hggo-Image-Transformed", "aes-128-cbc")
		}
		// Return the decoded complete image to the browser.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(imageBody)
		logImageResult(target, response.StatusCode, upstreamType, len(body), w.Header().Get("X-Hggo-Image-Decode"), imageStarted)
		return
	}

	if r.Method == http.MethodHead && isEncryptedImageTarget(target) {
		w.Header().Set("X-Hggo-Image-Upstream-Status", strconv.Itoa(response.StatusCode))
		w.Header().Set("X-Hggo-Image-Upstream-Type", response.Header.Get("Content-Type"))
	}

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
		delay := retryDelay(response, attempt)
		if response != nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			response = nil
		}
		timer := time.NewTimer(delay)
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
	return status == http.StatusTooManyRequests ||
		status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

// retryDelay honors Retry-After for rate-limited CDN responses, with a bounded
// wait so a broken or hostile header cannot stall the gateway for a long time.
func retryDelay(response *http.Response, attempt int) time.Duration {
	fallback := time.Duration(150*(attempt+1)) * time.Millisecond
	if response == nil || response.StatusCode != http.StatusTooManyRequests {
		return fallback
	}

	retryAfter := strings.TrimSpace(response.Header.Get("Retry-After"))
	if seconds, err := strconv.Atoi(retryAfter); err == nil {
		delay := time.Duration(seconds) * time.Second
		if delay < 200*time.Millisecond {
			delay = 200 * time.Millisecond
		}
		if delay > 3*time.Second {
			delay = 3 * time.Second
		}
		return delay
	}
	if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay := time.Until(retryAt)
		if delay < 200*time.Millisecond {
			delay = 200 * time.Millisecond
		}
		if delay > 3*time.Second {
			delay = 3 * time.Second
		}
		return delay
	}
	if fallback < 500*time.Millisecond {
		return 500 * time.Millisecond
	}
	return fallback
}

// logImageResult deliberately omits the query string because image URLs may
// contain short-lived auth_key signatures.
func logImageResult(target *url.URL, status int, contentType string, size int, outcome string, started time.Time) {
	if target == nil {
		return
	}
	log.Printf("image proxy host=%q path=%q upstream_status=%d upstream_type=%q upstream_bytes=%d outcome=%q elapsed_ms=%d",
		target.Hostname(), target.EscapedPath(), status, contentType, size, outcome, time.Since(started).Milliseconds())
}


func isEncryptedImageTarget(target *url.URL) bool {
	if target == nil || !strings.HasPrefix(strings.ToLower(target.Hostname()), "pic.") {
		return false
	}
	return isImageExtension(strings.ToLower(path.Ext(target.Path)))
}

// prepareImageBody handles the source's AES-CBC/no-padding cover protocol.
// Plain image payloads are accepted too, to remain compatible with CDN changes.
func prepareImageBody(target *url.URL, body []byte) ([]byte, string, bool, error) {
	if !isEncryptedImageTarget(target) {
		return body, "", false, fmt.Errorf("not an encrypted image URL")
	}
	if contentType := detectImageContentType(body); contentType != "" {
		return body, contentType, false, nil
	}
	if len(body) == 0 || len(body)%aes.BlockSize != 0 {
		return nil, "", false, fmt.Errorf("encrypted image length %d is not a non-zero AES block multiple", len(body))
	}
	block, err := aes.NewCipher([]byte(imageCipherKey))
	if err != nil {
		return nil, "", false, fmt.Errorf("initialize AES-128: %w", err)
	}
	plain := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, []byte(imageCipherIV)).CryptBlocks(plain, body)
	plain = removePKCS7Padding(plain)
	contentType := detectImageContentType(plain)
	if contentType == "" {
		return nil, "", false, fmt.Errorf("decrypted payload has no recognized image signature")
	}
	plain = trimJPEGEndMarker(plain)
	return plain, contentType, true, nil
}

// removePKCS7Padding mirrors Dramora's current native and Web cover decoders.
// Older source responses without valid PKCS#7 padding remain byte-for-byte intact.
func removePKCS7Padding(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	padding := int(data[len(data)-1])
	if padding < 1 || padding > aes.BlockSize || padding > len(data) {
		return data
	}
	for _, value := range data[len(data)-padding:] {
		if int(value) != padding {
			return data
		}
	}
	return data[:len(data)-padding]
}

// trimJPEGEndMarker removes bytes after the final JPEG EOI marker, matching
// Dramora's decoder and avoiding padding/trailing garbage in browser images.
func trimJPEGEndMarker(data []byte) []byte {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return data
	}
	for i := len(data) - 2; i >= 2; i-- {
		if data[i] == 0xff && data[i+1] == 0xd9 {
			return data[:i+2]
		}
	}
	return data
}

func detectImageContentType(data []byte) string {
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(data) >= 2 && string(data[:2]) == "BM" {
		return "image/bmp"
	}
	if len(data) >= 4 && string(data[:4]) == "\x00\x00\x01\x00" {
		return "image/x-icon"
	}
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		brand := string(data[8:12])
		if brand == "avif" || brand == "avis" {
			return "image/avif"
		}
	}
	if len(data) > 4 {
		prefix := strings.TrimSpace(strings.ToLower(string(data[:min(len(data), 256)])))
		if strings.HasPrefix(prefix, "<svg") || strings.HasPrefix(prefix, "<?xml") {
			return "image/svg+xml"
		}
	}
	return ""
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
	p.allowedDomainsMu.RLock()
	defer p.allowedDomainsMu.RUnlock()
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
