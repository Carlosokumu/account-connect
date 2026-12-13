package providers

import (
	"account-connect/assetmeta"
	"account-connect/config"
	messageutils "account-connect/internal/accountconnectmessageutils"
	"account-connect/internal/clients"
	"account-connect/internal/mappers"
	"account-connect/internal/messages"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"account-connect/persistence"

	"github.com/adshao/go-binance/v2"
	"github.com/adshao/go-binance/v2/delivery"
	"github.com/adshao/go-binance/v2/futures"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
)

var validBinanceIntervals = map[string]bool{
	"1m": true, "3m": true, "5m": true, "15m": true, "30m": true,
	"1h": true, "2h": true, "4h": true, "6h": true, "8h": true, "12h": true,
	"1d": true, "3d": true, "1w": true, "1M": true,
}

const binanceAssetClass = "Crypto"

const (
	symbolsCacheTTL            = 24 * time.Hour
	tradesCacheTTL             = 1 * time.Hour
	workerPoolSize             = 10
	workerCallIntervalMs       = 1000
	maxTickLimit               = 1000
	maxTickPages               = 200
	pageDelayMs                = 25
	tickWorkerPoolSize         = 15
	tickChunkDuration          = 1 * time.Minute
	maxFuturesWindowMs   int64 = 2 * 24 * 60 * 60 * 1000 // 2 days in milliseconds
)

// tradeResult carries the result of a single worker's symbol trade fetch.
type tradeResult struct {
	symbol string
	trades []messages.BinanceAccountConnectDeal
	err    error
}

// BinanceKlineEvent represents a kline/candlestick WebSocket message from Binance
type BinanceKlineEvent struct {
	EventType string       `json:"e"`
	EventTime int64        `json:"E"`
	Symbol    string       `json:"s"`
	Kline     BinanceKline `json:"k"`
}

type BinanceKline struct {
	StartTime           int64  `json:"t"`
	EndTime             int64  `json:"T"`
	Symbol              string `json:"s"`
	Interval            string `json:"i"`
	FirstTradeId        int64  `json:"f"`
	LastTradeId         int64  `json:"L"`
	Open                string `json:"o"`
	Close               string `json:"c"`
	High                string `json:"h"`
	Low                 string `json:"l"`
	Volume              string `json:"v"`
	NumberOfTrades      int64  `json:"n"`
	IsFinal             bool   `json:"x"`
	QuoteVolume         string `json:"q"`
	TakerBuyBaseVolume  string `json:"V"`
	TakerBuyQuoteVolume string `json:"Q"`
	Ignore              string `json:"B"`
}

// BinanceAggTradeStreamEvent represents a raw aggTrade WebSocket push from Binance
type BinanceAggTradeStreamEvent struct {
	EventType    string `json:"e"`
	EventTime    int64  `json:"E"`
	Symbol       string `json:"s"`
	AggTradeId   int64  `json:"a"`
	Price        string `json:"p"`
	Quantity     string `json:"q"`
	FirstTradeId int64  `json:"f"`
	LastTradeId  int64  `json:"l"`
	TradeTime    int64  `json:"T"`
	IsBuyerMaker bool   `json:"m"`
}

// BinanceDepthStreamEvent represents a partial book depth push (@depth5/10/20)
type BinanceDepthStreamEvent struct {
	LastUpdateId int64      `json:"lastUpdateId"`
	Bids         [][]string `json:"bids"`
	Asks         [][]string `json:"asks"`
}

type BinanceBookTickerEvent struct {
	UpdateId int64  `json:"u"`
	Symbol   string `json:"s"`
	BidPrice string `json:"b"`
	BidQty   string `json:"B"`
	AskPrice string `json:"a"`
	AskQty   string `json:"A"`
}

type BinanceConnection struct {
	AccountConnClient *clients.AccountConnectClient
	wsServeMux        sync.Mutex
	doneChans         map[string]chan struct{}
	accountType       messages.BinanceAccountType
	account           *binance.Account

	spotClient     *binance.Client
	futuresClient  *futures.Client
	deliveryClient *delivery.Client

	futuresAccount  *futures.Account
	deliveryAccount *delivery.Account
	marginAccount   *binance.MarginAccount

	cache persistence.AccountConnectCache

	assets map[string]BinanceAssetInfo
}

type BinanceAssetInfo struct {
	Symbol string `json:"symbol"`
	Name   string `json:"name"`
}

func NewBinanceConnection(accountConnClient *clients.AccountConnectClient, cache persistence.AccountConnectCache) *BinanceConnection {
	return &BinanceConnection{
		AccountConnClient: accountConnClient,
		doneChans:         make(map[string]chan struct{}),
		cache:             cache,
	}
}

func newAccountID(accountid *int64) messages.AccountID {
	if accountid == nil {
		var b [8]byte
		for {
			_, _ = rand.Read(b[:])
			n := int64(binary.BigEndian.Uint64(b[:]) & math.MaxInt64) // mask sign bit, always positive
			if n != 0 {
				return messages.AccountID(n)
			}
		}
	} else {
		return messages.AccountID(*accountid)
	}
}

// account holds everything needed to service subsequent
// requests for a single (apiKey, accountType) pair.
type Naccount struct {
	id          messages.AccountID
	accountType messages.BinanceAccountType

	spotClient     *binance.Client
	futuresClient  *futures.Client
	deliveryClient *delivery.Client

	info        any
	environment bool
}

// AccountRegistry owns the lifetime of allocated account IDs.
// One registry per BinanceAdapter (i.e. per WS connection).
type AccountRegistry struct {
	mu       sync.RWMutex
	accounts map[messages.AccountID]*Naccount
}

func NewAccountRegistry() *AccountRegistry {
	return &AccountRegistry{
		accounts: make(map[messages.AccountID]*Naccount),
	}
}

func (r *AccountRegistry) put(a *Naccount) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accounts[a.id] = a
}

func (r *AccountRegistry) Get(id messages.AccountID) (*Naccount, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.accounts[id]
	if !ok {
		return nil, fmt.Errorf("unknown or expired account id: %s", id)
	}
	return a, nil
}

// Drop removes an account.
func (r *AccountRegistry) Drop(id messages.AccountID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.accounts, id)
}

// All returns a snapshot of every currently registered account.
func (r *AccountRegistry) All() []*Naccount {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Naccount, 0, len(r.accounts))
	for _, a := range r.accounts {
		out = append(out, a)
	}
	return out
}

// ConnectResult reports, per Binance account type, either an allocated
// account ID or the error encountered authenticating against it.
type ConnectResult struct {
	Accounts map[messages.BinanceAccountType]messages.AccountID
	Errors   map[messages.BinanceAccountType]error
}

var binanceAccountTypes = []messages.BinanceAccountType{
	messages.BinanceAccountTypeSpot,
	messages.BinanceAccountTypeMargin,
	messages.BinanceAccountTypeFutures,
	messages.BinanceAccountTypeDelivery,
}

func (a *Naccount) fetch(ctx context.Context) (any, error) {
	switch a.accountType {
	case messages.BinanceAccountTypeSpot:
		return a.spotClient.NewGetAccountService().Do(ctx)
	case messages.BinanceAccountTypeMargin:
		return a.spotClient.NewGetMarginAccountService().Do(ctx)
	case messages.BinanceAccountTypeFutures:
		return a.futuresClient.NewGetAccountService().Do(ctx)
	case messages.BinanceAccountTypeDelivery:
		return a.deliveryClient.NewGetAccountService().Do(ctx)
	}
	return nil, fmt.Errorf("unsupported account type: %s", a.accountType)
}

func (a *Naccount) accountInfos(raw any) ([]messages.AccountInfo, error) {
	var out []messages.AccountInfo
	add := func(balance, currency string, leverage float64) {
		out = append(out, messages.AccountInfo{
			AccountID:   int64(a.id),
			AccountType: string(a.accountType),
			Broker:      string(messages.Binance),
			Balance:     balance,
			Currency:    currency,
			Leverage:    messages.LeverageRatio(leverage),
			Environment: a.environment,
		})
	}

	switch acct := raw.(type) {
	case *binance.Account:
		for _, b := range acct.Balances {
			free, err := decimal.NewFromString(b.Free)
			if err != nil {
				return nil, fmt.Errorf("parse free balance for %s: %w", b.Asset, err)
			}
			locked, err := decimal.NewFromString(b.Locked)
			if err != nil {
				return nil, fmt.Errorf("parse locked balance for %s: %w", b.Asset, err)
			}
			if total := free.Add(locked); !total.IsZero() {
				add(total.String(), b.Asset, 1)
			}
		}
		if len(out) == 0 { // an empty account should still be listed
			add("0", "USDT", 1)
		}

	case *binance.MarginAccount:
		add(acct.TotalNetAssetOfBTC, "BTC", 0)

	case *futures.Account:
		add(acct.TotalWalletBalance, "USDT", 0)

	case *delivery.Account:
		for _, asset := range acct.Assets {
			balance, err := decimal.NewFromString(asset.WalletBalance)
			if err != nil {
				return nil, fmt.Errorf("parse wallet balance for %s: %w", asset.Asset, err)
			}
			if !balance.IsZero() {
				add(asset.WalletBalance, asset.Asset, 0)
			}
		}
		if len(out) == 0 {
			add("0", "BTC", 0)
		}

	default:
		return nil, fmt.Errorf("unexpected account info type %T", raw)
	}
	return out, nil
}

func (b *BinanceConnection) Connect(ctx context.Context, registry *AccountRegistry, cfg config.BinanceConfig) (*ConnectResult, error) {
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)

	if cfg.ApiKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("binance api key and secret key are required or specify environment to connect to")
	}

	binance.UseDemo = cfg.Paper
	futures.UseDemo = cfg.Paper
	delivery.UseDemo = cfg.Paper

	live := true
	if cfg.Paper {
		live = false
	}

	result := &ConnectResult{
		Accounts: make(map[messages.BinanceAccountType]messages.AccountID),
		Errors:   make(map[messages.BinanceAccountType]error),
	}

	record := func(t messages.BinanceAccountType, id messages.AccountID, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			result.Errors[t] = err
			return
		}
		log.Printf("Successfully authenticated Binance account type: %s, assigned account ID: %v", t, id)
		result.Accounts[t] = id
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		spotClient := binance.NewClient(cfg.ApiKey, cfg.SecretKey)

		spotAcct, err := spotClient.NewGetAccountService().Do(ctx)
		if err != nil {
			log.Printf("Failed to authenticate binance spot account: %v", err)
			record(messages.BinanceAccountTypeSpot, 0, fmt.Errorf("failed to authenticate binance spot account: %w", err))
		} else {
			id := newAccountID(&spotAcct.UID)
			registry.put(&Naccount{
				id:          id,
				accountType: messages.BinanceAccountTypeSpot,
				spotClient:  spotClient,
				info:        spotAcct,
				environment: live,
			})
			record(messages.BinanceAccountTypeSpot, id, nil)
		}

		// Margin reuses the spot client, but gets its own account ID.
		marginAcct, err := spotClient.NewGetMarginAccountService().Do(ctx)
		if err != nil {
			log.Printf("Failed to authenticate binance margin account: %v", err)
			record(messages.BinanceAccountTypeMargin, 0, fmt.Errorf("failed to authenticate binance margin account: %w", err))
		} else {
			id := newAccountID(nil)
			registry.put(&Naccount{
				id:          id,
				accountType: messages.BinanceAccountTypeMargin,
				spotClient:  spotClient,
				info:        marginAcct,
				environment: live,
			})
			record(messages.BinanceAccountTypeMargin, id, nil)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		client := futures.NewClient(cfg.ApiKey, cfg.SecretKey)
		futuresAcct, err := client.NewGetAccountService().Do(ctx)
		if err != nil {
			record(messages.BinanceAccountTypeFutures, 0, fmt.Errorf("failed to authenticate binance futures account: %w", err))
			return
		}
		id := newAccountID(nil)
		registry.put(&Naccount{
			id:            id,
			accountType:   messages.BinanceAccountTypeFutures,
			futuresClient: client,
			environment:   live,
			info:          futuresAcct,
		})
		record(messages.BinanceAccountTypeFutures, id, nil)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		client := delivery.NewClient(cfg.ApiKey, cfg.SecretKey)
		deliveryAcct, err := client.NewGetAccountService().Do(ctx)
		if err != nil {
			log.Printf("Failed to authenticate binance delivery account: %v", err)
			record(messages.BinanceAccountTypeDelivery, 0, fmt.Errorf("failed to authenticate binance delivery account: %w", err))
			return
		}
		id := newAccountID(nil)
		registry.put(&Naccount{
			id:             id,
			accountType:    messages.BinanceAccountTypeDelivery,
			deliveryClient: client,
			info:           deliveryAcct,
			environment:    live,
		})
		record(messages.BinanceAccountTypeDelivery, id, nil)
	}()

	wg.Wait()

	if len(result.Accounts) == 0 {
		return result, fmt.Errorf("no binance account types could be authenticated")
	}

	return result, nil
}

func (b *BinanceConnection) GetAccountOrders(ctx context.Context, accountConnectPayload messages.AccountConnectOrderPayload) error {
	return nil
}

func (b *BinanceConnection) GetHistoricalTrades(ctx context.Context, payload messages.AccountConnectHistoricalDealsPayload) error {
	return nil
}

// fetchAllFuturesAggTrades handles both the 2-day search window restriction
// by chunking time windows AND inner page pagination via fromId.
func (b *BinanceConnection) fetchAllFuturesAggTrades(
	ctx context.Context,
	client *futures.Client,
	symbolName string,
	from, to *int64,
	limit int,
) ([]*futures.AggTrade, error) {
	var all []*futures.AggTrade
	var fromId *int64

	for page := 0; page < maxTickPages; page++ {
		select {
		case <-ctx.Done():
			return all, ctx.Err()
		default:
		}

		svc := client.NewAggTradesService().Symbol(symbolName).Limit(limit)

		if fromId != nil {
			// Pure FromID pagination bypasses the 2-day restriction completely
			svc = svc.FromID(*fromId)
		} else if from != nil {
			// First call: pass ONLY StartTime to locate the initial trade ID
			svc = svc.StartTime(*from)
		}

		batch, err := svc.Do(ctx)
		if err != nil {
			return all, fmt.Errorf("failed to fetch futures agg trades page %d: %w", page, err)
		}

		if len(batch) == 0 {
			break
		}

		// Client-side enforcement of to_timestamp (EndTime)
		if to != nil {
			cutoff := len(batch)
			hitCutoff := false
			for i, t := range batch {
				if t.Timestamp > *to {
					cutoff = i
					hitCutoff = true
					break
				}
			}
			batch = batch[:cutoff]
			all = append(all, batch...)
			if hitCutoff || len(batch) == 0 {
				break
			}
		} else {
			all = append(all, batch...)
		}

		if len(batch) < limit {
			break // Reached end of available trade history
		}

		// Increment last aggregate trade ID for the next page
		last := batch[len(batch)-1]
		next := last.AggTradeID + 1
		fromId = &next

		time.Sleep(time.Duration(pageDelayMs) * time.Millisecond)
	}

	return all, nil
}

// StartDepthStream starts a real-time partial-book-depth stream for the specified symbolName.
func (b *BinanceConnection) StartDepthStream(ctx context.Context, accountType messages.BinanceAccountType, symbolName string, limit int, strm chan []byte) error {
	host, err := depthStreamHost(accountType)
	if err != nil {
		return err
	}

	symbol := strings.ToLower(symbolName)
	streamKey := fmt.Sprintf("depth_%s_%d", symbol, limit)
	wsURL := url.URL{
		Scheme: "wss",
		Host:   host,
		Path:   fmt.Sprintf("/ws/%s@depth%d", symbol, limit),
	}
	return b.maintainWebSocketStream(ctx, streamKey, wsURL.String(), messages.Binance, func(msg []byte) {
		var event BinanceDepthStreamEvent
		if err := json.Unmarshal(msg, &event); err != nil {
			log.Printf("Failed to unmarshal depth event for %s, skipping frame: %v", streamKey, err)
			return
		}
		depth := messages.AccountConnectDepthRes{
			Bids:         parseDepthLevels(event.Bids),
			Asks:         parseDepthLevels(event.Asks),
			LastUpdateId: event.LastUpdateId,
			SymbolName:   symbolName,
		}
		depthB, err := json.Marshal(depth)
		if err != nil {
			log.Printf("Failed to marshal depth for %s, skipping frame: %v", streamKey, err)
			return
		}
		select {
		case <-ctx.Done():
		case strm <- depthB:
		default:
			log.Printf("Depth stream channel full for %s, dropping update", streamKey)
		}
	})
}

func (b *BinanceConnection) StartBBOStream(ctx context.Context, accountType messages.BinanceAccountType, symbolName string, strm chan []byte) error {
	var path string
	var streamKey string
	if symbolName == "" {
		path = "/ws/!bookTicker"
		streamKey = "bbo_all"
	} else {
		symbol := strings.ToLower(symbolName)
		path = fmt.Sprintf("/ws/%s@bookTicker", symbol)
		streamKey = "bbo_" + symbol
	}

	host, err := bboStreamHost(accountType)
	if err != nil {
		return err
	}

	wsURL := url.URL{Scheme: "wss", Host: host, Path: path}
	return b.maintainWebSocketStream(ctx, streamKey, wsURL.String(), messages.Binance, func(msg []byte) {
		var event BinanceBookTickerEvent
		if err := json.Unmarshal(msg, &event); err != nil {
			log.Printf("Failed to unmarshal BBO event for %s, skipping frame: %v", streamKey, err)
			return
		}
		bbo := messages.AccountConnectBBO{
			SymbolName: event.Symbol,
			BidPrice:   parseFloat(event.BidPrice),
			BidQty:     parseFloat(event.BidQty),
			AskPrice:   parseFloat(event.AskPrice),
			AskQty:     parseFloat(event.AskQty),
			UpdateId:   event.UpdateId,
		}
		bboB, err := json.Marshal(bbo)
		if err != nil {
			log.Printf("Failed to marshal BBO for %s, skipping frame: %v", streamKey, err)
			return
		}
		select {
		case <-ctx.Done():
		case strm <- bboB:
		default:
			log.Printf("BBO stream channel full for %s, dropping update", streamKey)
		}
	})
}

// StartTickStream starts a real-time aggregate-trade stream for a symbol.
func (b *BinanceConnection) StartTickStream(ctx context.Context, symbolName string, strm chan []byte) error {
	symbol := strings.ToLower(symbolName)
	streamKey := "ticks_" + symbol

	wsURL := url.URL{
		Scheme: "wss",
		Host:   "stream.binance.com:443",
		Path:   fmt.Sprintf("/ws/%s@aggTrade", symbol),
	}
	return b.maintainWebSocketStream(ctx, streamKey, wsURL.String(), messages.Binance, func(msg []byte) {
		var event BinanceAggTradeStreamEvent
		if err := json.Unmarshal(msg, &event); err != nil {
			log.Printf("Failed to unmarshal aggTrade event for %s, skipping frame: %v", streamKey, err)
			return
		}
		tick := messages.AccountConnectTickStreamMsg{
			SymbolName: event.Symbol,
			Price:      parseFloat(event.Price),
			Quantity:   parseFloat(event.Quantity),
			Timestamp:  mappers.MillisecondsToNanoseconds(event.TradeTime),
		}
		tickB, err := json.Marshal(tick)
		if err != nil {
			log.Printf("Failed to marshal tick for %s, skipping frame: %v", streamKey, err)
			return
		}
		select {
		case <-ctx.Done():
		case strm <- tickB:
		default:
			log.Printf("Tick stream channel full for %s, dropping update", streamKey)
		}
	})
}

func (b *BinanceConnection) maintainWebSocketStream(
	ctx context.Context,
	streamID, wsURL string,
	provider messages.Provider,
	handleMessage func([]byte),
) error {
	b.wsServeMux.Lock()
	doneChan := make(chan struct{})
	b.doneChans[streamID] = doneChan
	b.wsServeMux.Unlock()

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		b.wsServeMux.Lock()
		delete(b.doneChans, streamID)
		b.wsServeMux.Unlock()
		close(doneChan)
		return fmt.Errorf("failed to connect provider stream %s: %w", streamID, err)
	}

	go func() {
		defer func() {
			conn.Close()
			b.wsServeMux.Lock()
			if b.doneChans[streamID] == doneChan {
				delete(b.doneChans, streamID)
			}
			b.wsServeMux.Unlock()
			close(doneChan)
		}()

		backoff := time.Second
		for {
			type readResult struct {
				message []byte
				err     error
			}
			result := make(chan readResult, 1)
			currentConn := conn
			go func() {
				_, message, readErr := currentConn.ReadMessage()
				result <- readResult{message: message, err: readErr}
			}()

			select {
			case <-ctx.Done():
				conn.Close()
				return
			case read := <-result:
				if read.err == nil {
					handleMessage(read.message)
					continue
				}
				if ctx.Err() != nil {
					return
				}

				log.Printf("Binance stream %s disconnected: %v", streamID, read.err)
				conn.Close()
				notifyProviderConnection(ctx, b.AccountConnClient, provider, streamID, "reconnecting", read.err.Error(), backoff)

				for {
					timer := time.NewTimer(backoff)
					select {
					case <-ctx.Done():
						if !timer.Stop() {
							<-timer.C
						}
						return
					case <-timer.C:
					}

					reconnected, _, dialErr := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
					if dialErr == nil {
						conn = reconnected
						backoff = time.Second
						notifyProviderConnection(ctx, b.AccountConnClient, provider, streamID, "connected", "", 0)
						break
					}
					notifyProviderConnection(ctx, b.AccountConnClient, provider, streamID, "reconnecting", dialErr.Error(), backoff)
					backoff *= 2
					if backoff > 30*time.Second {
						backoff = 30 * time.Second
					}
				}
			}
		}
	}()
	return nil
}

func bboStreamHost(accountType messages.BinanceAccountType) (string, error) {
	switch accountType {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		return "stream.binance.com:443", nil
	case messages.BinanceAccountTypeFutures:
		return "fstream.binance.com", nil
	case messages.BinanceAccountTypeDelivery:
		return "dstream.binance.com", nil
	default:
		return "", fmt.Errorf("unsupported account type for BBO stream: %s", accountType)
	}
}

func depthStreamHost(accountType messages.BinanceAccountType) (string, error) {
	switch accountType {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		return "stream.binance.com:443", nil
	case messages.BinanceAccountTypeFutures:
		return "fstream.binance.com", nil
	case messages.BinanceAccountTypeDelivery:
		return "dstream.binance.com", nil
	default:
		return "", fmt.Errorf("unsupported account type for depth stream: %s", accountType)
	}
}

type BinanceAdapter struct {
	AccountConnClient *clients.AccountConnectClient
	assetProvider     assetmeta.Provider
	registry          *AccountRegistry
	binanceConn       *BinanceConnection
	wsServeMux        sync.Mutex
	doneChans         map[string]chan struct{}
}

func (b *BinanceAdapter) sendAccountInfo(ctx context.Context, msgType messages.MessageType, res messages.AccountConnectAccountInfoRes) error {
	resB, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("failed to marshal binance account info: %w", err)
	}
	msg := messageutils.CreateSuccessResponse(ctx, msgType, messages.Binance, b.AccountConnClient.ID, resB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b.AccountConnClient.Send <- msgB
	return nil
}

func (b *BinanceAdapter) EstablishConnection(ctx context.Context, cfg config.PlatformConfigs) error {
	registry := NewAccountRegistry()
	result, err := b.binanceConn.Connect(ctx, registry, cfg.Binance)
	if err != nil {
		return err
	}
	b.registry = registry

	res := messages.AccountConnectAccountInfoRes{
		Errors: make(map[messages.BinanceAccountType]string),
	}
	for _, t := range binanceAccountTypes {
		if connErr, ok := result.Errors[t]; ok {
			res.Errors[t] = connErr.Error()
			continue
		}
		id, ok := result.Accounts[t]
		if !ok {
			continue
		}
		acct, err := registry.Get(id)
		if err != nil {
			return err
		}
		infos, err := acct.accountInfos(acct.info)
		if err != nil {
			return err
		}
		res.AccountInfo = append(res.AccountInfo, infos...)
	}
	return b.sendAccountInfo(ctx, messages.TypeConnect, res)
}

func NewBinanceAdapter(accountConnClient *clients.AccountConnectClient, cache persistence.AccountConnectCache, assetProvider assetmeta.Provider) *BinanceAdapter {
	return &BinanceAdapter{
		binanceConn:       NewBinanceConnection(accountConnClient, cache),
		AccountConnClient: accountConnClient,
		assetProvider:     assetProvider,
		doneChans:         make(map[string]chan struct{}),
	}
}

func (b *BinanceAdapter) AuthorizeAccount(ctx context.Context, payload messages.AccountConnectAuthorizeTradingAccountPayload) error {
	return nil
}

func (b *BinanceAdapter) GetUserAccounts(ctx context.Context) error {
	return nil
}

func (b *BinanceAdapter) GetTradingSymbols(ctx context.Context, payload messages.AccountConnectSymbolsPayload) error {
	binanceSyms, err := b.GetBinanceTradingSymbols(ctx, payload.AccountID)
	if err != nil {
		return err
	}

	accconnectsyms := messages.AccountConnectSymbolRes{
		AccountConnectSymbols: binanceSyms,
	}

	accconnectsymsB, err := json.Marshal(accconnectsyms)
	if err != nil {
		log.Printf("failed to marshal symbol list data: %v", err)
		return err
	}

	msg := messageutils.CreateSuccessResponse(ctx, messages.TypeSymbolsList, messages.Binance, b.AccountConnClient.ID, accconnectsymsB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	b.AccountConnClient.Send <- msgB
	return nil
}

func (b *BinanceAdapter) GetHistoricalTrades(ctx context.Context, payload messages.AccountConnectHistoricalDealsPayload) error {
	return b.binanceConn.GetHistoricalTrades(ctx, payload)
}

// GetHistoricalTicks fetches historical aggregate trades for a symbol.
// Validation errors are returned (the router answers them). Fetch errors happen
// in the background and are sent to the client as failure messages.
func (b *BinanceAdapter) GetHistoricalTicks(ctx context.Context, payload messages.AccountConnectTickDataPayload) error {
	if payload.Binance == nil {
		return fmt.Errorf("binance payload is required for historical tick data")
	}
	bp := payload.Binance
	if bp.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for historical tick data")
	}

	acct, err := b.registry.Get(bp.AccountID)
	if err != nil {
		return err
	}

	limit := 500
	if bp.Limit != nil {
		limit = *bp.Limit
	}
	if limit <= 0 {
		return fmt.Errorf("limit must be positive, got %d", limit)
	}
	if limit > maxTickLimit {
		limit = maxTickLimit
	}

	symbol, from, to := bp.SymbolName, bp.FromTimestamp, bp.ToTimestamp

	go func() {
		emit := func(ticks []messages.AccountConnectTick, hasMore bool) error {
			resB, err := json.Marshal(messages.BinanceAccountConnectTickDataRes{
				Ticks:      ticks,
				HasMore:    hasMore,
				SymbolName: symbol,
			})
			if err != nil {
				return fmt.Errorf("failed to encode tick data: %w", err)
			}
			msg := messageutils.CreateSuccessResponse(ctx, messages.TypeTicksHistory, messages.Binance, b.AccountConnClient.ID, resB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				return fmt.Errorf("failed to encode tick history response: %w", err)
			}
			select {
			case b.AccountConnClient.Send <- msgB:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		if err := b.streamHistoricalTicks(ctx, acct, symbol, from, to, limit, emit); err != nil {
			log.Printf("historical ticks for %s failed: %v", symbol, err)
			b.sendFailure(ctx, messages.TypeTicksHistory, err)
		}
	}()

	return nil
}

// streamHistoricalTicks fetches and emits each account-type-specific page.
func (b *BinanceAdapter) streamHistoricalTicks(
	ctx context.Context,
	acct *Naccount,
	symbol string,
	from, to *int64,
	limit int,
	emit func([]messages.AccountConnectTick, bool) error,
) error {
	switch acct.accountType {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		if acct.spotClient == nil {
			return fmt.Errorf("no spot client for account %d", acct.id)
		}
		fetchPage := func(fromID *int64) ([]*binance.AggTrade, error) {
			svc := acct.spotClient.NewAggTradesService().Symbol(symbol).Limit(limit)
			if fromID != nil {
				svc = svc.FromID(*fromID)
			} else {
				if from != nil {
					svc = svc.StartTime(*from)
				}
				if to != nil {
					svc = svc.EndTime(*to)
				}
			}
			return svc.Do(ctx)
		}
		return streamAggTradePages(ctx, limit, to, fetchPage,
			func(trade *binance.AggTrade) int64 { return trade.AggTradeID },
			func(trade *binance.AggTrade) int64 { return trade.Timestamp },
			mappers.BinanceAggTradesToTicks,
			emit,
		)

	case messages.BinanceAccountTypeFutures:
		if acct.futuresClient == nil {
			return fmt.Errorf("no futures client for account %d", acct.id)
		}
		fetchPage := func(fromID *int64) ([]*futures.AggTrade, error) {
			svc := acct.futuresClient.NewAggTradesService().Symbol(symbol).Limit(limit)
			if fromID != nil {
				svc = svc.FromID(*fromID)
			} else if from != nil {
				svc = svc.StartTime(*from)
			}
			return svc.Do(ctx)
		}
		return streamAggTradePages(ctx, limit, to, fetchPage,
			func(trade *futures.AggTrade) int64 { return trade.AggTradeID },
			func(trade *futures.AggTrade) int64 { return trade.Timestamp },
			mappers.BinanceFuturesAggTradesToTicks,
			emit,
		)

	case messages.BinanceAccountTypeDelivery:
		return fmt.Errorf("historical tick data not yet supported for delivery accounts")

	default:
		return fmt.Errorf("unsupported account type for historical tick data: %s", acct.accountType)
	}
}

func streamAggTradePages[T any](
	ctx context.Context,
	limit int,
	to *int64,
	fetchPage func(*int64) ([]T, error),
	tradeID func(T) int64,
	tradeTimestamp func(T) int64,
	mapPage func([]T) []messages.AccountConnectTick,
	emit func([]messages.AccountConnectTick, bool) error,
) error {
	batch, err := fetchPage(nil)
	if err != nil {
		return fmt.Errorf("failed to fetch agg trades page 0: %w", err)
	}
	if len(batch) == 0 {
		return emit(nil, false)
	}

	for page := 0; page < maxTickPages; page++ {
		cutoff := len(batch)
		hitCutoff := false
		if to != nil {
			for i, trade := range batch {
				if tradeTimestamp(trade) > *to {
					cutoff = i
					hitCutoff = true
					break
				}
			}
		}
		batch = batch[:cutoff]

		if len(batch) == 0 {
			return emit(nil, false)
		}

		hasMore := false
		var nextBatch []T
		if len(batch) == limit && !hitCutoff && page+1 < maxTickPages {
			nextID := tradeID(batch[len(batch)-1]) + 1
			time.Sleep(time.Duration(pageDelayMs) * time.Millisecond)
			nextBatch, err = fetchPage(&nextID)
			if err != nil {
				if emitErr := emit(mapPage(batch), false); emitErr != nil {
					return emitErr
				}
				return fmt.Errorf("failed to fetch agg trades page %d: %w", page+1, err)
			}
			hasMore = len(nextBatch) > 0
		}

		if err := emit(mapPage(batch), hasMore); err != nil {
			return err
		}
		if !hasMore {
			return nil
		}
		batch = nextBatch
	}

	return nil
}

func (b *BinanceAdapter) GetAccountInfo(ctx context.Context, payload messages.AccountConnectAccountInfoPayload) error {
	if b.registry == nil {
		return fmt.Errorf("binance account not connected")
	}

	var accounts []*Naccount
	if payload.AccountID != nil {
		acct, err := b.registry.Get(*payload.AccountID)
		if err != nil {
			return err
		}
		accounts = []*Naccount{acct}
	} else {
		accounts = b.registry.All()
	}

	var res messages.AccountConnectAccountInfoRes
	for _, acct := range accounts {
		raw, err := acct.fetch(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch binance %s account: %w", acct.accountType, err)
		}
		infos, err := acct.accountInfos(raw)
		if err != nil {
			return err
		}
		res.AccountInfo = append(res.AccountInfo, infos...)
	}
	return b.sendAccountInfo(ctx, messages.TypeAccountInfo, res)
}

func (b *BinanceAdapter) GetSymbolTrendBars(ctx context.Context, trendbarsArgs messages.AccountConnectTrendBarsPayload) error {
	if trendbarsArgs.SymbolName == "" || trendbarsArgs.Period == "" {
		return fmt.Errorf("symbol name and period are required for trend bars")
	}
	if trendbarsArgs.FromTimestamp == nil || trendbarsArgs.ToTimestamp == nil {
		return fmt.Errorf("from and to timestamps are required for trend bars")
	}

	acct, err := b.registry.Get(trendbarsArgs.AccountID)
	if err != nil {
		return err
	}

	var ohlc []*binance.Kline

	switch acct.accountType {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		if acct.spotClient == nil {
			return fmt.Errorf("no spot client for account %d", acct.id)
		}
		ohlc, err = acct.spotClient.NewKlinesService().
			Symbol(trendbarsArgs.SymbolName).
			Interval(trendbarsArgs.Period).
			StartTime(*trendbarsArgs.FromTimestamp).
			EndTime(*trendbarsArgs.ToTimestamp).
			Do(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch klines: %w", err)
		}

	case messages.BinanceAccountTypeFutures:
		if acct.futuresClient == nil {
			return fmt.Errorf("no futures client for account %d", acct.id)
		}
		futuresOhlc, err := acct.futuresClient.NewKlinesService().
			Symbol(trendbarsArgs.SymbolName).
			Interval(trendbarsArgs.Period).
			StartTime(*trendbarsArgs.FromTimestamp).
			EndTime(*trendbarsArgs.ToTimestamp).
			Do(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch futures klines: %w", err)
		}
		ohlc = mappers.FuturesKlinesToBinanceKlines(futuresOhlc)

	case messages.BinanceAccountTypeDelivery:
		if acct.deliveryClient == nil {
			return fmt.Errorf("no delivery client for account %d", acct.id)
		}
		deliveryOhlc, err := acct.deliveryClient.NewKlinesService().
			Symbol(trendbarsArgs.SymbolName).
			Interval(trendbarsArgs.Period).
			StartTime(*trendbarsArgs.FromTimestamp).
			EndTime(*trendbarsArgs.ToTimestamp).
			Do(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch delivery klines: %w", err)
		}
		ohlc = mappers.DeliveryKlinesToBinanceKlines(deliveryOhlc)

	default:
		return fmt.Errorf("unsupported account type for trend bars: %s", acct.accountType)
	}

	acctrendbars, err := mappers.BinanceKlineDataToAccountConnectTrendBar(ohlc)
	if err != nil {
		return err
	}

	acctrendbarsRes := messages.AccountConnectTrendBarRes{
		Trendbars: acctrendbars,
		Symbol:    trendbarsArgs.SymbolName,
		Period:    trendbarsArgs.Period,
	}
	acctrendbarsB, err := json.Marshal(acctrendbarsRes)
	if err != nil {
		return fmt.Errorf("failed to marshal trend bars: %w", err)
	}

	msg := messageutils.CreateSuccessResponse(ctx, messages.TypeOHLCHistory, messages.Binance, b.AccountConnClient.ID, acctrendbarsB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	b.AccountConnClient.Send <- msgB
	return nil
}

// GetBinanceTradingSymbols retrieves tradable symbols for the specified account.
func (b *BinanceAdapter) GetBinanceTradingSymbols(ctx context.Context, id messages.AccountID) ([]messages.AccountConnectSymbol, error) {
	acct, err := b.registry.Get(id)
	if err != nil {
		return nil, err
	}

	var syms []messages.AccountConnectSymbol

	switch acct.accountType {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		if acct.spotClient == nil {
			return nil, fmt.Errorf("no spot client for account %d", id)
		}
		exchangeInfo, err := acct.spotClient.NewExchangeInfoService().Do(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve binance spot trading symbols: %w", err)
		}
		syms = mappers.BinanceSymbolToAccountConnectSymbol(exchangeInfo.Symbols)

	case messages.BinanceAccountTypeFutures:
		if acct.futuresClient == nil {
			return nil, fmt.Errorf("no futures client for account %d", id)
		}
		exchangeInfo, err := acct.futuresClient.NewExchangeInfoService().Do(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve binance futures trading symbols: %w", err)
		}
		syms = mappers.FuturesSymbolToAccountConnectSymbol(exchangeInfo.Symbols)

	case messages.BinanceAccountTypeDelivery:
		if acct.deliveryClient == nil {
			return nil, fmt.Errorf("no delivery client for account %d", id)
		}
		exchangeInfo, err := acct.deliveryClient.NewExchangeInfoService().Do(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve binance delivery trading symbols: %w", err)
		}
		syms = mappers.DeliverySymbolToAccountConnectSymbol(exchangeInfo.Symbols)

	default:
		return nil, fmt.Errorf("unsupported account type for trading symbols: %s", acct.accountType)
	}

	b.enrichSymbolsWithAssetInfo(syms)
	source := binanceMarketSource(acct.accountType)
	for i := range syms {
		syms[i].MarketDataProvider = string(messages.Binance)
		syms[i].MarketDataSource = source
		syms[i].MarketType = source
	}

	return syms, nil
}

func binanceMarketSource(t messages.BinanceAccountType) string {
	switch t {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		return "spot"
	case messages.BinanceAccountTypeFutures:
		return "futures"
	case messages.BinanceAccountTypeDelivery:
		return "delivery"
	}
	return ""
}

// enrichSymbolsWithAssetInfo attaches full asset names (e.g. "Bitcoin" for
// "BTC") from the shared asset metadata provider.
func (b *BinanceAdapter) enrichSymbolsWithAssetInfo(syms []messages.AccountConnectSymbol) {
	for i := range syms {
		if syms[i].Binance == nil {
			continue
		}
		bs := syms[i].Binance

		bs.AssetClass = binanceAssetClass

		if info, ok := b.assetProvider.GetAssetInfo(bs.BaseAsset); ok {
			bs.BaseAssetFullName = info.FullName
			bs.BaseAssetSymbolIcon = info.Icon
		}
		if info, ok := b.assetProvider.GetAssetInfo(bs.QuoteAsset); ok {
			bs.QuoteAssetFullName = info.FullName
			bs.QuoteAssetSymbolIcon = info.Icon
		}

		switch {
		case bs.BaseAssetFullName != "" && bs.QuoteAssetFullName != "":
			syms[i].SymbolName = fmt.Sprintf("%s / %s", bs.BaseAssetFullName, bs.QuoteAssetFullName)
		default:
			syms[i].SymbolName = syms[i].SymbolAbbreviation
		}
	}
}

// StartCandlestickStream starts a real-time candlestick/kline stream for a given symbol and period.
func (b *BinanceAdapter) StartCandlestickStream(ctx context.Context, payload messages.AccountConnectCandlestickStreamPayload, strm chan []byte) error {
	symbol := strings.ToLower(payload.SymbolName)
	streamKey := symbol + "_" + payload.Period
	wsURL := url.URL{
		Scheme: "wss",
		Host:   "stream.binance.com:443",
		Path:   fmt.Sprintf("/ws/%s@kline_%s", symbol, payload.Period),
	}
	return b.binanceConn.maintainWebSocketStream(ctx, streamKey, wsURL.String(), messages.Binance, func(msg []byte) {
		var event BinanceKlineEvent
		if err := json.Unmarshal(msg, &event); err != nil {
			log.Printf("Failed to unmarshal kline event for %s, skipping frame: %v", streamKey, err)
			return
		}
		bar := messages.AccountConnectCandlestickBar{
			OpenTime:  mappers.MillisecondsToNanoseconds(event.Kline.StartTime),
			Open:      parseFloat(event.Kline.Open),
			High:      parseFloat(event.Kline.High),
			Low:       parseFloat(event.Kline.Low),
			Close:     parseFloat(event.Kline.Close),
			Volume:    parseFloat(event.Kline.Volume),
			CloseTime: mappers.MillisecondsToNanoseconds(event.Kline.EndTime),
			IsFinal:   event.Kline.IsFinal,
		}
		barRes := messages.AccountConnectCandlestickBarRes{
			Bars:     []messages.AccountConnectCandlestickBar{bar},
			Symbol:   payload.SymbolName,
			Interval: payload.Period,
		}
		barB, err := json.Marshal(barRes)
		if err != nil {
			log.Printf("Failed to marshal candlestick bar for %s, skipping frame: %v", streamKey, err)
			return
		}
		select {
		case <-ctx.Done():
		case strm <- barB:
		default:
			log.Printf("Stream channel full for %s, dropping update", streamKey)
		}
	})
}

func (b *BinanceAdapter) SubscribeTicks(ctx context.Context, payload messages.AccountConnectTickDataPayload) error {
	if payload.Binance == nil {
		return fmt.Errorf("binance payload is required for tick stream")
	}
	if payload.Binance.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for tick stream")
	}

	streamId := "ticks_" + strings.ToLower(payload.Binance.SymbolName)
	if err := b.binanceConn.AccountConnClient.AddStream(ctx, streamId); err != nil {
		return err
	}
	stream := b.binanceConn.AccountConnClient.Streams[streamId]

	go func() {
		for tickB := range stream {
			msg := messageutils.CreateSuccessResponse(ctx, messages.TypeTicksUpdate, messages.Binance, b.binanceConn.AccountConnClient.ID, tickB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				log.Printf("Failed to marshal tick stream message: %v", err)
				continue
			}
			b.binanceConn.AccountConnClient.Send <- msgB
		}
	}()

	return b.binanceConn.StartTickStream(ctx, payload.Binance.SymbolName, stream)
}

func (b *BinanceAdapter) GetAccountOrders(ctx context.Context, payload messages.AccountConnectOrderPayload) error {
	return nil
}

func (b *BinanceAdapter) SubscribeOHLC(ctx context.Context, payload messages.AccountConnectCandlestickStreamPayload) error {
	if payload.AccountID == 0 {
		return fmt.Errorf("account_id is required for binance candlestick stream")
	}
	if payload.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for binance candlestick stream")
	}
	if payload.Period == "" {
		return fmt.Errorf("period is required for binance candlestick stream")
	}

	if !validBinanceIntervals[payload.Period] {
		return fmt.Errorf("invalid period %q for binance candlestick stream — must be one of 1m,3m,5m,15m,30m,1h,2h,4h,6h,8h,12h,1d,3d,1w,1M", payload.Period)
	}

	if _, err := b.registry.Get(payload.AccountID); err != nil {
		return err
	}

	streamId := fmt.Sprintf("candlestick_binance_%d_%s", payload.AccountID, payload.SymbolName)
	if err := b.AccountConnClient.AddStream(ctx, streamId); err != nil {
		return err
	}
	stream := b.AccountConnClient.Streams[streamId]

	go func() {
		for barB := range stream {
			msg := messageutils.CreateSuccessResponse(ctx, messages.TypeOHLCUpdate, messages.Binance, b.AccountConnClient.ID, barB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				log.Printf("Failed to marshal candlestick stream message: %v", err)
				continue
			}
			b.AccountConnClient.Send <- msgB
		}
	}()
	return b.StartCandlestickStream(ctx, payload, stream)
}

func (b *BinanceAdapter) Disconnect(ctx context.Context) error {
	return nil
}

func (b *BinanceAdapter) GetOrderBookDepth(ctx context.Context, payload messages.AccountConnectDepthPayload) error {
	if payload.Binance == nil {
		return fmt.Errorf("binance payload is required for order book depth")
	}
	bp := payload.Binance
	if bp.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for order book depth")
	}

	acct, err := b.registry.Get(bp.AccountID)
	if err != nil {
		return err
	}

	limit := 100
	if bp.Limit != nil {
		limit = *bp.Limit
	}

	var res messages.AccountConnectDepthRes

	switch acct.accountType {
	case messages.BinanceAccountTypeSpot, messages.BinanceAccountTypeMargin:
		if acct.spotClient == nil {
			return fmt.Errorf("no spot client for account %d", acct.id)
		}
		depth, err := acct.spotClient.NewDepthService().Symbol(bp.SymbolName).Limit(limit).Do(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch spot order book depth: %w", err)
		}
		res = mappers.BinanceDepthToAccountConnectDepth(depth.Bids, depth.Asks, depth.LastUpdateID)

	case messages.BinanceAccountTypeFutures:
		if acct.futuresClient == nil {
			return fmt.Errorf("no futures client for account %d", acct.id)
		}
		depth, err := acct.futuresClient.NewDepthService().Symbol(bp.SymbolName).Limit(limit).Do(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch futures order book depth: %w", err)
		}
		res = mappers.BinanceDepthToAccountConnectDepth(depth.Bids, depth.Asks, depth.LastUpdateID)

	default:
		return fmt.Errorf("unsupported account type for order book depth: %s", acct.accountType)
	}

	res.SymbolName = bp.SymbolName
	resB, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("failed to marshal order book depth: %w", err)
	}

	msg := messageutils.CreateSuccessResponse(ctx, messages.TypeDepthSnapshot, messages.Binance, b.AccountConnClient.ID, resB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b.AccountConnClient.Send <- msgB
	return nil
}

func (b *BinanceAdapter) SubscribeDepth(ctx context.Context, payload messages.AccountConnectDepthPayload) error {
	if payload.Binance == nil {
		return fmt.Errorf("binance payload is required for depth stream")
	}
	bp := payload.Binance
	if bp.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for depth stream")
	}
	limit := 20
	if bp.Limit != nil {
		limit = *bp.Limit
	}
	if limit != 5 && limit != 10 && limit != 20 {
		return fmt.Errorf("depth stream limit must be 5, 10, or 20, got %d", limit)
	}

	acct, err := b.registry.Get(bp.AccountID)
	if err != nil {
		return err
	}

	streamId := fmt.Sprintf("depth_%s_%d", strings.ToLower(bp.SymbolName), limit)
	if err := b.AccountConnClient.AddStream(ctx, streamId); err != nil {
		return err
	}
	stream := b.AccountConnClient.Streams[streamId]

	go func() {
		for depthB := range stream {
			msg := messageutils.CreateSuccessResponse(ctx, messages.TypeDepthUpdate, messages.Binance, b.AccountConnClient.ID, depthB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				log.Printf("Failed to marshal depth stream message: %v", err)
				continue
			}
			b.AccountConnClient.Send <- msgB
		}
	}()

	return b.binanceConn.StartDepthStream(ctx, acct.accountType, bp.SymbolName, limit, stream)
}

func (b *BinanceAdapter) SubscribeBBO(ctx context.Context, payload messages.AccountConnectBBOPayload) error {
	if payload.Binance == nil {
		return fmt.Errorf("binance payload is required for BBO stream")
	}
	bp := payload.Binance

	acct, err := b.registry.Get(bp.AccountID)
	if err != nil {
		return err
	}

	symbolName := bp.SymbolName

	var streamId string
	if symbolName == "" {
		streamId = "bbo_all"
	} else {
		streamId = "bbo_" + strings.ToLower(symbolName)
	}

	if err := b.AccountConnClient.AddStream(ctx, streamId); err != nil {
		return err
	}
	stream := b.AccountConnClient.Streams[streamId]

	go func() {
		for bboB := range stream {
			msg := messageutils.CreateSuccessResponse(ctx, messages.TypeBBOUpdate, messages.Binance, b.AccountConnClient.ID, bboB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				log.Printf("Failed to marshal BBO stream message: %v", err)
				continue
			}
			b.AccountConnClient.Send <- msgB
		}
	}()

	return b.binanceConn.StartBBOStream(ctx, acct.accountType, symbolName, stream)
}

// sendFailure reports a background failure to the client. It gives up if the
// client's context is cancelled, so it can't block on a gone client.
func (b *BinanceAdapter) sendFailure(ctx context.Context, msgType messages.MessageType, cause error) {
	msg := messageutils.CreateFailureResponse(ctx, msgType, messages.Binance, b.AccountConnClient.ID, cause)
	msgB, err := json.Marshal(msg)
	if err != nil {
		log.Printf("failed to marshal failure response: %v", err)
		return
	}
	select {
	case b.AccountConnClient.Send <- msgB:
	case <-ctx.Done():
	}
}

func parseFloat(s string) float64 {
	val, err := strconv.ParseFloat(s, 64)
	if err != nil {
		log.Printf("Failed to parse float from string %q: %v", s, err)
		return 0
	}
	return val
}

// parseDepthLevels converts Binance's [price, qty] string-pair arrays into typed levels.
func parseDepthLevels(raw [][]string) []messages.AccountConnectDepthLevel {
	levels := make([]messages.AccountConnectDepthLevel, 0, len(raw))
	for _, lvl := range raw {
		if len(lvl) != 2 {
			continue
		}
		levels = append(levels, messages.AccountConnectDepthLevel{
			Price:    parseFloat(lvl[0]),
			Quantity: parseFloat(lvl[1]),
		})
	}
	return levels
}
