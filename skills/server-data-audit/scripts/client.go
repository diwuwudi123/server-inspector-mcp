// inspect connects to existing MCP tools and emits bounded, single-copy results.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultOutputBytes = 8192
const fullOutputBytes = 65536

type profile struct {
	Transport  string `json:"transport"`
	URL        string `json:"url,omitempty"`
	TokenEnv   string `json:"token_env,omitempty"`
	TokenFile  string `json:"token_file,omitempty"`
	Host       string `json:"host,omitempty"`
	User       string `json:"user,omitempty"`
	Key        string `json:"key,omitempty"`
	KnownHosts string `json:"known_hosts,omitempty"`
	Binary     string `json:"binary,omitempty"`
	Config     string `json:"config,omitempty"`
}
type listFlag []string

func (s *listFlag) String() string     { return strings.Join(*s, ",") }
func (s *listFlag) Set(v string) error { *s = append(*s, v); return nil }

type options struct {
	Command, Database, Table, Columns, Project, Source, File, Match, Directory, GroupBy, Output, Tool, Encoding string
	Limit, Preview, MaxLines                                                                                    int
	Offset                                                                                                      int64
	Summary, Full                                                                                               bool
	Timeout                                                                                                     time.Duration
	Profile                                                                                                     profile
	Arguments                                                                                                   map[string]any
}

func names(s string) []string {
	if s == "" {
		return nil
	}
	v := strings.Split(s, ",")
	for i := range v {
		v[i] = strings.TrimSpace(v[i])
	}
	return v
}
func validName(s string) bool { return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0) }
func resolvePath(s, base string) (string, error) {
	if s == "" {
		return "", nil
	}
	if s == "~" || strings.HasPrefix(s, "~/") {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", fmt.Errorf("home unavailable")
		}
		if s == "~" {
			s = home
		} else {
			s = filepath.Join(home, strings.TrimPrefix(s, "~/"))
		}
	}
	if !filepath.IsAbs(s) {
		s = filepath.Join(base, s)
	}
	return filepath.Clean(s), nil
}

// Tool arguments are checked before token reads or network activity.
func parseOptions(args []string) (options, error) {
	var o options
	if len(args) == 0 {
		return o, fmt.Errorf("usage: inspect {db|file|schema|sources} [options]")
	}
	o.Command = args[0]
	if o.Command == "sql" {
		return o, fmt.Errorf("arbitrary SQL is not supported by this MCP service")
	}
	if o.Command != "db" && o.Command != "file" && o.Command != "schema" && o.Command != "sources" {
		return o, fmt.Errorf("expected db, file, schema, or sources")
	}
	f := flag.NewFlagSet("inspect", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var path, sql string
	var filters listFlag
	var p profile
	f.StringVar(&path, "profile", "", "connection profile")
	f.StringVar(&p.Transport, "transport", "", "ssh or http")
	f.StringVar(&p.URL, "url", "", "HTTP MCP URL")
	f.StringVar(&p.TokenEnv, "token-env", "", "token environment variable")
	f.StringVar(&p.TokenFile, "token-file", "", "private plain token file")
	f.StringVar(&p.Host, "host", "", "SSH host")
	f.StringVar(&p.User, "user", "", "SSH user")
	f.StringVar(&p.Key, "key", "", "identity path")
	f.StringVar(&p.KnownHosts, "known-hosts", "", "pinned host file")
	f.StringVar(&p.Binary, "binary", "", "remote binary")
	f.StringVar(&p.Config, "config", "", "remote config")
	f.StringVar(&o.Database, "database", "", "database")
	f.StringVar(&o.Table, "table", "", "table")
	f.StringVar(&o.Columns, "columns", "", "comma separated columns")
	f.Var(&filters, "filter", "column=value")
	f.StringVar(&o.Project, "project", "", "project containing the source")
	f.StringVar(&o.Source, "source", "", "source")
	f.StringVar(&o.File, "file", "", "relative file")
	f.StringVar(&o.Match, "match", "", "literal match")
	f.StringVar(&o.Directory, "directory", "", "relative directory")
	defaultLimit := 200
	if o.Command == "file" {
		defaultLimit = 8192
	}
	f.IntVar(&o.Limit, "limit", defaultLimit, "db row cap or file byte cap")
	f.Int64Var(&o.Offset, "offset", 0, "raw byte offset for file reads")
	f.StringVar(&o.Encoding, "encoding", "utf-8", "file encoding: utf-8 or base64")
	f.IntVar(&o.MaxLines, "max-lines", 50, "matched line cap with file --match")
	f.IntVar(&o.Preview, "preview", 5, "preview count")
	f.BoolVar(&o.Summary, "summary", false, "summary only")
	f.StringVar(&o.GroupBy, "group-by", "", "group fields")
	f.BoolVar(&o.Full, "full", false, "full stdout")
	f.StringVar(&o.Output, "output", "", "exclusive result path")
	f.DurationVar(&o.Timeout, "timeout", 20*time.Second, "timeout")
	f.StringVar(&sql, "sql", "", "unsupported")
	if e := f.Parse(args[1:]); e != nil {
		if e == flag.ErrHelp {
			return o, e
		}
		return o, fmt.Errorf("invalid command options: %s", e)
	}
	if f.NArg() != 0 {
		return o, fmt.Errorf("unexpected positional arguments")
	}
	sqlSet := false
	explicit := map[string]bool{}
	f.Visit(func(v *flag.Flag) {
		explicit[v.Name] = true
		if v.Name == "sql" {
			sqlSet = true
		}
	})
	if sqlSet {
		return o, fmt.Errorf("arbitrary SQL is not supported by this MCP service")
	}
	if o.Preview < 0 || o.Preview > 200 || o.Timeout <= 0 {
		return o, fmt.Errorf("preview must be 0..200 and timeout positive")
	}
	if o.Command != "file" && (o.Limit < 1 || o.Limit > 200) {
		return o, fmt.Errorf("limit must be 1..200")
	}
	if o.Command != "file" && (explicit["offset"] || explicit["encoding"] || explicit["max-lines"]) {
		return o, fmt.Errorf("offset/encoding/max-lines require file")
	}

	if o.Full && (o.Summary || o.GroupBy != "" || o.Output != "") {
		return o, fmt.Errorf("--full cannot be combined with summary/group-by/output")
	}
	if o.GroupBy != "" {
		o.Summary = true
	}
	if o.Command != "db" && (o.Columns != "" || len(filters) > 0 || o.GroupBy != "") {
		return o, fmt.Errorf("columns/filter/group-by require db")
	}
	if o.Project != "" && (o.Command != "file" && o.Command != "sources") {
		return o, fmt.Errorf("project requires file or sources")
	}
	if o.Project != "" && (!validName(o.Project) || strings.Contains(o.Project, "/") || !fs.ValidPath(o.Project) || o.Project == ".") {
		return o, fmt.Errorf("project must be a single name")
	}
	switch o.Command {
	case "db":
		cols := names(o.Columns)
		if !validName(o.Database) || !validName(o.Table) || len(cols) < 1 || len(cols) > 20 || len(filters) > 8 {
			return o, fmt.Errorf("db requires database, table, 1..20 columns and at most 8 filters")
		}
		for _, c := range cols {
			if !validName(c) {
				return o, fmt.Errorf("invalid column")
			}
		}
		values := []map[string]string{}
		for _, x := range filters {
			c, v, ok := strings.Cut(x, "=")
			if !ok || !validName(c) || len(v) > 1024 {
				return o, fmt.Errorf("filter requires column=value; value at most 1024 bytes")
			}
			values = append(values, map[string]string{"column": c, "value": v})
		}
		for _, g := range names(o.GroupBy) {
			found := false
			for _, c := range cols {
				found = found || g == c
			}
			if !found {
				return o, fmt.Errorf("group fields must be projected columns")
			}
		}
		o.Tool = "table_query"
		o.Arguments = map[string]any{"database": o.Database, "table": o.Table, "columns": cols, "filters": values, "limit": o.Limit}
	case "file":
		if !validName(o.Source) || o.File == "." || !fs.ValidPath(o.File) {
			return o, fmt.Errorf("file requires source and confined relative file")
		}
		o.Tool = "file_read"
		o.Arguments = map[string]any{"source": o.Source, "file": o.File}
		if explicit["match"] {
			if len(o.Match) < 1 || len(o.Match) > 256 || !utf8.ValidString(o.Match) {
				return o, fmt.Errorf("match must be 1..256 UTF-8 bytes")
			}
			if explicit["offset"] || explicit["limit"] || explicit["encoding"] {
				return o, fmt.Errorf("--match uses --max-lines; omit --offset, byte --limit and --encoding")
			}
			if o.MaxLines < 1 || o.MaxLines > 200 {
				return o, fmt.Errorf("max-lines must be 1..200")
			}
			o.Arguments["match"] = o.Match
			o.Arguments["max_lines"] = o.MaxLines
		} else {
			if explicit["max-lines"] {
				return o, fmt.Errorf("max-lines requires match")
			}
			minimum := 4
			if o.Encoding == "base64" {
				minimum = 1
			} else if o.Encoding != "utf-8" {
				return o, fmt.Errorf("encoding must be utf-8 or base64")
			}
			if o.Offset < 0 || o.Limit < minimum || o.Limit > 16384 {
				return o, fmt.Errorf("offset must be nonnegative; file byte limit 4..16384 for utf-8 or 1..16384 for base64")
			}
			o.Arguments["offset"] = o.Offset
			o.Arguments["limit"] = o.Limit
			o.Arguments["encoding"] = o.Encoding
		}

	case "schema":
		o.Tool = "table_schema"
		o.Arguments = map[string]any{}
		if o.Database != "" {
			o.Arguments["database"] = o.Database
		}
		if o.Table != "" {
			o.Arguments["table"] = o.Table
		}
	case "sources":
		if o.Directory != "" && o.Directory != "." && !fs.ValidPath(o.Directory) {
			return o, fmt.Errorf("directory must be relative and confined")
		}
		o.Tool = "file_sources"
		o.Arguments = map[string]any{}
		if o.Source != "" {
			o.Arguments["source"] = o.Source
		}
		if o.Directory != "" {
			o.Arguments["directory"] = o.Directory
		}
	}
	if o.Project != "" {
		o.Arguments["project"] = o.Project
	}
	if o.Output != "" {
		abs, e := filepath.Abs(o.Output)
		if e != nil {
			return o, fmt.Errorf("invalid output path")
		}
		o.Output = abs
		if _, e := os.Lstat(abs); e == nil || !os.IsNotExist(e) {
			return o, fmt.Errorf("output path already exists or is inaccessible")
		}
	}
	profileExplicit := path != ""
	if path == "" {
		path = os.Getenv("SERVER_DATA_AUDIT_PROFILE")
		profileExplicit = path != ""
	}
	if path == "" {
		path = os.Getenv("INSPECT_PROFILE_DEFAULT")
	}
	cwd, _ := os.Getwd()
	if path != "" {
		resolved, e := resolvePath(path, cwd)
		if e != nil {
			return o, e
		}
		b, e := os.ReadFile(resolved)
		if e != nil {
			if profileExplicit || !os.IsNotExist(e) {
				return o, fmt.Errorf("cannot read connection profile")
			}
		} else {
			d := json.NewDecoder(bytes.NewReader(b))
			d.DisallowUnknownFields()
			if d.Decode(&o.Profile) != nil {
				return o, fmt.Errorf("invalid connection profile")
			}
			for _, s := range []*string{&o.Profile.Key, &o.Profile.KnownHosts, &o.Profile.TokenFile} {
				*s, e = resolvePath(*s, filepath.Dir(resolved))
				if e != nil {
					return o, e
				}
			}
		}
	}
	for _, pair := range [][2]*string{{&o.Profile.Transport, &p.Transport}, {&o.Profile.URL, &p.URL}, {&o.Profile.TokenEnv, &p.TokenEnv}, {&o.Profile.TokenFile, &p.TokenFile}, {&o.Profile.Host, &p.Host}, {&o.Profile.User, &p.User}, {&o.Profile.Key, &p.Key}, {&o.Profile.KnownHosts, &p.KnownHosts}, {&o.Profile.Binary, &p.Binary}, {&o.Profile.Config, &p.Config}} {
		if *pair[1] != "" {
			*pair[0] = *pair[1]
		}
	}
	if p.TokenEnv != "" && p.TokenFile != "" {
		return o, fmt.Errorf("choose one explicit token-env or token-file")
	}
	if p.TokenEnv != "" {
		o.Profile.TokenFile = ""
	}
	if p.TokenFile != "" {
		o.Profile.TokenEnv = ""
	}
	for _, s := range []*string{&o.Profile.Key, &o.Profile.KnownHosts, &o.Profile.TokenFile} {
		var e error
		*s, e = resolvePath(*s, cwd)
		if e != nil {
			return o, e
		}
	}
	if p.URL != "" {
		o.Profile.Transport = "http"
	} else if p.Host != "" {
		o.Profile.Transport = "ssh"
	}
	if o.Profile.Transport == "" {
		if o.Profile.URL != "" {
			o.Profile.Transport = "http"
		} else {
			o.Profile.Transport = "ssh"
		}
	}
	switch o.Profile.Transport {
	case "http":
		u, e := url.Parse(o.Profile.URL)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return o, fmt.Errorf("HTTP requires an http(s) URL without credentials/query/fragment")
		}
		if o.Profile.TokenEnv == "" && o.Profile.TokenFile == "" {
			return o, fmt.Errorf("HTTP requires token-env or token-file")
		}
	case "ssh":
		if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`).MatchString(o.Profile.User) || !regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:-]*$`).MatchString(o.Profile.Host) || o.Profile.KnownHosts == "" {
			return o, fmt.Errorf("SSH requires valid user, host, and pinned known-hosts")
		}
		if o.Profile.Binary == "" {
			o.Profile.Binary = "/data/www/mcp-server/bin/server-inspector"
		}
		if o.Profile.Config == "" {
			o.Profile.Config = "/data/www/mcp-server/config.json"
		}
		if !filepath.IsAbs(o.Profile.Binary) || !filepath.IsAbs(o.Profile.Config) || strings.ContainsAny(o.Profile.Binary+o.Profile.Config, "\x00\r\n") {
			return o, fmt.Errorf("remote binary/config must be absolute paths")
		}
	default:
		return o, fmt.Errorf("transport must be ssh or http")
	}
	return o, nil
}

type bearerTransport struct {
	token, origin string
	base          http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme+"://"+r.URL.Host != t.origin {
		return nil, fmt.Errorf("cross-origin request rejected")
	}
	copy := r.Clone(r.Context())
	copy.Header = r.Header.Clone()
	copy.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(copy)
}
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func connect(ctx context.Context, p profile) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "server-data-audit", Version: "1"}, nil)
	var transport mcp.Transport
	var diagnostic bytes.Buffer
	if p.Transport == "http" {
		token := os.Getenv(p.TokenEnv)
		if p.TokenFile != "" {
			f, e := os.Open(p.TokenFile)
			if e != nil {
				return nil, fmt.Errorf("cannot read token file")
			}
			b, e := io.ReadAll(io.LimitReader(f, 8193))
			f.Close()
			if e != nil || len(b) > 8192 {
				return nil, fmt.Errorf("invalid token file")
			}
			token = strings.TrimSpace(string(b))
		}
		if token == "" || strings.ContainsAny(token, "\r\n") {
			return nil, fmt.Errorf("bearer token missing or invalid")
		}
		u, _ := url.Parse(p.URL)
		h := &http.Client{Transport: bearerTransport{token: token, origin: u.Scheme + "://" + u.Host, base: http.DefaultTransport}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		transport = &mcp.StreamableClientTransport{Endpoint: p.URL, HTTPClient: h}
	} else {
		args := []string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + p.KnownHosts, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "Hostname=" + p.Host, "-o", "ConnectTimeout=10", "-o", "ConnectionAttempts=1"}
		if p.Key != "" {
			args = append(args, "-i", p.Key, "-o", "IdentitiesOnly=yes")
		}
		args = append(args, p.User+"@"+p.Host, quote(p.Binary)+" -config "+quote(p.Config))
		cmd := exec.CommandContext(ctx, "ssh", args...)
		cmd.Stderr = &diagnostic
		transport = &mcp.CommandTransport{Command: cmd}
	}
	session, e := client.Connect(ctx, transport, nil)
	if e != nil {
		if strings.Contains(diagnostic.String(), "Permission denied") {
			return nil, fmt.Errorf("SSH authentication rejected")
		}
		if strings.Contains(diagnostic.String(), "invalid or unavailable configuration") {
			return nil, fmt.Errorf("remote MCP configuration unreadable or invalid")
		}
		if strings.Contains(e.Error(), "401") {
			return nil, fmt.Errorf("HTTP authentication rejected (401)")
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("MCP connection timed out or cancelled")
		}
		return nil, fmt.Errorf("MCP connection failed; diagnostic payload withheld")
	}
	return session, nil
}
func decoded(r *mcp.CallToolResult) (any, error) {
	if r != nil && r.IsError {
		for _, content := range r.Content {
			if text, ok := content.(*mcp.TextContent); ok && safeLogError(text.Text) {
				return nil, fmt.Errorf("MCP tool error: %s", text.Text)
			}
		}
	}
	if r == nil || r.IsError {
		return nil, fmt.Errorf("MCP tool returned an error; no successful result")
	}
	var b []byte
	// SDK StructuredContent uses interface decoding without UseNumber. Its JSON
	// text mirror preserves integer spelling, including IDs larger than 2^53.
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok && json.Valid([]byte(t.Text)) {
			b = []byte(t.Text)
			break
		}
	}
	if len(b) == 0 && r.StructuredContent != nil {
		if unsafeInteger(r.StructuredContent) {
			return nil, fmt.Errorf("structured-only result has potentially imprecise large integers; JSON text is required")
		}
		var e error
		b, e = json.Marshal(r.StructuredContent)
		if e != nil {
			return nil, fmt.Errorf("cannot decode structured result")
		}
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("MCP result has no JSON data")
	}
	var data any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if d.Decode(&data) != nil {
		return nil, fmt.Errorf("MCP result is not valid JSON")
	}
	return data, nil
}

// Only known, path-free service diagnostics may cross the error-output boundary.
func safeLogError(message string) bool {
	if message == "source is ambiguous; specify project" || message == "project not allowed" {
		return true
	}
	for _, resource := range []string{"root", "directory", "file"} {
		base := resource + " unavailable"
		if message == base {
			return true
		} // Compatibility with deployed older servers.
		for _, reason := range []string{"permission denied", "not found", "not a directory", "I/O error"} {
			if message == base+": "+reason {
				return true
			}
		}
	}
	switch message {
	case "file read failed", "invalid UTF-8 or offset is not a character boundary; use next_offset or encoding=base64 without match", "offset exceeds file size", "regular file required", "source/file not allowed", "match mode uses max_lines; omit offset, byte limit and encoding", "max_lines requires match", "encoding must be utf-8 or base64":
		return true
	}
	return false
}

func unsafeInteger(v any) bool {
	switch v := v.(type) {
	case float64:
		return math.Abs(v) >= 1<<53 && math.Trunc(v) == v
	case []any:
		for _, x := range v {
			if unsafeInteger(x) {
				return true
			}
		}
	case map[string]any:
		for _, x := range v {
			if unsafeInteger(x) {
				return true
			}
		}
	}
	return false
}

type omission struct{ Items, Fields int }

// Shortened strings have explicit markers, while collection omissions remain counted.
func compact(v any, n int, s *omission) any {
	switch v := v.(type) {
	case string:
		if len(v) <= 256 {
			return v
		}
		end := 256
		for !utf8.ValidString(v[:end]) {
			end--
		}
		s.Fields++
		return map[string]any{"preview": v[:end], "omitted_bytes": len(v) - end}
	case []any:
		count := len(v)
		if count > n {
			count = n
			s.Items += len(v) - n
		}
		out := make([]any, 0, count)
		for _, x := range v[:count] {
			out = append(out, compact(x, n, s))
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		count := len(keys)
		metadata := v["root"] != nil || v["columns"] != nil || (v["values"] != nil && v["count"] != nil)
		scalar := true
		for _, x := range v {
			switch x.(type) {
			case map[string]any, []any:
				scalar = false
			}
		}
		if !metadata && !scalar && count > n {
			count = n
			s.Items += len(keys) - n
		}
		out := map[string]any{}
		for _, k := range keys[:count] {
			out[k] = compact(v[k], n, s)
		}
		return out
	default:
		return v
	}
}
func rowsOf(data any) ([]any, bool) {
	v, ok := data.([]any)
	if !ok {
		if m, yes := data.(map[string]any); yes {
			v, ok = m["result"].([]any)
		}
	}
	return v, ok
}
func groupsOf(rows []any, fields []string) ([]any, error) {
	groups := map[string]map[string]any{}
	for _, value := range rows {
		row, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid db row")
		}
		values := map[string]any{}
		for _, f := range fields {
			x, ok := row[f]
			if !ok {
				return nil, fmt.Errorf("group field missing in actual result")
			}
			values[f] = x
		}
		key, _ := json.Marshal(values)
		g := groups[string(key)]
		if g == nil {
			g = map[string]any{"values": values, "count": 0}
			groups[string(key)] = g
		}
		g["count"] = g["count"].(int) + 1
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []any{}
	for _, k := range keys {
		out = append(out, groups[k])
	}
	return out, nil
}
func envelope(o options, data any, n int) (map[string]any, error) {
	r := map[string]any{"ok": true, "command": o.Command, "output_truncated": false, "omitted_items": 0}
	s := &omission{}
	switch o.Command {
	case "db":
		rows, ok := rowsOf(data)
		if !ok {
			return nil, fmt.Errorf("db result is not an array")
		}
		r["database"] = o.Database
		r["table"] = o.Table
		r["row_count"] = len(rows)
		r["limit"] = o.Limit
		r["limit_reached"] = len(rows) >= o.Limit
		r["count_exact"] = len(rows) < o.Limit
		r["count_scope"] = "query"
		if o.Summary {
			if fields := names(o.GroupBy); len(fields) > 0 {
				groups, e := groupsOf(rows, fields)
				if e != nil {
					return nil, e
				}
				r["group_by"] = fields
				r["groups"] = compact(groups, n, s)
			}
		} else if !o.Full && o.Output == "" {
			r["preview"] = compact(rows, n, s)
		}
	case "file":
		m, ok := data.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("file result is not an object")
		}
		r["source"] = o.Source
		r["file"] = o.File
		if o.Project != "" {
			r["project"] = o.Project
		}
		if o.Match == "" {
			if m["mode"] != "read" {
				return nil, fmt.Errorf("file result is not read mode")
			}
			for _, key := range []string{"mode", "encoding", "offset", "next_offset", "bytes_read", "size", "eof"} {
				value, ok := m[key]
				if !ok {
					return nil, fmt.Errorf("file result missing pagination metadata")
				}
				r[key] = value
			}
			content, ok := m["content"].(string)
			if !ok {
				return nil, fmt.Errorf("file result has no content")
			}
			if !o.Summary && !o.Full && o.Output == "" {
				preview := compact(content, n, s)
				r["content"] = preview
				if shortened, ok := preview.(map[string]any); ok {
					shown := shortened["preview"].(string)
					shownBytes := len(shown)
					totalBytes := len(content)
					if m["encoding"] == "base64" {
						raw, err := base64.StdEncoding.DecodeString(shown)
						if err != nil {
							return nil, fmt.Errorf("invalid base64 file preview")
						}
						shownBytes = len(raw)
						raw, err = base64.StdEncoding.DecodeString(content)
						if err != nil {
							return nil, fmt.Errorf("invalid base64 file content")
						}
						totalBytes = len(raw)
					} else if m["encoding"] != "utf-8" {
						return nil, fmt.Errorf("unknown file encoding")
					}
					offset, err := strconv.ParseInt(fmt.Sprint(m["offset"]), 10, 64)
					if err != nil {
						return nil, fmt.Errorf("invalid file offset")
					}
					r["preview_next_offset"] = offset + int64(shownBytes)
					r["omitted_raw_bytes"] = totalBytes - shownBytes
				}
			}
			break
		}
		if m["mode"] != "match" {
			return nil, fmt.Errorf("file result is not match mode")
		}
		r["mode"] = "match"
		lines, ok := m["lines"].([]any)
		if !ok {
			return nil, fmt.Errorf("match result has no lines array")
		}
		for _, k := range []string{"start_offset", "end_offset", "truncated"} {
			x, ok := m[k]
			if !ok {
				return nil, fmt.Errorf("match result missing evidence metadata")
			}
			r[k] = x
		}
		if o.Project != "" {
			r["project"] = o.Project
		}
		r["source"] = o.Source
		r["file"] = o.File
		r["line_count"] = len(lines)
		if !o.Summary && !o.Full && o.Output == "" {
			r["preview"] = compact(lines, n, s)
		}
	default:
		if m, ok := data.(map[string]any); ok {
			r["item_count"] = len(m)
		}
		if !o.Full && o.Output == "" && !o.Summary {
			r["preview"] = compact(data, n, s)
		}
	}
	if o.Full {
		r["data"] = data
	}
	if o.Output != "" {
		r["output"] = o.Output
	}
	r["omitted_items"] = s.Items
	r["truncated_fields"] = s.Fields
	r["output_truncated"] = s.Items > 0 || s.Fields > 0
	return r, nil
}
func present(o options, data any) ([]byte, error) {
	budget := defaultOutputBytes
	if o.Full {
		budget = fullOutputBytes
	}
	for n := o.Preview; n >= 0; n-- {
		r, e := envelope(o, data, n)
		if e != nil {
			return nil, e
		}
		if n < o.Preview {
			r["output_truncated"] = true
		}
		b, e := json.Marshal(r)
		if e != nil {
			return nil, fmt.Errorf("cannot encode result")
		}
		if len(b)+1 <= budget {
			return append(b, '\n'), nil
		}
		if o.Full {
			break
		}
	}
	return nil, fmt.Errorf("stdout budget exceeded; use a smaller selection or --output")
}
func writeOutput(o options, data any) error {
	f, e := os.OpenFile(o.Output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return fmt.Errorf("cannot create exclusive result file")
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(o.Output)
		}
	}()
	if json.NewEncoder(f).Encode(map[string]any{"tool": o.Tool, "arguments": o.Arguments, "data": data}) != nil {
		return fmt.Errorf("cannot write result file")
	}
	if f.Close() != nil {
		return fmt.Errorf("cannot finish result file")
	}
	ok = true
	return nil
}

const usageText = `Usage:
  inspect db --database DB --table TABLE --columns a,b [--filter column=value] [--limit 200]
  inspect file [--project PROJECT] --source ALIAS --file relative/path [--offset 0] [--limit 8192] [--encoding utf-8|base64]
  inspect file [--project PROJECT] --source ALIAS --file relative/path --match TEXT [--max-lines 50]
  inspect schema [--database DB] [--table TABLE]
  inspect sources [--project PROJECT] [--source ALIAS] [--directory relative/subdir]
Output: --preview N (default 5), --summary [--group-by a,b], --full,
        --output FILE (full decoded JSON, exclusive 0600; stdout stays concise).
Connect: --profile FILE, or --url URL --token-env NAME / --token-file FILE;
         SSH: --host HOST --user USER [--key FILE] --known-hosts FILE
              [--binary ABSOLUTE_PATH] [--config ABSOLUTE_PATH].
Other: --timeout 20s. Connection/output flags follow the command.
Default stdout <=8192 bytes; --full <=65536. Omissions are marked.
Counts describe this query; reaching --limit makes the total unknown.
File pages use raw byte offsets; match scans only the last 256 KiB.
A shortened content preview provides preview_next_offset; use --full/--output for the full page.
No arbitrary SQL, COUNT, or database pagination is supported.
`

func run(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
		_, err := io.WriteString(stdout, usageText)
		return err
	}
	o, e := parseOptions(args)
	if e == flag.ErrHelp {
		_, err := io.WriteString(stdout, usageText)
		return err
	}
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	session, e := connect(ctx, o.Profile)
	if e != nil {
		return e
	}
	closed := false
	defer func() {
		if !closed {
			_ = session.Close()
		}
	}()
	tools, e := session.ListTools(ctx, nil)
	if e != nil {
		return fmt.Errorf("MCP tool discovery failed")
	}
	found := false
	for _, t := range tools.Tools {
		found = found || t.Name == o.Tool
	}
	if !found {
		return fmt.Errorf("requested MCP tool %s unavailable; server upgrade required", o.Tool)
	}
	response, e := session.CallTool(ctx, &mcp.CallToolParams{Name: o.Tool, Arguments: o.Arguments})
	if e != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("MCP request timed out or cancelled")
		}
		return fmt.Errorf("MCP protocol request failed; no successful result")
	}
	data, e := decoded(response)
	if e != nil {
		return e
	}
	out, e := present(o, data)
	if e != nil {
		return e
	}
	// CommandTransport.Close waits for SSH's exit status. Do not emit success
	// or create a result file when the subprocess exits unsuccessfully.
	e = session.Close()
	closed = true
	if e != nil {
		return fmt.Errorf("MCP transport did not close successfully; result withheld")
	}
	if o.Output != "" {
		if e := writeOutput(o, data); e != nil {
			return e
		}
	}
	_, e = stdout.Write(out)
	return e
}
func main() {
	if e := run(context.Background(), os.Args[1:], os.Stdout); e != nil {
		_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"ok": false, "error": e.Error()})
		os.Exit(1)
	}
}
