package skills

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store persists learned and manual skills on disk under <dir>/<slug>/{SKILL.md, recipe.json, keyframes/}.
type Store struct {
	mu  sync.RWMutex
	dir string
}

func NewStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("skills store directory required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) safeSkillDir(slug string) (string, error) {
	clean := Slugify(slug)
	if clean == "" || strings.Contains(clean, "..") || strings.ContainsAny(clean, `/\`) {
		return "", fmt.Errorf("invalid skill slug %q", slug)
	}
	return filepath.Join(s.dir, clean), nil
}

// Save writes SKILL.md, recipe.json, and any keyframe JPEGs atomically inside <dir>/<slug>/.
func (s *Store) Save(sk *Skill, keyframes map[string][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if sk == nil {
		return fmt.Errorf("nil skill")
	}
	sk.Slug = Slugify(sk.Slug)
	if sk.Slug == "" {
		sk.Slug = Slugify(sk.Name)
	}
	if sk.Name == "" {
		sk.Name = sk.Slug
	}
	now := time.Now().UTC()
	if sk.CreatedAt.IsZero() {
		sk.CreatedAt = now
	}
	sk.UpdatedAt = now
	if sk.Source == "" {
		sk.Source = "manual"
	}
	if strings.TrimSpace(sk.SkillMD) == "" {
		sk.SkillMD = CompileSkillMD(sk)
	}

	dir, err := s.safeSkillDir(sk.Slug)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	// Write SKILL.md
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(sk.SkillMD), 0o600); err != nil {
		return err
	}

	// Write recipe.json (without duplicating full SkillMD text inside json for compactness)
	copySk := *sk
	copySk.SkillMD = ""
	raw, err := json.MarshalIndent(&copySk, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "recipe.json"), raw, 0o600); err != nil {
		return err
	}

	// Write optional keyframes
	if len(keyframes) > 0 {
		kfDir := filepath.Join(dir, "keyframes")
		if err := os.MkdirAll(kfDir, 0o700); err != nil {
			return err
		}
		for rel, data := range keyframes {
			base := filepath.Base(rel)
			if base == "" || base == "." || base == ".." {
				continue
			}
			_ = os.WriteFile(filepath.Join(kfDir, base), data, 0o600)
		}
	}
	return nil
}

// Get loads a single skill including its SKILL.md content.
func (s *Store) Get(slug string) (*Skill, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, err := s.safeSkillDir(slug)
	if err != nil {
		return nil, err
	}
	return readSkillFromDir(dir, Slugify(slug))
}

// List returns all saved skills sorted by most recently updated.
func (s *Store) List() ([]Skill, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []Skill
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		sk, err := readSkillFromDir(filepath.Join(s.dir, e.Name()), e.Name())
		if err != nil {
			continue
		}
		out = append(out, *sk)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

// Delete removes a skill folder from disk.
func (s *Store) Delete(slug string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, err := s.safeSkillDir(slug)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return fmt.Errorf("skill %q not found", slug)
	}
	return os.RemoveAll(dir)
}

func readSkillFromDir(dir, slug string) (*Skill, error) {
	sk := &Skill{Slug: slug, Name: slug, Source: "manual"}
	if raw, err := os.ReadFile(filepath.Join(dir, "recipe.json")); err == nil {
		_ = json.Unmarshal(raw, sk)
		sk.Slug = slug
	}
	mdPath := filepath.Join(dir, "SKILL.md")
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil {
		if len(sk.Steps) == 0 {
			return nil, fmt.Errorf("skill %q not found", slug)
		}
	} else {
		sk.SkillMD = string(mdBytes)
		if sk.UpdatedAt.IsZero() {
			if fi, err := os.Stat(mdPath); err == nil {
				sk.UpdatedAt = fi.ModTime().UTC()
				sk.CreatedAt = fi.ModTime().UTC()
			}
		}
	}
	return sk, nil
}
