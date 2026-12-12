package library

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Artifact describes a workspace or download file exposed in the /view Artifact Library drawer.
type Artifact struct {
	Path      string    `json:"path"`      // relative path inside root
	Name      string    `json:"name"`
	Category  string    `json:"category"`  // "media", "page", "file"
	SizeBytes int64     `json:"size_bytes"`
	ModTime   time.Time `json:"mod_time"`
}

// Indexer lists and safely serves files from the agent's artifact/workspace folder (path-traversal proof).
type Indexer struct {
	root string
}

func NewIndexer(root string) (*Indexer, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("library root directory required")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &Indexer{root: abs}, nil
}

func (idx *Indexer) Root() string { return idx.root }

// List scans up to 200 most recently modified files matching optional category & search query.
func (idx *Indexer) List(category, query string) ([]Artifact, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	cat := strings.ToLower(strings.TrimSpace(category))

	var items []Artifact
	_ = filepath.WalkDir(idx.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != idx.root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "Cache" || name == "Code Cache") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel, err := filepath.Rel(idx.root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		c := classifyExt(filepath.Ext(d.Name()))
		if cat != "" && cat != "all" && c != cat {
			return nil
		}
		if q != "" && !strings.Contains(strings.ToLower(rel), q) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		items = append(items, Artifact{
			Path:      rel,
			Name:      d.Name(),
			Category:  c,
			SizeBytes: info.Size(),
			ModTime:   info.ModTime().UTC(),
		})
		return nil
	})

	sort.Slice(items, func(i, j int) bool {
		return items[i].ModTime.After(items[j].ModTime)
	})
	if len(items) > 200 {
		items = items[:200]
	}
	return items, nil
}

// ResolveSafe validates a relative path and ensures it stays strictly inside root,
// resolving symlinks and blocking vault/key material.
func (idx *Indexer) ResolveSafe(rel string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimLeft(strings.TrimSpace(rel), "/")))
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("invalid artifact path")
	}
	baseLow := strings.ToLower(filepath.Base(cleaned))
	if baseLow == "vault.enc" || baseLow == ".token" || strings.HasSuffix(baseLow, ".enc") || strings.HasSuffix(baseLow, ".key") || strings.HasSuffix(baseLow, ".pem") {
		return "", fmt.Errorf("access to protected file denied")
	}
	realRoot, err := filepath.EvalSymlinks(idx.root)
	if err != nil {
		realRoot = idx.root
	}
	full := filepath.Join(idx.root, cleaned)
	abs, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if abs != idx.root && !strings.HasPrefix(abs, idx.root+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes library root")
	}
	realTarget, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("artifact not found")
	}
	if realTarget != realRoot && !strings.HasPrefix(realTarget, realRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("symlink escapes library root")
	}
	fi, err := os.Stat(realTarget)
	if err != nil || fi.IsDir() {
		return "", fmt.Errorf("artifact not found")
	}
	return realTarget, nil
}

// SaveBytes writes a named artifact (e.g. captured screenshot) inside the library root.
func (idx *Indexer) SaveBytes(rel string, data []byte) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimLeft(strings.TrimSpace(rel), "/")))
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("invalid path")
	}
	realRoot, err := filepath.EvalSymlinks(idx.root)
	if err != nil {
		realRoot = idx.root
	}
	full := filepath.Join(idx.root, cleaned)
	abs, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if abs != idx.root && !strings.HasPrefix(abs, idx.root+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes library root")
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return "", err
	}
	if realDir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		if realDir != realRoot && !strings.HasPrefix(realDir, realRoot+string(filepath.Separator)) {
			return "", fmt.Errorf("symlink escapes library root")
		}
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		return "", err
	}
	return filepath.ToSlash(cleaned), nil
}

func classifyExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".mp4", ".webm":
		return "media"
	case ".html", ".htm", ".md":
		return "page"
	default:
		return "file"
	}
}
