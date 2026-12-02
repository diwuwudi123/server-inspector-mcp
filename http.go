package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxHTTPRequestBytes = 64 * 1024
const defaultHTTPListen = "127.0.0.1:18080"

type HTTPConfig struct {
	Listen string `json:"listen,omitempty"`
	Token  string `json:"token,omitempty"`
}

// HTTP stays on loopback and requires a configured secret, including for health checks.
func validateHTTPConfig(c HTTPConfig) (HTTPConfig, error) {
	if c.Listen == "" {
		c.Listen = defaultHTTPListen
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return c, fmt.Errorf("http.listen must be a loopback IP and port")
	}
	ip := net.ParseIP(host)
	n, err := strconv.Atoi(port)
	if ip == nil || !ip.IsLoopback() || err != nil || n < 0 || n > 65535 {
		return c, fmt.Errorf("http.listen must be a loopback IP and port")
	}
	if strings.TrimSpace(c.Token) == "" || strings.ContainsAny(c.Token, "\r\n") || strings.HasPrefix(c.Token, "REPLACE_") {
		return c, fmt.Errorf("http.token must contain a configured secret")
	}
	return c, nil
}

// Keep browser origin checks independent of bearer authentication and SSH tunnel port choices.
func allowedHTTPRequest(r *http.Request) bool {
	host := r.Host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "http" || !strings.EqualFold(u.Host, r.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
	}
	return true
}

// The official SDK owns MCP protocol handling; the outer boundary also protects health checks.
func newHTTPHandler(s *mcp.Server, c HTTPConfig) http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxHTTPRequestBytes, PropagateRequestCancellation: true,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"service": "server-inspector", "status": "ok", "transport": "http"})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowedHTTPRequest(r) {
			http.Error(w, "forbidden host or origin", http.StatusForbidden)
			return
		}
		expected := "Bearer " + c.Token
		if c.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(expected)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Stop accepting requests on cancellation, then allow active calls their bounded shutdown interval.
func runHTTP(ctx context.Context, s *mcp.Server, c HTTPConfig) error {
	c, err := validateHTTPConfig(c)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return fmt.Errorf("HTTP listen failed: %w", err)
	}
	server := &http.Server{Handler: newHTTPHandler(s, c), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: maxHTTPRequestBytes}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	select {
	case err := <-stopped:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}
