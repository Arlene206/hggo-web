package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGatewayDebugLogsCanBeReadAndCleared(t *testing.T) {
	gatewayLogStore.Lock()
	gatewayLogStore.entries = nil
	gatewayLogStore.Unlock()
	appendGatewayLog(gatewayAccessLog{Time: "2026-12-03T12:00:00Z", Method: "GET", Path: "/__proxy", Status: 502, Duration: "35ms", UpstreamHost: "pic.qnlycc.cn", ProxyError: "upstream connection failed"})

	read := httptest.NewRecorder()
	gatewayDebugLogsHandler(read, httptest.NewRequest(http.MethodGet, "/__debug/logs", nil))
	if read.Code != http.StatusOK {
		t.Fatalf("GET returned %d", read.Code)
	}
	var payload struct { Items []gatewayAccessLog `json:"items"` }
	if err := json.Unmarshal(read.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Items) != 1 || payload.Items[0].Status != 502 || payload.Items[0].UpstreamHost != "pic.qnlycc.cn" {
		t.Fatalf("unexpected log payload: %#v", payload.Items)
	}

	clear := httptest.NewRecorder()
	gatewayDebugLogsHandler(clear, httptest.NewRequest(http.MethodDelete, "/__debug/logs", nil))
	if clear.Code != http.StatusNoContent {
		t.Fatalf("DELETE returned %d", clear.Code)
	}
	readAgain := httptest.NewRecorder()
	gatewayDebugLogsHandler(readAgain, httptest.NewRequest(http.MethodGet, "/__debug/logs", nil))
	if err := json.Unmarshal(readAgain.Body.Bytes(), &payload); err != nil || len(payload.Items) != 0 {
		t.Fatalf("logs were not cleared: err=%v payload=%#v", err, payload.Items)
	}
}
