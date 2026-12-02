package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const clientTestToken = "local-client-test-token-never-print-this"

func TestClientDBPreviewAndSummary(t *testing.T) {
	rows := make([]map[string]any, 8)
	for i := range rows {
		rows[i] = map[string]any{"id": i, "plan": "pro", "status": "active"}
	}
	srv, _, calls := clientTestServer(t, clientTestResult(t, rows), false)
	args := clientTestArgs(srv, "db", "--database", "example_db", "--table", "subscription", "--columns", "id,plan,status", "--limit", "8")
	preview := clientTestRun(t, args)
	if preview["row_count"] != float64(8) || preview["limit_reached"] != true || preview["count_exact"] != false || preview["count_scope"] != "query" || len(preview["preview"].([]any)) > 5 {
		t.Fatalf("preview must report bounded query coverage: %#v", preview)
	}
	arguments := <-calls
	if arguments["database"] != "example_db" || arguments["table"] != "subscription" || arguments["limit"] != float64(8) || !reflect.DeepEqual(arguments["columns"], []any{"id", "plan", "status"}) {
		t.Fatalf("MCP query arguments: %#v", arguments)
	}
	summary := clientTestRun(t, append(args, "--summary", "--group-by", "plan,status", "--filter", "plan=pro", "--filter", "status=active"))
	if summary["count_exact"] != false || summary["limit_reached"] != true || summary["count_scope"] != "query" || summary["preview"] != nil {
		t.Fatalf("summary must not claim an exact whole-table count: %#v", summary)
	}
	groups, ok := summary["groups"].([]any)
	if !ok || len(groups) != 1 || groups[0].(map[string]any)["count"] != float64(8) {
		t.Fatalf("group summary: %#v", summary)
	}
	arguments = <-calls
	if !reflect.DeepEqual(arguments["filters"], []any{map[string]any{"column": "plan", "value": "pro"}, map[string]any{"column": "status", "value": "active"}}) {
		t.Fatalf("repeated equality filters: %#v", arguments)
	}
}

func TestClientBoundsLargeFieldsAndHighCardinality(t *testing.T) {
	largeField, _, _ := clientTestServer(t, clientTestResult(t, []map[string]any{{"id": 1, "plan": strings.Repeat("界", 4000)}}), false)
	preview := clientTestRun(t, clientTestArgs(largeField, "db", "--database", "example_db", "--table", "subscription", "--columns", "id,plan"))
	if preview["output_truncated"] != true {
		t.Fatalf("large field lacks omission metadata: %#v", preview)
	}
	rows := make([]map[string]any, 200)
	for i := range rows {
		rows[i] = map[string]any{"id": i, "plan": fmt.Sprintf("plan-%d-", i) + strings.Repeat("界", 50), "status": "active"}
	}
	srv, _, _ := clientTestServer(t, clientTestResult(t, rows), false)
	args := clientTestArgs(srv, "db", "--database", "example_db", "--table", "subscription", "--columns", "id,plan,status", "--limit", "200")
	for _, flags := range [][]string{nil, {"--summary", "--group-by", "plan,status"}} {
		got := clientTestRun(t, append(append([]string(nil), args...), flags...))
		if got["output_truncated"] != true || got["omitted_items"] == nil {
			t.Fatalf("large output lacks omission metadata: %#v", got)
		}
		if len(flags) != 0 && got["omitted_items"].(float64) <= 0 {
			t.Fatalf("high-cardinality summary must report omitted groups: %#v", got)
		}
	}
}

func TestClientErrorsDoNotBecomeEmptySuccess(t *testing.T) {
	for name, result := range map[string]*mcp.CallToolResult{
		"JSON-RPC failure": nil,
		"tool failure":     {IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "database unavailable"}}},
		"invalid JSON":     {Content: []mcp.Content{&mcp.TextContent{Text: "not JSON"}}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, requests, _ := clientTestServer(t, result, false)
			args := clientTestArgs(srv, "db", "--database", "example_db", "--table", "subscription", "--columns", "id")
			var out bytes.Buffer
			if err := run(context.Background(), args, &out); err == nil || out.Len() != 0 {
				t.Fatalf("failure became success: err=%v output=%s", err, &out)
			}
			before := requests.Load()
			out.Reset()
			if err := run(context.Background(), append(args, "--sql", "SELECT 1"), &out); err == nil || requests.Load() != before || out.Len() != 0 {
				t.Fatalf("invalid local flag reached server or produced success: err=%v requests=%d/%d output=%s", err, before, requests.Load(), &out)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		srv, _, _ := clientTestServer(t, clientTestResult(t, []any{}), true)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		var out bytes.Buffer
		if err := run(ctx, clientTestArgs(srv, "db", "--database", "example_db", "--table", "subscription", "--columns", "id"), &out); err == nil || out.Len() != 0 {
			t.Fatalf("timeout became success: err=%v output=%s", err, &out)
		}
	})
}

func TestClientLogErrorDiagnostics(t *testing.T) {
	for _, message := range []string{"source is ambiguous; specify project", "project not allowed", "root unavailable", "root unavailable: permission denied", "file unavailable: not found", "directory unavailable: not a directory", "file unavailable: permission denied; token=secret-value"} {
		t.Run(message, func(t *testing.T) {
			srv, _, _ := clientTestServer(t, &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}, false)
			var out bytes.Buffer
			err := run(context.Background(), clientTestArgs(srv, "file", "--source", "app", "--file", "app.log", "--match", "x"), &out)
			if err == nil || out.Len() != 0 {
				t.Fatalf("tool failure became success: %v", err)
			}
			if strings.Contains(message, "secret-value") {
				if strings.Contains(err.Error(), "secret-value") {
					t.Fatal("arbitrary backend diagnostic leaked")
				}
			} else if !strings.Contains(err.Error(), message) {
				t.Fatalf("safe cause discarded: %v", err)
			}
		})
	}
}

func TestClientOutputFileIsCompletePrivateAndExclusive(t *testing.T) {
	marker := "unique-payload-marker"
	rows := []map[string]any{{"id": 1, "message": marker + strings.Repeat("x", 12000)}}
	srv, _, _ := clientTestServer(t, clientTestResult(t, rows), false)
	args := clientTestArgs(srv, "db", "--database", "example_db", "--table", "subscription", "--columns", "id,message")
	path := filepath.Join(t.TempDir(), "result.json")
	got := clientTestRun(t, append(args, "--output", path))
	if got["output"] != path || got["preview"] != nil || got["data"] != nil {
		t.Fatalf("file output should leave only a concise receipt: %#v", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Tool string           `json:"tool"`
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(data, &saved); err != nil || saved.Tool != "table_query" || len(saved.Data) != 1 || !reflect.DeepEqual(saved.Data[0]["message"], rows[0]["message"]) {
		t.Fatalf("saved data is incomplete: %v, %s", err, data)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private file permissions: %v, %v", info, err)
	}
	for _, target := range []string{path, filepath.Join(filepath.Dir(path), "link.json")} {
		if target != path {
			if err := os.Symlink(path, target); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := run(context.Background(), append(args, "--output", target), &out); err == nil || out.Len() != 0 {
			t.Fatalf("existing file/symlink accepted: %s err=%v output=%s", target, err, &out)
		}
		unchanged, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, unchanged) {
			t.Fatal("existing output was modified", err)
		}
	}
	var full bytes.Buffer
	if err := run(context.Background(), append(args, "--full"), &full); err != nil || !json.Valid(full.Bytes()) || bytes.Count(full.Bytes(), []byte(marker)) != 1 || full.Len() > 64*1024 {
		t.Fatalf("full mode must emit one decoded payload: bytes=%d err=%v", full.Len(), err)
	}
}

func TestClientLogSummaryPreservesCoverage(t *testing.T) {
	payload := map[string]any{"mode": "match", "lines": []string{"MATCH first", "MATCH second"}, "start_offset": 4096, "end_offset": 9000, "truncated": true}
	srv, _, calls := clientTestServer(t, clientTestResult(t, payload), false)
	got := clientTestRun(t, clientTestArgs(srv, "file", "--source", "app", "--file", "sub/app.log", "--match", "MATCH", "--max-lines", "2", "--summary"))
	if got["line_count"] != float64(2) || got["start_offset"] != float64(4096) || got["end_offset"] != float64(9000) || got["truncated"] != true || got["preview"] != nil {
		t.Fatalf("log summary lost scan coverage: %#v", got)
	}
	args := <-calls
	if args["source"] != "app" || args["file"] != "sub/app.log" || args["match"] != "MATCH" {
		t.Fatalf("log arguments: %#v", args)
	}
}

func TestClientLargeIntegersSurviveHTTPAndRemainDistinct(t *testing.T) {
	rows := []map[string]any{{"id": int64(9007199254740992)}, {"id": int64(9007199254740993)}}
	srv, _, _ := clientTestServer(t, clientTestResult(t, rows), false)
	args := clientTestArgs(srv, "db", "--database", "example_db", "--table", "subscription", "--columns", "id", "--limit", "2")
	var full bytes.Buffer
	if err := run(context.Background(), append(args, "--full"), &full); err != nil {
		t.Fatal(err)
	}
	assertIDs := func(data []byte) {
		t.Helper()
		var saved struct {
			Data []struct {
				ID json.Number `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(data, &saved); err != nil || len(saved.Data) != 2 || saved.Data[0].ID.String() != "9007199254740992" || saved.Data[1].ID.String() != "9007199254740993" {
			t.Fatalf("large integer IDs changed: %s, %v", data, err)
		}
	}
	assertIDs(full.Bytes())
	path := filepath.Join(t.TempDir(), "large-ids.json")
	clientTestRun(t, append(args, "--output", path))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(data)
	summary := clientTestRun(t, append(args, "--summary", "--group-by", "id"))
	groups, ok := summary["groups"].([]any)
	if !ok || len(groups) != 2 {
		t.Fatalf("adjacent large integer IDs were merged: %#v", summary)
	}
	for _, group := range groups {
		if group.(map[string]any)["count"] != float64(1) {
			t.Fatalf("incorrect adjacent-ID group count: %#v", groups)
		}
	}
}

func TestClientHelpNeedsNoConnectionOrProfile(t *testing.T) {
	missingProfile := filepath.Join(t.TempDir(), "missing-profile.json")
	for _, args := range [][]string{{"--help", "--profile", missingProfile}, {"db", "--help", "--profile", missingProfile}} {
		var out bytes.Buffer
		if err := run(context.Background(), args, &out); err != nil {
			t.Fatalf("offline help failed: args=%v err=%v", args, err)
		}
		if out.Len() == 0 || out.Len() > 8192 {
			t.Fatalf("help should be concise: %d bytes", out.Len())
		}
		for _, text := range []string{"db", "file", "--url", "--profile", "--token-env"} {
			if !strings.Contains(out.String(), text) {
				t.Fatalf("help missing %q: %s", text, &out)
			}
		}
	}
}

func clientTestArgs(srv *httptest.Server, command string, args ...string) []string {
	return append(append([]string{command}, args...), "--url", srv.URL+"/mcp", "--token-env", "TEST_TOKEN")
}

func clientTestRun(t *testing.T, args []string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := run(ctx, args, &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() > 8192 || !json.Valid(out.Bytes()) || strings.Contains(out.String(), clientTestToken) {
		t.Fatalf("output must be bounded JSON without credentials: bytes=%d output=%s", out.Len(), &out)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got["ok"] != true {
		t.Fatalf("successful JSON output: %#v, %v", got, err)
	}
	return got
}

func clientTestResult(t *testing.T, payload any) *mcp.CallToolResult {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return &mcp.CallToolResult{StructuredContent: payload, Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}
}

func clientTestServer(t *testing.T, result *mcp.CallToolResult, wait bool) (*httptest.Server, *atomic.Int32, <-chan map[string]any) {
	t.Helper()
	t.Setenv("TEST_TOKEN", clientTestToken)
	server := mcp.NewServer(&mcp.Implementation{Name: "script-test", Version: "1"}, nil)
	calls := make(chan map[string]any, 20)
	for _, name := range []string{"table_query", "file_read", "table_schema", "file_sources"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object", "additionalProperties": true}}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			if err := json.Unmarshal(request.Params.Arguments, &args); err != nil {
				return nil, err
			}
			calls <- args
			if wait {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if result == nil {
				return nil, fmt.Errorf("synthetic RPC failure")
			}
			return result, nil
		})
	}
	var requests atomic.Int32
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("Authorization") != "Bearer "+clientTestToken {
			http.Error(w, "bad bearer token", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, request)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests, calls
}

func TestClientProjectLogDiscoveryKeepsDescriptions(t *testing.T) {
	payload := map[string]any{"alpha/api": map[string]any{"project": "alpha", "source": "api", "project_description": "Customer API project", "description": "HTTP request and error logs", "root": "/srv/alpha/logs", "files": []string{"app.log"}, "directories": []string{}, "all_files": true, "truncated": false}}
	srv, _, calls := clientTestServer(t, clientTestResult(t, payload), false)
	got := clientTestRun(t, clientTestArgs(srv, "sources", "--project", "alpha"))
	args := <-calls
	if args["project"] != "alpha" {
		t.Fatalf("project not passed: %#v", args)
	}
	preview := got["preview"].(map[string]any)["alpha/api"].(map[string]any)
	for _, key := range []string{"project", "source", "project_description", "description", "root"} {
		if preview[key] != payload["alpha/api"].(map[string]any)[key] {
			t.Fatalf("missing discovery %s: %#v", key, got)
		}
	}
	if !reflect.DeepEqual(preview["files"], []any{"app.log"}) {
		t.Fatalf("missing associated file list: %#v", got)
	}
}

func TestClientProjectLogQuery(t *testing.T) {
	srv, _, calls := clientTestServer(t, clientTestResult(t, map[string]any{"mode": "match", "lines": []string{"MATCH"}, "start_offset": 0, "end_offset": 6, "truncated": false}), false)
	got := clientTestRun(t, clientTestArgs(srv, "file", "--project", "alpha", "--source", "api", "--file", "app.log", "--match", "MATCH", "--summary"))
	args := <-calls
	if args["project"] != "alpha" || args["source"] != "api" || got["project"] != "alpha" || got["source"] != "api" {
		t.Fatalf("project/source lost: args=%#v result=%#v", args, got)
	}
	var out bytes.Buffer
	if err := run(context.Background(), clientTestArgs(srv, "schema", "--project", "alpha"), &out); err == nil || out.Len() != 0 {
		t.Fatal("project silently ignored for non-log tool")
	}
}

func TestClientFilePagesExposeResumablePreviewAndFullData(t *testing.T) {
	for _, encoding := range []string{"utf-8", "base64"} {
		t.Run(encoding, func(t *testing.T) {
			raw := []byte(strings.Repeat("中文🙂 setting=value\n", 80))
			content := string(raw)
			if encoding == "base64" {
				content = base64.StdEncoding.EncodeToString(raw)
			}
			payload := map[string]any{"mode": "read", "encoding": encoding, "content": content, "offset": 10, "next_offset": 10 + len(raw), "bytes_read": len(raw), "size": 20000, "eof": false}
			srv, _, calls := clientTestServer(t, clientTestResult(t, payload), false)
			args := clientTestArgs(srv, "file", "--source", "settings", "--file", "app.conf", "--offset", "10", "--limit", "8192", "--encoding", encoding)
			got := clientTestRun(t, args)
			if got["output_truncated"] != true || got["next_offset"] != float64(10+len(raw)) || got["eof"] != false {
				t.Fatalf("lost complete page evidence: %#v", got)
			}
			preview := got["content"].(map[string]any)["preview"].(string)
			shown := []byte(preview)
			if encoding == "base64" {
				var err error
				shown, err = base64.StdEncoding.DecodeString(preview)
				if err != nil {
					t.Fatal(err)
				}
			}
			if got["preview_next_offset"] != float64(10+len(shown)) || got["omitted_raw_bytes"] != float64(len(raw)-len(shown)) || !bytes.HasPrefix(raw, shown) {
				t.Fatalf("preview would lose unread bytes: %#v", got)
			}
			call := <-calls
			if call["offset"] != float64(10) || call["encoding"] != encoding || call["limit"] != float64(8192) {
				t.Fatalf("wrong page arguments: %#v", call)
			}
			var full bytes.Buffer
			if err := run(context.Background(), append(args, "--full"), &full); err != nil {
				t.Fatal(err)
			}
			var out map[string]any
			if err := json.Unmarshal(full.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out["data"].(map[string]any)["content"] != content {
				t.Fatal("full file page changed")
			}
			path := filepath.Join(t.TempDir(), "page.json")
			clientTestRun(t, append(args, "--output", path))
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(saved, &out); err != nil {
				t.Fatal(err)
			}
			if out["data"].(map[string]any)["content"] != content {
				t.Fatal("saved file page changed")
			}
		})
	}
}

func TestClientFileMatchAndReadModesCannotBeMixed(t *testing.T) {
	srv, requests, _ := clientTestServer(t, clientTestResult(t, map[string]any{"mode": "match", "lines": []string{}, "start_offset": 0, "end_offset": 0, "truncated": false}), false)
	args := clientTestArgs(srv, "file", "--source", "settings", "--file", "app.conf", "--match", "ERROR")
	for _, flags := range [][]string{{"--offset", "0"}, {"--limit", "8"}, {"--encoding", "utf-8"}} {
		before := requests.Load()
		var out bytes.Buffer
		if err := run(context.Background(), append(append([]string{}, args...), flags...), &out); err == nil || out.Len() != 0 || requests.Load() != before {
			t.Fatal("mixed file modes reached network")
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"log", "--source", "settings", "--file", "app.conf", "--match", "ERROR"}, &out); err == nil || out.Len() != 0 {
		t.Fatal("removed log command still accepted")
	}
}
