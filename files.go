package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"
	"unicode/utf8"
)

const maxFilePageBytes = 16 * 1024

type FileInput struct {
	Project  string `json:"project,omitempty"`
	Source   string `json:"source"`
	File     string `json:"file"`
	Offset   int64  `json:"offset,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	Match    string `json:"match,omitempty"`
	MaxLines int    `json:"max_lines,omitempty"`
}

func openAllowedFile(c Config, project, source, file string) (*os.File, os.FileInfo, error) {
	if source == "" || !validLogPath(file) {
		return nil, nil, fmt.Errorf("source/file not allowed")
	}
	sources, err := selectLogSources(c, project, source)
	if err != nil {
		return nil, nil, err
	}
	var policy LogSource
	for _, source := range sources {
		policy = source.LogSource
	}
	if len(policy.Files) > 0 && !slices.Contains(policy.Files, file) {
		return nil, nil, fmt.Errorf("source/file not allowed")
	}
	root, err := os.OpenRoot(policy.Root)
	if err != nil {
		return nil, nil, logAccessError("root", err)
	}
	defer root.Close()
	f, err := root.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, logAccessError("file", err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("regular file required")
	}
	return f, info, nil
}

// UTF-8 pages stop before an incomplete final rune, never replace invalid bytes.
func textPage(data []byte, eof bool) ([]byte, error) {
	for pos := 0; pos < len(data); {
		_, size := utf8.DecodeRune(data[pos:])
		if size == 1 && data[pos] >= utf8.RuneSelf {
			if !eof && !utf8.FullRune(data[pos:]) {
				return data[:pos], nil
			}
			return nil, fmt.Errorf("invalid UTF-8 or offset is not a character boundary; use next_offset or encoding=base64 without match")
		}
		pos += size
	}
	return data, nil
}

// One tool reads pages or performs a bounded literal tail match; it never writes files.
func readFile(ctx context.Context, c Config, in FileInput) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if in.Match != "" {
		if in.Offset != 0 || in.Limit != 0 || (in.Encoding != "" && in.Encoding != "utf-8") {
			return nil, fmt.Errorf("match mode uses max_lines; omit offset, byte limit and encoding")
		}
		result, err := searchLog(ctx, c, LogInput{Project: in.Project, Source: in.Source, File: in.File, Match: in.Match, Limit: in.MaxLines})
		if err != nil {
			return nil, err
		}
		return map[string]any{"mode": "match", "lines": result.Lines, "start_offset": result.StartOffset, "end_offset": result.EndOffset, "truncated": result.Truncated}, nil
	}
	if in.MaxLines != 0 {
		return nil, fmt.Errorf("max_lines requires match")
	}
	if in.Encoding == "" {
		in.Encoding = "utf-8"
	}
	if in.Encoding != "utf-8" && in.Encoding != "base64" {
		return nil, fmt.Errorf("encoding must be utf-8 or base64")
	}
	if in.Limit == 0 {
		in.Limit = 8192
	}
	minimum := 1
	if in.Encoding == "utf-8" {
		minimum = utf8.UTFMax
	}
	if in.Offset < 0 || in.Limit < minimum || in.Limit > maxFilePageBytes {
		return nil, fmt.Errorf("offset must be nonnegative; byte limit must be 4..16384 for utf-8 or 1..16384 for base64")
	}
	f, info, err := openAllowedFile(c, in.Project, in.Source, in.File)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if in.Offset > info.Size() {
		return nil, fmt.Errorf("offset exceeds file size")
	}
	count := min(int64(in.Limit), info.Size()-in.Offset)
	data := make([]byte, int(count))
	n, err := f.ReadAt(data, in.Offset)
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("file read failed")
	}
	data = data[:n]
	reachedEnd := in.Offset+int64(n) >= info.Size() || err == io.EOF
	if in.Encoding == "utf-8" {
		data, err = textPage(data, reachedEnd)
		if err != nil {
			return nil, err
		}
	}
	available := n
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		content := string(data)
		if in.Encoding == "base64" {
			content = base64.StdEncoding.EncodeToString(data)
		}
		out := map[string]any{"mode": "read", "encoding": in.Encoding, "content": content, "offset": in.Offset, "next_offset": in.Offset + int64(len(data)), "bytes_read": len(data), "size": info.Size(), "eof": reachedEnd && len(data) == available}
		size, err := responseSize(out)
		if err == nil && size <= responseBytes {
			return out, nil
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("response too large; narrow query")
		}
		data = data[:len(data)/2]
		if in.Encoding == "utf-8" {
			data, _ = textPage(data, false)
		}
	}
}
