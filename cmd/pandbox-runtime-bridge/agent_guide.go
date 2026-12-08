//go:build linux

package main

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const guideStart = "<!-- pandbox-environment:start -->"
const guideEnd = "<!-- pandbox-environment:end -->"
const maxInstructionFiles = 8

func maintainAgentGuide(rootPath, name string, files []string, source io.Reader) error {
	if len(files) == 0 || len(files) > maxInstructionFiles {
		return errors.New("agent instruction precedence is invalid")
	}
	seen := map[string]bool{}
	for _, file := range files {
		if file == "." || file == ".." || filepath.Base(file) != file || strings.ContainsAny(file, "\\\x00") || seen[file] {
			return errors.New("agent instruction file is invalid")
		}
		seen[file] = true
	}
	if !validScopedPath(rootPath, name) {
		return errors.New("agent context directory is invalid")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	prefix := ""
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		info, e := root.Lstat(prefix)
		if errors.Is(e, os.ErrNotExist) {
			if e = root.Mkdir(prefix, 0o700); e != nil && !errors.Is(e, os.ErrExist) {
				return e
			}
			info, e = root.Lstat(prefix)
		}
		if e != nil {
			return e
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("agent context directory must not be a symlink")
		}
	}
	home, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer home.Close()
	read := func(file string) (string, error) {
		info, e := home.Lstat(file)
		if errors.Is(e, os.ErrNotExist) {
			return "", nil
		}
		if e != nil {
			return "", e
		}
		if !info.Mode().IsRegular() || info.Size() > 32768 {
			return "", errors.New("agent instruction target must be a bounded regular file")
		}
		f, e := home.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if e != nil {
			return "", e
		}
		defer f.Close()
		metadata, e := f.Stat()
		if e != nil {
			return "", e
		}
		if !metadata.Mode().IsRegular() || metadata.Size() > 32768 {
			return "", errors.New("agent instruction target must be a bounded regular file")
		}
		data, e := io.ReadAll(io.LimitReader(f, 32769))
		if len(data) > 32768 {
			return "", errors.New("agent instructions exceed their bounded size")
		}
		return string(data), e
	}
	var file, content string
	selected := 0
	for i, candidate := range files {
		file = candidate
		content, err = read(file)
		if err != nil {
			return err
		}
		selected = i
		if strings.TrimSpace(content) != "" {
			break
		}
	}
	block, err := io.ReadAll(io.LimitReader(source, 1537))
	if err != nil {
		return err
	}
	if len(block) > 1536 || !strings.HasPrefix(string(block), guideStart) || !strings.HasSuffix(strings.TrimSpace(string(block)), guideEnd) {
		return errors.New("agent context block is invalid")
	}
	start, end := strings.Index(content, guideStart), strings.Index(content, guideEnd)
	if (start < 0) != (end < 0) || start >= 0 && (end < start || strings.Count(content, guideStart) != 1 || strings.Count(content, guideEnd) != 1) {
		return errors.New("agent context block is invalid")
	}
	result := string(block) + "\n" + content
	if start >= 0 {
		result = content[:start] + string(block) + strings.TrimPrefix(content[end+len(guideEnd):], "\n")
	}
	if len(result) > 32768 {
		return errors.New("agent instructions exceed their bounded size")
	}
	if result == content {
		// Every launch refreshes the guide; an unchanged file keeps its inode and mtime.
		return nil
	}
	temp := ".pandbox-agent-guide-" + strings.ToLower(rand.Text())
	f, err := home.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer home.Remove(temp)
	if _, err = f.WriteString(result); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	latest, err := read(file)
	if err != nil {
		return err
	}
	if latest != content {
		return errors.New("agent instructions changed during materialization")
	}
	for _, candidate := range files[:selected] {
		earlier, err := read(candidate)
		if err != nil {
			return err
		}
		if strings.TrimSpace(earlier) != "" {
			return errors.New("agent instruction precedence changed during materialization")
		}
	}
	return home.Rename(temp, file)
}
