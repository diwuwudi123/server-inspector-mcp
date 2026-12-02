package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func fileFixture(t *testing.T, data []byte) (Config, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "example.txt"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return Config{Logs: map[string]LogSource{"example": {Root: root, Description: "General files"}}}, root
}

func TestFileReadTextAndBinaryPagination(t *testing.T) {
	for _, tc := range []struct {
		name, encoding string
		data           []byte
		limit          int
	}{
		{"unicode", "utf-8", []byte(strings.Repeat("中文🙂abc\n", 20)), 7},
		{"binary", "base64", bytes.Repeat([]byte{0, 255, 128, 10}, 50), 3},
		{"escaped budget", "utf-8", bytes.Repeat([]byte{0}, maxFilePageBytes*2), maxFilePageBytes},
		{"empty", "utf-8", nil, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fileFixture(t, tc.data)
			ctx := context.Background()
			offset := int64(0)
			got := []byte{}
			for pages := 0; pages < 1000; pages++ {
				result, err := readFile(ctx, c, FileInput{Source: "example", File: "example.txt", Offset: offset, Limit: tc.limit, Encoding: tc.encoding})
				if err != nil {
					t.Fatal(err)
				}
				size, err := responseSize(result)
				if err != nil || size > responseBytes {
					t.Fatalf("MCP page budget: %d %v", size, err)
				}
				content := []byte(result["content"].(string))
				if tc.encoding == "base64" {
					content, err = base64.StdEncoding.DecodeString(string(content))
					if err != nil {
						t.Fatal(err)
					}
				}
				next := result["next_offset"].(int64)
				if next-offset != int64(len(content)) || result["bytes_read"] != len(content) {
					t.Fatalf("incorrect byte evidence: %#v", result)
				}
				got = append(got, content...)
				if result["eof"] == true {
					break
				}
				if next <= offset {
					t.Fatalf("pagination did not advance: %#v", result)
				}
				offset = next
			}
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("page reconstruction differs: got %d want %d bytes", len(got), len(tc.data))
			}
		})
	}
}

func TestFileReadBoundariesAndConfinement(t *testing.T) {
	c, root := fileFixture(t, []byte("中文 configuration\n"))
	ctx := context.Background()
	for _, in := range []FileInput{
		{Source: "example", File: "../outside", Limit: 4},
		{Source: "example", File: "/etc/passwd", Limit: 4},
		{Source: "example", File: "example.txt", Offset: -1},
		{Source: "example", File: "example.txt", Offset: 1},
		{Source: "example", File: "example.txt", Offset: 1000},
		{Source: "example", File: "example.txt", Limit: 1},
		{Source: "example", File: "example.txt", Limit: maxFilePageBytes + 1},
		{Source: "example", File: "example.txt", Encoding: "unknown"},
		{Source: "example", File: "example.txt", MaxLines: 2},
	} {
		if _, err := readFile(ctx, c, in); err == nil {
			t.Fatalf("invalid read accepted: %#v", in)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := readFile(ctx, c, FileInput{Source: "example", File: "escape/secret"}); err == nil {
		t.Fatal("escaped root")
	}
	if err := syscall.Mkfifo(filepath.Join(root, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"fifo", "."} {
		if _, err := readFile(ctx, c, FileInput{Source: "example", File: file}); err == nil {
			t.Fatal("nonregular file accepted", file)
		}
	}
	policy := c.Logs["example"]
	policy.Files = []string{"allowed.txt"}
	c.Logs["example"] = policy
	if _, err := readFile(ctx, c, FileInput{Source: "example", File: "example.txt"}); err == nil {
		t.Fatal("exact file policy bypassed")
	}
	binary, _ := fileFixture(t, []byte{255, 128})
	if _, err := readFile(ctx, binary, FileInput{Source: "example", File: "example.txt"}); err == nil || !strings.Contains(err.Error(), "base64") {
		t.Fatal("binary bytes silently replaced", err)
	}
}

func TestFileReadNativeDiscoveryPagesAndMatch(t *testing.T) {
	c, root := fileFixture(t, []byte("setting=中文\nMATCH useful setting\nMATCH other setting\n"))
	c.Projects = map[string]ProjectConfig{"example_project": {Description: "Example application", Logs: map[string]LogSource{"settings": {Root: root, Description: "Configuration files"}}}}
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "files-test", Version: "1"}, nil)
	addFileTools(server, c, make(chan struct{}, 4))
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if !names["file_sources"] || !names["file_read"] || names["log_search"] {
		t.Fatalf("wrong native tools: %#v", names)
	}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || result.IsError {
			t.Fatalf("MCP %s failed: %#v %v", name, result, err)
		}
		b, err := json.Marshal(result)
		if err != nil || len(b) > responseBytes {
			t.Fatalf("wire response budget: %d %v", len(b), err)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	discovery := call("file_sources", map[string]any{"project": "example_project"})
	source := discovery["example_project/settings"].(map[string]any)
	if source["description"] != "Configuration files" || source["root"] != root {
		t.Fatalf("discovery lost directory meaning: %#v", source)
	}
	page := call("file_read", map[string]any{"project": source["project"], "source": source["source"], "file": "example.txt", "limit": 12})
	if page["mode"] != "read" || page["offset"] != float64(0) || page["next_offset"].(float64) <= 0 {
		t.Fatalf("missing page: %#v", page)
	}
	match := call("file_read", map[string]any{"source": "example", "file": "example.txt", "match": "MATCH", "max_lines": 1})
	lines := match["lines"].([]any)
	if match["mode"] != "match" || len(lines) != 1 || lines[0] != "MATCH other setting" || match["truncated"] != true {
		t.Fatalf("wrong unified match: %#v", match)
	}
	for _, args := range []map[string]any{
		{"source": "example", "file": "example.txt", "match": "MATCH", "limit": 4},
		{"source": "example", "file": "example.txt", "match": "MATCH", "offset": 1},
		{"source": "example", "file": "example.txt", "match": "MATCH", "encoding": "base64"},
	} {
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "file_read", Arguments: args})
		if err == nil && !result.IsError {
			t.Fatalf("mixed modes accepted: %#v", args)
		}
	}
}

func TestFileMatchCompleteResponseBudget(t *testing.T) {
	c, _ := fileFixture(t, []byte(strings.Repeat("MATCH"+strings.Repeat("\"", 3000)+"\n", 40)))
	result, err := readFile(context.Background(), c, FileInput{Source: "example", File: "example.txt", Match: "MATCH", MaxLines: 200})
	if err != nil {
		t.Fatal(err)
	}
	size, err := responseSize(result)
	if err != nil || size > responseBytes || result["truncated"] != true {
		t.Fatalf("match response budget: size=%d result=%#v error=%v", size, result, err)
	}
}
