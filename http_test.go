package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const httpTestToken = "test-only-token-for-local-http-transport-12345"

func TestHTTPStreamableSDKRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: "http-test", Version: "1"}, nil)
	var calls atomic.Int32
	add(server, "file_sources", "test discovery", make(chan struct{}, 1), func(context.Context, struct{}) (map[string][]string, error) {
		calls.Add(1)
		return map[string][]string{"app": {"app.log"}}, nil
	})
	host := httptest.NewServer(newHTTPHandler(server, HTTPConfig{Token: httpTestToken}))
	defer host.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "http-test-client", Version: "1"}, nil)
	httpClient := host.Client()
	httpClient.Transport = httpTestBearerTransport{base: httpClient.Transport}
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: host.URL + "/mcp", HTTPClient: httpClient, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "file_sources" {
		t.Fatalf("list tools: %#v, %v", tools, err)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "file_sources", Arguments: map[string]any{}})
	if err != nil || result == nil || result.IsError || calls.Load() != 1 {
		t.Fatalf("call tool: %#v, %v, handler calls=%d", result, err, calls.Load())
	}
	if len(result.Content) == 0 {
		t.Fatal("tool result has no content")
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(content.Text, "app.log") {
		t.Fatalf("unexpected tool response: %#v", result.Content)
	}
}

type httpTestBearerTransport struct{ base http.RoundTripper }

func (t httpTestBearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+httpTestToken)
	request.Header.Set("Origin", request.URL.Scheme+"://"+request.URL.Host)
	return t.base.RoundTrip(request)
}

func TestHTTPRejectsInvalidTokenAndRequestOrigin(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "http-test", Version: "1"}, nil)
	handler := newHTTPHandler(server, HTTPConfig{Token: httpTestToken})
	for _, test := range []struct {
		name, token, host, origin string
	}{
		{name: "missing token", host: "127.0.0.1:18080"},
		{name: "wrong token", token: "wrong", host: "127.0.0.1:18080"},
		{name: "nonloopback host", token: httpTestToken, host: "attacker.example:18080"},
		{name: "cross origin", token: httpTestToken, host: "127.0.0.1:18080", origin: "https://attacker.example"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
			request.Host = test.host
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			if test.token != "" {
				request.Header.Set("Authorization", "Bearer "+test.token)
			}
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusUnauthorized && response.Code != http.StatusForbidden {
				t.Fatalf("request accepted: status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestHTTPConfigRequiresLoopbackAndToken(t *testing.T) {
	got, err := validateHTTPConfig(HTTPConfig{Token: httpTestToken})
	if err != nil || got.Listen != "127.0.0.1:18080" {
		t.Fatalf("default listen: %#v, %v", got, err)
	}
	for _, config := range []HTTPConfig{{Listen: "127.0.0.1:18080"}, {Listen: "0.0.0.0:18080", Token: httpTestToken}, {Listen: ":18080", Token: httpTestToken}, {Listen: "192.0.2.1:18080", Token: httpTestToken}} {
		if _, err := validateHTTPConfig(config); err == nil {
			t.Fatalf("accepted invalid HTTP configuration: listen=%q hasToken=%t", config.Listen, config.Token != "")
		}
	}
}

func TestHTTPHealthIdentityAndBodyLimit(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "http-test", Version: "1"}, nil)
	handler := newHTTPHandler(server, HTTPConfig{Token: httpTestToken})
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/healthz", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated health status: %d", response.Code)
	}
	request.Header.Set("Authorization", "Bearer "+httpTestToken)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var health map[string]string
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &health) != nil || len(health) != 3 || health["service"] != "server-inspector" || health["status"] != "ok" || health["transport"] != "http" {
		t.Fatalf("health identity: status=%d body=%s", response.Code, response.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"padding":"`+strings.Repeat("x", 64*1024)+`"}}`))
	request.Header.Set("Authorization", "Bearer "+httpTestToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestHTTPRunStopsOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: "http-test", Version: "1"}, nil)
	done := make(chan error, 1)
	go func() { done <- runHTTP(ctx, server, HTTPConfig{Listen: "127.0.0.1:0", Token: httpTestToken}) }()
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP server did not stop after context cancellation")
	}
}
