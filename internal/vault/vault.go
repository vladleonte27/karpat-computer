package vault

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

type ItemKind string

const (
	KindLogin   ItemKind = "login"
	KindContact ItemKind = "contact"
	KindAPIKey  ItemKind = "api_key"
)

// Item stores one encrypted credential or contact record inside vault.enc.
// Plaintext Password and Secret are NEVER serialized in RedactedItem responses.
type Item struct {
	ID        string    `json:"id"`
	Kind      ItemKind  `json:"kind"`
	Domain    string    `json:"domain,omitempty"`
	Label     string    `json:"label"`
	Username  string    `json:"username,omitempty"`
	Password  string    `json:"password,omitempty"`
	Email     string    `json:"email,omitempty"`
	Phone     string    `json:"phone,omitempty"`
	FullName  string    `json:"full_name,omitempty"`
	Address   string    `json:"address,omitempty"`
	Secret    string    `json:"secret,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RedactedItem is safe to return to the viewer list and to LLM MCP tools (zero secret exposure).
type RedactedItem struct {
	ID          string    `json:"id"`
	Kind        ItemKind  `json:"kind"`
	Domain      string    `json:"domain,omitempty"`
	Label       string    `json:"label"`
	Username    string    `json:"username,omitempty"`
	Email       string    `json:"email,omitempty"`
	FullName    string    `json:"full_name,omitempty"`
	HasPassword bool      `json:"has_password,omitempty"`
	HasSecret   bool      `json:"has_secret,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type diskEnvelope struct {
	Version int    `json:"v"`
	SaltHex string `json:"salt"`
	Nonce   string `json:"nonce"`
	Data    string `json:"data"`
}

// Store is a zero-dependency local AES-256-GCM encrypted credential vault stored on the user's VPS.
type Store struct {
	mu     sync.RWMutex
	path   string
	secret string
	items  map[string]Item
}

func NewStore(path, masterSecret string) (*Store, error) {
	if strings.TrimSpace(masterSecret) == "" {
		return nil, fmt.Errorf("vault master secret required")
	}
	s := &Store{
		path:   path,
		secret: masterSecret,
		items:  make(map[string]Item),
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

func (s *Store) Upsert(it Item) (RedactedItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if it.Kind == "" {
		it.Kind = KindLogin
	}
	if it.ID == "" {
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		it.ID = "vlt-" + hex.EncodeToString(b)
	}
	it.Domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(it.Domain)), "www.")
	it.Label = strings.TrimSpace(it.Label)
	if it.Label == "" {
		if it.Domain != "" {
			it.Label = it.Domain
		} else if it.FullName != "" {
			it.Label = it.FullName
		} else {
			it.Label = it.ID
		}
	}
	// Preserve existing password/secret if updating metadata without replacing secret
	if prev, ok := s.items[it.ID]; ok {
		if it.Password == "" {
			it.Password = prev.Password
		}
		if it.Secret == "" {
			it.Secret = prev.Secret
		}
	}
	it.UpdatedAt = time.Now().UTC()
	s.items[it.ID] = it
	if err := s.saveLocked(); err != nil {
		return RedactedItem{}, err
	}
	return redact(it), nil
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return fmt.Errorf("vault item %q not found", id)
	}
	delete(s.items, id)
	return s.saveLocked()
}

// ListRedacted returns metadata for all items without ever exposing passwords or API secrets.
func (s *Store) ListRedacted(kindFilter ItemKind) []RedactedItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RedactedItem, 0, len(s.items))
	for _, it := range s.items {
		if kindFilter != "" && it.Kind != kindFilter {
			continue
		}
		out = append(out, redact(it))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// ResolveField retrieves one specific field for direct CDP autofill inside the Go daemon.
// It accepts either an exact item ID or a domain name.
func (s *Store) ResolveField(idOrDomain, field string) (value string, label string, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var found *Item
	if it, ok := s.items[idOrDomain]; ok {
		cp := it
		found = &cp
	} else {
		want := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(idOrDomain)), "www.")
		for _, it := range s.items {
			if it.Domain != "" && (it.Domain == want || strings.HasSuffix(want, "."+it.Domain)) {
				cp := it
				found = &cp
				break
			}
		}
	}
	if found == nil {
		return "", "", fmt.Errorf("no vault item matches %q", idOrDomain)
	}

	switch strings.ToLower(strings.TrimSpace(field)) {
	case "username", "user":
		value = found.Username
		if value == "" {
			value = found.Email
		}
	case "password", "pass":
		value = found.Password
	case "email":
		value = found.Email
		if value == "" {
			value = found.Username
		}
	case "phone":
		value = found.Phone
	case "full_name", "name":
		value = found.FullName
	case "address":
		value = found.Address
	case "secret", "api_key", "token":
		value = found.Secret
	default:
		return "", "", fmt.Errorf("unknown vault field %q", field)
	}
	if value == "" {
		return "", "", fmt.Errorf("vault item %q has empty %q field", found.Label, field)
	}
	return value, found.Label + " (" + field + ")", nil
}

func redact(it Item) RedactedItem {
	return RedactedItem{
		ID:          it.ID,
		Kind:        it.Kind,
		Domain:      it.Domain,
		Label:       it.Label,
		Username:    it.Username,
		Email:       it.Email,
		FullName:    it.FullName,
		HasPassword: it.Password != "",
		HasSecret:   it.Secret != "",
		UpdatedAt:   it.UpdatedAt,
	}
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	plain, err := json.Marshal(s.items)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	key := pbkdf2SHA256([]byte(s.secret), salt, 60000, 32)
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
	sealed := gcm.Seal(nil, nonce, plain, []byte("karpat-vault-v1"))
	env := diskEnvelope{
		Version: 1,
		SaltHex: hex.EncodeToString(salt),
		Nonce:   hex.EncodeToString(nonce),
		Data:    hex.EncodeToString(sealed),
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, raw, 0o600)
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var env diskEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("vault parse: %w", err)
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
	key := pbkdf2SHA256([]byte(s.secret), salt, 60000, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	plain, err := gcm.Open(nil, nonce, sealed, []byte("karpat-vault-v1"))
	if err != nil {
		return fmt.Errorf("vault decrypt failed (wrong token/master key?): %w", err)
	}
	return json.Unmarshal(plain, &s.items)
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2-HMAC-SHA256 in pure Go stdlib (zero external deps).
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
