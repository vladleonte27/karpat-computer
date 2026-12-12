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
	"net/url"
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
	Version    int    `json:"v"`
	Iterations int    `json:"iter,omitempty"`
	SaltHex    string `json:"salt"`
	Nonce      string `json:"nonce"`
	Data       string `json:"data"`
}

const (
	legacyPBKDF2Iterations = 60000
	pbkdf2Iterations       = 210000
)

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

// MatchDomain returns redacted vault items whose saved Domain matches rawURL's host.
// Used by computer_observe to tell the agent which logins are ready for zero-knowledge autofill.
func (s *Store) MatchDomain(rawURL string) []RedactedItem {
	host := NormalizeHost(rawURL)
	if host == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []RedactedItem
	for _, it := range s.items {
		if it.Domain != "" && HostMatchesDomain(host, it.Domain) {
			out = append(out, redact(it))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// NormalizeHost extracts a lowercase, www.-stripped hostname from a URL or bare host string.
func NormalizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			s = u.Hostname()
		}
	} else {
		if idx := strings.IndexByte(s, '/'); idx >= 0 {
			s = s[:idx]
		}
		if idx := strings.IndexByte(s, ':'); idx >= 0 {
			s = s[:idx]
		}
	}
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "www.")
}

// HostMatchesDomain enforces domain-scoped credential binding:
// a secret stored for itemDomain may ONLY be injected into an exact host match,
// a subdomain of itemDomain, or a sibling subdomain sharing the same registrable base
// (e.g. login.cloudflare.com <-> dash.cloudflare.com), NEVER an unrelated domain.
func HostMatchesDomain(pageHost, itemDomain string) bool {
	p := NormalizeHost(pageHost)
	d := NormalizeHost(itemDomain)
	if d == "" {
		return true
	}
	if p == "" {
		return false
	}
	if p == d || strings.HasSuffix(p, "."+d) || strings.HasSuffix(d, "."+p) {
		return true
	}
	return registrableRoot(p) != "" && registrableRoot(p) == registrableRoot(d)
}

func registrableRoot(host string) string {
	parts := strings.Split(host, ".")
	if len(parts) < 2 {
		return ""
	}
	// Handle common 2-label public suffixes (co.uk, com.au, co.jp, com.br, co.nz, org.uk).
	last2 := parts[len(parts)-2] + "." + parts[len(parts)-1]
	if len(parts) >= 3 && (last2 == "co.uk" || last2 == "org.uk" || last2 == "com.au" || last2 == "co.jp" || last2 == "com.br" || last2 == "co.nz") {
		return parts[len(parts)-3] + "." + last2
	}
	return last2
}

func isSecretField(field string) bool {
	switch strings.ToLower(strings.TrimSpace(field)) {
	case "password", "pass", "secret", "api_key", "token":
		return true
	default:
		return false
	}
}

func (s *Store) findLocked(idOrDomain string) *Item {
	if it, ok := s.items[idOrDomain]; ok {
		cp := it
		return &cp
	}
	want := NormalizeHost(idOrDomain)
	if want == "" {
		return nil
	}
	var best *Item
	for _, it := range s.items {
		if it.Domain != "" && HostMatchesDomain(want, it.Domain) {
			if best == nil || it.UpdatedAt.After(best.UpdatedAt) {
				cp := it
				best = &cp
			}
		}
	}
	return best
}

// ResolveField retrieves one specific field for direct CDP autofill inside the Go daemon.
// It accepts either an exact item ID or a domain name.
func (s *Store) ResolveField(idOrDomain, field string) (value string, label string, err error) {
	v, lbl, _, err := s.ResolveForHost(idOrDomain, field, "")
	return v, lbl, err
}

// ResolveForHost enforces strict domain binding before returning a password or API secret
// when activePageURL is non-empty, preventing prompt-injection credential exfiltration to
// attacker-controlled phishing domains.
func (s *Store) ResolveForHost(idOrDomain, field, activePageURL string) (value string, label string, itemDomain string, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	found := s.findLocked(idOrDomain)
	if found == nil {
		return "", "", "", fmt.Errorf("no vault item matches %q", idOrDomain)
	}
	if activePageURL != "" && isSecretField(field) && found.Domain != "" {
		if !HostMatchesDomain(activePageURL, found.Domain) {
			return "", "", found.Domain, fmt.Errorf("STOP [vault_domain_mismatch]: refusing to inject secret for %q into unrelated page host %q", found.Domain, NormalizeHost(activePageURL))
		}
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
		return "", "", found.Domain, fmt.Errorf("unknown vault field %q", field)
	}
	if value == "" {
		return "", "", found.Domain, fmt.Errorf("vault item %q has empty %q field", found.Label, field)
	}
	return value, found.Label + " (" + field + ")", found.Domain, nil
}

// ResolveLoginForHost resolves both username and password for one-call autonomous login,
// enforcing strict domain binding against activePageURL.
func (s *Store) ResolveLoginForHost(idOrDomain, activePageURL string) (username, password, label string, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	key := strings.TrimSpace(idOrDomain)
	if key == "" {
		key = NormalizeHost(activePageURL)
	}
	found := s.findLocked(key)
	if found == nil {
		return "", "", "", fmt.Errorf("no vault login matches %q", key)
	}
	if activePageURL != "" && found.Domain != "" && !HostMatchesDomain(activePageURL, found.Domain) {
		return "", "", "", fmt.Errorf("STOP [vault_domain_mismatch]: refusing to inject login for %q into unrelated page host %q", found.Domain, NormalizeHost(activePageURL))
	}
	username = found.Username
	if username == "" {
		username = found.Email
	}
	password = found.Password
	if username == "" && password == "" {
		return "", "", "", fmt.Errorf("vault item %q has no username or password", found.Label)
	}
	return username, password, found.Label, nil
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

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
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
	defer zeroBytes(plain)
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	key := pbkdf2SHA256([]byte(s.secret), salt, pbkdf2Iterations, 32)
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
	sealed := gcm.Seal(nil, nonce, plain, []byte("karpat-vault-v1"))
	env := diskEnvelope{
		Version:    1,
		Iterations: pbkdf2Iterations,
		SaltHex:    hex.EncodeToString(salt),
		Nonce:      hex.EncodeToString(nonce),
		Data:       hex.EncodeToString(sealed),
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	// Atomic 0600 write via temp file + rename so crashes never corrupt vault.enc.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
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
	iters := env.Iterations
	if iters < legacyPBKDF2Iterations {
		iters = legacyPBKDF2Iterations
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
	plain, err := gcm.Open(nil, nonce, sealed, []byte("karpat-vault-v1"))
	if err != nil {
		return fmt.Errorf("vault decrypt failed (wrong token/master key?): %w", err)
	}
	defer zeroBytes(plain)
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
