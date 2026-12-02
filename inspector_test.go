package main

import (
	"context"
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogBoundaries(t *testing.T) {
	dir := t.TempDir()
	c := Config{Logs: map[string]LogSource{"app": {Root: dir, Files: []string{"app.log", "escape", "pipe"}}}}
	os.WriteFile(filepath.Join(dir, "app.log"), []byte("ok\nERROR one\nerror two\nERROR unfinished"), 0600)
	got, e := searchLog(context.Background(), c, LogInput{Source: "app", File: "app.log", Match: "ERROR", Limit: 1})
	if e != nil || len(got.Lines) != 1 || got.Lines[0] != "ERROR unfinished" || !got.Truncated {
		t.Fatalf("%+v %v", got, e)
	}
	for _, f := range []string{"../app.log", "missing"} {
		if _, e = searchLog(context.Background(), c, LogInput{Source: "app", File: f, Match: "x"}); e == nil {
			t.Fatal("accepted", f)
		}
	}
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600)
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "escape"))
	if _, e = searchLog(context.Background(), c, LogInput{Source: "app", File: "escape", Match: "secret"}); e == nil {
		t.Fatal("escaped root")
	}
	os.WriteFile(filepath.Join(dir, "app.log"), []byte(strings.Repeat("x", int(scanBytes)+10)), 0600)
	got, e = searchLog(context.Background(), c, LogInput{Source: "app", File: "app.log", Match: "x"})
	if e != nil || !got.Truncated || len(got.Lines) != 0 {
		t.Fatalf("long line %+v %v", got, e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	os.WriteFile(filepath.Join(dir, "app.log"), []byte("x\n"), 0600)
	if _, e = searchLog(ctx, c, LogInput{Source: "app", File: "app.log", Match: "x"}); e == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestLogAccessDiagnostics(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ name, root, want string }{
		{"missing", filepath.Join(dir, "missing"), "log directory unavailable: not found"},
		{"not_directory", filepath.Join(dir, "plain"), "log directory unavailable: not a directory"},
		{"denied", filepath.Join(dir, "denied"), "log directory unavailable: permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "not_directory" {
				if err := os.WriteFile(tc.root, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "denied" {
				if os.Geteuid() == 0 {
					t.Skip("root bypasses directory permissions")
				}
				if err := os.Mkdir(tc.root, 0000); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(tc.root, 0700)
			}
			c := Config{Logs: map[string]LogSource{"app": {Root: tc.root}}}
			got, err := logSources(context.Background(), c, LogSourcesInput{Source: "app"})
			if err != nil || got["app"].Error != tc.want {
				t.Fatalf("directory diagnostic=%q err=%v", got["app"].Error, err)
			}
			_, err = searchLog(context.Background(), c, LogInput{Source: "app", File: "app.log", Match: "x"})
			want := strings.Replace(tc.want, "directory", "root", 1)
			if err == nil || err.Error() != want {
				t.Fatalf("root diagnostic=%v want=%q", err, want)
			}
		})
	}
	c := Config{Logs: map[string]LogSource{"app": {Root: dir}}}
	_, err := searchLog(context.Background(), c, LogInput{Source: "app", File: "missing.log", Match: "x"})
	if err == nil || err.Error() != "log file unavailable: not found" {
		t.Fatalf("file diagnostic=%v", err)
	}
}
func TestQueryPolicy(t *testing.T) {
	var c Config
	c.MySQL.Database = "appdb"
	c.MySQL.Tables = map[string]Table{"orders": {Columns: []string{"id", "status"}, OrderBy: "id"}}
	in := QueryInput{Database: "appdb", Table: "orders", Columns: []string{"id"}, Filters: []Filter{{Column: "status", Value: "' OR 1=1 --"}}}
	q, args, e := buildQuery(c, in)
	if e != nil || strings.Contains(q, "OR 1=1") || args[0] != in.Filters[0].Value {
		t.Fatalf("%s %v %v", q, args, e)
	}
	in.Columns = []string{"password"}
	if _, _, e = buildQuery(c, in); e == nil {
		t.Fatal("sensitive column allowed")
	}
	in.Columns = []string{"id"}
	in.Filters = nil
	if q, args, e := buildQuery(c, in); e != nil || strings.Contains(q, " WHERE ") || len(args) != 1 {
		t.Fatal("bounded table browsing failed", e)
	}
}

func TestLogWindowAlignmentAndEncodedBudget(t *testing.T) {
	dir := t.TempDir()
	c := Config{Logs: map[string]LogSource{"app": {Root: dir}}}
	window := "MATCH only\n" + strings.Repeat("x", int(scanBytes)-len("MATCH only\n"))
	if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte("prefix\n"+window), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := searchLog(context.Background(), c, LogInput{Source: "app", File: "app.log", Match: "MATCH"})
	if err != nil || len(got.Lines) != 1 || got.Lines[0] != "MATCH only" {
		t.Fatal("complete first line lost at window boundary", err)
	}
	data := "MATCH older\nMATCH" + strings.Repeat("\"", 40000) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = searchLog(context.Background(), c, LogInput{Source: "app", File: "app.log", Match: "MATCH"})
	size, sizeErr := responseSize(got)
	if err != nil || sizeErr != nil || !got.Truncated || size > responseBytes {
		t.Fatal("JSON-escaped log result exceeds response budget", err, sizeErr)
	}
}
func TestMCPRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	add(s, "log_sources", "test", make(chan struct{}, 1), func(context.Context, struct{}) (map[string][]string, error) {
		return map[string][]string{"app": {"app.log"}}, nil
	})
	a, b := mcp.NewInMemoryTransports()
	ss, e := s.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	cs, e := client.Connect(ctx, b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	tools, e := cs.ListTools(ctx, nil)
	if e != nil || len(tools.Tools) != 1 {
		t.Fatalf("%v %v", tools, e)
	}
	result, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: "log_sources", Arguments: map[string]any{}})
	if e != nil || result.IsError {
		t.Fatalf("%v %v", result, e)
	}
}

func TestMCPSerializedResponseBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte(strings.Repeat("MATCH"+strings.Repeat("\"", 4000)+"\n", 20)), 0600); err != nil {
		t.Fatal(err)
	}
	c := Config{Logs: map[string]LogSource{"app": {Root: dir}}}
	s := mcp.NewServer(&mcp.Implementation{Name: "budget-test", Version: "1"}, nil)
	add(s, "logs", "test", make(chan struct{}, 1), func(ctx context.Context, in LogInput) (LogResult, error) { return searchLog(ctx, c, in) })
	add(s, "rows", "test", make(chan struct{}, 1), func(context.Context, struct{}) ([]map[string]any, error) {
		return []map[string]any{{"value": strings.Repeat("\"", 6000)}}, nil
	})
	a, b := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, params := range []*mcp.CallToolParams{
		{Name: "logs", Arguments: map[string]any{"source": "app", "file": "app.log", "match": "MATCH"}},
		{Name: "rows", Arguments: map[string]any{}},
	} {
		result, err := cs.CallTool(ctx, params)
		if err != nil || result.IsError {
			t.Fatal("valid bounded call failed", err)
		}
		encoded, err := json.Marshal(result)
		if err != nil || len(encoded) > responseBytes {
			t.Fatal("actual MCP result exceeds byte limit", err, len(encoded))
		}
		if len(result.Content) != 1 || result.StructuredContent == nil {
			t.Fatal("missing SDK text/structured output")
		}
	}
}
