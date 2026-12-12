package memory

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Entry is one persistent cross-agent memory item stored encrypted on the VPS.
// Shared seamlessly across OpenCode, Claude Code, Codex, Cursor, and Gemini CLI sessions.
type Entry struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Scope     string    `json:"scope,omitempty"` // optional domain or project namespace (e.g. "karpat.cloud", "global")
	Tags      []string  `json:"tags,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type diskEnvelope struct {
	Version    int    `json:"v"`
	Iterations int    `json:"iter"`
	SaltHex    string `json:"salt"`
	Nonce      string `json:"nonce"`
	Data       string `json:"data"`
}

const pbkdf2Iter = 120000

// Store is an encrypted-at-rest (AES-256-GCM) persistent shared memory store on the VPS.
type Store struct {
	mu      sync.RWMutex
	path    string
	secret  string
	entries map[string]Entry
}

func NewStore(path, masterSecret string) (*Store, error) {
	if strings.TrimSpace(masterSecret) == "" {
		return nil, fmt.Errorf("memory master secret required")
	}
	s := &Store{
		path:    path,
		secret:  masterSecret,
		entries: make(map[string]Entry),
	}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if err := s.load(); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) Put(e Entry) (Entry, error) {
	e.Key = strings.TrimSpace(e.Key)
	e.Value = strings.TrimSpace(e.Value)
	e.Scope = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(e.Scope)), "www.")
	if e.Key == "" {
		return Entry{}, fmt.Errorf("memory key required")
	}
	if e.Value == "" {
		return Entry{}, fmt.Errorf("memory value required")
	}
	if e.Scope == "" {
		e.Scope = "global"
	}
	var cleanTags []string
	for _, t := range e.Tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" {
			cleanTags = append(cleanTags, t)
		}
	}
	e.Tags = cleanTags
	e.UpdatedAt = time.Now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[e.Key] = e
	if err := s.saveLocked(); err != nil {
		return Entry{}, err
	}
	return e, nil
}

func (s *Store) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[key]; !ok {
		return fmt.Errorf("memory key %q not found", key)
	}
	delete(s.entries, key)
	return s.saveLocked()
}

func (s *Store) List(scope string, limit int) []Entry {
	sc := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(scope)), "www.")
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Entry
	for _, e := range s.entries {
		if sc != "" && sc != "all" && e.Scope != sc {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Recall searches memories by keyword query and optional scope, ranking exact key/scope matches first.
func (s *Store) Recall(query, scope string, limit int) []Entry {
	if limit <= 0 {
		limit = 15
	}
	q := strings.ToLower(strings.TrimSpace(query))
	sc := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(scope)), "www.")
	tokens := strings.Fields(q)

	s.mu.RLock()
	defer s.mu.RUnlock()

	type scored struct {
		entry Entry
		score int
	}
	var hits []scored
	for _, e := range s.entries {
		if sc != "" && sc != "all" && e.Scope != sc && e.Scope != "global" {
			continue
		}
		if len(tokens) == 0 {
			hits = append(hits, scored{entry: e, score: 1})
			continue
		}
		hay := strings.ToLower(e.Key + " " + e.Scope + " " + strings.Join(e.Tags, " ") + " " + e.Value)
		scVal := 0
		for _, tok := range tokens {
			if strings.Contains(strings.ToLower(e.Key), tok) {
				scVal += 4
			}
			if strings.Contains(strings.ToLower(e.Scope), tok) {
				scVal += 3
			}
			if strings.Contains(hay, tok) {
				scVal += 1
			}
		}
		if scVal > 0 {
			hits = append(hits, scored{entry: e, score: scVal})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].entry.UpdatedAt.After(hits[j].entry.UpdatedAt)
	})
	out := make([]Entry, 0, min(limit, len(hits)))
	for i := 0; i < len(hits) && i < limit; i++ {
		out = append(out, hits[i].entry)
	}
	return out
}

// MatchHost returns memories whose scope matches a browser URL host (excluding generic "global" entries).
func (s *Store) MatchHost(rawURL string, limit int) []Entry {
	host := strings.ToLower(strings.TrimSpace(rawURL))
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	host = strings.TrimPrefix(host, "www.")
	if host == "" {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Entry
	for _, e := range s.entries {
		if e.Scope == "" || e.Scope == "global" {
			continue
		}
		if e.Scope == host || strings.HasSuffix(host, "."+e.Scope) || strings.HasSuffix(e.Scope, "."+host) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	plain, err := json.Marshal(s.entries)
	if err != nil {
		return err
	}
	defer zeroBytes(plain)
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	key := pbkdf2SHA256([]byte(s.secret), salt, pbkdf2Iter, 32)
	defer zeroBytes(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := gcm.Seal(nil, nonce, plain, []byte("karpat-memory-v1"))
	env := diskEnvelope{
		Version:    1,
		Iterations: pbkdf2Iter,
		SaltHex:    hex.EncodeToString(salt),
		Nonce:      hex.EncodeToString(nonce),
		Data:       hex.EncodeToString(sealed),
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var env diskEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("memory parse: %w", err)
	}
	salt, err := hex.DecodeString(env.SaltHex)
	if err != nil {
		return err
	}
	nonce, err := hex.DecodeString(env.Nonce)
	if err != nil {
		return err
	}
	sealed, err := hex.DecodeString(env.Data)
	if err != nil {
		return err
	}
	iters := env.Iterations
	if iters < 60000 {
		iters = 60000
	}
	key := pbkdf2SHA256([]byte(s.secret), salt, iters, 32)
	defer zeroBytes(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	plain, err := gcm.Open(nil, nonce, sealed, []byte("karpat-memory-v1"))
	if err != nil {
		return fmt.Errorf("memory decrypt failed: %w", err)
	}
	defer zeroBytes(plain)
	return json.Unmarshal(plain, &s.entries)
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	hashLen := 32
	numBlocks := (keyLen + hashLen - 1) / hashLen
	var out []byte
	var blk [4]byte
	for i := 1; i <= numBlocks; i++ {
		binary.BigEndian.PutUint32(blk[:], uint32(i))
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write(blk[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for j := 1; j < iter; j++ {
			mac := hmac.New(sha256.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for k := range t {
				t[k] ^= u[k]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}
