package margo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultCatalogTTL is how long a fetched provider catalog is reused
// before the next refresh. Model line-ups move on the order of weeks, so
// a day is generous; the user can force a refresh from the UI.
const DefaultCatalogTTL = 24 * time.Hour

// catalogCacheVersion stamps the on-disk format. Bump it when
// MergeLive's algorithm changes in a way the overlay fingerprint below
// cannot detect — new alias rules, a different sort, added fallbacks.
const catalogCacheVersion = 4

// cacheFile is one provider's catalog as written to disk.
//
// The cache stores merged output rather than the raw provider response,
// so it goes stale on two independent axes: the merge algorithm, and
// the overlay it merges against. Version covers the first. Overlay is a
// fingerprint of the provider's models.json slice and covers the
// second, because a manual counter that has to be bumped on every
// models.json edit gets forgotten — it was, the first time OpenAI
// prices were filled in, and every existing cache kept reporting
// "no rate" for models that now had one.
type cacheFile struct {
	Version   int       `json:"version"`
	Overlay   string    `json:"overlay"`
	Provider  string    `json:"provider"`
	FetchedAt time.Time `json:"fetchedAt"`
	Models    []Model   `json:"models"`
}

// overlayFingerprint hashes a provider's embedded catalog slice. Any
// edit to its entries — a new model, a changed rate, a corrected
// context window — yields a different value and retires the caches
// derived from the old one.
func overlayFingerprint(provider string) string {
	raw, err := json.Marshal(DefaultCatalog[provider])
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:6])
}

// CatalogCache resolves a provider's model list from, in order of
// preference: a live fetch, a fresh-enough disk cache, and the embedded
// models.json. The embedded file is the offline seed and the metadata
// overlay, not the source of truth — see MergeLive.
//
// Every method is safe for concurrent use. Lookups are served from an
// id-keyed index rebuilt on each mutation, because the frontend's cost
// meter calls Cost per render and OpenRouter's catalog is ~400 entries;
// a linear scan per token was fine at 26.
type CatalogCache struct {
	dir string
	ttl time.Duration

	mu        sync.RWMutex
	models    map[string][]Model // provider -> ordered models
	fetchedAt map[string]time.Time
	byID      map[string]Model // flattened index for lookups
}

// NewCatalogCache returns a cache seeded from the embedded catalog and
// then overlaid with whatever is already on disk. dir is where per-
// provider caches live; pass "" to run memory-only (tests, and any
// caller with no writable config directory).
func NewCatalogCache(dir string, ttl time.Duration) *CatalogCache {
	if ttl <= 0 {
		ttl = DefaultCatalogTTL
	}
	c := &CatalogCache{
		dir:       dir,
		ttl:       ttl,
		models:    map[string][]Model{},
		fetchedAt: map[string]time.Time{},
	}
	for provider, ms := range DefaultCatalog {
		c.models[provider] = append([]Model(nil), ms...)
	}
	c.loadFromDisk()
	c.reindex()
	return c
}

// DefaultCatalogDir returns the per-user directory holding cached
// provider catalogs. Callers that cannot determine it should pass "" to
// NewCatalogCache and run memory-only rather than failing.
func DefaultCatalogDir() (string, error) {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("user config dir: %w", err)
	}
	return filepath.Join(cfg, "Margo", "catalog"), nil
}

// Catalog returns a snapshot of every provider's current model list.
func (c *CatalogCache) Catalog() Catalog {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(Catalog, len(c.models))
	for p, ms := range c.models {
		out[p] = append([]Model(nil), ms...)
	}
	return out
}

// Models returns one provider's models in display order.
func (c *CatalogCache) Models(provider string) []Model {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Model(nil), c.models[provider]...)
}

// ModelIDs returns just the ids for a provider, preserving order.
func (c *CatalogCache) ModelIDs(provider string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ms := c.models[provider]
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

// Lookup returns the catalog entry for an id across every provider.
func (c *CatalogCache) Lookup(id string) (Model, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byID[id]
	return m, ok
}

// Stale reports whether provider's catalog is older than the TTL. A
// provider never fetched is stale.
func (c *CatalogCache) Stale(provider string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	at, ok := c.fetchedAt[provider]
	return !ok || time.Since(at) > c.ttl
}

// Refresh fetches provider's catalog through lister and stores the
// merged result. A fetch failure leaves the previous contents in place
// and returns the error, so a provider that is down or rate-limited
// degrades to the last good list rather than to an empty picker.
func (c *CatalogCache) Refresh(ctx context.Context, provider string, lister ModelLister) error {
	if lister == nil {
		return fmt.Errorf("provider %q cannot list models", provider)
	}
	live, err := lister.ListModels(ctx)
	if err != nil {
		return err
	}
	merged, err := MergeLive(provider, live)
	if err != nil {
		return err
	}
	if pl, ok := lister.(PriceLister); ok {
		// A failed price fetch leaves those models unpriced, as before.
		if prices, err := pl.ListPrices(ctx); err == nil {
			fillPrices(merged, prices)
		}
	}

	c.mu.Lock()
	c.models[provider] = merged
	c.fetchedAt[provider] = time.Now()
	c.mu.Unlock()
	c.reindex()

	c.writeToDisk(provider, merged)
	return nil
}

// PriceLister is a ModelLister that can also price models from another
// source, for providers whose own list carries no prices.
type PriceLister interface {
	ListPrices(ctx context.Context) ([]Model, error)
}

// fillPrices sets each price field that models leaves nil from the
// entry in prices with the same id, ignoring case, "." against "-", and
// a dated snapshot suffix. models.json rates therefore win over prices.
func fillPrices(models []Model, prices []Model) {
	byKey := make(map[string]Model, len(prices))
	for _, p := range prices {
		byKey[priceKey(p.ID)] = p
	}
	for i := range models {
		m := &models[i]
		p, ok := byKey[priceKey(m.ID)]
		if !ok {
			continue
		}
		before := *m
		m.CostPerMTokIn = firstNonNil(m.CostPerMTokIn, p.CostPerMTokIn)
		m.CostPerMTokOut = firstNonNil(m.CostPerMTokOut, p.CostPerMTokOut)
		m.CostPerMTokCacheRead = firstNonNil(m.CostPerMTokCacheRead, p.CostPerMTokCacheRead)
		m.CostPerMTokCacheWrite = firstNonNil(m.CostPerMTokCacheWrite, p.CostPerMTokCacheWrite)
		m.PricedAt = firstNonEmpty(m.PricedAt, p.PricedAt)
		if *m != before {
			m.PriceSource = p.PriceSource
		}
	}
}

// snapshotTail matches a dated snapshot suffix at the end of an id.
var snapshotTail = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// priceKey maps claude-opus-4-7-20260101 and claude-opus-4.7 to one key.
func priceKey(id string) string {
	return strings.ReplaceAll(strings.ToLower(snapshotTail.ReplaceAllString(id, "")), ".", "-")
}

// RefreshIfStale is Refresh gated on the TTL. Returns false when the
// cache was already fresh and no call was made.
func (c *CatalogCache) RefreshIfStale(ctx context.Context, provider string, lister ModelLister) (bool, error) {
	if !c.Stale(provider) {
		return false, nil
	}
	return true, c.Refresh(ctx, provider, lister)
}

// MergeLive combines a provider's live model list with the embedded
// catalog, which supplies whatever the endpoint did not report.
//
// The merge exists because the three endpoints are not equivalent.
// OpenRouter reports context length, modality, and both prices.
// Anthropic reports everything but price. OpenAI reports identifiers and
// nothing else. Without an overlay, switching to live data would silently
// blank the context windows the budget rewriter depends on and hide the
// cost meter for every OpenAI model.
//
// Live wins for any field it actually populates; the overlay fills the
// rest. Models present in the overlay but absent from the live response
// are dropped — the provider is authoritative about what exists.
// A live response with no usable entries is rejected so a malformed or
// empty fetch cannot replace a working catalog with nothing.
func MergeLive(provider string, live []Model) ([]Model, error) {
	overlay := map[string]Model{}
	for _, m := range DefaultCatalog[provider] {
		overlay[m.ID] = m
	}
	// Overlay order is the curated one; live ids not in it sort after,
	// alphabetically, so the picker's head stays stable across refreshes.
	rank := map[string]int{}
	for i, m := range DefaultCatalog[provider] {
		rank[m.ID] = i
	}

	// rankOf maps a live id to the curated position it inherited, which
	// may come from its alias rather than from itself.
	rankOf := map[string]int{}

	out := make([]Model, 0, len(live))
	for _, m := range live {
		if m.ID == "" {
			continue
		}
		base, baseID := overlay[m.ID], m.ID
		if _, exact := overlay[m.ID]; !exact {
			// Anthropic's catalog endpoint returns dated snapshots
			// (claude-haiku-4-5-20251001) while models.json seeds the
			// alias (claude-haiku-4-5). Without this the snapshot
			// inherits nothing: no price, no real context window, and
			// no curated rank — which silently moved the default model
			// from Haiku to Sonnet, a 4x price difference.
			if alias, ok := aliasFor(m.ID, overlay); ok {
				base, baseID = overlay[alias], alias
			}
		}
		merged := Model{
			ID:                    m.ID,
			ContextTokens:         firstNonZero(m.ContextTokens, base.ContextTokens, defaultContextTokens),
			Multimodal:            m.Multimodal || base.Multimodal,
			CostPerMTokIn:         firstNonNil(m.CostPerMTokIn, base.CostPerMTokIn),
			CostPerMTokOut:        firstNonNil(m.CostPerMTokOut, base.CostPerMTokOut),
			CostPerMTokCacheRead:  firstNonNil(m.CostPerMTokCacheRead, base.CostPerMTokCacheRead),
			CostPerMTokCacheWrite: firstNonNil(m.CostPerMTokCacheWrite, base.CostPerMTokCacheWrite),
			PricedAt:              firstNonEmpty(m.PricedAt, base.PricedAt),
		}
		if r, ok := rank[baseID]; ok {
			rankOf[m.ID] = r
		}
		out = append(out, merged)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("provider %q returned no usable models", provider)
	}

	sort.SliceStable(out, func(i, j int) bool {
		ri, iok := rankOf[out[i].ID]
		rj, jok := rankOf[out[j].ID]
		switch {
		case iok && jok:
			return ri < rj
		case iok:
			return true
		case jok:
			return false
		default:
			return out[i].ID < out[j].ID
		}
	})
	return out, nil
}

// snapshotSuffix matches the date a provider appends to pin a dated
// snapshot of an aliased model. Anthropic writes `-20251001`; OpenAI
// writes `-2025-04-14`. Both forms, nothing else — a bare prefix match
// would let `gpt-4.1` claim `gpt-4.1-mini`.
var snapshotSuffix = regexp.MustCompile(`^-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// aliasFor finds the overlay entry a dated snapshot id belongs to:
// "claude-haiku-4-5-20251001" resolves to "claude-haiku-4-5".
//
// The date-shaped suffix is required rather than accepting any prefix,
// so "claude-opus-4-5" cannot claim "claude-opus-4-50".
func aliasFor(id string, overlay map[string]Model) (string, bool) {
	best := ""
	for alias := range overlay {
		if len(alias) >= len(id) || !strings.HasPrefix(id, alias) {
			continue
		}
		if !snapshotSuffix.MatchString(id[len(alias):]) {
			continue
		}
		if len(alias) > len(best) {
			best = alias
		}
	}
	return best, best != ""
}

// defaultContextTokens is the fallback when neither the provider nor the
// overlay declares a window. Matches agent.defaultContextWindow: low
// enough that an unknown model does not silently overflow.
const defaultContextTokens = 128_000

func firstNonZero(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstNonNil(vals ...*float64) *float64 {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// reindex rebuilds the id lookup table. Called after every mutation;
// lookups then cost a map hit instead of a scan over every provider.
func (c *CatalogCache) reindex() {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := make(map[string]Model, 512)
	for _, ms := range c.models {
		for _, m := range ms {
			idx[m.ID] = m
		}
	}
	c.byID = idx
}

func (c *CatalogCache) cachePath(provider string) string {
	return filepath.Join(c.dir, "models-"+provider+".json")
}

// loadFromDisk overlays any cached catalogs onto the embedded seed. A
// missing, unreadable, or malformed file is not an error: the seed is
// already in place and is a valid catalog.
func (c *CatalogCache) loadFromDisk() {
	if c.dir == "" {
		return
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(c.dir, e.Name()))
		if err != nil {
			continue
		}
		var cf cacheFile
		if err := json.Unmarshal(raw, &cf); err != nil || cf.Provider == "" || len(cf.Models) == 0 {
			continue
		}
		if cf.Version != catalogCacheVersion || cf.Overlay != overlayFingerprint(cf.Provider) {
			// Written against a different merge or a different overlay.
			// Ignore it and leave the provider stale so the next refresh
			// rebuilds it.
			continue
		}
		c.models[cf.Provider] = cf.Models
		c.fetchedAt[cf.Provider] = cf.FetchedAt
	}
}

// writeToDisk persists one provider's catalog. Best-effort: a failed
// write costs a refetch next launch, which is not worth failing a call
// the user did not ask for.
func (c *CatalogCache) writeToDisk(provider string, models []Model) {
	if c.dir == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(cacheFile{
		Version:   catalogCacheVersion,
		Overlay:   overlayFingerprint(provider),
		Provider:  provider,
		FetchedAt: time.Now().UTC(),
		Models:    models,
	}, "", "  ")
	if err != nil {
		return
	}
	// Write-then-rename so a crash mid-write cannot leave a truncated
	// file that loadFromDisk would silently skip on the next launch.
	tmp := c.cachePath(provider) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, c.cachePath(provider))
}

// The active catalog. DefaultCatalog stays the immutable embedded seed;
// this points at whatever CatalogCache the running process built, so the
// budget rewriter and any other id-keyed lookup see live context windows
// rather than whatever was true at build time.
//
// A package-level pointer rather than a threaded parameter because the
// readers (agent.BudgetForModel) are called from deep inside runner
// middleware that has no Session to hand. Reads that were already
// package-global stay package-global; nothing new becomes mutable that
// was not already.
var (
	activeMu    sync.RWMutex
	activeCache *CatalogCache
)

// SetActiveCatalog installs c as the process-wide lookup source.
func SetActiveCatalog(c *CatalogCache) {
	activeMu.Lock()
	activeCache = c
	activeMu.Unlock()
}

// LookupModel resolves a model id against the active catalog, falling
// back to the embedded seed when no cache has been installed (tests, and
// any caller using pkg/margo as a bare library).
func LookupModel(id string) (Model, bool) {
	activeMu.RLock()
	c := activeCache
	activeMu.RUnlock()
	if c != nil {
		if m, ok := c.Lookup(id); ok {
			return m, true
		}
	}
	for _, ms := range DefaultCatalog {
		for _, m := range ms {
			if m.ID == id {
				return m, true
			}
		}
	}
	return Model{}, false
}
