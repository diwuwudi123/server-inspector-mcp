package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

const scanBytes int64 = 256 * 1024
const responseBytes = 64 * 1024

// Results are a byte-bounded suffix snapshot, not a timestamp window.
type LogInput struct {
	Project string `json:"project,omitempty"`
	Source  string `json:"source"`
	File    string `json:"file"`
	Match   string `json:"match"`
	Limit   int    `json:"limit,omitempty"`
}
type LogResult struct {
	Lines       []string `json:"lines"`
	StartOffset int64    `json:"start_offset"`
	EndOffset   int64    `json:"end_offset"`
	Truncated   bool     `json:"truncated"`
}

type LogSourcesInput struct {
	Project   string `json:"project,omitempty"`
	Source    string `json:"source,omitempty"`
	Directory string `json:"directory,omitempty"`
}

type LogSourceInfo struct {
	Project            string   `json:"project,omitempty"`
	Source             string   `json:"source"`
	Description        string   `json:"description,omitempty"`
	ProjectDescription string   `json:"project_description,omitempty"`
	Root               string   `json:"root"`
	Directory          string   `json:"directory"`
	Files              []string `json:"files"`
	Directories        []string `json:"directories"`
	AllFiles           bool     `json:"all_files"`
	Truncated          bool     `json:"truncated"`
	Error              string   `json:"error,omitempty"`
}

// Relative nested files stay inside os.Root, including during symlink resolution.
func validLogPath(path string) bool {
	return path != "." && fs.ValidPath(path)
}

// New project/source names each occupy one component of the discovery key.
func validLogAlias(name string) bool {
	return validLogPath(name) && !strings.Contains(name, "/") && !strings.ContainsRune(name, 0) && utf8.ValidString(name)
}

type configuredLog struct {
	LogSource
	Project, Source, ProjectDescription string
}

// A bare source stays compatible only when it identifies exactly one root.
func selectLogSources(c Config, project, source string) (map[string]configuredLog, error) {
	out := map[string]configuredLog{}
	if project != "" {
		if _, ok := c.Projects[project]; !ok {
			return nil, fmt.Errorf("project not allowed")
		}
	}
	add := func(key string, entry configuredLog) error {
		if _, exists := out[key]; exists {
			return fmt.Errorf("conflicting log source names")
		}
		out[key] = entry
		return nil
	}
	if project == "" {
		for name, log := range c.Logs {
			if source == "" || source == name {
				if err := add(name, configuredLog{LogSource: log, Source: name}); err != nil {
					return nil, err
				}
			}
		}
	}
	for name, config := range c.Projects {
		if project != "" && project != name {
			continue
		}
		for alias, log := range config.Logs {
			if source != "" && source != alias {
				continue
			}
			if err := add(name+"/"+alias, configuredLog{LogSource: log, Project: name, Source: alias, ProjectDescription: config.Description}); err != nil {
				return nil, err
			}
		}
	}
	if source != "" {
		if len(out) == 0 {
			return nil, fmt.Errorf("source not allowed")
		}
		if len(out) > 1 {
			return nil, fmt.Errorf("source is ambiguous; specify project")
		}
	}
	return out, nil
}

// Return actionable OS categories without exposing paths or arbitrary error payloads.
func logAccessError(resource string, err error) error {
	reason := "I/O error"
	var pathError *fs.PathError
	// os.OpenRoot also uses a private, non-sentinel error for this condition.
	notDirectory := errors.As(err, &pathError) && pathError.Err.Error() == "not a directory"
	switch {
	case errors.Is(err, fs.ErrPermission):
		reason = "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		reason = "not found"
	case errors.Is(err, syscall.ENOTDIR) || notDirectory:
		reason = "not a directory"
	}
	return fmt.Errorf("log %s unavailable: %s", resource, reason)
}

// Discover one bounded directory level without following paths outside the configured root.
func logSources(ctx context.Context, c Config, in LogSourcesInput) (map[string]LogSourceInfo, error) {
	if in.Directory == "" {
		in.Directory = "."
	}
	if in.Directory != "." && !validLogPath(in.Directory) {
		return nil, fmt.Errorf("relative directory required")
	}
	sources, err := selectLogSources(c, in.Project, in.Source)
	if err != nil {
		return nil, err
	}

	out := map[string]LogSourceInfo{}
	for name, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info := LogSourceInfo{Project: source.Project, Source: source.Source, Description: source.Description, ProjectDescription: source.ProjectDescription, Root: source.Root, Directory: in.Directory, Files: []string{}, Directories: []string{}, AllFiles: len(source.Files) == 0}
		if !info.AllFiles {
			// A legacy files policy reveals only the configured files and their relative directories.
			for _, file := range source.Files {
				relative := file
				if in.Directory != "." {
					var ok bool
					relative, ok = strings.CutPrefix(file, in.Directory+"/")
					if !ok {
						continue
					}
				}
				child, _, nested := strings.Cut(relative, "/")
				if !nested {
					info.Files = append(info.Files, child)
				} else if !slices.Contains(info.Directories, child) {
					info.Directories = append(info.Directories, child)
				}
			}
			out[name] = info
			continue
		}
		entries, err := readLogDirectory(source.Root, in.Directory)
		if err != nil {
			info.Error = logAccessError("directory", err).Error()
			out[name] = info
			continue
		}
		info.Truncated = len(entries) > 200
		for i, entry := range entries {
			if i == 200 {
				break
			}
			if entry.IsDir() {
				info.Directories = append(info.Directories, entry.Name())
			} else {
				info.Files = append(info.Files, entry.Name())
			}
			out[name] = info
			if size, err := responseSize(out); err != nil || size > responseBytes-32 {
				if entry.IsDir() {
					info.Directories = info.Directories[:len(info.Directories)-1]
				} else {
					info.Files = info.Files[:len(info.Files)-1]
				}
				info.Truncated = true
				break
			}
		}
		out[name] = info
	}
	return out, nil
}

func readLogDirectory(rootPath, directory string) ([]os.DirEntry, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(directory, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(201)
	if err == io.EOF {
		err = nil
	}
	return entries, err
}

func searchLog(ctx context.Context, c Config, in LogInput) (LogResult, error) {
	out := LogResult{Lines: []string{}}
	sources, err := selectLogSources(c, in.Project, in.Source)
	if err != nil {
		return out, err
	}
	if in.Source == "" {
		return out, fmt.Errorf("source/file not allowed")
	}
	var s LogSource
	for _, source := range sources {
		s = source.LogSource
	}
	if !validLogPath(in.File) || (len(s.Files) > 0 && !slices.Contains(s.Files, in.File)) {
		return out, fmt.Errorf("source/file not allowed")
	}

	if len(in.Match) == 0 || len(in.Match) > 256 || !utf8.ValidString(in.Match) {
		return out, fmt.Errorf("match must be 1..256 UTF-8 bytes")
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	if in.Limit < 1 || in.Limit > 200 {
		return out, fmt.Errorf("limit must be 1..200")
	}
	// os.Root confines path resolution even across symlinks and rename races.
	root, e := os.OpenRoot(s.Root)
	if e != nil {
		return out, logAccessError("root", e)
	}
	defer root.Close()
	f, e := root.OpenFile(in.File, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return out, logAccessError("file", e)
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		return out, fmt.Errorf("regular file required")
	}
	out.EndOffset = st.Size()
	out.StartOffset = max(int64(0), st.Size()-scanBytes)
	out.Truncated = out.StartOffset > 0
	b := make([]byte, st.Size()-out.StartOffset)
	n, e := f.ReadAt(b, out.StartOffset)
	if e != nil && e != io.EOF {
		return out, fmt.Errorf("log read failed")
	}
	b = b[:n]
	if out.StartOffset > 0 {
		var previous [1]byte
		if _, e := f.ReadAt(previous[:], out.StartOffset-1); e != nil {
			return out, fmt.Errorf("log read failed")
		}
		if previous[0] != '\n' {
			if i := strings.IndexByte(string(b), '\n'); i >= 0 {
				b = b[i+1:]
			} else {
				b = nil
			}
		}
	}
	lines := strings.Split(string(b), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if e = ctx.Err(); e != nil {
			return out, e
		}
		line := lines[i]
		if !strings.Contains(line, in.Match) {
			continue
		}
		if len(out.Lines) == in.Limit {
			out.Truncated = true
			break
		}
		out.Lines = append(out.Lines, line)
		// Count JSON escaping and both MCP result representations before retaining a line.
		if size, err := responseSize(out); err != nil || size > responseBytes-32 {
			out.Lines = out.Lines[:len(out.Lines)-1]
			out.Truncated = true
			break
		}
	}
	slices.Reverse(out.Lines)
	return out, nil
}
