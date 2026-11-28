package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultRateLimitCooldown is applied when a 429 carries no usable Retry-After.
const defaultRateLimitCooldown = time.Minute

// Account is one upstream Command Code credential plus its ephemeral health
// state. Durable request/token counters live in the UsageTracker keyed by ID;
// everything here resets on restart.
type Account struct {
	ID      string
	Name    string
	APIKey  string
	Enabled bool
	Errors  atomic.Int64

	mu               sync.Mutex
	lastError        string
	lastErrorAt      time.Time
	lastUsedAt       time.Time
	rateLimitedUntil time.Time
	authFailures     int
}

func newAccount(name, apiKey string, enabled bool) *Account {
	return &Account{ID: accountID(apiKey), Name: name, APIKey: apiKey, Enabled: enabled}
}

// cloneAccount creates a stable replacement for admin mutations. Requests may
// still hold the previous account pointer after the pool lock is released.
func cloneAccount(a *Account) *Account {
	a.mu.Lock()
	defer a.mu.Unlock()
	clone := &Account{
		ID:               a.ID,
		Name:             a.Name,
		APIKey:           a.APIKey,
		Enabled:          a.Enabled,
		lastError:        a.lastError,
		lastErrorAt:      a.lastErrorAt,
		lastUsedAt:       a.lastUsedAt,
		rateLimitedUntil: a.rateLimitedUntil,
		authFailures:     a.authFailures,
	}
	clone.Errors.Store(a.Errors.Load())
	return clone
}

// accountID derives a stable identifier from the key so stats survive renames
// and the raw key never has to appear in persisted data or URLs.
func accountID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return "a" + hex.EncodeToString(sum[:4])
}

func (a *Account) MaskedKey() string {
	if len(a.APIKey) > 12 {
		return a.APIKey[:6] + "…" + a.APIKey[len(a.APIKey)-4:]
	}
	return strings.Repeat("*", len(a.APIKey))
}

func (a *Account) RateLimited(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.rateLimitedUntil)
}

func (a *Account) RecordSuccess() {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastUsedAt = now
	a.lastError = ""
	a.lastErrorAt = time.Time{}
	a.authFailures = 0
}

func (a *Account) RecordFailure(err error) {
	now := time.Now()
	a.Errors.Add(1)

	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastError = err.Error()
	a.lastErrorAt = now

	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		switch {
		case upstreamErr.Code == zenFreeUsageLimitCode:
			// Free-model quota: the key still serves paid models, so a
			// cooldown here would take the whole account offline for hours.
		case upstreamErr.Status == http.StatusTooManyRequests:
			cooldown := defaultRateLimitCooldown
			if seconds, parseErr := strconv.Atoi(upstreamErr.RetryAfter); parseErr == nil && seconds > 0 {
				cooldown = time.Duration(seconds) * time.Second
			}
			a.rateLimitedUntil = now.Add(cooldown)
		case upstreamErr.Code == "upgrade_required":
			// Plan gate (e.g. /provider/* on a Go plan): the key itself is fine.
		case upstreamErr.Status == http.StatusUnauthorized || upstreamErr.Status == http.StatusForbidden:
			a.authFailures++
		}
	}
}

// authErrorThreshold marks an account as suspect once this many consecutive
// 401/403 failures accumulate. The account stays enabled; the UI surfaces it.
const authErrorThreshold = 3

// AccountView is the JSON projection of an account for the admin API. It never
// contains the raw key.
type AccountView struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	KeyMasked        string     `json:"key_masked"`
	Enabled          bool       `json:"enabled"`
	RateLimited      bool       `json:"rate_limited"`
	Status           string     `json:"status"`
	Errors           int64      `json:"errors"`
	AuthFailures     int        `json:"auth_failures"`
	LastError        string     `json:"last_error,omitempty"`
	LastErrorAt      *time.Time `json:"last_error_at,omitempty"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
	RateLimitedUntil *time.Time `json:"rate_limited_until,omitempty"`
}

func (a *Account) View() AccountView {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()

	view := AccountView{
		ID:           a.ID,
		Name:         a.Name,
		KeyMasked:    a.MaskedKey(),
		Enabled:      a.Enabled,
		Errors:       a.Errors.Load(),
		AuthFailures: a.authFailures,
	}
	if a.lastError != "" {
		view.LastError = a.lastError
		lastErrorAt := a.lastErrorAt
		view.LastErrorAt = &lastErrorAt
	}
	if !a.lastUsedAt.IsZero() {
		lastUsedAt := a.lastUsedAt
		view.LastUsedAt = &lastUsedAt
	}
	if now.Before(a.rateLimitedUntil) {
		rateLimitedUntil := a.rateLimitedUntil
		view.RateLimitedUntil = &rateLimitedUntil
		view.RateLimited = true
	}
	switch {
	case !a.Enabled:
		view.Status = "disabled"
	case now.Before(a.rateLimitedUntil):
		view.Status = "rate_limited"
	case a.authFailures >= authErrorThreshold:
		view.Status = "auth_error"
	default:
		view.Status = "ok"
	}
	return view
}

// AccountPool holds the configured upstream accounts and rotates between them.
type AccountPool struct {
	mu       sync.RWMutex
	accounts []*Account
	cursor   atomic.Uint64
}

func NewAccountPool(list []AccountConfig) *AccountPool {
	pool := &AccountPool{}
	for _, ac := range list {
		if strings.TrimSpace(ac.APIKey) == "" {
			continue
		}
		pool.accounts = append(pool.accounts, newAccount(ac.Name, ac.APIKey, ac.IsEnabled()))
	}
	return pool
}

// Acquire picks the next eligible account in round-robin order. Disabled and
// rate-limited accounts are skipped; nil means every enabled account is
// currently rate limited (or the pool is empty).
func (p *AccountPool) Acquire() *Account {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()

	n := len(p.accounts)
	if n == 0 {
		return nil
	}
	start := int((p.cursor.Add(1) - 1) % uint64(n))
	for i := 0; i < n; i++ {
		a := p.accounts[(start+i)%n]
		if !a.Enabled || a.RateLimited(now) {
			continue
		}
		return a
	}
	return nil
}

func (p *AccountPool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.accounts)
}

// List returns a snapshot of the pool's accounts for background jobs that
// iterate without holding the pool lock.
func (p *AccountPool) List() []*Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]*Account(nil), p.accounts...)
}

func (p *AccountPool) EnabledCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, a := range p.accounts {
		if a.Enabled {
			n++
		}
	}
	return n
}

// Primary returns the first enabled account, for callers that need a single
// representative key (e.g. the model catalog fetch).
func (p *AccountPool) Primary() *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.Enabled {
			return a
		}
	}
	if len(p.accounts) > 0 {
		return p.accounts[0]
	}
	return nil
}

func (p *AccountPool) Get(id string) *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

var errDuplicateAccount = errors.New("an account with this key already exists")

func (p *AccountPool) Add(name, apiKey string, enabled bool) (*Account, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("api_key is required")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := accountID(apiKey)
	for _, account := range p.accounts {
		if account.ID == id {
			return nil, errDuplicateAccount
		}
	}
	account := newAccount(name, apiKey, enabled)
	p.accounts = append(p.accounts, account)
	return account, nil
}

func (p *AccountPool) Remove(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			return true
		}
	}
	return false
}

func (p *AccountPool) SetEnabled(id string, enabled bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			updated := cloneAccount(a)
			updated.Enabled = enabled
			p.accounts[i] = updated
			return true
		}
	}
	return false
}

func (p *AccountPool) Rename(id, name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			updated := cloneAccount(a)
			updated.Name = name
			p.accounts[i] = updated
			return true
		}
	}
	return false
}

// SetKey replaces an account's credential. Because IDs derive from the key,
// the account's ID changes too; the caller is responsible for migrating usage
// counters (UsageTracker.MoveAccount).
func (p *AccountPool) SetKey(id, newKey string) (string, error) {
	newKey = strings.TrimSpace(newKey)
	if newKey == "" {
		return "", fmt.Errorf("api_key cannot be empty")
	}
	newID := accountID(newKey)

	p.mu.Lock()
	defer p.mu.Unlock()
	var a *Account
	for _, cand := range p.accounts {
		if cand.ID == id {
			a = cand
			break
		}
	}
	if a == nil {
		return "", fmt.Errorf("account not found")
	}
	for _, other := range p.accounts {
		if other != a && other.ID == newID {
			return "", errDuplicateAccount
		}
	}
	updated := cloneAccount(a)
	updated.APIKey = newKey
	updated.ID = newID
	for i, account := range p.accounts {
		if account == a {
			p.accounts[i] = updated
			break
		}
	}
	return newID, nil
}

// EarliestRateLimitWait reports how long until the first rate-limited account
// recovers, for the 429 response sent when every enabled account is cooling
// down.
func (p *AccountPool) EarliestRateLimitWait(now time.Time) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var earliest time.Time
	for _, a := range p.accounts {
		if !a.Enabled {
			continue
		}
		a.mu.Lock()
		until := a.rateLimitedUntil
		a.mu.Unlock()
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	if earliest.IsZero() {
		return 0
	}
	return earliest.Sub(now)
}

func (p *AccountPool) Views() []AccountView {
	p.mu.RLock()
	defer p.mu.RUnlock()
	views := make([]AccountView, 0, len(p.accounts))
	for _, a := range p.accounts {
		views = append(views, a.View())
	}
	return views
}

// Stats returns total, enabled, and currently-rate-limited account counts.
func (p *AccountPool) Stats() (total, enabled, rateLimited int) {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()
	total = len(p.accounts)
	for _, a := range p.accounts {
		if a.Enabled {
			enabled++
			if a.RateLimited(now) {
				rateLimited++
			}
		}
	}
	return total, enabled, rateLimited
}

// Config projects the pool back into its YAML representation for persistence.
func (p *AccountPool) Config() []AccountConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	list := make([]AccountConfig, 0, len(p.accounts))
	for _, a := range p.accounts {
		enabled := a.Enabled
		list = append(list, AccountConfig{
			Name:    a.Name,
			APIKey:  a.APIKey,
			Enabled: &enabled,
		})
	}
	return list
}

// SyncToConfig copies the cmdcode pool into the gateway source of truth and
// refreshes the legacy compatibility mirror for existing callers.
func (p *AccountPool) SyncToConfig(cfg *Config) {
	accounts := p.Config()
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	if cfg.Gateways == nil {
		cfg.Gateways = map[string]*GatewayConfig{}
	}
	gc := cfg.Gateways[GatewayCmdcode]
	if gc == nil {
		gc = &GatewayConfig{}
		cfg.Gateways[GatewayCmdcode] = gc
	}
	gc.Accounts = accounts
	if len(accounts) > 0 {
		gc.APIKey = ""
	}
	cfg.mirrorCmdcodeLocked()
}
