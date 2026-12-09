package tools

import (
	"errors"
	"os"
	"path/filepath"
)

type miseWorkspace struct{ directory, cache string }

func (i miseInvocation) workspace(cacheRoot string) (*miseWorkspace, error) {
	directory, err := os.MkdirTemp("", "pandbox-mise-command-")
	if err != nil {
		return nil, i.launchFailure(err, "")
	}
	w := &miseWorkspace{directory: directory, cache: filepath.Join(directory, "cache")}
	if i.Config != nil {
		if err := os.WriteFile(filepath.Join(directory, "mise.toml"), i.Config, 0o600); err != nil {
			w.cleanup()
			return nil, i.launchFailure(err, "")
		}
	}
	if err := w.privateCache(cacheRoot); err != nil {
		w.cleanup()
		return nil, i.launchFailure(err, "mise cache")
	}
	return w, nil
}

func (w *miseWorkspace) privateCache(root string) error {
	if root == "" {
		return nil
	}
	if !filepath.IsAbs(root) {
		return errors.New("mise cache root is not absolute")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	directory, err := os.MkdirTemp(root, "pandbox-mise-cache-")
	if err != nil {
		return err
	}
	w.cache = directory
	return nil
}

func (w *miseWorkspace) cleanup() {
	// Only the directories allocated by this invocation are disposable. The
	// configured executable cache root may be shared and is never removed.
	if w.cache != "" {
		_ = os.RemoveAll(w.cache)
	}
	_ = os.RemoveAll(w.directory)
}

func (w *miseWorkspace) environment(searchPath string, configured bool) []string {
	directory := w.directory
	values := []string{
		"PATH=" + searchPath, "HOME=" + directory,
		"XDG_CONFIG_HOME=" + filepath.Join(directory, "config"), "MISE_CONFIG_DIR=" + filepath.Join(directory, "config"),
		"MISE_DATA_DIR=" + filepath.Join(directory, "data"), "MISE_CACHE_DIR=" + w.cache,
		"MISE_STATE_DIR=" + filepath.Join(directory, "state"), "MISE_USE_VERSIONS_HOST=0", "MISE_TRUSTED_CONFIG_PATHS=" + directory,
		"MISE_ALL_COMPILE=0", "MISE_NODE_COMPILE=0",
	}
	if !configured {
		values = append(values, "MISE_NO_CONFIG=1")
	}
	return values
}
