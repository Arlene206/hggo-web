package main

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

const maxGatewayLogEntries = 200

type gatewayAccessLog struct {
	Time           string `json:"time"`
	Method         string `json:"method"`
	Path           string `json:"path"`
	Status         int    `json:"status"`
	Duration       string `json:"duration"`
	UpstreamHost   string `json:"upstreamHost,omitempty"`
	UpstreamStatus string `json:"upstreamStatus,omitempty"`
	ProxyError     string `json:"proxyError,omitempty"`
}

var gatewayLogStore = struct {
	sync.Mutex
	entries []gatewayAccessLog
}{}

func appendGatewayLog(entry gatewayAccessLog) {
	gatewayLogStore.Lock()
	defer gatewayLogStore.Unlock()
	gatewayLogStore.entries = append(gatewayLogStore.entries, entry)
	if len(gatewayLogStore.entries) > maxGatewayLogEntries {
		gatewayLogStore.entries = append([]gatewayAccessLog(nil), gatewayLogStore.entries[len(gatewayLogStore.entries)-maxGatewayLogEntries:]...)
	}
}

func gatewayDebugLogsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	switch r.Method {
	case http.MethodGet:
		gatewayLogStore.Lock()
		entries := append([]gatewayAccessLog(nil), gatewayLogStore.entries...)
		gatewayLogStore.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": entries})
	case http.MethodDelete:
		gatewayLogStore.Lock()
		gatewayLogStore.entries = nil
		gatewayLogStore.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
