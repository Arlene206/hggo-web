package main

import (
	"embed"
	"encoding/json"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/Arlene206/hggo-web/internal/gateway"
)

// version is set by the release workflow at link time.
var version = "dev"

//go:embed all:web/dist
var webAssets embed.FS

func main() {
	listenDefault := envOr("HGGO_LISTEN", "0.0.0.0:8080")
	listen := flag.String("listen", listenDefault, "HTTP listen address")
	flag.Parse()

	static, err := newStaticHandler(webAssets)
	if err != nil {
		log.Fatalf("prepare embedded web assets: %v", err)
	}

	proxy := gateway.NewFromEnvironment()
	proxy.StartSourceManifestRefresh()
	mux := http.NewServeMux()
	mux.Handle("/__proxy", proxy)
	mux.HandleFunc("/__debug/logs", gatewayDebugLogsHandler)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version})
	})
	mux.Handle("/", static)

	server := &http.Server{
		Addr:              *listen,
		Handler:           requestLogger(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
		// WriteTimeout intentionally remains zero: HLS and MP4 responses are streamed.
	}

	log.Printf("hggo-web %s listening on %s", version, *listen)
	log.Printf("proxy uses the host network routing; configure PassWall transparent routing on N1")
	if strings.EqualFold(envOr("HGGO_DEBUG", "0"), "1") || strings.EqualFold(envOr("HGGO_DEBUG", "0"), "true") {
		log.Printf("DEBUG logging enabled (HGGO_DEBUG=1)")
	}
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("HTTP server: %v", err)
	}
}

func newStaticHandler(assets fs.FS) (http.Handler, error) {
	dist, err := fs.Sub(assets, "web/dist")
	if err != nil {
		return nil, err
	}
	if _, err := fs.Stat(dist, "index.html"); err != nil {
		return nil, err
	}
	files := http.FileServer(http.FS(dist))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if clean == "." || clean == "" {
			clean = "index.html"
		}
		if fs.ValidPath(clean) {
			if info, err := fs.Stat(dist, clean); err == nil && !info.IsDir() {
				if clean == "index.html" {
					w.Header().Set("Cache-Control", "no-cache")
				} else {
					w.Header().Set("Cache-Control", "public, max-age=3600")
				}
				files.ServeHTTP(w, r)
				return
			}
		}

		// Flutter web uses client-side routes; return index.html for unknown paths.
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		index, err := fs.ReadFile(dist, "index.html")
		if err != nil {
			http.Error(w, "embedded web entrypoint is missing", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(index)
	}), nil
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		wrapped := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		// Do not log query strings: proxy URLs can contain temporary CDN signatures.
		duration := time.Since(started).Round(time.Millisecond)
		appendGatewayLog(gatewayAccessLog{Time: time.Now().UTC().Format(time.RFC3339Nano), Method: r.Method, Path: r.URL.Path, Status: wrapped.status, Duration: duration.String(), UpstreamHost: wrapped.Header().Get("X-Hggo-Upstream-Host"), UpstreamStatus: wrapped.Header().Get("X-Hggo-Upstream-Status"), ProxyError: wrapped.Header().Get("X-Hggo-Proxy-Error")})
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, wrapped.status, duration)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
