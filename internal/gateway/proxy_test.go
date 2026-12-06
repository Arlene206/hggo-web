package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAllowedHostRequiresDomainBoundary(t *testing.T) {
	proxy := New(nil)
	for _, host := range []string{
		"huangguoai.com",
		"api.huangguoai.com",
		"media.example.cloudfront.net",
		"pic.qnlycc.cn",
		"yd-lphu-hls.tjyyjk.cn",
	} {
		if !proxy.allowedHost(host) {
			t.Errorf("expected %q to be allowed", host)
		}
	}
	for _, host := range []string{
		"nothuangguoai.com",
		"huangguoai.com.attacker.test",
		"localhost",
		"127.0.0.1",
		"attacker.test",
		"tjyyjk.cn.attacker.test",
		"nottjyyjk.cn",
	} {
		if proxy.allowedHost(host) {
			t.Errorf("did not expect %q to be allowed", host)
		}
	}
}

func TestValidateTargetRejectsUnsafeSchemesAndPorts(t *testing.T) {
	proxy := New(nil)
	cases := []string{
		"file:///etc/passwd",
		"http://huangguoai.com:8080/api/home",
		"https://user:pass@huangguoai.com/api/home",
		"http://127.0.0.1/api/home",
	}
	for _, raw := range cases {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := proxy.validateTarget(context.Background(), target); err == nil {
			t.Errorf("expected %q to be rejected", raw)
		}
	}
}

func TestRewritePlaylistRewritesSegmentsAndKeyURI(t *testing.T) {
	proxy := New(nil)
	base, _ := url.Parse("https://api.huangguoai.com/hls/season/index.m3u8?token=abc")
	request := httptest.NewRequest("GET", "http://n1.lan/__proxy", nil)
	playlist := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"../keys/1.key?x=1\"\n#EXTINF:4.0,\nsegments/001.ts?sig=two\n"

	result, err := proxy.rewritePlaylist(request, base, []byte(playlist))
	if err != nil {
		t.Fatal(err)
	}
	text := string(result)
	for _, expected := range []string{
		"/__proxy?url=https%3A%2F%2Fapi.huangguoai.com%2Fhls%2Fkeys%2F1.key%3Fx%3D1",
		"/__proxy?url=https%3A%2F%2Fapi.huangguoai.com%2Fhls%2Fseason%2Fsegments%2F001.ts%3Fsig%3Dtwo",
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("rewritten playlist does not contain %q:\n%s", expected, text)
		}
	}
}

func TestRewritePlaylistRejectsUnapprovedMediaHost(t *testing.T) {
	proxy := New(nil)
	base, _ := url.Parse("https://api.huangguoai.com/hls/index.m3u8")
	request := httptest.NewRequest("GET", "http://n1.lan/__proxy", nil)
	_, err := proxy.rewritePlaylist(request, base, []byte("#EXTM3U\nhttps://attacker.test/video.ts\n"))
	if err == nil {
		t.Fatal("expected an unapproved media host to be rejected")
	}
}

func TestNormalizeDomainsDeduplicatesAndSupportsWildcards(t *testing.T) {
	got := normalizeDomains([]string{"*.Example.COM", ".example.com", "MEDIA.TEST"})
	if len(got) != 2 || got[0] != "example.com" || got[1] != "media.test" {
		t.Fatalf("unexpected normalized domains: %#v", got)
	}
}

func TestDebugModeIsExplicitlyOptIn(t *testing.T) {
	originalGetenv := getenv
	t.Cleanup(func() { getenv = originalGetenv })

	cases := []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "0", want: false},
		{value: "false", want: false},
		{value: "1", want: true},
		{value: "true", want: true},
		{value: "TRUE", want: true},
	}
	for _, tc := range cases {
		getenv = func(key string) string {
			if key == "HGGO_DEBUG" {
				return tc.value
			}
			return ""
		}
		if got := NewFromEnvironment().debug; got != tc.want {
			t.Errorf("HGGO_DEBUG=%q: got %v, want %v", tc.value, got, tc.want)
		}
	}
}


func TestImageRequestsDoNotForwardRangeHeaders(t *testing.T) {
	imageURL, err := url.Parse("https://pic.qnlycc.cn/upload/poster.jpg?auth_key=abc")
	if err != nil {
		t.Fatal(err)
	}
	headers := make(http.Header)
	headers.Set("Range", "bytes=0-2047")
	headers.Set("If-Range", "etag-value")
	normalizeImageRequestHeaders(headers, imageURL)
	if headers.Get("Range") != "" || headers.Get("If-Range") != "" {
		t.Fatalf("image request retained partial range headers: %#v", headers)
	}

	mediaURL, _ := url.Parse("https://tp4.qnlycc.cn/video/segment.ts")
	mediaHeaders := make(http.Header)
	mediaHeaders.Set("Range", "bytes=0-2047")
	normalizeImageRequestHeaders(mediaHeaders, mediaURL)
	if mediaHeaders.Get("Range") != "bytes=0-2047" {
		t.Fatal("video segment range request must be preserved")
	}
}

func TestRetryableUpstreamStatus(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		if !retryableUpstreamStatus(status) {
			t.Errorf("expected status %d to be retryable", status)
		}
	}
	for _, status := range []int{http.StatusOK, http.StatusPartialContent, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		if retryableUpstreamStatus(status) {
			t.Errorf("did not expect status %d to be retryable", status)
		}
	}
}


func TestRetryDelayHonorsRetryAfterForRateLimitedResponses(t *testing.T) {
	response := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     make(http.Header),
	}
	response.Header.Set("Retry-After", "2")
	if got := retryDelay(response, 0); got != 2*time.Second {
		t.Fatalf("retry delay = %v, want 2s", got)
	}

	response.Header.Set("Retry-After", "99")
	if got := retryDelay(response, 0); got != 3*time.Second {
		t.Fatalf("retry delay = %v, want capped 3s", got)
	}

	response.Header.Set("Retry-After", "invalid")
	if got := retryDelay(response, 0); got < 500*time.Millisecond {
		t.Fatalf("retry delay = %v, want at least 500ms fallback", got)
	}
}

func TestPrepareImageBodyDecryptsAES128CBCWithoutPadding(t *testing.T) {
	target, err := url.Parse("https://pic.qnlycc.cn/upload/poster.jpg?auth_key=example")
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, 32)
	copy(plain, []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46})
	copy(plain[24:], []byte{0xff, 0xd9})
	block, err := aes.NewCipher([]byte(imageCipherKey))
	if err != nil {
		t.Fatal(err)
	}
	encrypted := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, []byte(imageCipherIV)).CryptBlocks(encrypted, plain)

	decoded, contentType, transformed, err := prepareImageBody(target, encrypted)
	if err != nil {
		t.Fatal(err)
	}
	if !transformed {
		t.Fatal("expected encrypted image to be transformed")
	}
	if contentType != "image/jpeg" {
		t.Fatalf("content type = %q, want image/jpeg", contentType)
	}
	if !bytes.Equal(decoded, plain[:26]) {
		t.Fatalf("decrypted image does not match JPEG payload: got %v, want %v", decoded, plain[:26])
	}
}

func TestPrepareImageBodyDecryptsDramoraPKCS7Cover(t *testing.T) {
	target, err := url.Parse("https://pic.qnlycc.cn/upload/poster.jpg?auth_key=example")
	if err != nil {
		t.Fatal(err)
	}
	// A minimal JPEG-like payload followed by PKCS#7 padding to one AES block.
	want := []byte{0xff, 0xd8, 0xff, 0xd9}
	plain := append([]byte(nil), want...)
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	for i := 0; i < padding; i++ {
		plain = append(plain, byte(padding))
	}
	block, err := aes.NewCipher([]byte(imageCipherKey))
	if err != nil {
		t.Fatal(err)
	}
	encrypted := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, []byte(imageCipherIV)).CryptBlocks(encrypted, plain)

	decoded, contentType, transformed, err := prepareImageBody(target, encrypted)
	if err != nil {
		t.Fatal(err)
	}
	if !transformed || contentType != "image/jpeg" {
		t.Fatalf("unexpected decode result: transformed=%v type=%q", transformed, contentType)
	}
	if !bytes.Equal(decoded, want) {
		t.Fatalf("decoded bytes = %v, want %v", decoded, want)
	}
}

func TestPrepareImageBodyKeepsAlreadyDecodedImage(t *testing.T) {
	target, _ := url.Parse("https://pic.qnlycc.cn/upload/poster.png")
	plain := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	decoded, contentType, transformed, err := prepareImageBody(target, plain)
	if err != nil {
		t.Fatal(err)
	}
	if transformed {
		t.Fatal("plain image must not be decrypted")
	}
	if contentType != "image/png" || !bytes.Equal(decoded, plain) {
		t.Fatalf("unexpected image result: type=%q bytes=%v", contentType, decoded)
	}
}

func TestPrepareImageBodyRejectsInvalidCiphertext(t *testing.T) {
	target, _ := url.Parse("https://pic.qnlycc.cn/upload/poster.jpg")
	if _, _, _, err := prepareImageBody(target, []byte("too short")); err == nil {
		t.Fatal("expected invalid AES block length to fail")
	}
	if _, _, _, err := prepareImageBody(target, make([]byte, aes.BlockSize)); err == nil {
		t.Fatal("expected non-image decrypted bytes to fail")
	}
}

func TestEncryptedImageTargetRequiresPicHostAndImageExtension(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://pic.qnlycc.cn/poster.jpg", true},
		{"https://pic.drleao.cn/poster.png", true},
		{"https://tp4.qnlycc.cn/segment.ts", false},
		{"https://pic.qnlycc.cn/segment.ts", false},
		{"https://attacker.test/poster.jpg", false},
	}
	for _, tc := range cases {
		target, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := isEncryptedImageTarget(target); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.raw, got, tc.want)
		}
	}
}
