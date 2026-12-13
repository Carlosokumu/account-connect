package assetmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
)

type Cache interface {
	GetAllAssetMetadata() (map[string][]byte, error)
	PutAssetMetadata(symbol string, data []byte) error
	PutAssetMetadataBulk(entries map[string][]byte) error
}

const (
	cryptoKeyPrefix = "crypto:"
	equityKeyPrefix = "equity:"
)

// MemoryProvider holds all asset metadata in memory.
type MemoryProvider struct {
	mu     sync.RWMutex
	crypto map[string]AssetInfo // coin symbol -> info (CoinGecko)
	equity map[string]AssetInfo // stock symbol -> info (Finnhub)

	cache      Cache
	finnhubKey string
}

// NewMemoryProvider loads asset metadata. Each source is fetched fresh and
// persisted; if a source fails, that source alone falls back to the cache.
// It only returns an error if there is no metadata at all.
func NewMemoryProvider(ctx context.Context, cache Cache, finnhubKey string) (*MemoryProvider, error) {
	p := &MemoryProvider{
		crypto:     make(map[string]AssetInfo),
		equity:     make(map[string]AssetInfo),
		cache:      cache,
		finnhubKey: finnhubKey,
	}

	cryptoErr := p.refreshCrypto(ctx)
	if cryptoErr != nil {
		log.Printf("assetmeta: coingecko fetch failed at startup: %v", cryptoErr)
	}
	equityErr := p.refreshEquities(ctx)
	if equityErr != nil {
		log.Printf("assetmeta: finnhub fetch failed at startup: %v", equityErr)
	}

	if cryptoErr != nil || equityErr != nil {
		if err := p.loadMissingFromCache(cryptoErr != nil, equityErr != nil); err != nil {
			log.Printf("assetmeta: cache fallback failed: %v", err)
		}
	}

	p.mu.RLock()
	nCrypto, nEquity := len(p.crypto), len(p.equity)
	p.mu.RUnlock()

	if nCrypto == 0 && nEquity == 0 {
		return nil, fmt.Errorf("no asset metadata available: coingecko=%v finnhub=%v", cryptoErr, equityErr)
	}
	log.Printf("assetmeta: ready, %d crypto assets, %d equities", nCrypto, nEquity)
	return p, nil
}

// GetAssetInfo looks up a crypto asset by symbol.
func (p *MemoryProvider) GetAssetInfo(symbol string) (AssetInfo, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	info, ok := p.crypto[symbol]
	return info, ok
}

// GetEquityInfo looks up a stock by ticker.
func (p *MemoryProvider) GetEquityInfo(symbol string) (AssetInfo, bool) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	p.mu.RLock()
	defer p.mu.RUnlock()
	info, ok := p.equity[symbol]
	return info, ok
}

// Refresh re-fetches both sources. A failure in one does not stop the other;
// errors are joined.
func (p *MemoryProvider) Refresh(ctx context.Context) error {
	return errors.Join(p.refreshCrypto(ctx), p.refreshEquities(ctx))
}

func (p *MemoryProvider) refreshCrypto(ctx context.Context) error {
	fresh, err := fetchFromCoinGecko(ctx)
	if err != nil {
		return err
	}
	log.Printf("assetmeta: coingecko fetch complete, %d coins", len(fresh))

	p.mu.Lock()
	p.crypto = fresh
	p.mu.Unlock()

	p.persistToCache(cryptoKeyPrefix, fresh)
	return nil
}

func (p *MemoryProvider) refreshEquities(ctx context.Context) error {
	fresh, err := fetchFromFinnhub(ctx, p.finnhubKey)
	if err != nil {
		return err
	}
	log.Printf("assetmeta: finnhub fetch complete, %d stock symbols", len(fresh))

	p.mu.Lock()
	p.equity = fresh
	p.mu.Unlock()

	p.persistToCache(equityKeyPrefix, fresh)
	return nil
}

// loadMissingFromCache fills only the maps whose fresh fetch failed, and only
// if the cache actually has entries for them.
func (p *MemoryProvider) loadMissingFromCache(needCrypto, needEquity bool) error {
	raw, err := p.cache.GetAllAssetMetadata()
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return fmt.Errorf("cache is empty")
	}

	crypto := make(map[string]AssetInfo)
	equity := make(map[string]AssetInfo)
	for key, data := range raw {
		if strings.HasPrefix(key, profileKeyPrefix) {
			continue
		}
		var info AssetInfo
		if err := json.Unmarshal(data, &info); err != nil {
			continue // skip corrupt entries
		}
		switch {
		case strings.HasPrefix(key, equityKeyPrefix):
			equity[strings.TrimPrefix(key, equityKeyPrefix)] = info
		case strings.HasPrefix(key, cryptoKeyPrefix):
			crypto[strings.TrimPrefix(key, cryptoKeyPrefix)] = info
		default:
			if _, exists := crypto[key]; !exists {
				crypto[key] = info
			}
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if needCrypto && len(crypto) > 0 {
		p.crypto = crypto
		log.Printf("assetmeta: loaded %d crypto assets from cache fallback", len(crypto))
	}
	if needEquity && len(equity) > 0 {
		p.equity = equity
		log.Printf("assetmeta: loaded %d equities from cache fallback", len(equity))
	}
	return nil
}

func (p *MemoryProvider) persistToCache(prefix string, assets map[string]AssetInfo) {
	entries := make(map[string][]byte, len(assets))
	for symbol, info := range assets {
		data, err := json.Marshal(info)
		if err != nil {
			log.Printf("assetmeta: failed to marshal %s%s, skipping: %v", prefix, symbol, err)
			continue
		}
		entries[prefix+symbol] = data
	}

	if err := p.cache.PutAssetMetadataBulk(entries); err != nil {
		log.Printf("assetmeta: failed to persist %s metadata to cache: %v", strings.TrimSuffix(prefix, ":"), err)
	}
}

func (p *MemoryProvider) EquitySymbols() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.equity))
	for s := range p.equity {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
