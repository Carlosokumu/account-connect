package assetmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	finnhub "github.com/Finnhub-Stock-API/finnhub-go/v2"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

const (
	profileKeyPrefix = "profile:"

	profileTTL         = 30 * 24 * time.Hour
	profileNegativeTTL = 7 * 24 * time.Hour

	profileFetchTimeout      = 15 * time.Second
	defaultRateLimitCooldown = 15 * time.Second

	finnhubMaxRPS = 30

	tickerLogosCDN    = "https://cdn.tickerlogos.com"
	warmHighQueueSize = 1024
	warmLowQueueSize  = 16384
)

var (
	ErrProfileNotFound = errors.New("assetmeta: no company profile for symbol")
	ErrRateLimited     = errors.New("assetmeta: finnhub rate limit hit")
)

// EquityProfile is the subset of Finnhub's profile2 response.
type EquityProfile struct {
	Ticker           string    `json:"ticker"`
	Name             string    `json:"name"`
	Country          string    `json:"country"`
	Currency         string    `json:"currency"`
	Exchange         string    `json:"exchange"`
	IPO              string    `json:"ipo"`
	Phone            string    `json:"phone"`
	MarketCap        float64   `json:"market_cap"`
	ShareOutstanding float64   `json:"share_outstanding"`
	WebURL           string    `json:"weburl"`
	Logo             string    `json:"logo"`
	Industry         string    `json:"industry"`
	FetchedAt        time.Time `json:"fetched_at"`
	NotFound         bool      `json:"not_found,omitempty"`
}

func (e EquityProfile) fresh() bool {
	ttl := profileTTL
	if e.NotFound {
		ttl = profileNegativeTTL
	}
	return time.Since(e.FetchedAt) < ttl
}

// LogoURL prefers Finnhub's own logo and falls back to tickerlogos, keyed by
// the website's hostname (minus "www.").
func (e EquityProfile) LogoURL() string {
	if e.Logo != "" {
		return e.Logo
	}
	u, err := url.Parse(e.WebURL)
	if err != nil {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "" {
		return ""
	}
	return tickerLogosCDN + "/" + host
}

// ProfileProvider fetches Finnhub company profiles on demand. Results are
// cached in memory and persisted to the shared Cache.
type ProfileProvider struct {
	client  *finnhub.APIClient
	limiter *rate.Limiter
	cache   Cache
	known   func(symbol string) bool

	sf singleflight.Group

	mu       sync.RWMutex
	profiles map[string]EquityProfile

	cooldownMu    sync.Mutex
	cooldownUntil time.Time

	warmHigh  chan string
	warmLow   chan string
	pendingMu sync.Mutex
	pending   map[string]bool
}

// NewProfileProvider builds the provider and hydrates it from the cache.
func NewProfileProvider(cache Cache, apiKey string, requestsPerSecond float64, known func(symbol string) bool) (*ProfileProvider, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("finnhub api key is empty")
	}
	if requestsPerSecond <= 0 {
		requestsPerSecond = 1
	}
	if requestsPerSecond > finnhubMaxRPS {
		requestsPerSecond = finnhubMaxRPS
	}

	cfg := finnhub.NewConfiguration()
	cfg.AddDefaultHeader("X-Finnhub-Token", apiKey)

	p := &ProfileProvider{
		client:   finnhub.NewAPIClient(cfg),
		limiter:  rate.NewLimiter(rate.Limit(requestsPerSecond), int(math.Ceil(requestsPerSecond))),
		cache:    cache,
		known:    known,
		profiles: make(map[string]EquityProfile),
		warmHigh: make(chan string, warmHighQueueSize),
		warmLow:  make(chan string, warmLowQueueSize),
		pending:  make(map[string]bool),
	}
	p.loadFromCache()
	return p, nil
}

// GetProfile returns the company profile for a symbol.
func (p *ProfileProvider) GetProfile(ctx context.Context, symbol string) (EquityProfile, error) {
	symbol = normalizeProfileSymbol(symbol)
	if symbol == "" {
		return EquityProfile{}, ErrProfileNotFound
	}

	cached, hit := p.lookup(symbol)
	if hit && cached.fresh() {
		if cached.NotFound {
			return EquityProfile{}, ErrProfileNotFound
		}
		return cached, nil
	}

	if p.known != nil && !p.known(symbol) {
		return EquityProfile{}, ErrProfileNotFound
	}

	ch := p.sf.DoChan(symbol, func() (any, error) { return p.fetch(symbol) })

	select {
	case <-ctx.Done():
		return EquityProfile{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			if hit && !cached.NotFound {
				return cached, nil
			}
			return EquityProfile{}, res.Err
		}
		prof := res.Val.(EquityProfile)
		if prof.NotFound {
			return EquityProfile{}, ErrProfileNotFound
		}
		return prof, nil
	}
}

// GetCachedProfile never touches the network. Use it when rendering lists
// where you don't want to trigger a burst of API calls.
func (p *ProfileProvider) GetCachedProfile(symbol string) (EquityProfile, bool) {
	prof, ok := p.lookup(normalizeProfileSymbol(symbol))
	if !ok || prof.NotFound {
		return EquityProfile{}, false
	}
	return prof, true
}

func (p *ProfileProvider) fetch(symbol string) (EquityProfile, error) {
	if p.inCooldown() {
		return EquityProfile{}, ErrRateLimited
	}

	ctx, cancel := context.WithTimeout(context.Background(), profileFetchTimeout)
	defer cancel()

	if err := p.limiter.Wait(ctx); err != nil {
		return EquityProfile{}, fmt.Errorf("waiting for finnhub rate limiter: %w", err)
	}

	res, resp, err := p.client.DefaultApi.CompanyProfile2(ctx).Symbol(symbol).Execute()
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		p.startCooldown(resp)
		return EquityProfile{}, ErrRateLimited
	}
	if err != nil {
		return EquityProfile{}, fmt.Errorf("finnhub profile2 %s: %w", symbol, err)
	}

	prof := EquityProfile{FetchedAt: time.Now()}
	if res.GetTicker() == "" {
		prof.Ticker = symbol
		prof.NotFound = true
	} else {
		prof.Ticker = res.GetTicker()
		prof.Name = res.GetName()
		prof.Country = res.GetCountry()
		prof.Currency = res.GetCurrency()
		prof.Exchange = res.GetExchange()
		prof.IPO = res.GetIpo()
		prof.Phone = res.GetPhone()
		prof.MarketCap = float64(res.GetMarketCapitalization())
		prof.ShareOutstanding = float64(res.GetShareOutstanding())
		prof.WebURL = res.GetWeburl()
		prof.Logo = res.GetLogo()
		prof.Industry = res.GetFinnhubIndustry()
	}

	p.store(symbol, prof)
	return prof, nil
}

func (p *ProfileProvider) lookup(symbol string) (EquityProfile, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	prof, ok := p.profiles[symbol]
	return prof, ok
}

func (p *ProfileProvider) store(symbol string, prof EquityProfile) {
	p.mu.Lock()
	p.profiles[symbol] = prof
	p.mu.Unlock()

	data, err := json.Marshal(prof)
	if err != nil {
		log.Printf("assetmeta: failed to marshal profile %s: %v", symbol, err)
		return
	}
	if err := p.cache.PutAssetMetadata(profileKeyPrefix+symbol, data); err != nil {
		log.Printf("assetmeta: failed to persist profile %s: %v", symbol, err)
	}
}

func (p *ProfileProvider) loadFromCache() {
	raw, err := p.cache.GetAllAssetMetadata()
	if err != nil {
		log.Printf("assetmeta: could not load company profiles from cache: %v", err)
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for key, data := range raw {
		if !strings.HasPrefix(key, profileKeyPrefix) {
			continue
		}
		var prof EquityProfile
		if err := json.Unmarshal(data, &prof); err != nil {
			continue // skip corrupt entries
		}
		p.profiles[strings.TrimPrefix(key, profileKeyPrefix)] = prof
	}
	log.Printf("assetmeta: loaded %d company profiles from cache", len(p.profiles))
}

func (p *ProfileProvider) inCooldown() bool {
	p.cooldownMu.Lock()
	defer p.cooldownMu.Unlock()
	return time.Now().Before(p.cooldownUntil)
}

// startCooldown pauses all outgoing calls after a 429 so we stop hammering
// the API. Honors Retry-After (seconds) when Finnhub sends it.
func (p *ProfileProvider) startCooldown(resp *http.Response) {
	d := defaultRateLimitCooldown
	if s := resp.Header.Get("Retry-After"); s != "" {
		if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
			d = time.Duration(secs) * time.Second
		}
	}

	p.cooldownMu.Lock()
	defer p.cooldownMu.Unlock()
	if until := time.Now().Add(d); until.After(p.cooldownUntil) {
		p.cooldownUntil = until
	}
	log.Printf("assetmeta: finnhub returned 429, pausing profile fetches for %s", d)
}

func normalizeProfileSymbol(symbol string) string {
	return strings.ToUpper(strings.TrimSpace(symbol))
}

// Warm queues symbols for background profile fetching and returns how many
// were actually queued.
func (p *ProfileProvider) Warm(high bool, symbols ...string) int {
	queue := p.warmLow
	if high {
		queue = p.warmHigh
	}

	queued := 0
	for _, raw := range symbols {
		symbol := normalizeProfileSymbol(raw)
		if symbol == "" {
			continue
		}
		if prof, ok := p.lookup(symbol); ok && prof.fresh() {
			continue
		}
		if p.known != nil && !p.known(symbol) {
			continue
		}

		p.pendingMu.Lock()
		if wasHigh, already := p.pending[symbol]; already && (wasHigh || !high) {
			p.pendingMu.Unlock()
			continue
		}
		p.pending[symbol] = high
		p.pendingMu.Unlock()

		select {
		case queue <- symbol:
			queued++
		default:
			p.pendingMu.Lock()
			delete(p.pending, symbol)
			p.pendingMu.Unlock()
			return queued
		}
	}
	return queued
}

// RunWarmer processes the warm queues until ctx is cancelled. It blocks, so
// run it in its own goroutine. A single worker fetches one symbol at a time
// through the shared rate limiter, so an on-demand GetProfile never waits
// behind more than one warm request.
func (p *ProfileProvider) RunWarmer(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		select {
		case symbol := <-p.warmHigh:
			p.warmOne(ctx, symbol)
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case symbol := <-p.warmHigh:
			p.warmOne(ctx, symbol)
		case symbol := <-p.warmLow:
			p.warmOne(ctx, symbol)
		}
	}
}

func (p *ProfileProvider) warmOne(ctx context.Context, symbol string) {
	p.pendingMu.Lock()
	delete(p.pending, symbol)
	p.pendingMu.Unlock()

	if ctx.Err() != nil {
		return
	}
	if prof, ok := p.lookup(symbol); ok && prof.fresh() {
		return
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := p.waitCooldown(ctx); err != nil {
			return
		}

		_, err, _ := p.sf.Do(symbol, func() (any, error) { return p.fetch(symbol) })
		if err == nil {
			return
		}
		if errors.Is(err, ErrRateLimited) {
			continue
		}
		log.Printf("assetmeta: warm %s failed: %v", symbol, err)
		return
	}
}

// waitCooldown blocks until any active [429] cooldown has passed.
func (p *ProfileProvider) waitCooldown(ctx context.Context) error {
	p.cooldownMu.Lock()
	d := time.Until(p.cooldownUntil)
	p.cooldownMu.Unlock()
	if d <= 0 {
		return nil
	}

	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func WantsProfile(sym string) bool {
	_, suf, dotted := strings.Cut(sym, ".")
	return !dotted || len(suf) == 1
}
