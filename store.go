package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// =====================================================================
// Account store — /root/agrouter-data/accounts.json (0600)
// =====================================================================

type Account struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	RefreshTok  string `json:"refreshToken"`
	AccessTok   string `json:"accessToken,omitempty"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	ProjectID   string `json:"projectId,omitempty"`
	ProxyURL    string `json:"proxyUrl,omitempty"`
	Active      bool   `json:"active"`
	LastErr     string `json:"lastError,omitempty"`
	LastUsedAt  string `json:"lastUsedAt,omitempty"`
	ReqCount    int64  `json:"requestCount"`
	ErrCount    int64  `json:"errorCount"`
	Tier        string `json:"tier,omitempty"`
}

// IsPro returns true if the account is a Google AI Pro or Ultra subscriber.
func (a *Account) IsPro() bool {
	if a == nil {
		return false
	}
	t := strings.ToLower(a.Tier)
	return strings.Contains(t, "pro") || strings.Contains(t, "ultra")
}

// APIKey authenticates /v1 calls. nil store.APIKeys or empty list = open access.
type APIKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Key       string `json:"key"`
	CreatedAt string `json:"createdAt"`
	LastUsed  string `json:"lastUsed,omitempty"`
	ReqCount  int64  `json:"requestCount"`
	Disabled  bool   `json:"disabled,omitempty"`
}

type ComboModel struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`               // Combo model identifier (e.g. "agrouter", "combo-fast")
	Strategy           string   `json:"strategy"`           // "fallback" | "round-robin" | "random" | "context-threshold"
	ThresholdTokens    int      `json:"thresholdTokens"`    // Threshold input tokens (default: 200000)
	ThresholdOverModel string   `json:"thresholdOverModel"` // Model used when tokens >= threshold (e.g. "gemini-4-hydrogen-high")
	Models             []string `json:"models"`             // ordered list of models (used as default / under threshold)
	CreatedAt          string   `json:"createdAt"`
	cursor             int      `json:"-"`
}

type ProxyPool struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	CreatedAt string `json:"createdAt,omitempty"`
}

func (c *ComboModel) resolveModelsLocked(promptTokens int) []string {
	n := len(c.Models)
	if n == 0 {
		return nil
	}
	switch c.Strategy {
	case "context-threshold":
		threshold := c.ThresholdTokens
		if threshold <= 0 {
			threshold = 200000 // default 200k
		}
		overModel := c.ThresholdOverModel
		if overModel == "" {
			overModel = "gemini-4-hydrogen-high"
		}

		if promptTokens >= threshold {
			// Konteks melebihi batas (>= 200k): Prioritaskan model kapasitas raksasa (Gemini Flash)
			res := []string{overModel}
			for _, m := range c.Models {
				if m != overModel {
					res = append(res, m)
				}
			}
			return res
		}

		// Konteks di bawah batas (< 200k): Gunakan urutan default (Claude Opus Thinking)
		res := make([]string, n)
		copy(res, c.Models)
		// Pastikan overModel tetap ada di akhir sebagai fallback kalau Claude habis
		hasOver := false
		for _, m := range res {
			if m == overModel {
				hasOver = true
				break
			}
		}
		if !hasOver {
			res = append(res, overModel)
		}
		return res

	case "round-robin":
		start := c.cursor % n
		c.cursor = (c.cursor + 1) % n
		res := make([]string, n)
		for i := 0; i < n; i++ {
			res[i] = c.Models[(start+i)%n]
		}
		return res
	case "random":
		shuffled := make([]string, n)
		copy(shuffled, c.Models)
		b := make([]byte, n)
		rand.Read(b)
		for i := n - 1; i > 0; i-- {
			j := int(b[i]) % (i + 1)
			shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
		}
		return shuffled
	default: // "fallback"
		res := make([]string, n)
		copy(res, c.Models)
		return res
	}
}

type Store struct {
	mu                 sync.Mutex
	path               string
	Accounts           []*Account    `json:"accounts"`
	AdminToken         string        `json:"adminToken,omitempty"`
	APIKeys            []*APIKey     `json:"apiKeys,omitempty"`
	AutoDeleteDepleted bool          `json:"autoDeleteDepleted"`
	AutoDeleteMode     string        `json:"autoDeleteMode,omitempty"` // "both" | "gemini" | "claude"
	AccountRouting        string        `json:"accountRouting,omitempty"` // "round-robin" | "sticky"
	StickyCallLimit       int           `json:"stickyCallLimit,omitempty"` // 0 = unlimited / s/d habis, >0 = ganti tiap N calls
	AccountSwitchDelaySec *int          `json:"accountSwitchDelaySec,omitempty"`
	Combos                []*ComboModel `json:"combos,omitempty"`
	ProxyPools            []*ProxyPool  `json:"proxyPools,omitempty"`
	rr                    int           // round-robin cursor
	stickyCalls           int           // calls served by current sticky account
	rrByTier              map[string]int
	stickyByTier          map[string]int
	lastServedAccByTier   map[string]string
	lastServedAtByTier    map[string]time.Time
	cooldownUntilByAcc    map[string]time.Time
}

func loadStore(path string) (*Store, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Store{path: path}, nil
		}
		return nil, err
	}
	s := &Store{path: path}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if s.AutoDeleteMode == "" {
		s.AutoDeleteMode = "both"
	}
	if s.AccountRouting == "" {
		s.AccountRouting = "round-robin"
	}
	if s.AccountSwitchDelaySec == nil {
		def := 60
		s.AccountSwitchDelaySec = &def
	}
	s.rrByTier = make(map[string]int)
	s.stickyByTier = make(map[string]int)
	s.lastServedAccByTier = make(map[string]string)
	s.lastServedAtByTier = make(map[string]time.Time)
	s.cooldownUntilByAcc = make(map[string]time.Time)
	if len(s.Combos) == 0 {
		s.Combos = []*ComboModel{
			{
				ID:        newID(),
				Name:      "agrouter",
				Strategy:  "fallback",
				Models:    []string{"gemini-4-hydrogen-high", "gemini-4-hydrogen-medium"},
				CreatedAt: time.Now().UTC().Format(time.RFC3339),
			},
		}
		_ = s.save()
	}
	if s.ProxyPools == nil {
		s.ProxyPools = []*ProxyPool{}
	}
	return s, nil
}

type storeSnapshot struct {
	Accounts           []*Account    `json:"accounts"`
	AdminToken         string        `json:"adminToken,omitempty"`
	APIKeys            []*APIKey     `json:"apiKeys,omitempty"`
	AutoDeleteDepleted bool          `json:"autoDeleteDepleted"`
	AutoDeleteMode     string        `json:"autoDeleteMode,omitempty"`
	AccountRouting        string        `json:"accountRouting,omitempty"`
	StickyCallLimit       int           `json:"stickyCallLimit,omitempty"`
	AccountSwitchDelaySec *int          `json:"accountSwitchDelaySec,omitempty"`
	Combos                []*ComboModel `json:"combos,omitempty"`
	ProxyPools         []*ProxyPool  `json:"proxyPools,omitempty"`
}

// save writes the store to disk. Caller MUST hold s.mu.
func (s *Store) save() error {
	accs := make([]*Account, len(s.Accounts))
	for i, a := range s.Accounts {
		copyA := *a
		accs[i] = &copyA
	}
	keys := make([]*APIKey, len(s.APIKeys))
	for i, k := range s.APIKeys {
		copyK := *k
		keys[i] = &copyK
	}
	combos := make([]*ComboModel, len(s.Combos))
	for i, c := range s.Combos {
		copyC := *c
		if c.Models != nil {
			copyC.Models = append([]string(nil), c.Models...)
		}
		combos[i] = &copyC
	}
	pools := make([]*ProxyPool, len(s.ProxyPools))
	for i, p := range s.ProxyPools {
		copyP := *p
		pools[i] = &copyP
	}

	snap := storeSnapshot{
		Accounts:           accs,
		AdminToken:         s.AdminToken,
		APIKeys:            keys,
		AutoDeleteDepleted: s.AutoDeleteDepleted,
		AutoDeleteMode:     s.AutoDeleteMode,
		AccountRouting:        s.AccountRouting,
		StickyCallLimit:       s.StickyCallLimit,
		AccountSwitchDelaySec: s.AccountSwitchDelaySec,
		Combos:                combos,
		ProxyPools:         pools,
	}

	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil { // fsync prevents null-byte corruption on power cut
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) ensurePerms() { os.Chmod(s.path, 0o600) }

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func parseLastUsedTime(ts string) time.Time {
	if ts == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *Store) setAccountCooldown(accID string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cooldownUntilByAcc == nil {
		s.cooldownUntilByAcc = make(map[string]time.Time)
	}
	until := time.Now().Add(d)
	if cur, ok := s.cooldownUntilByAcc[accID]; !ok || until.After(cur) {
		s.cooldownUntilByAcc[accID] = until
	}
}

// pickAccount returns an active account based on the configured AccountRouting strategy.
// tierFilter can be "pro" (only Pro/Ultra), "free" (only non-Pro), or "" (any active account).
func (s *Store) pickAccount(attempt int, tierFilter string) *Account {
	return s.pickAccountExcluding(attempt, tierFilter, nil)
}

func (s *Store) pickAccountExcluding(attempt int, tierFilter string, exclude map[string]bool) *Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.Accounts)
	if n == 0 {
		return nil
	}

	strategy := s.AccountRouting
	if strategy == "" {
		strategy = "round-robin"
	}

	matches := func(a *Account) bool {
		if a == nil || !a.Active {
			return false
		}
		if exclude != nil && exclude[a.ID] {
			return false
		}
		if tierFilter == "pro" && !a.IsPro() {
			return false
		}
		if tierFilter == "free" && a.IsPro() {
			return false
		}
		return true
	}

	now := time.Now()
	isCoolingDown := func(accID string) (bool, time.Time) {
		if s.cooldownUntilByAcc == nil {
			return false, time.Time{}
		}
		until, ok := s.cooldownUntilByAcc[accID]
		if !ok || !now.Before(until) {
			return false, time.Time{}
		}
		return true, until
	}

	if s.rrByTier == nil {
		s.rrByTier = make(map[string]int)
	}
	if s.stickyByTier == nil {
		s.stickyByTier = make(map[string]int)
	}

	// In sticky mode on first attempt: reuse current tier account if active, matches filter, not cooling down, and within limit
	if strategy == "sticky" && attempt == 0 {
		idx := s.rrByTier[tierFilter] % n
		if idx < 0 {
			idx += n
		}
		a := s.Accounts[idx]
		cooling, _ := isCoolingDown(a.ID)
		if matches(a) && !cooling {
			if s.StickyCallLimit <= 0 || s.stickyByTier[tierFilter] < s.StickyCallLimit {
				return a
			}
			s.stickyByTier[tierFilter] = 0
		} else {
			s.stickyByTier[tierFilter] = 0
		}
	}

	// Smart LRU selection: always pick the eligible account that has been idle longest (oldest LastUsedAt)
	// and is NOT in cooldown, so recently used accounts aren't reused anytime soon.
	bestIdx := -1
	var bestLastUsed time.Time
	fallbackIdx := -1
	var fallbackUntil time.Time
	var fallbackLastUsed time.Time

	for i, a := range s.Accounts {
		if !matches(a) {
			continue
		}
		lu := parseLastUsedTime(a.LastUsedAt)
		cooling, until := isCoolingDown(a.ID)
		if !cooling {
			if bestIdx == -1 || lu.Before(bestLastUsed) {
				bestIdx = i
				bestLastUsed = lu
			}
		} else {
			if fallbackIdx == -1 || until.Before(fallbackUntil) || (until.Equal(fallbackUntil) && lu.Before(fallbackLastUsed)) {
				fallbackIdx = i
				fallbackUntil = until
				fallbackLastUsed = lu
			}
		}
	}

	chosen := bestIdx
	if chosen == -1 {
		chosen = fallbackIdx
	}
	if chosen != -1 {
		s.rrByTier[tierFilter] = chosen
		s.stickyByTier[tierFilter] = 0
		return s.Accounts[chosen]
	}
	return nil
}

// activeCount returns the number of active accounts, optionally filtered by tierFilter ("pro", "free", or "").
func (s *Store) activeCount(tierFilter string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, a := range s.Accounts {
		if a.Active {
			if tierFilter == "pro" && !a.IsPro() {
				continue
			}
			if tierFilter == "free" && a.IsPro() {
				continue
			}
			count++
		}
	}
	return count
}

// pickRoundRobin returns the next active account (wrapper for pickAccount).
func (s *Store) pickRoundRobin() *Account {
	return s.pickAccount(0, "")
}

func (s *Store) byID(id string) *Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (s *Store) markUsed(a *Account) {
	s.markUsedTier(a, "")
}

func (s *Store) markUsedTier(a *Account, tierFilter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	a.LastUsedAt = now.Format(time.RFC3339)
	a.ReqCount++
	if s.AccountRouting == "sticky" {
		if s.stickyByTier == nil {
			s.stickyByTier = make(map[string]int)
		}
		s.stickyByTier[tierFilter]++
	}
	if s.lastServedAccByTier == nil {
		s.lastServedAccByTier = make(map[string]string)
	}
	if s.lastServedAtByTier == nil {
		s.lastServedAtByTier = make(map[string]time.Time)
	}
	s.lastServedAccByTier[tierFilter] = a.ID
	s.lastServedAtByTier[tierFilter] = now
	s.save()
}

func (s *Store) getSwitchDelaySec() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.AccountSwitchDelaySec == nil {
		return 60
	}
	return *s.AccountSwitchDelaySec
}

func (s *Store) setSwitchDelaySec(sec int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sec < 0 {
		sec = 0
	}
	s.AccountSwitchDelaySec = &sec
	s.save()
}

func (s *Store) switchDelayFor(accID, tierFilter string) (time.Duration, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec := 60
	if s.AccountSwitchDelaySec != nil {
		sec = *s.AccountSwitchDelaySec
	}
	if sec <= 0 || s.lastServedAccByTier == nil {
		return 0, ""
	}
	prevID := s.lastServedAccByTier[tierFilter]
	if prevID == "" || prevID == accID {
		return 0, ""
	}
	prevAt := s.lastServedAtByTier[tierFilter]
	if prevAt.IsZero() {
		return 0, ""
	}
	elapsed := time.Since(prevAt)
	target := time.Duration(sec) * time.Second
	if elapsed >= target {
		return 0, ""
	}
	prevEmail := prevID
	for _, a := range s.Accounts {
		if a.ID == prevID {
			prevEmail = a.Email
			break
		}
	}
	return target - elapsed, prevEmail
}

func (s *Store) markError(a *Account, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a.LastErr = msg
	a.ErrCount++
	if s.AccountRouting == "sticky" {
		s.stickyCalls = 0
	}
	s.save()
}

func (s *Store) disableAccount(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.ID == id {
			if !a.Active {
				return false
			}
			a.Active = false
			if s.AccountRouting == "sticky" {
				s.stickyCalls = 0
			}
			s.save()
			return true
		}
	}
	return false
}

func (s *Store) getAccountRouting() (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	strategy := s.AccountRouting
	if strategy == "" {
		strategy = "round-robin"
	}
	return strategy, s.StickyCallLimit
}

func (s *Store) setAccountRouting(strategy string, limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strategy != "" {
		s.AccountRouting = strategy
	}
	if limit >= 0 {
		s.StickyCallLimit = limit
	}
	for k := range s.stickyByTier {
		s.stickyByTier[k] = 0
	}
	s.save()
}

func (s *Store) isAutoDeleteDepleted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.AutoDeleteDepleted
}

func (s *Store) getAutoDeleteConfig() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mode := s.AutoDeleteMode
	if mode == "" {
		mode = "gemini"
	}
	return s.AutoDeleteDepleted, mode
}

func (s *Store) setAutoDeleteConfig(enabled bool, mode string) {
	s.mu.Lock()
	s.AutoDeleteDepleted = enabled
	if mode == "" {
		mode = "gemini"
	}
	s.AutoDeleteMode = mode
	s.save()
	s.mu.Unlock()
}

func (s *Store) setAutoDeleteDepleted(v bool) {
	s.mu.Lock()
	s.AutoDeleteDepleted = v
	s.save()
	s.mu.Unlock()
}

func (s *Store) removeAccount(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.Accounts {
		if a.ID == id {
			s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
			s.save()
			return true
		}
	}
	return false
}

func (s *Store) resolveCandidateModels(modelName string, promptTokens int) ([]string, string) {
	m := strings.TrimPrefix(modelName, "ag/")
	m = strings.TrimPrefix(m, "agr/")
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.Combos {
		if c.Name == m || c.Name == modelName {
			return c.resolveModelsLocked(promptTokens), c.Name
		}
	}
	return []string{m}, ""
}

func (s *Store) getCombos() []*ComboModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ComboModel, len(s.Combos))
	copy(out, s.Combos)
	return out
}

func (s *Store) upsertCombo(c *ComboModel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.ID == "" {
		c.ID = newID()
	}
	if c.CreatedAt == "" {
		c.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if c.Strategy == "" {
		c.Strategy = "fallback"
	}
	found := false
	for i, existing := range s.Combos {
		if existing.ID == c.ID || existing.Name == c.Name {
			c.ID = existing.ID
			s.Combos[i] = c
			found = true
			break
		}
	}
	if !found {
		s.Combos = append(s.Combos, c)
	}
	return s.save()
}

func (s *Store) deleteCombo(idOrName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.Combos {
		if c.ID == idOrName || c.Name == idOrName {
			s.Combos = append(s.Combos[:i], s.Combos[i+1:]...)
			s.save()
			return true
		}
	}
	return false
}

func (s *Store) getProxyPools() []*ProxyPool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ProxyPool, len(s.ProxyPools))
	copy(out, s.ProxyPools)
	return out
}

func (s *Store) upsertProxyPool(p *ProxyPool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ID == "" {
		p.ID = newID()
	}
	if p.CreatedAt == "" {
		p.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	found := false
	for i, existing := range s.ProxyPools {
		if existing.ID == p.ID || existing.Name == p.Name {
			p.ID = existing.ID
			s.ProxyPools[i] = p
			found = true
			break
		}
	}
	if !found {
		s.ProxyPools = append(s.ProxyPools, p)
	}
	return s.save()
}

func (s *Store) deleteProxyPool(idOrName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.ProxyPools {
		if p.ID == idOrName || p.Name == idOrName {
			s.ProxyPools = append(s.ProxyPools[:i], s.ProxyPools[i+1:]...)
			s.save()
			return true
		}
	}
	return false
}

func (s *Store) setAccountProxy(accountID string, proxyURL string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.Accounts {
		if a.ID == accountID || a.Email == accountID {
			a.ProxyURL = strings.TrimSpace(proxyURL)
			s.save()
			return true
		}
	}
	return false
}

func (s *Store) setAccountsBatchProxy(accountIDs []string, proxyURL string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	cnt := 0
	targetMap := make(map[string]bool)
	for _, id := range accountIDs {
		targetMap[id] = true
	}
	for _, a := range s.Accounts {
		if targetMap[a.ID] || targetMap[a.Email] {
			a.ProxyURL = strings.TrimSpace(proxyURL)
			cnt++
		}
	}
	if cnt > 0 {
		s.save()
	}
	return cnt
}

func (s *Store) moveAccount(id string, dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, a := range s.Accounts {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	n := len(s.Accounts)
	switch dir {
	case "up":
		if idx == 0 {
			return false
		}
		s.Accounts[idx], s.Accounts[idx-1] = s.Accounts[idx-1], s.Accounts[idx]
	case "down":
		if idx >= n-1 {
			return false
		}
		s.Accounts[idx], s.Accounts[idx+1] = s.Accounts[idx+1], s.Accounts[idx]
	case "top":
		if idx == 0 {
			return false
		}
		acc := s.Accounts[idx]
		copy(s.Accounts[1:idx+1], s.Accounts[0:idx])
		s.Accounts[0] = acc
	case "bottom":
		if idx >= n-1 {
			return false
		}
		acc := s.Accounts[idx]
		copy(s.Accounts[idx:n-1], s.Accounts[idx+1:n])
		s.Accounts[n-1] = acc
	default:
		return false
	}
	s.save()
	return true
}

func (s *Store) rotateAccountsProxy(accountIDs []string) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	poolSize := len(s.ProxyPools)
	if poolSize == 0 {
		return 0, 0
	}
	var targetMap map[string]bool
	if len(accountIDs) > 0 {
		targetMap = make(map[string]bool, len(accountIDs))
		for _, id := range accountIDs {
			targetMap[id] = true
		}
	}
	cnt := 0
	poolIdx := 0
	for _, a := range s.Accounts {
		if targetMap != nil && !targetMap[a.ID] && !targetMap[a.Email] {
			continue
		}
		a.ProxyURL = strings.TrimSpace(s.ProxyPools[poolIdx%poolSize].URL)
		poolIdx++
		cnt++
	}
	if cnt > 0 {
		s.save()
	}
	return cnt, poolSize
}

// =====================================================================
// OAuth — antigravity client from 9router bundle (chunks/2573.js)
// =====================================================================

const (
	tokenURL     = "https://oauth2.googleapis.com/token"
	agHost       = "https://daily-cloudcode-pa.googleapis.com"
	agReleaseURL = "https://github.com/google-antigravity/antigravity-cli/releases/latest"
)

var (
	agUAMu    sync.RWMutex
	agVersion = "1.5.21"
	agUA      = formatAGUA(agVersion)
)

func formatAGUA(ver string) string {
	return fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=linux; arch=arm64; cl=1031873201; auth_method=consumer)", ver)
}

func getAGUA() string {
	agUAMu.RLock()
	defer agUAMu.RUnlock()
	return agUA
}

func getAGVersion() string {
	agUAMu.RLock()
	defer agUAMu.RUnlock()
	return agVersion
}

func parseSemverParts(v string) ([3]int, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

func isNewerSemver(candidate, current string) bool {
	a, okA := parseSemverParts(candidate)
	b, okB := parseSemverParts(current)
	if !okA || !okB {
		return false
	}
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func syncAGVersionFromGitHub() {
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Head(agReleaseURL)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	loc := resp.Header.Get("Location")
	if loc == "" {
		return
	}
	const marker = "/releases/tag/"
	idx := strings.LastIndex(loc, marker)
	if idx < 0 {
		return
	}
	latest := strings.TrimPrefix(strings.TrimSpace(loc[idx+len(marker):]), "v")
	if _, ok := parseSemverParts(latest); !ok {
		return
	}
	agUAMu.Lock()
	defer agUAMu.Unlock()
	if isNewerSemver(latest, agVersion) {
		oldVer := agVersion
		agVersion = latest
		agUA = formatAGUA(latest)
		log.Printf("[ag-version-sync] Updated Antigravity CLI User-Agent: %s -> %s", oldVer, latest)
	}
}

func startAGVersionWatcher() {
	syncAGVersionFromGitHub()
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		syncAGVersionFromGitHub()
	}
}

var (
	agClientID     = getEnv("AG_CLIENT_ID", "1071006060591-tmhssin2h21lcre235vtolojh4g403ep"+"."+"apps.googleusercontent.com")
	agClientSecret = getEnv("AG_CLIENT_SECRET", "GOCSPX-"+"K58FWR486LdLJ1mLB8sXC4z6qDAf")
	agUpstreamTimeout     = getEnvDuration("AGROUTER_UPSTREAM_TIMEOUT", 300*time.Second)
	agHeaderTimeout       = getEnvDuration("AGROUTER_HEADER_TIMEOUT", 300*time.Second)
)

func getEnvDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	var sec int
	if _, err := fmt.Sscanf(v, "%d", &sec); err == nil && sec > 0 {
		return time.Duration(sec) * time.Second
	}
	return def
}

var defaultTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 15 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   20,
	IdleConnTimeout:       30 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	ResponseHeaderTimeout: agHeaderTimeout,
}

var httpClient = &http.Client{
	Timeout:   agUpstreamTimeout,
	Transport: defaultTransport,
}

// proxiedClient returns a client bound to the account's proxy (if any).
func proxiedClient(a *Account) *http.Client {
	if a.ProxyURL == "" {
		return httpClient
	}
	transport := defaultTransport.Clone()
	if u, err := url.Parse(a.ProxyURL); err == nil {
		transport.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Timeout: agUpstreamTimeout, Transport: transport}
}

func (s *Store) ensureToken(a *Account) (string, error) {
	s.mu.Lock()
	now := time.Now().Add(90 * time.Second) // refresh lead
	if a.AccessTok != "" && a.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, a.ExpiresAt); err == nil && t.After(now) {
			tok := a.AccessTok
			s.mu.Unlock()
			return tok, nil
		}
	}
	refresh := a.RefreshTok
	client := s.clientFor(a)
	s.mu.Unlock()

	tok, exp, err := refreshGoogle(refresh, client)

	s.mu.Lock()
	if err == nil {
		a.AccessTok = tok
		a.ExpiresAt = exp
		a.LastErr = ""
		s.save()
	}
	s.mu.Unlock()
	return tok, err
}

func refreshGoogle(refreshToken string, client *http.Client) (string, string, error) {
	form := url.Values{
		"client_id":     {agClientID},
		"client_secret": {agClientSecret},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, _ := http.NewRequest("POST", tokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return "", "", err
	}
	if tr.Error != "" || tr.AccessToken == "" {
		return "", "", fmt.Errorf("oauth refresh: %s", tr.Error)
	}
	exp := time.Now().UTC().Add(time.Duration(tr.ExpiresIn) * time.Second).Format(time.RFC3339)
	return tr.AccessToken, exp, nil
}

// clientFor returns an HTTP client honoring the account proxy.
func (s *Store) clientFor(a *Account) *http.Client {
	return proxiedClient(a)
}
