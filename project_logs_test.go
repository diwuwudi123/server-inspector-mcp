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

func projectLogConfig(t *testing.T, projects, legacy any) Config {
	t.Helper()
	b, err := json.Marshal(map[string]any{"projects": projects, "logs": legacy})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestProjectLogSourcesAndSelection(t *testing.T) {
	first, second, old := t.TempDir(), t.TempDir(), t.TempDir()
	for dir, text := range map[string]string{first: "MATCH first\n", second: "MATCH second\n", old: "MATCH legacy\n"} {
		if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := projectLogConfig(t, map[string]any{
		"alpha": map[string]any{"description": "First project", "logs": map[string]any{"api": map[string]any{"root": first, "description": "API application output"}, "jobs": map[string]any{"root": first, "description": "Background jobs"}}},
		"beta":  map[string]any{"logs": map[string]any{"api": map[string]any{"root": second, "description": "Other API"}}},
	}, map[string]any{"legacy": map[string]any{"root": old}})
	ctx := context.Background()
	// Decode new fields as JSON so this regression test can fail on the old model.
	var input LogSourcesInput
	if err := json.Unmarshal([]byte(`{"project":"alpha"}`), &input); err != nil {
		t.Fatal(err)
	}
	sources, err := logSources(ctx, c, input)
	if err != nil || len(sources) != 2 {
		t.Fatalf("project scope: %#v %v", sources, err)
	}
	b, _ := json.Marshal(sources)
	var got map[string]map[string]any
	_ = json.Unmarshal(b, &got)
	api := got["alpha/api"]
	if api["description"] != "API application output" || api["project"] != "alpha" || api["source"] != "api" || api["project_description"] != "First project" {
		t.Fatalf("missing discovery metadata: %s", b)
	}
	for _, tc := range []struct{ project, source, want string }{{"alpha", "api", "MATCH first"}, {"beta", "api", "MATCH second"}, {"", "jobs", "MATCH first"}, {"", "legacy", "MATCH legacy"}} {
		var in LogInput
		b, _ := json.Marshal(map[string]any{"project": tc.project, "source": tc.source, "file": "app.log", "match": "MATCH"})
		_ = json.Unmarshal(b, &in)
		result, err := searchLog(ctx, c, in)
		if err != nil || len(result.Lines) != 1 || result.Lines[0] != tc.want {
			t.Fatalf("selection %s/%s: %#v %v", tc.project, tc.source, result, err)
		}
	}
	_, err = logSources(ctx, c, LogSourcesInput{Source: "api"})
	if err == nil || !strings.Contains(err.Error(), "specify project") {
		t.Fatalf("ambiguous discovery accepted: %v", err)
	}
	_, err = searchLog(ctx, c, LogInput{Source: "api", File: "app.log", Match: "MATCH"})
	if err == nil || !strings.Contains(err.Error(), "specify project") {
		t.Fatalf("ambiguous read accepted: %v", err)
	}
}

func TestProjectLogConfigValidation(t *testing.T) {
	for name, raw := range map[string]string{
		"empty project":       `{"projects":{"":{"logs":{"api":{"root":"/tmp"}}}}}`,
		"slash project":       `{"projects":{"a/b":{"logs":{"api":{"root":"/tmp"}}}}}`,
		"empty source":        `{"projects":{"alpha":{"logs":{"":{"root":"/tmp"}}}}}`,
		"slash source":        `{"projects":{"alpha":{"logs":{"a/b":{"root":"/tmp"}}}}}`,
		"relative root":       `{"projects":{"alpha":{"logs":{"api":{"root":"relative"}}}}}`,
		"escaping file":       `{"projects":{"alpha":{"logs":{"api":{"root":"/tmp","files":["../outside"]}}}}}`,
		"discovery collision": `{"logs":{"alpha/api":{"root":"/tmp"}},"projects":{"alpha":{"logs":{"api":{"root":"/tmp"}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadConfig(path); err == nil {
				t.Fatal("invalid project configuration accepted")
			}
		})
	}
}

func TestProjectLogMCPDiscoveryAndRead(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "api.log"), []byte("MATCH request\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := projectLogConfig(t, map[string]any{"alpha": map[string]any{"description": "Example project", "logs": map[string]any{"api": map[string]any{"root": root, "description": "API requests and errors"}}}}, nil)
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "project-log-test", Version: "1"}, nil)
	slots := make(chan struct{}, 4)
	add(server, "log_sources", "discover", slots, func(ctx context.Context, in LogSourcesInput) (map[string]LogSourceInfo, error) {
		return logSources(ctx, c, in)
	})
	add(server, "log_search", "search", slots, func(ctx context.Context, in LogInput) (LogResult, error) { return searchLog(ctx, c, in) })
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	cs, err := client.Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "log_sources", Arguments: map[string]any{"project": "alpha"}})
	if err != nil || result.IsError {
		t.Fatalf("MCP discovery failed: %#v %v", result, err)
	}
	var discovered map[string]LogSourceInfo
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &discovered); err != nil {
		t.Fatal(err)
	}
	api := discovered["alpha/api"]
	if api.Project != "alpha" || api.Source != "api" || api.Description != "API requests and errors" || api.ProjectDescription != "Example project" || api.Root != root || len(api.Files) != 1 || api.Files[0] != "api.log" {
		t.Fatalf("MCP discovery lost explanation or mapping: %#v", api)
	}
	result, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "log_search", Arguments: map[string]any{"project": api.Project, "source": api.Source, "file": api.Files[0], "match": "MATCH"}})
	if err != nil || result.IsError {
		t.Fatalf("MCP project read failed: %#v %v", result, err)
	}
	var lines LogResult
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &lines); err != nil || len(lines.Lines) != 1 || lines.Lines[0] != "MATCH request" {
		t.Fatalf("MCP wrong root selected: %#v %v", lines, err)
	}
}

func TestProjectLogLegacyCollisionAndRootConfinement(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "private.log"), []byte("MATCH outside\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	c := projectLogConfig(t, map[string]any{"alpha": map[string]any{"logs": map[string]any{"api": map[string]any{"root": root}}}}, map[string]any{"api": map[string]any{"root": outside}})
	ctx := context.Background()
	discovered, err := logSources(ctx, c, LogSourcesInput{})
	if err != nil || len(discovered) != 2 || discovered["api"].Project != "" || discovered["alpha/api"].Project != "alpha" {
		t.Fatalf("legacy/project listing collision: %#v %v", discovered, err)
	}
	if _, err := searchLog(ctx, c, LogInput{Source: "api", File: "private.log", Match: "MATCH"}); err == nil || !strings.Contains(err.Error(), "specify project") {
		t.Fatalf("ambiguous legacy source accepted: %v", err)
	}
	if _, err := searchLog(ctx, c, LogInput{Project: "alpha", Source: "api", File: "escape/private.log", Match: "MATCH"}); err == nil {
		t.Fatal("project log escaped configured root")
	}
	escaped, err := logSources(ctx, c, LogSourcesInput{Project: "alpha", Source: "api", Directory: "escape"})
	if err != nil || escaped["alpha/api"].Error == "" || len(escaped["alpha/api"].Files) != 0 {
		t.Fatalf("project discovery escaped configured root: %#v %v", escaped, err)
	}
	if _, err := logSources(ctx, c, LogSourcesInput{Project: "missing"}); err == nil {
		t.Fatal("unknown project accepted")
	}
}
