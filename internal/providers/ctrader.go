package providers

import (
	"account-connect/assetmeta"
	"account-connect/common"
	"account-connect/config"
	gen_messages "account-connect/gen"
	reqtrack "account-connect/internal/accountconnectrequestutils"
	"account-connect/internal/clients"
	"account-connect/internal/mappers"
	accdb "account-connect/persistence"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	acount_connect_messages "account-connect/internal/messages"

	messageutils "account-connect/internal/accountconnectmessageutils"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

const (
	MESSAGE_TYPE             = websocket.BinaryMessage
	ctraderHeartbeatInterval = 10 * time.Second
	ctraderPriceScale        = 100000.0
	ctraderCallTimeout       = 20 * time.Second
	maxCtraderTickages       = 300
	ctraderBulkTimeout       = 45 * time.Second
	symbolInfoChunk          = 300
)

type MessageHandler func(ctx context.Context, clientMsgId string, payload []byte) error

type appauthcredentials struct {
	ClientSecret string
	ClientId     string
	AccessToken  string
}

type SymCategory struct {
	name         string
	assetClassId int64
}

type AssetInfo struct {
	AssetId     int64
	Name        string
	DisplayName string
	Digits      int32
}

// ctraderReqMeta is the cTrader-specific data a request carries alongside the
// generic context and response channel.
type ctraderReqMeta struct {
	ctid            *int64
	symbolId        int64
	isReconnect     bool
	silent          bool
	symbolName      string
	period          string
	trendbarspaging *trendbarPaging
	tickPaging      *tickPaging
}

type trendbarPaging struct {
	ctid                 *int64
	symbolId             int64
	period               gen_messages.ProtoOATrendbarPeriod
	from, to             int64
	lastEmittedTimestamp uint32
	hasEmittedTimestamp  bool
}

type rawTick struct{ ts, px int64 }

type tickPaging struct {
	ctid             *int64
	symbolId         int64
	quoteType        gen_messages.ProtoOAQuoteType
	from, to         int64 // `to` moves back as pages arrive
	overlapTimestamp *int64
	pages            int
}

// pendingRequest and pendingResponse are the shared tracker's types, fixed to
// cTrader's metadata.
type pendingRequest = reqtrack.Pending[ctraderReqMeta]
type pendingResponse = reqtrack.Response

type CTrader struct {
	accDb             accdb.AccountConnectCache
	AccountConnClient *clients.AccountConnectClient
	AccessToken       string
	accountCurrencies map[int64]string
	PlatformConn      *websocket.Conn
	handlers          map[uint32]MessageHandler
	authCompleted     chan bool
	readyForAccount   bool
	reqs              *reqtrack.Tracker[ctraderReqMeta]
	mutex             sync.Mutex
	accountBrokers    map[int64]string

	candleBuilders     map[int64][]*candleBuilder
	symbolDigits       map[int64]int32
	builderMutex       sync.Mutex
	tickListeners      map[int64][]chan []byte
	writeMu            sync.Mutex
	symbolCategories   map[int64]*SymCategory
	assetClasses       map[int64]string
	categoryMutex      sync.Mutex
	accountEnvs        map[int64]bool // ctid -> Live (true = live account, false = demo)
	accountEnvMu       sync.Mutex
	activeAccounts     map[int64]bool
	accountAuthWaiters map[int64]chan struct{}
	sessionCtx         context.Context
	sessionMu          sync.Mutex
	symbolAccounts     map[int64]map[int64]struct{} // symbol ID -> active CTIDs
	currentEnv         string
	connMu             sync.Mutex
	connCancel         context.CancelFunc
	clientId           string
	clientSecret       string
	hasConnectedOnce   bool
	symbolNameToId     map[int64]map[string]int64 // ctid -> symbol name -> symbol id
	symbolMu           sync.Mutex
	assetsByCtid       map[int64]map[int64]*AssetInfo // ctid -> assetId -> AssetInfo
	assetInfoMu        sync.Mutex
	iconResolver       *assetmeta.IconResolver
}

type CtraderAdapter struct {
	ctrader       CTrader
	assetProvider assetmeta.Provider
}

func NewCtraderAdapter(accdb accdb.AccountConnectCache, accountConnClient *clients.AccountConnectClient, ctraderconfig *config.CtraderConfig, assetProvider assetmeta.Provider, iconResolver *assetmeta.IconResolver) *CtraderAdapter {
	cta := &CtraderAdapter{
		ctrader:       *NewCTrader(accdb, accountConnClient, ctraderconfig),
		assetProvider: assetProvider,
	}
	cta.ctrader.iconResolver = iconResolver
	return cta
}

func NewCTrader(accdb accdb.AccountConnectCache, accountConnClient *clients.AccountConnectClient, ctraderconfig *config.CtraderConfig) *CTrader {
	return &CTrader{
		accDb:              accdb,
		AccountConnClient:  accountConnClient,
		AccessToken:        ctraderconfig.AccessToken,
		accountCurrencies:  make(map[int64]string),
		handlers:           make(map[uint32]MessageHandler),
		authCompleted:      make(chan bool, 1),
		reqs:               reqtrack.NewTracker[ctraderReqMeta](),
		candleBuilders:     make(map[int64][]*candleBuilder),
		tickListeners:      make(map[int64][]chan []byte),
		symbolDigits:       make(map[int64]int32),
		symbolCategories:   make(map[int64]*SymCategory),
		assetClasses:       make(map[int64]string),
		accountEnvs:        make(map[int64]bool),
		activeAccounts:     make(map[int64]bool),
		accountAuthWaiters: make(map[int64]chan struct{}),
		symbolAccounts:     make(map[int64]map[int64]struct{}),
		symbolNameToId:     make(map[int64]map[string]int64),
		assetsByCtid:       make(map[int64]map[int64]*AssetInfo),
		accountBrokers:     make(map[int64]string),
	}
}

// RegisterHandler registers a handler for expected protobuf messages.
func (t *CTrader) RegisterHandler(msgType uint32, handler MessageHandler) {
	t.handlers[msgType] = handler
}

func (t *CTrader) registerHandlers() {
	t.RegisterHandler(uint32(common.ApplicationAthRes), t.handleApplicationAuthResponse)
	t.RegisterHandler(uint32(common.AccountAuthRes), t.handleAccountAuthResponse)
	t.RegisterHandler(uint32(common.ErrorRes), t.handleErrorReponse)
	t.RegisterHandler(uint32(common.HeartBeatRes), t.handleHeartBeatMessage)
	t.RegisterHandler(uint32(common.DealsRes), t.handleAccountHistoricalDeals)
	t.RegisterHandler(uint32(common.TokenRes), t.handleRefreshTokenResponse)
	t.RegisterHandler(uint32(common.TraderInfoRes), t.handleTraderInfoResponse)
	t.RegisterHandler(uint32(common.TrendBarsRes), t.handleTrendBarsResponse)
	t.RegisterHandler(uint32(common.SymbolListRes), t.handleSymbolListResponse)
	t.RegisterHandler(uint32(common.AccountSymbolInfoRes), t.handlePassthrough)
	t.RegisterHandler(uint32(common.AccountListRes), t.handleAccountListResponse)
	t.RegisterHandler(uint32(common.SpotEventMsgType), t.handleSpotEvent)
	t.RegisterHandler(uint32(common.AccountReconcileRes), t.handleAccountReconcileRes)
	t.RegisterHandler(uint32(common.TickDataRes), t.handleTickDataResponse)
	t.RegisterHandler(uint32(common.SymbolCategoryListRes), t.handlePassthrough)
	t.RegisterHandler(uint32(common.AssetClassListRes), t.handlePassthrough)
	t.RegisterHandler(uint32(common.AssetListRes), t.handlePassthrough)
}

func (t *CTrader) cacheSymbolNames(ctid int64, syms []acount_connect_messages.AccountConnectSymbol) {
	t.symbolMu.Lock()
	defer t.symbolMu.Unlock()

	m, ok := t.symbolNameToId[ctid]
	if !ok {
		m = make(map[string]int64)
		t.symbolNameToId[ctid] = m
	}

	for _, s := range syms {
		if s.Ctrader == nil {
			continue
		}
		m[s.Ctrader.SymbolName] = s.Ctrader.SymbolId
	}
}

func (t *CTrader) cacheAssets(ctid int64, assets []*gen_messages.ProtoOAAsset) {
	t.assetInfoMu.Lock()
	defer t.assetInfoMu.Unlock()

	m, ok := t.assetsByCtid[ctid]
	if !ok {
		m = make(map[int64]*AssetInfo)
		t.assetsByCtid[ctid] = m
	}

	for _, a := range assets {
		if a.AssetId == nil || a.Name == nil {
			continue
		}
		info := &AssetInfo{
			AssetId: *a.AssetId,
			Name:    *a.Name,
		}
		if a.DisplayName != nil {
			info.DisplayName = *a.DisplayName
		}
		if a.Digits != nil {
			info.Digits = *a.Digits
		}
		m[*a.AssetId] = info
	}
}

func (t *CTrader) getAssetInfo(ctid int64, assetId int64) (*AssetInfo, bool) {
	t.assetInfoMu.Lock()
	defer t.assetInfoMu.Unlock()
	info, ok := t.assetsByCtid[ctid][assetId]
	return info, ok
}

func (t *CTrader) getCategoryAndAssetClass(categoryId int64) (categoryName string, assetClassName string, ok bool) {
	t.categoryMutex.Lock()
	defer t.categoryMutex.Unlock()

	cat, exists := t.symbolCategories[categoryId]
	if !exists || cat == nil {
		return "", "", false
	}

	assetClassName = t.assetClasses[cat.assetClassId]
	return cat.name, assetClassName, true
}

func (t *CTrader) resolveSymbolId(ctx context.Context, ctid *int64, symbolName string) (int64, error) {
	if ctid == nil {
		return 0, fmt.Errorf("ctid is required to resolve symbol name %q", symbolName)
	}

	t.symbolMu.Lock()
	id, ok := t.symbolNameToId[*ctid][symbolName]
	t.symbolMu.Unlock()
	if ok {
		return id, nil
	}

	if err := t.fetchAndCacheSymbolList(ctx, ctid); err != nil {
		return 0, fmt.Errorf("failed to resolve symbol %q: %w", symbolName, err)
	}

	t.symbolMu.Lock()
	id, ok = t.symbolNameToId[*ctid][symbolName]
	t.symbolMu.Unlock()

	if !ok {
		return 0, fmt.Errorf("unknown symbol name %q for account %d", symbolName, *ctid)
	}
	return id, nil
}

func (t *CTrader) fetchAndCacheSymbolList(ctx context.Context, ctid *int64) error {
	// silent: the response handler hands the raw payload back to us instead of
	// forwarding a symbol list to the client.
	req := newCtraderPending(ctx)
	req.Meta.silent = true

	payload, err := t.callReq(ctx, common.REQ_SYMBOL_LIST, common.AccountSymbolListMsgType,
		&gen_messages.ProtoOASymbolsListReq{CtidTraderAccountId: ctid}, req)
	if err != nil {
		return fmt.Errorf("symbol list request: %w", err)
	}

	var r gen_messages.ProtoOASymbolsListRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal symbol list: %w", err)
	}

	syms := mappers.ProtoSymbolListResponseToAccountConnectSymbol(&r)
	t.cacheSymbolNames(*ctid, syms)
	return nil
}

// connectToEnvironment (re)establishes PlatformConn against the given
// environment ("demo" or "live").
func (t *CTrader) connectToEnvironment(ctx context.Context, env string) error {
	t.connMu.Lock()
	defer t.connMu.Unlock()

	if t.currentEnv == env && t.PlatformConn != nil {
		return nil
	}

	isReconnect := t.hasConnectedOnce

	// tear down the existing connection, if any
	if t.connCancel != nil {
		t.connCancel()
	}
	if t.PlatformConn != nil {
		t.PlatformConn.Close()
	}

	endpoint, port, err := config.EndpointForEnvironment(env)
	if err != nil {
		return err
	}
	if endpoint == "" || port == 0 {
		return fmt.Errorf("missing endpoint configuration for environment %q", env)
	}

	dialer := websocket.DefaultDialer
	dialer.EnableCompression = true
	dialer.HandshakeTimeout = 10 * time.Second

	url := fmt.Sprintf("wss://%s:%d", endpoint, port)
	conn, _, err := dialer.Dial(url, nil)
	if err != nil {
		return fmt.Errorf("failed to dial %s environment: %w", env, err)
	}

	connCtx, cancel := context.WithCancel(ctx)
	t.PlatformConn = conn
	t.connCancel = cancel
	t.currentEnv = env

	t.mutex.Lock()
	t.readyForAccount = false
	t.mutex.Unlock()

	t.registerHandlers()

	go t.StartConnectionReader(connCtx, conn)
	go t.startHeartbeatTicker(connCtx)

	if err := t.AuthorizeApplication(connCtx, appauthcredentials{
		ClientId:     t.clientId,
		ClientSecret: t.clientSecret,
	}, isReconnect); err != nil {
		return fmt.Errorf("failed to re-authorize application on %s: %w", env, err)
	}

	select {
	case <-t.authCompleted:
		t.hasConnectedOnce = true
		return nil
	case <-connCtx.Done():
		return fmt.Errorf("context cancelled while waiting for application auth on %s", env)
	case <-time.After(15 * time.Second):
		return fmt.Errorf("timed out waiting for application auth on %s", env)
	}
}

func (cta *CtraderAdapter) EstablishConnection(ctx context.Context, cfg config.PlatformConfigs) error {
	cta.ctrader.sessionMu.Lock()
	cta.ctrader.sessionCtx = ctx
	cta.ctrader.sessionMu.Unlock()
	if err := cta.ctrader.EstablishCtraderConnection(ctx, config.CtraderConfig{
		ClientId:     cfg.Ctrader.ClientId,
		ClientSecret: cfg.Ctrader.ClientSecret,
	}); err != nil {
		log.Printf("Connection establishment to ctrader fail: %v", err)
		return err
	}
	return nil
}

func (cta *CtraderAdapter) AuthorizeAccount(ctx context.Context, payload acount_connect_messages.AccountConnectAuthorizeTradingAccountPayload) error {
	return cta.ctrader.AuthorizeAccount(ctx, payload.AccountId)
}

func (cta *CtraderAdapter) GetUserAccounts(ctx context.Context) error {
	return nil
}

func (cta *CtraderAdapter) GetTradingSymbols(ctx context.Context, payload acount_connect_messages.AccountConnectSymbolsPayload) error {
	//Add additional check if the ctid is a valid ctid
	return cta.ctrader.GetAccountTradingSymbols(ctx, payload.AccountID)
}

func (cta *CtraderAdapter) GetHistoricalTrades(ctx context.Context, payload acount_connect_messages.AccountConnectHistoricalDealsPayload) error {
	if payload.Ctid == nil {
		return fmt.Errorf("ctid is required for historical deals")
	}
	return cta.ctrader.GetAccountHistoricalDeals(ctx, payload)
}

func (cta *CtraderAdapter) GetAccountInfo(ctx context.Context, payload acount_connect_messages.AccountConnectAccountInfoPayload) error {
	return cta.ctrader.GetAccountInfo(ctx, (*int64)(payload.AccountID))
}

func (cta *CtraderAdapter) GetAccountOrders(ctx context.Context, accountConnectPayload acount_connect_messages.AccountConnectOrderPayload) error {

	if accountConnectPayload.Ctrader == nil {
		return fmt.Errorf("ctrader payload is required")
	}

	if err := cta.requireCtid(accountConnectPayload.Ctrader.CtID); err != nil {
		return err
	}
	return cta.ctrader.GetAccountOrders(ctx, *accountConnectPayload.Ctrader)

}

func (cta *CtraderAdapter) GetHistoricalTicks(ctx context.Context, payload acount_connect_messages.AccountConnectTickDataPayload) error {
	if payload.Ctrader == nil {
		return fmt.Errorf("ctrader payload is required for tick data")
	}
	return cta.ctrader.GetAccountHistoricalTicks(ctx, *payload.Ctrader)
}

func (cta *CtraderAdapter) requireCtid(ctid *int64) error {
	if ctid == nil {
		return fmt.Errorf("ctid is required")
	}
	return nil
}

func (cta *CtraderAdapter) GetSymbolTrendBars(ctx context.Context, payload acount_connect_messages.AccountConnectTrendBarsPayload) error {
	return cta.ctrader.GetChartTrendBars(ctx, payload)
}

func (cta *CtraderAdapter) SubscribeOHLC(ctx context.Context, payload acount_connect_messages.AccountConnectCandlestickStreamPayload) error {
	if payload.AccountID == 0 {
		return fmt.Errorf("account_id is required for ctrader candlestick stream")
	}
	if payload.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for ctrader candlestick stream")
	}
	if payload.Period == "" {
		return fmt.Errorf("period is required for ctrader candlestick stream")
	}

	if _, err := mappers.PeriodStrToDuration(payload.Period); err != nil {
		return fmt.Errorf("invalid period: %w", err)
	}

	streamId := fmt.Sprintf("candlestick_ctrader_%d_%s", payload.AccountID, payload.SymbolName)
	if err := cta.ctrader.AccountConnClient.AddStream(ctx, streamId); err != nil {
		return err
	}
	stream := cta.ctrader.AccountConnClient.Streams[streamId]

	go func() {
		for barB := range stream {
			msg := messageutils.CreateSuccessResponse(ctx, acount_connect_messages.TypeOHLCUpdate, acount_connect_messages.Ctrader, cta.ctrader.AccountConnClient.ID, barB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				log.Printf("Failed to marshal candlestick stream message: %v", err)
				continue
			}
			cta.ctrader.AccountConnClient.Send <- msgB
		}
	}()

	return cta.ctrader.StartCandlestickStream(ctx, payload, stream)
}

func (cta *CtraderAdapter) SubscribeTicks(ctx context.Context, payload acount_connect_messages.AccountConnectTickDataPayload) error {
	if payload.Ctrader == nil {
		return fmt.Errorf("ctrader payload is required for tick stream")
	}
	if payload.Ctrader.AccountID == 0 {
		return fmt.Errorf("account_id is required for ctrader candlestick stream")
	}
	if payload.Ctrader.SymbolName == "" {
		return fmt.Errorf("symbol_name is required for ctrader subscribe")
	}

	ctid := (*int64)(&payload.Ctrader.AccountID)

	streamId := fmt.Sprintf("ticks_ctrader_%s", payload.Ctrader.SymbolName)
	if err := cta.ctrader.AccountConnClient.AddStream(ctx, streamId); err != nil {
		return err
	}
	stream := cta.ctrader.AccountConnClient.Streams[streamId]

	go func() {
		for tickB := range stream {
			msg := messageutils.CreateSuccessResponse(ctx, acount_connect_messages.TypeTicksUpdate, acount_connect_messages.Ctrader, cta.ctrader.AccountConnClient.ID, tickB)
			msgB, err := json.Marshal(msg)
			if err != nil {
				log.Printf("Failed to marshal tick stream message: %v", err)
				continue
			}
			cta.ctrader.AccountConnClient.Send <- msgB
		}
	}()

	return cta.ctrader.StartTickStream(ctx, ctid, payload.Ctrader.SymbolName, stream)
}

func (cta *CtraderAdapter) GetOrderBookDepth(ctx context.Context, payload acount_connect_messages.AccountConnectDepthPayload) error {
	return fmt.Errorf("order book depth not yet supported for ctrader")
}
func (cta *CtraderAdapter) SubscribeDepth(ctx context.Context, payload acount_connect_messages.AccountConnectDepthPayload) error {
	return fmt.Errorf("live depth stream not yet supported for ctrader")
}

func (cta *CtraderAdapter) SubscribeBBO(ctx context.Context, payload acount_connect_messages.AccountConnectBBOPayload) error {
	return fmt.Errorf("bbo stream not yet supported for ctrader")
}

func (cta *CtraderAdapter) Disconnect(ctx context.Context) error {
	return cta.ctrader.DisconnectPlatformConn()
}

func (t *CTrader) EstablishCtraderConnection(ctx context.Context, ctraderConfig config.CtraderConfig) error {
	t.sessionMu.Lock()
	t.sessionCtx = ctx
	t.sessionMu.Unlock()
	if ctraderConfig.ClientId == "" || ctraderConfig.ClientSecret == "" {
		return fmt.Errorf("missing cTrader client credentials")
	}
	t.clientId = ctraderConfig.ClientId
	t.clientSecret = ctraderConfig.ClientSecret

	return t.connectToEnvironment(ctx, "demo")
}

// safeWriteMessage serializes all writes to PlatformConn.
func (t *CTrader) safeWriteMessage(data []byte) error {
	conn := t.PlatformConn
	if conn == nil {
		return errors.New("not connected to ctrader")
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return conn.WriteMessage(MESSAGE_TYPE, data)
}

// startHeartbeatTicker proactively sends a heartbeat to cTrader on a fixed interval
func (t *CTrader) startHeartbeatTicker(ctx context.Context) {
	ticker := time.NewTicker(ctraderHeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			msgP := &gen_messages.ProtoMessage{
				PayloadType: &common.HeartBeatMsgType,
			}
			protoMessage, err := proto.Marshal(msgP)
			if err != nil {
				log.Printf("failed to marshal heartbeat: %v", err)
				continue
			}

			if err := t.safeWriteMessage(protoMessage); err != nil {
				log.Printf("failed to send heartbeat, ctrader connection likely dead: %v", err)
				return
			}
		}
	}
}

// StartConnectionReader continuously reads protobuf messages from conn until it
// fails.
func (t *CTrader) StartConnectionReader(ctx context.Context, conn *websocket.Conn) {
	for {
		_, msgB, err := conn.ReadMessage()
		if err != nil {
			t.handleConnectionLost(ctx, conn, err)
			return
		}

		var msgP gen_messages.ProtoMessage
		if err := proto.Unmarshal(msgB, &msgP); err != nil {
			log.Printf("Failed to unmarshal protocol message: %v", err)
			continue
		}

		handler, ok := t.handlers[msgP.GetPayloadType()]
		if !ok {
			log.Printf("No handler for message type %d", msgP.GetPayloadType())
			continue
		}

		id := msgP.GetClientMsgId()
		var (
			req    *pendingRequest
			hasReq bool
		)
		if id != "" {
			req, hasReq = t.reqs.Get(id)
		}

		if err := handler(ctx, id, msgP.Payload); err != nil {
			log.Printf("Handler error for type %d: %v", msgP.GetPayloadType(), err)
			if hasReq {
				t.reqs.Take(id)
				go t.sendFailure(req.Ctx, acount_connect_messages.TypeError, err)
			}
		}
	}
}

// handleConnectionLost runs when a read fails. A cancelled ctx means we closed
// the connection ourselves (disconnect or environment switch), which is not a
// failure. Otherwise the connection is dropped from the adapter, so later
// requests fail cleanly and the next account authorization reconnects, and the
// client is told.
func (t *CTrader) handleConnectionLost(ctx context.Context, conn *websocket.Conn, err error) {
	if ctx.Err() != nil {
		return
	}
	log.Printf("cTrader connection lost: %v", err)
	conn.Close()

	t.connMu.Lock()
	if t.PlatformConn != conn {
		t.connMu.Unlock()
		return
	}
	t.PlatformConn = nil
	env := t.currentEnv
	t.connMu.Unlock()

	t.reqs.FailAll(fmt.Errorf("connection to ctrader was lost: %w", err))
	t.sessionMu.Lock()
	sessionCtx := t.sessionCtx
	t.sessionMu.Unlock()
	if sessionCtx == nil {
		sessionCtx = ctx
	}
	notifyProviderConnection(sessionCtx, t.AccountConnClient, acount_connect_messages.Ctrader,
		"ctrader.connection", "reconnecting", err.Error(), 0)
	go t.reconnect(sessionCtx, env)
}

func (t *CTrader) reconnect(ctx context.Context, env string) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := t.connectToEnvironment(ctx, env)
		if err == nil {
			err = t.restoreSubscriptions(ctx, env)
		}
		if err == nil {
			notifyProviderConnection(ctx, t.AccountConnClient, acount_connect_messages.Ctrader,
				"ctrader.connection", "connected", "", 0)
			return
		}
		t.DisconnectPlatformConn()

		notifyProviderConnection(ctx, t.AccountConnClient, acount_connect_messages.Ctrader,
			"ctrader.connection", "reconnecting", err.Error(), backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

func (t *CTrader) restoreSubscriptions(ctx context.Context, env string) error {
	t.accountEnvMu.Lock()
	activeAccounts := make([]int64, 0, len(t.activeAccounts))
	accountEnvs := make(map[int64]bool, len(t.accountEnvs))
	for ctid, isLive := range t.accountEnvs {
		accountEnvs[ctid] = isLive
	}
	for ctid := range t.activeAccounts {
		if (env == "live") == accountEnvs[ctid] {
			activeAccounts = append(activeAccounts, ctid)
		}
	}
	t.accountEnvMu.Unlock()

	for _, ctid := range activeAccounts {
		authenticated := make(chan struct{}, 1)
		t.accountEnvMu.Lock()
		t.accountAuthWaiters[ctid] = authenticated
		t.accountEnvMu.Unlock()
		if err := t.AuthorizeAccount(ctx, &ctid); err != nil {
			t.accountEnvMu.Lock()
			delete(t.accountAuthWaiters, ctid)
			t.accountEnvMu.Unlock()
			return fmt.Errorf("failed to reauthorize cTrader account %d: %w", ctid, err)
		}
		select {
		case <-ctx.Done():
			t.accountEnvMu.Lock()
			delete(t.accountAuthWaiters, ctid)
			t.accountEnvMu.Unlock()
			return ctx.Err()
		case <-time.After(ctraderCallTimeout):
			t.accountEnvMu.Lock()
			delete(t.accountAuthWaiters, ctid)
			t.accountEnvMu.Unlock()
			return fmt.Errorf("timed out reauthorizing cTrader account %d", ctid)
		case <-authenticated:
		}
	}

	t.builderMutex.Lock()
	type spotSubscription struct {
		ctid     int64
		symbolID int64
		builders []*candleBuilder
	}
	var subscriptions []spotSubscription
	for symbolID, accounts := range t.symbolAccounts {
		for ctid := range accounts {
			if (env == "live") != accountEnvs[ctid] {
				continue
			}
			var builders []*candleBuilder
			for _, builder := range t.candleBuilders[symbolID] {
				if builder.ctid == ctid {
					builders = append(builders, builder)
				}
			}
			subscriptions = append(subscriptions, spotSubscription{ctid: ctid, symbolID: symbolID, builders: builders})
		}
	}
	t.builderMutex.Unlock()

	for _, sub := range subscriptions {
		ctid := sub.ctid
		if err := t.subscribeSpots(ctx, &ctid, []int64{sub.symbolID}); err != nil {
			return fmt.Errorf("failed to restore cTrader spot subscription: %w", err)
		}
		for _, builder := range sub.builders {
			if err := t.subscribeLiveTrendbar(ctx, &ctid, sub.symbolID, builder.period); err != nil {
				return fmt.Errorf("failed to restore cTrader trendbar subscription: %w", err)
			}
		}
	}
	return nil
}

// AuthorizeApplication is a request  authorizing an application to work with the cTrader platform Proxies.
func (t *CTrader) AuthorizeApplication(ctx context.Context, creds appauthcredentials, isReconnect bool) error {
	if creds.ClientId == "" || creds.ClientSecret == "" {
		return errors.New("client credentials not set")
	}

	msgReq := &gen_messages.ProtoOAApplicationAuthReq{
		ClientId:     &creds.ClientId,
		ClientSecret: &creds.ClientSecret,
	}
	msgB, err := proto.Marshal(msgReq)
	if err != nil {
		return fmt.Errorf("failed to marshal auth request: %w", err)
	}
	msgP := &gen_messages.ProtoMessage{
		PayloadType: &common.AppAuthMsgType,
		Payload:     msgB,
		ClientMsgId: &common.REQ_APP_AUTH,
	}

	protoMessage, err := proto.Marshal(msgP)
	if err != nil {
		return fmt.Errorf("failed to marshal protocol message: %w", err)
	}

	req := newCtraderPending(ctx)
	req.Meta.isReconnect = isReconnect

	t.reqs.Add(common.REQ_ACCOUNT_LIST, req)

	err = t.safeWriteMessage(protoMessage)
	if err != nil {
		t.reqs.Take(common.REQ_ACCOUNT_LIST)
		return fmt.Errorf("failed to send auth request: %w", err)
	}

	return nil

}

// DisconnectPlatformConn is idempotent. It used to return an error when there
// was no connection, and handleClientDisconnect returns on the first adapter
// error, so one already-dropped adapter skipped closing the client's streams.
func (t *CTrader) DisconnectPlatformConn() error {
	t.connMu.Lock()
	defer t.connMu.Unlock()

	if t.connCancel != nil {
		t.connCancel()
		t.connCancel = nil
	}
	if t.PlatformConn == nil {
		return nil
	}
	err := t.PlatformConn.Close()
	t.PlatformConn = nil
	return err
}

func (t *CTrader) AuthorizeAccount(ctx context.Context, accountId *int64) error {
	if accountId == nil {
		return errors.New("account id cannot be nil")
	}
	if len(strconv.FormatInt(*accountId, 10)) < 8 {
		return errors.New("invalid Account id")
	}

	t.accountEnvMu.Lock()
	isLive, known := t.accountEnvs[*accountId]
	t.accountEnvMu.Unlock()
	if !known {
		return fmt.Errorf("account id %d not found in fetched account list — call connect first", *accountId)
	}

	wantEnv := "demo"
	if isLive {
		wantEnv = "live"
	}

	if err := t.connectToEnvironment(ctx, wantEnv); err != nil {
		return fmt.Errorf("failed to connect to %s environment for account %d: %w", wantEnv, *accountId, err)
	}

	t.mutex.Lock()
	ready := t.readyForAccount
	t.mutex.Unlock()
	if !ready {
		return errors.New("application not yet authorized")
	}

	msgReq := &gen_messages.ProtoOAAccountAuthReq{
		CtidTraderAccountId: accountId,
		AccessToken:         &t.AccessToken,
	}
	msgB, err := proto.Marshal(msgReq)
	if err != nil {
		return fmt.Errorf("failed to marshal auth request: %w", err)
	}
	msgP := &gen_messages.ProtoMessage{
		PayloadType: &common.AccountAuthMsgType,
		Payload:     msgB,
		ClientMsgId: &common.REQ_ACCOUNT_AUTH,
	}
	protoMessage, err := proto.Marshal(msgP)
	if err != nil {
		return fmt.Errorf("failed to marshal protocol message: %w", err)
	}

	return t.safeWriteMessage(protoMessage)
}

// GetUserAcountListByAccessToken gets a list of granted trader's accounts for the access token
func (t *CTrader) GetUserAcountListByAccessToken(accessToken string) error {
	t.mutex.Lock()
	if !t.readyForAccount {
		t.mutex.Unlock()
		return errors.New("application not yet authorized")
	}
	t.mutex.Unlock()

	msgReq := &gen_messages.ProtoOAGetAccountListByAccessTokenReq{
		AccessToken: &accessToken,
	}
	msgB, err := proto.Marshal(msgReq)
	if err != nil {
		return fmt.Errorf("failed to marshal account list request: %w", err)
	}
	msgP := &gen_messages.ProtoMessage{
		PayloadType: &common.AccountListMsgType,
		Payload:     msgB,
		ClientMsgId: &common.REQ_ACCOUNT_LIST,
	}
	protoMessage, err := proto.Marshal(msgP)
	if err != nil {
		return fmt.Errorf("failed to marshal protocol message: %w", err)
	}

	err = t.safeWriteMessage(protoMessage)
	if err != nil {
		return fmt.Errorf("failed to send account list request: %w", err)
	}

	return nil
}

// GetAccountInfo will retrieve the trader's information for the specified ctidTraderAccountId
func (t *CTrader) GetAccountInfo(ctx context.Context, ctidTraderAccountId *int64) error {
	_, err := t.send(common.REQ_TRADER_INFO, common.TraderInfoMsgType,
		&gen_messages.ProtoOATraderReq{CtidTraderAccountId: ctidTraderAccountId},
		newCtraderPending(ctx))
	if err != nil {
		return fmt.Errorf("failed to get trader info: %w", err)
	}
	return nil
}

// GetAccountTraderInfo will retrieve the trader's information for the specified ctidTraderAccountId
func (t *CTrader) GetAccountOrders(ctx context.Context, requestOPts acount_connect_messages.CtraderOrdersRequestPayload) error {
	_, err := t.send(common.REQ_ACCOUNT_ORDERS, common.AccountReconcileReq,
		&gen_messages.ProtoOAReconcileReq{CtidTraderAccountId: requestOPts.CtID},
		newCtraderPending(ctx))
	if err != nil {
		return fmt.Errorf("failed to get account orders: %w", err)
	}
	return nil
}

func (t *CTrader) StartCandlestickStream(ctx context.Context, payload acount_connect_messages.AccountConnectCandlestickStreamPayload, strm chan []byte) error {
	ctid := int64(payload.AccountID)

	symbolId, err := t.resolveSymbolId(ctx, &ctid, payload.SymbolName)
	if err != nil {
		return err
	}

	digits, err := t.getSymbolDigits(ctx, &ctid, symbolId)
	if err != nil {
		return fmt.Errorf("failed to fetch symbol digits: %w", err)
	}

	builder, err := newCandleBuilder(ctid, symbolId, payload.SymbolName, payload.Period, digits, strm)
	if err != nil {
		return fmt.Errorf("invalid period: %w", err)
	}

	t.builderMutex.Lock()
	existingCandles := t.candleBuilders[symbolId]
	existingTicks := t.tickListeners[symbolId]
	spotAlreadySubscribed := len(existingCandles) > 0 || len(existingTicks) > 0
	t.candleBuilders[symbolId] = append(existingCandles, builder)
	if t.symbolAccounts[symbolId] == nil {
		t.symbolAccounts[symbolId] = make(map[int64]struct{})
	}
	t.symbolAccounts[symbolId][ctid] = struct{}{}
	t.builderMutex.Unlock()

	if !spotAlreadySubscribed {
		if err := t.subscribeSpots(ctx, &ctid, []int64{symbolId}); err != nil {
			return fmt.Errorf("failed to subscribe to spots: %w", err)
		}
	}

	if err := t.subscribeLiveTrendbar(ctx, &ctid, symbolId, payload.Period); err != nil {
		return fmt.Errorf("failed to subscribe to live trendbar: %w", err)
	}

	return nil
}

// StartTickStream subscribes strm to live bid/ask updates for a symbol.
func (t *CTrader) StartTickStream(ctx context.Context, ctid *int64, symbolName string, strm chan []byte) error {
	symbolId, err := t.resolveSymbolId(ctx, ctid, symbolName)
	if err != nil {
		return err
	}
	if _, err := t.getSymbolDigits(ctx, ctid, symbolId); err != nil {
		return fmt.Errorf("failed to fetch symbol digits: %w", err)
	}

	t.builderMutex.Lock()
	existingCandles := len(t.candleBuilders[symbolId]) > 0
	existingTicks := len(t.tickListeners[symbolId]) > 0
	t.tickListeners[symbolId] = append(t.tickListeners[symbolId], strm)
	if t.symbolAccounts[symbolId] == nil {
		t.symbolAccounts[symbolId] = make(map[int64]struct{})
	}
	t.symbolAccounts[symbolId][*ctid] = struct{}{}
	t.builderMutex.Unlock()

	if !existingCandles && !existingTicks {
		if err := t.subscribeSpots(ctx, ctid, []int64{symbolId}); err != nil {
			return fmt.Errorf("failed to subscribe to spots: %w", err)
		}
	}

	return nil
}

// subscribeSpots sends a request to subscribe to live spot price events for the given symbol IDs.
// This is fire-and-forget: cTrader does not send a meaningful synchronous response to correlate,
// since live ProtoOASpotEvent pushes are the de facto continuation of this request.
func (t *CTrader) subscribeSpots(ctx context.Context, ctid *int64, symbolIds []int64) error {
	msgReq := &gen_messages.ProtoOASubscribeSpotsReq{
		CtidTraderAccountId: ctid,
		SymbolId:            symbolIds,
	}
	msgB, err := proto.Marshal(msgReq)
	if err != nil {
		return fmt.Errorf("failed to marshal subscribe spots request: %w", err)
	}
	msgP := &gen_messages.ProtoMessage{
		PayloadType: &common.SubscribeSpotsMsgType,
		Payload:     msgB,
		ClientMsgId: &common.REQ_SUBSCRIBE_SPOTS,
	}

	protoMessage, err := proto.Marshal(msgP)
	if err != nil {
		return fmt.Errorf("failed to marshal protocol message: %w", err)
	}

	if err := t.safeWriteMessage(protoMessage); err != nil {
		return fmt.Errorf("failed to send subscribe spots request: %w", err)
	}

	return nil
}

// subscribeLiveTrendbar sends a request to subscribe to live trend bar pushes for the given
// symbol and period. Per cTrader's OpenAPI, this requires an existing spot subscription for
// the same symbol — callers must subscribeSpots first.
func (t *CTrader) subscribeLiveTrendbar(ctx context.Context, ctid *int64, symbolId int64, period string) error {
	trendPeriod, err := mappers.PeriodStrToBarPeriod(period)
	if err != nil {
		return fmt.Errorf("invalid period: %w", err)
	}

	msgReq := &gen_messages.ProtoOASubscribeLiveTrendbarReq{
		CtidTraderAccountId: ctid,
		SymbolId:            &symbolId,
		Period:              &trendPeriod,
	}
	msgB, err := proto.Marshal(msgReq)
	if err != nil {
		return fmt.Errorf("failed to marshal subscribe live trendbar request: %w", err)
	}
	msgP := &gen_messages.ProtoMessage{
		PayloadType: &common.SubscribeLiveTrendbarMsgType,
		Payload:     msgB,
		ClientMsgId: &common.REQ_SUBSCRIBE_LIVE_TRENDBAR,
	}
	protoMessage, err := proto.Marshal(msgP)
	if err != nil {
		return fmt.Errorf("failed to marshal protocol message: %w", err)
	}

	if err := t.safeWriteMessage(protoMessage); err != nil {
		return fmt.Errorf("failed to send subscribe live trendbar request: %w", err)
	}

	return nil
}

// GetAccountTradingSymbols  retrieves a list of trading symbols for the specified ctid
func (t *CTrader) GetAccountTradingSymbols(ctx context.Context, accountId acount_connect_messages.AccountID) error {
	ctid := int64(accountId)
	_, err := t.send(common.REQ_SYMBOL_LIST, common.AccountSymbolListMsgType,
		&gen_messages.ProtoOASymbolsListReq{CtidTraderAccountId: &ctid},
		newCtraderPending(ctx))
	if err != nil {
		return fmt.Errorf("failed to send trading account symbols request: %w", err)
	}
	return nil
}

// GetChartTrendBars will request trend bar series data as  requested by [trendbarsArgs]
func (t *CTrader) GetChartTrendBars(ctx context.Context, trendbarsArgs acount_connect_messages.AccountConnectTrendBarsPayload) error {
	ctid := (*int64)(&trendbarsArgs.AccountID)

	symbolId, err := t.resolveSymbolId(ctx, ctid, trendbarsArgs.SymbolName)
	if err != nil {
		return err
	}

	if trendbarsArgs.FromTimestamp == nil || trendbarsArgs.ToTimestamp == nil {
		return fmt.Errorf("trend bars request requires from and to timestamps")
	}

	trendPeriod, err := mappers.PeriodStrToBarPeriod(trendbarsArgs.Period)
	if err != nil {
		return fmt.Errorf("invalid trend period: %w", err)
	}
	if _, err := t.getSymbolDigits(ctx, ctid, symbolId); err != nil {
		return fmt.Errorf("failed to fetch symbol digits: %w", err)
	}

	req := newCtraderPending(ctx)
	req.Meta.symbolName = trendbarsArgs.SymbolName
	req.Meta.period = trendbarsArgs.Period
	req.Meta.trendbarspaging = &trendbarPaging{
		ctid:     ctid,
		symbolId: symbolId,
		period:   trendPeriod,
		from:     *trendbarsArgs.FromTimestamp,
		to:       *trendbarsArgs.ToTimestamp,
	}

	_, err = t.send(common.REQ_TREND_BARS, common.TrendBarsMsyType,
		&gen_messages.ProtoOAGetTrendbarsReq{
			CtidTraderAccountId: ctid,
			Period:              &trendPeriod,
			SymbolId:            &symbolId,
			FromTimestamp:       trendbarsArgs.FromTimestamp,
			ToTimestamp:         trendbarsArgs.ToTimestamp,
		}, req)
	if err != nil {
		return fmt.Errorf("failed to send trend bars request: %w", err)
	}
	return nil
}

// GetAccountHistoricalDeals is a request for getting trader's deals historical data (execution details).
func (t *CTrader) GetAccountHistoricalDeals(ctx context.Context, payload acount_connect_messages.AccountConnectHistoricalDealsPayload) error {
	if payload.Ctid == nil {
		return errors.New("ctid cannot be nil")
	}
	if len(strconv.FormatInt(*payload.Ctid, 10)) < 8 {
		return errors.New("invalid ctid")
	}

	_, err := t.send(common.REQ_ACCOUNT_HISTORICAL_DEALS, common.AccountHistoricalDeals,
		&gen_messages.ProtoOADealListReq{
			CtidTraderAccountId: payload.Ctid,
			FromTimestamp:       payload.FromTimestamp,
			ToTimestamp:         payload.ToTimestamp,
			MaxRows:             payload.MaxRows,
		}, newCtraderPending(ctx))
	if err != nil {
		return fmt.Errorf("failed to request account historical trades: %w", err)
	}
	return nil
}

func (t *CTrader) GetAccountHistoricalTicks(ctx context.Context, payload acount_connect_messages.CtraderTickDataRequestPayload) error {
	ctid := (*int64)(&payload.AccountID)
	symbolId, err := t.resolveSymbolId(ctx, ctid, payload.SymbolName)
	if err != nil {
		return err
	}
	if payload.FromTimestamp == nil || payload.ToTimestamp == nil {
		return fmt.Errorf("tick data request requires from and to timestamps")
	}
	quoteType, err := mappers.QuoteTypeStrToProto(payload.QuoteType)
	if err != nil {
		return fmt.Errorf("invalid quote_type: %w", err)
	}
	if _, err := t.getSymbolDigits(ctx, ctid, symbolId); err != nil {
		return fmt.Errorf("failed to fetch symbol digits: %w", err)
	}

	req := newCtraderPending(ctx)
	req.Meta.ctid = ctid
	req.Meta.symbolId = symbolId
	req.Meta.tickPaging = &tickPaging{
		ctid: ctid, symbolId: symbolId, quoteType: quoteType,
		from: *payload.FromTimestamp, to: *payload.ToTimestamp,
	}
	return t.sendTickPage(req)
}

func (t *CTrader) sendTickPage(req *pendingRequest) error {
	p := req.Meta.tickPaging
	_, err := t.send(common.REQ_TICK_DATA, common.TickDataMsgType,
		&gen_messages.ProtoOAGetTickDataReq{
			CtidTraderAccountId: p.ctid,
			SymbolId:            &p.symbolId,
			Type:                &p.quoteType,
			FromTimestamp:       &p.from,
			ToTimestamp:         &p.to,
		}, req)
	if err != nil {
		return fmt.Errorf("failed to send tick data request: %w", err)
	}
	return nil
}

func (t *CTrader) GetSymbolCategories(ctx context.Context, ctid *int64) error {
	payload, err := t.call(ctx, common.REQ_SYMBOL_CATEGORY_LIST, common.SymbolCategoryListMsgType,
		&gen_messages.ProtoOASymbolCategoryListReq{CtidTraderAccountId: ctid})
	if err != nil {
		return fmt.Errorf("symbol category list request: %w", err)
	}

	var catRes gen_messages.ProtoOASymbolCategoryListRes
	if err := proto.Unmarshal(payload, &catRes); err != nil {
		return fmt.Errorf("failed to unmarshal symbol category list: %w", err)
	}

	t.categoryMutex.Lock()
	for _, cat := range catRes.SymbolCategory {
		if cat.Id != nil && cat.AssetClassId != nil && cat.Name != nil {
			t.symbolCategories[*cat.Id] = &SymCategory{
				assetClassId: *cat.AssetClassId,
				name:         *cat.Name,
			}
		}
	}
	t.categoryMutex.Unlock()

	return nil
}

// GetAssetList fetches and caches the asset list (display names, precision) for ctid.
func (t *CTrader) GetAssetList(ctx context.Context, ctid *int64) error {
	payload, err := t.call(ctx, common.REQ_ASSET_LIST, common.AssetListMsgType,
		&gen_messages.ProtoOAAssetListReq{CtidTraderAccountId: ctid})
	if err != nil {
		return fmt.Errorf("asset list request: %w", err)
	}

	var r gen_messages.ProtoOAAssetListRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal asset list: %w", err)
	}
	if ctid != nil {
		t.cacheAssets(*ctid, r.Asset)
	}
	return nil
}

func (t *CTrader) GetAssetClasses(ctx context.Context, ctid *int64) error {
	payload, err := t.call(ctx, common.REQ_ASSET_CLASS_LIST, common.AssetClassListMsgType,
		&gen_messages.ProtoOAAssetClassListReq{CtidTraderAccountId: ctid})
	if err != nil {
		return fmt.Errorf("asset class list request: %w", err)
	}

	var acRes gen_messages.ProtoOAAssetClassListRes
	if err := proto.Unmarshal(payload, &acRes); err != nil {
		return fmt.Errorf("failed to unmarshal asset class list: %w", err)
	}

	t.categoryMutex.Lock()
	for _, ac := range acRes.AssetClass {
		if ac.Id != nil && ac.Name != nil {
			t.assetClasses[*ac.Id] = *ac.Name
		}
	}
	t.categoryMutex.Unlock()

	return nil
}

// getSymbolDigits fetches and caches the price scale (10^digits) for symbolId, used to convert
// raw integer spot prices into actual decimal prices.
func (t *CTrader) getSymbolDigits(ctx context.Context, ctid *int64, symbolId int64) (int32, error) {
	t.builderMutex.Lock()
	if scale, ok := t.symbolDigits[symbolId]; ok {
		t.builderMutex.Unlock()
		return scale, nil
	}
	t.builderMutex.Unlock()

	payload, err := t.call(ctx, common.REQ_SYMBOL_INFO, common.AccountSymbolInfo,
		&gen_messages.ProtoOASymbolByIdReq{CtidTraderAccountId: ctid, SymbolId: []int64{symbolId}})
	if err != nil {
		return 0, fmt.Errorf("symbol info request: %w", err)
	}

	var symbolRes gen_messages.ProtoOASymbolByIdRes
	if err := proto.Unmarshal(payload, &symbolRes); err != nil {
		return 0, fmt.Errorf("failed to unmarshal symbol info: %w", err)
	}
	if len(symbolRes.Symbol) == 0 || symbolRes.Symbol[0].Digits == nil {
		return 0, fmt.Errorf("symbol info missing digits for symbol_id %d", symbolId)
	}
	digits := *symbolRes.Symbol[0].Digits

	t.builderMutex.Lock()
	t.symbolDigits[symbolId] = digits
	t.builderMutex.Unlock()

	return digits, nil
}

func (t *CTrader) getTradingAccounts(
	ctx context.Context,
	accessToken string,
) ([]acount_connect_messages.CTraderTradingAccount, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		"https://api.spotware.com/connect/tradingaccounts",
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create trading accounts request: %w", err)
	}

	q := req.URL.Query()
	q.Set("access_token", accessToken)
	req.URL.RawQuery = q.Encode()

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get trading accounts: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"trading accounts request returned status %d",
			resp.StatusCode,
		)
	}

	var result acount_connect_messages.CTraderTradingAccountsResponse

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf(
			"failed to decode trading accounts response: %w",
			err,
		)
	}
	return result.Data, nil
}

func (t *CTrader) handleApplicationAuthResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOAApplicationAuthRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal auth response: %w", err)
	}

	t.mutex.Lock()
	t.readyForAccount = true
	t.mutex.Unlock()
	req, ok := t.reqs.Get(common.REQ_ACCOUNT_LIST)

	select {
	case t.authCompleted <- true:
	default:
	}

	if !ok {
		return fmt.Errorf("failed to find pending request for account list to authorize")
	}

	if !req.Meta.isReconnect {
		go func() {
			select {
			case ch := <-req.Ch:
				if err := t.sendSuccess(req.Ctx, acount_connect_messages.TypeConnect, ch.Payload); err != nil {
					log.Printf("Failed to send connect response: %v", err)
				}
			case <-req.Ctx.Done():
			}
		}()
	}

	if err := t.GetUserAcountListByAccessToken(t.AccessToken); err != nil {
		t.sendFailure(req.Ctx, acount_connect_messages.TypeConnect, err)
		return err
	}
	return nil
}

func (t *CTrader) handleAccountListResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var (
		r gen_messages.ProtoOAGetAccountListByAccessTokenRes
	)

	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal auth response: %w", err)
	}
	t.mutex.Lock()
	t.readyForAccount = true
	t.mutex.Unlock()
	req, ok := t.reqs.Get(common.REQ_ACCOUNT_LIST)

	if !ok {
		return fmt.Errorf("failed to find pending request for account list to authorize")
	}

	if r.AccessToken == nil || *r.AccessToken == "" {
		cause := fmt.Errorf("account list response missing access token")
		t.sendFailure(req.Ctx, acount_connect_messages.TypeConnect, cause)
		return cause
	}

	accounts, err := t.getTradingAccounts(ctx, *r.AccessToken)
	if err != nil {
		cause := fmt.Errorf("failed to retrieve full trading account information: %w", err)
		t.sendFailure(req.Ctx, acount_connect_messages.TypeConnect, cause)
		return cause
	}

	t.accountEnvMu.Lock()
	for _, acc := range accounts {
		t.accountEnvs[acc.AccountID] = acc.Live
		t.accountBrokers[acc.AccountID] = acc.BrokerName
	}
	t.accountEnvMu.Unlock()

	tradingAccounts := make(
		[]acount_connect_messages.AccountInfo,
		0,
		len(accounts),
	)

	for _, account := range accounts {
		t.accountCurrencies[account.AccountID] = account.DepositCurrency
		tradingAccounts = append(
			tradingAccounts,
			acount_connect_messages.AccountInfo{
				AccountID:   account.AccountID,
				Broker:      account.BrokerName,
				Balance:     strconv.FormatInt(account.Balance, 10),
				Currency:    account.DepositCurrency,
				Leverage:    acount_connect_messages.LeverageRatio(float64(account.LeverageInCents)),
				Environment: account.Live,
			},
		)
	}

	res := acount_connect_messages.AccountConnectAccountInfoRes{
		AccountInfo: tradingAccounts,
	}

	resB, err := json.Marshal(res)
	if err != nil {
		return err
	}
	req.Ch <- &pendingResponse{
		Payload: resB,
	}
	return nil
}

func (t *CTrader) handleHeartBeatMessage(ctx context.Context, clientMsgId string, payload []byte) error {
	msgP := &gen_messages.ProtoMessage{
		PayloadType: &common.HeartBeatMsgType,
	}
	protoMessage, err := proto.Marshal(msgP)
	if err != nil {
		return fmt.Errorf("failed to marshal protocol message: %w", err)
	}

	err = t.safeWriteMessage(protoMessage)
	if err != nil {
		return fmt.Errorf("failed to send back a heartbeat message: %w", err)
	}
	return nil
}

func (t *CTrader) handleAccountAuthResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var (
		r gen_messages.ProtoOAAccountAuthRes
	)
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal account auth response: %w", err)
	}
	if r.CtidTraderAccountId != nil {
		t.accountEnvMu.Lock()
		t.activeAccounts[*r.CtidTraderAccountId] = true
		waiter := t.accountAuthWaiters[*r.CtidTraderAccountId]
		delete(t.accountAuthWaiters, *r.CtidTraderAccountId)
		t.accountEnvMu.Unlock()
		if waiter != nil {
			select {
			case waiter <- struct{}{}:
			default:
			}
		}
	}

	accauthresB, err := json.Marshal(map[string]any{
		"message":    "account authorized",
		"account_id": r.CtidTraderAccountId,
	})

	if err != nil {
		return err
	}
	msg := messageutils.CreateSuccessResponse(ctx, acount_connect_messages.TypeAccountAuthorize, acount_connect_messages.Ctrader, t.AccountConnClient.ID, accauthresB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	t.AccountConnClient.Send <- msgB

	go func() {
		if err := t.GetSymbolCategories(ctx, r.CtidTraderAccountId); err != nil {
			log.Printf("failed to preload symbol categories: %v", err)
		}
	}()
	go func() {
		if err := t.GetAssetClasses(ctx, r.CtidTraderAccountId); err != nil {
			log.Printf("failed to preload asset classes: %v", err)
		}
	}()

	return nil
}

func (t *CTrader) handleRefreshTokenResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOARefreshTokenRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal refresh token response: %w", err)
	}
	// err := t.accDb.Put("ctrader", "refresh_token", *r.AccessToken)
	// if err != nil {
	// 	return err
	// }
	return nil
}

func (t *CTrader) handleTraderInfoResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOATraderRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal trader info response: %w", err)
	}
	trader := mappers.ProtoOATraderToaccountConnectTrader(&r)

	ctid := r.GetCtidTraderAccountId()

	t.accountEnvMu.Lock()
	live := t.accountEnvs[ctid]
	broker := t.accountBrokers[ctid]
	currency := t.accountCurrencies[ctid]
	t.accountEnvMu.Unlock()

	res := acount_connect_messages.AccountConnectAccountInfoRes{
		AccountInfo: []acount_connect_messages.AccountInfo{
			ctraderAccountInfo(
				ctid,
				int64(trader.Balance),
				float64(trader.LeverageInCents),
				broker,
				currency,
				live,
			),
		},
	}

	resB, err := json.Marshal(res)
	if err != nil {
		return err
	}

	req, ok := t.reqs.Take(clientMsgId)
	if !ok {
		return fmt.Errorf("failed to find pending request for key: %s", clientMsgId)
	}

	msg := messageutils.CreateSuccessResponse(req.Ctx, acount_connect_messages.TypeAccountInfo, acount_connect_messages.Ctrader, t.AccountConnClient.ID, resB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	t.AccountConnClient.Send <- msgB
	return nil
}

func ctraderAccountInfo(id, balance int64, leverageInCents float64, broker, currency string, live bool) acount_connect_messages.AccountInfo {
	return acount_connect_messages.AccountInfo{
		AccountID:   id,
		Broker:      broker,
		Balance:     strconv.FormatInt(balance, 10),
		Currency:    currency,
		Leverage:    acount_connect_messages.LeverageRatio(leverageInCents),
		Environment: live,
	}
}

func (t *CTrader) handleTrendBarsResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var res gen_messages.ProtoOAGetTrendbarsRes
	if err := proto.Unmarshal(payload, &res); err != nil {
		return fmt.Errorf("failed to unmarshal trend bars: %w", err)
	}

	req, ok := t.reqs.Take(clientMsgId)
	if !ok {
		return fmt.Errorf("failed to find pending request for key: %s", clientMsgId)
	}

	if res.SymbolId == nil || res.CtidTraderAccountId == nil {
		err := fmt.Errorf("trend bars response missing symbol_id or ctid")
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeOHLCHistory, err)
		return err
	}

	p := req.Meta.trendbarspaging
	if p == nil {
		err := fmt.Errorf("trend bars response without paging state")
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeOHLCHistory, err)
		return err
	}

	page := append([]*gen_messages.ProtoOATrendbar(nil), res.Trendbar...)
	sort.Slice(page, func(i, j int) bool {
		return page[i].GetUtcTimestampInMinutes() < page[j].GetUtcTimestampInMinutes()
	})
	page = dedupeBars(page)
	if p.hasEmittedTimestamp {
		uniquePage := page[:0]
		for _, bar := range page {
			if bar.GetUtcTimestampInMinutes() < p.lastEmittedTimestamp {
				uniquePage = append(uniquePage, bar)
			}
		}
		page = uniquePage
	}

	var oldestMs int64
	if len(res.Trendbar) > 0 {
		oldestMs = int64(res.Trendbar[0].GetUtcTimestampInMinutes()) * 60_000
		for _, b := range res.Trendbar {
			if ms := int64(b.GetUtcTimestampInMinutes()) * 60_000; ms < oldestMs {
				oldestMs = ms
			}
		}
	}

	var next int64
	hasMore := false
	if res.GetHasMore() && len(res.Trendbar) > 0 {
		next = oldestMs - 1
		if next >= p.from && next < p.to {
			hasMore = true
		}
	}

	res.Trendbar = page
	if err := t.sendTrendBars(req, &res, hasMore); err != nil {
		log.Printf("trend bars for %s failed: %v", req.Meta.symbolName, err)
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeOHLCHistory, err)
		return nil
	}
	if len(page) > 0 {
		p.lastEmittedTimestamp = page[0].GetUtcTimestampInMinutes()
		p.hasEmittedTimestamp = true
	}
	if !hasMore {
		return nil
	}
	if err := req.Ctx.Err(); err != nil {
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeOHLCHistory, err)
		return nil
	}
	p.to = next
	_, err := t.send(common.REQ_TREND_BARS, common.TrendBarsMsyType,
		&gen_messages.ProtoOAGetTrendbarsReq{
			CtidTraderAccountId: p.ctid,
			Period:              &p.period,
			SymbolId:            &p.symbolId,
			FromTimestamp:       &p.from,
			ToTimestamp:         &p.to,
		}, req)
	if err != nil {
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeOHLCHistory, err)
	}

	return nil
}

// dedupeBars removes bars with a duplicate UtcTimestampInMinutes.
// The input must already be sorted ascending by timestamp.
func dedupeBars(bars []*gen_messages.ProtoOATrendbar) []*gen_messages.ProtoOATrendbar {
	if len(bars) < 2 {
		return bars
	}

	out := bars[:1]
	for _, b := range bars[1:] {
		if b.GetUtcTimestampInMinutes() != out[len(out)-1].GetUtcTimestampInMinutes() {
			out = append(out, b)
		}
	}
	return out
}

func (t *CTrader) sendTrendBars(req *pendingRequest, res *gen_messages.ProtoOAGetTrendbarsRes, hasMore bool) error {
	digits, err := t.getSymbolDigits(req.Ctx, res.CtidTraderAccountId, *res.SymbolId)
	if err != nil {
		return fmt.Errorf("failed to fetch symbol digits: %w", err)
	}
	p := math.Pow(10, float64(digits))
	round := func(v float64) float64 { return math.Round(v*p) / p }

	trendBars := mappers.ProotoOAToTrendBars(res)
	mapped := make([]acount_connect_messages.AccountConnectTrendBar, 0, len(trendBars))
	for _, bar := range trendBars {
		mapped = append(mapped, acount_connect_messages.AccountConnectTrendBar{
			High:                      round(bar.High / ctraderPriceScale),
			Low:                       round(bar.Low / ctraderPriceScale),
			Close:                     round(bar.Close / ctraderPriceScale),
			Open:                      round(bar.Open / ctraderPriceScale),
			Volume:                    bar.Volume,
			UtcTimestampInNanoSeconds: bar.UtcTimestampInNanoSeconds,
		})
	}

	resB, err := json.Marshal(acount_connect_messages.AccountConnectTrendBarRes{
		Trendbars: mapped,
		Symbol:    req.Meta.symbolName,
		Period:    req.Meta.period,
		HasMore:   hasMore,
	})
	if err != nil {
		return fmt.Errorf("failed to encode trend bars: %w", err)
	}
	return t.sendSuccess(req.Ctx, acount_connect_messages.TypeOHLCHistory, resB)
}

func (t *CTrader) handleSymbolListResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOASymbolsListRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal symbol list: %w", err)
	}

	req, ok := t.reqs.Take(clientMsgId)
	if !ok {
		return fmt.Errorf("failed to find pending request for key: %s", clientMsgId)
	}

	if req.Meta.silent {
		req.Ch <- &pendingResponse{Payload: payload}
		return nil
	}

	syms := mappers.ProtoSymbolListResponseToAccountConnectSymbol(&r)

	if r.CtidTraderAccountId != nil {
		t.cacheSymbolNames(*r.CtidTraderAccountId, syms)
	}

	for i, lightSym := range r.Symbol {
		if lightSym.SymbolCategoryId == nil || syms[i].Ctrader == nil {
			continue
		}

		catName, assetClassName, ok := t.getCategoryAndAssetClass(*lightSym.SymbolCategoryId)
		if ok {
			syms[i].Ctrader.AssetClass = assetClassName

			syms[i].Ctrader.SymbolCategory = catName
		}
	}

	syms = dropJunkSymbols(syms)

	if r.CtidTraderAccountId != nil {
		t.enrichSymbolsWithAssetInfo(*r.CtidTraderAccountId, syms)
	}

	t.enrichSymbolsWithIcons(syms)
	t.stampMarketData(r.CtidTraderAccountId, syms)

	symbolIds := make([]int64, 0, len(syms))
	for _, s := range syms {
		if s.Ctrader == nil {
			continue
		}
		symbolIds = append(symbolIds, s.Ctrader.SymbolId)
	}

	if len(symbolIds) == 0 {
		return t.sendSymbolListResponse(req.Ctx, syms)
	}

	go t.enrichDigitsAndSend(req.Ctx, r.CtidTraderAccountId, syms, symbolIds)

	return nil
}

func (t *CTrader) stampMarketData(ctid *int64, syms []acount_connect_messages.AccountConnectSymbol) {
	source := ""
	if ctid != nil {
		t.accountEnvMu.Lock()
		source = t.accountBrokers[*ctid]
		t.accountEnvMu.Unlock()
	}
	for i := range syms {
		syms[i].MarketDataProvider = string(acount_connect_messages.Ctrader)
		syms[i].MarketDataSource = source
		syms[i].MarketType = "spot"
	}
}

func (t *CTrader) enrichDigitsAndSend(ctx context.Context, ctid *int64, syms []acount_connect_messages.AccountConnectSymbol, ids []int64) {
	digits := make(map[int64]int32, len(ids))
	for start := 0; start < len(ids); start += symbolInfoChunk {
		end := min(start+symbolInfoChunk, len(ids))
		payload, err := t.callReqTimeout(ctx, ctraderBulkTimeout, common.REQ_SYMBOL_INFO, common.AccountSymbolInfo,
			&gen_messages.ProtoOASymbolByIdReq{CtidTraderAccountId: ctid, SymbolId: ids[start:end]},
			newCtraderPending(ctx))
		if err != nil {
			log.Printf("symbol enrichment stopped at %d/%d: %v (sending list without remaining digits)", start, len(ids), err)
			break
		}
		var res gen_messages.ProtoOASymbolByIdRes
		if err := proto.Unmarshal(payload, &res); err != nil {
			log.Printf("symbol enrichment: bad chunk: %v", err)
			break
		}
		t.builderMutex.Lock()
		for _, s := range res.Symbol {
			if s.SymbolId != nil && s.Digits != nil {
				digits[*s.SymbolId] = *s.Digits
				t.symbolDigits[*s.SymbolId] = *s.Digits // also warms getSymbolDigits
			}
		}
		t.builderMutex.Unlock()
	}

	for i := range syms {
		if c := syms[i].Ctrader; c != nil {
			if d, ok := digits[c.SymbolId]; ok {
				c.Digits = &d
			}
		}
	}
	if err := t.sendSymbolListResponse(ctx, syms); err != nil {
		log.Printf("failed to send symbol list: %v", err)
		t.sendFailure(ctx, acount_connect_messages.TypeSymbolsList, err)
	}
}

// enrichSymbolsWithAssetInfo attaches base/quote asset display names to each
// symbol from the cached asset list.
func (t *CTrader) enrichSymbolsWithAssetInfo(ctid int64, syms []acount_connect_messages.AccountConnectSymbol) {
	for i := range syms {
		if syms[i].Ctrader == nil {
			continue
		}
		cs := syms[i].Ctrader

		if base, ok := t.getAssetInfo(ctid, cs.BaseAssetId); ok {
			cs.BaseAsset = &acount_connect_messages.CtraderAsset{
				AssetId:     base.AssetId,
				Name:        base.Name,
				DisplayName: base.DisplayName,
			}
		}
		if quote, ok := t.getAssetInfo(ctid, cs.QuoteAssetId); ok {
			cs.QuoteAsset = &acount_connect_messages.CtraderAsset{
				AssetId:     quote.AssetId,
				Name:        quote.Name,
				DisplayName: quote.DisplayName,
			}
		}
	}
}

func (t *CTrader) enrichSymbolsWithIcons(syms []acount_connect_messages.AccountConnectSymbol) {
	if t.iconResolver == nil {
		return
	}
	for i := range syms {
		c := syms[i].Ctrader
		if c == nil {
			continue
		}
		icons := t.iconResolver.ForCTrader(syms[i].SymbolAbbreviation, c.AssetClass)
		c.LogoURL = icons.LogoURL
		c.BaseAssetSymbolIcon = icons.BaseIcon
		c.QuoteAssetSymbolIcon = icons.QuoteIcon
	}
}

func dropJunkSymbols(syms []acount_connect_messages.AccountConnectSymbol) []acount_connect_messages.AccountConnectSymbol {
	out := syms[:0]
	for _, s := range syms {
		if c := s.Ctrader; c != nil {
			if strings.EqualFold(c.AssetClass, "test") ||
				strings.HasPrefix(strings.ToLower(c.SymbolCategory), "delisted") {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func (t *CTrader) sendSymbolListResponse(ctx context.Context, syms []acount_connect_messages.AccountConnectSymbol) error {
	accconnectsyms := acount_connect_messages.AccountConnectSymbolRes{AccountConnectSymbols: syms}
	accconnectsymsB, err := json.Marshal(accconnectsyms)
	if err != nil {
		return fmt.Errorf("failed to marshal symbol list data: %w", err)
	}
	msg := messageutils.CreateSuccessResponse(ctx, acount_connect_messages.TypeSymbolsList, acount_connect_messages.Ctrader, t.AccountConnClient.ID, accconnectsymsB)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	t.AccountConnClient.Send <- msgB
	return nil
}

func (t *CTrader) handleAccountHistoricalDeals(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOADealListRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal historical deals: %w", err)
	}

	req, ok := t.reqs.Take(clientMsgId)

	if ok {
		deals := mappers.ProtoOADealToAccountConnectDeal(&r)
		dealsB, err := json.Marshal(deals)
		if err != nil {
			return fmt.Errorf("failed to marshal deal: %s", err)
		}
		msg := messageutils.CreateSuccessResponse(req.Ctx, acount_connect_messages.TypeAccountTrades, acount_connect_messages.Ctrader, t.AccountConnClient.ID, dealsB)
		msgB, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		t.AccountConnClient.Send <- msgB
		return nil
	}
	return fmt.Errorf("failed to find pending request for msg id: %v", clientMsgId)
}

func (t *CTrader) handleAccountReconcileRes(ctx context.Context, clientMsgId string, payload []byte) error {

	var r gen_messages.ProtoOAReconcileRes

	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal historical deals: %w", err)
	}

	req, ok := t.reqs.Take(clientMsgId)

	if ok {
		orders := mappers.ProtoOAReconcileToAccountConnectOrder(&r)
		ordersB, err := json.Marshal(orders)
		if err != nil {
			return fmt.Errorf("failed to marshal deal: %s", err)
		}
		msg := messageutils.CreateSuccessResponse(req.Ctx, acount_connect_messages.TypeAccountOrders, acount_connect_messages.Ctrader, t.AccountConnClient.ID, ordersB)
		msgB, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		t.AccountConnClient.Send <- msgB
		return nil
	}
	return fmt.Errorf("failed to find pending request for msg id: %v", clientMsgId)

}

// handlePassthrough completes the pending request registered under clientMsgId
// with the raw payload. The caller that registered it (via call/await) does
// the unmarshalling, so a malformed payload surfaces as an error there instead
// of leaving the caller blocked forever.
func (t *CTrader) handlePassthrough(ctx context.Context, clientMsgId string, payload []byte) error {
	req, ok := t.reqs.Take(clientMsgId)
	if !ok {
		return fmt.Errorf("failed to find pending request for key: %s", clientMsgId)
	}
	req.Ch <- &pendingResponse{Payload: payload}
	return nil
}

func (t *CTrader) handleTickDataResponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOAGetTickDataRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal tick data: %w", err)
	}
	req, ok := t.reqs.Take(clientMsgId)
	if !ok {
		return fmt.Errorf("failed to find pending request for key: %s", clientMsgId)
	}
	p := req.Meta.tickPaging
	if p == nil {
		err := fmt.Errorf("tick data response without paging state")
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeTicksHistory, err)
		return err
	}

	page := decodeTickPage(&r)
	p.pages++

	var oldest int64
	if len(page) > 0 {
		oldest = page[0].ts
		for _, tk := range page {
			if tk.ts < oldest {
				oldest = tk.ts
			}
		}
	}

	if p.overlapTimestamp != nil {
		boundary := *p.overlapTimestamp
		nonOverlapping := page[:0]
		for _, tk := range page {
			if tk.ts < boundary {
				nonOverlapping = append(nonOverlapping, tk)
			}
		}
		page = nonOverlapping
		p.overlapTimestamp = nil
	}

	out := page[:0]
	for _, tk := range page {
		if tk.ts >= p.from {
			out = append(out, tk)
		}
	}

	hasMore := r.GetHasMore() && len(page) > 0 && oldest > p.from
	if hasMore && p.pages < maxCtraderTickages {
		if err := req.Ctx.Err(); err != nil {
			go t.sendFailure(req.Ctx, acount_connect_messages.TypeTicksHistory, err)
			return nil
		}
	}

	if err := t.sendTickHistory(req, out, hasMore); err != nil {
		log.Printf("tick history for symbol %d failed: %v", req.Meta.symbolId, err)
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeTicksHistory, err)
		return nil
	}

	if !hasMore || p.pages >= maxCtraderTickages {
		return nil
	}
	if oldest < p.to {
		p.to = oldest
		p.overlapTimestamp = &oldest
	} else {
		p.to = oldest - 1
	}
	if err := t.sendTickPage(req); err != nil {
		go t.sendFailure(req.Ctx, acount_connect_messages.TypeTicksHistory, err)
	}
	return nil
}

// decodeTickPage undoes cTrader's delta encoding for ONE page.
func decodeTickPage(r *gen_messages.ProtoOAGetTickDataRes) []rawTick {
	out := make([]rawTick, 0, len(r.TickData))
	var ts, px int64
	first := true
	for _, td := range r.TickData {
		if td.Timestamp == nil || td.Tick == nil {
			continue
		}
		if first {
			ts, px, first = *td.Timestamp, *td.Tick, false
		} else {
			ts += *td.Timestamp
			px += *td.Tick
		}
		out = append(out, rawTick{ts, px})
	}
	return out
}

func (t *CTrader) sendTickHistory(req *pendingRequest, raw []rawTick, hasMore bool) error {
	digits, err := t.getSymbolDigits(req.Ctx, req.Meta.ctid, req.Meta.symbolId)
	if err != nil {
		return fmt.Errorf("failed to fetch symbol digits: %w", err)
	}
	quoteType, err := mappers.QuoteTypeProtoToStr(req.Meta.tickPaging.quoteType)
	if err != nil {
		return err
	}
	f := math.Pow(10, float64(digits))
	ticks := make([]acount_connect_messages.CtraderAccountConnectTick, 0, len(raw))
	for _, tk := range raw {
		ticks = append(ticks, acount_connect_messages.CtraderAccountConnectTick{
			Timestamp: mappers.MillisecondsToNanoseconds(tk.ts),
			Price:     math.Round(float64(tk.px)/ctraderPriceScale*f) / f,
		})
	}
	resB, err := json.Marshal(acount_connect_messages.CtraderAccountConnectTickDataRes{
		Ticks: ticks, HasMore: hasMore, Symbol: req.Meta.symbolId, QuoteType: quoteType,
	})
	if err != nil {
		return fmt.Errorf("failed to encode tick data: %w", err)
	}
	return t.sendSuccess(req.Ctx, acount_connect_messages.TypeTicksHistory, resB)
}

// sendSuccess wraps and sends a success response, giving up if the client is gone.
func (t *CTrader) sendSuccess(ctx context.Context, msgType acount_connect_messages.MessageType, payload []byte) error {
	msg := messageutils.CreateSuccessResponse(ctx, msgType, acount_connect_messages.Ctrader, t.AccountConnClient.ID, payload)
	msgB, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to encode response: %w", err)
	}
	select {
	case t.AccountConnClient.Send <- msgB:
	case <-ctx.Done():
	}
	return nil
}

func (t *CTrader) handleSpotEvent(ctx context.Context, clientMsgId string, payload []byte) error {
	var ev gen_messages.ProtoOASpotEvent
	if err := proto.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("failed to unmarshal spot event: %w", err)
	}

	if ev.SymbolId == nil {
		return nil
	}

	// candle path
	if len(ev.Trendbar) > 0 {
		t.builderMutex.Lock()
		builders := t.candleBuilders[*ev.SymbolId]
		t.builderMutex.Unlock()

		for _, tb := range ev.Trendbar {
			if tb.Period == nil {
				continue
			}
			for _, b := range builders {
				if *tb.Period == b.periodEnum {
					b.onTrendbar(tb)
				}
			}
		}
	}

	// live tick path — relay raw bid/ask to any registered tick-stream listeners
	if ev.Bid != nil || ev.Ask != nil {
		t.builderMutex.Lock()
		listeners := t.tickListeners[*ev.SymbolId]
		digits := t.symbolDigits[*ev.SymbolId]
		t.builderMutex.Unlock()

		if len(listeners) > 0 && digits > 0 {
			p := math.Pow(10, float64(digits))
			round := func(v float64) float64 { return math.Round(v*p) / p }

			var bid, ask float64
			if ev.Bid != nil {
				bid = round(float64(*ev.Bid) / ctraderPriceScale)
			}
			if ev.Ask != nil {
				ask = round(float64(*ev.Ask) / ctraderPriceScale)
			}

			tick := acount_connect_messages.AccountConnectTickStreamMsg{
				SymbolId:  *ev.SymbolId,
				Price:     bid,
				Timestamp: time.Now().UnixNano(),
				Bid:       bid,
				Ask:       ask,
			}

			tickB, err := json.Marshal(tick)
			if err != nil {
				log.Printf("Failed to marshal live tick for symbol %d: %v", *ev.SymbolId, err)
			} else {
				for _, ch := range listeners {
					select {
					case ch <- tickB:
					default:
						log.Printf("Tick stream channel full for symbol %d, dropping update", *ev.SymbolId)
					}
				}
			}
		}
	}

	return nil
}

// Errors for fire-and-forget requests.
func (t *CTrader) handleErrorReponse(ctx context.Context, clientMsgId string, payload []byte) error {
	var r gen_messages.ProtoOAErrorRes
	if err := proto.Unmarshal(payload, &r); err != nil {
		return fmt.Errorf("failed to unmarshal error response: %w", err)
	}

	cause := fmt.Errorf("ctrader error %s: %s", r.GetErrorCode(), r.GetDescription())
	log.Printf("Received an error response for %q: %v", clientMsgId, cause)

	errCtx := ctx
	if req, ok := t.reqs.Take(clientMsgId); ok {
		errCtx = req.Ctx
	}
	t.sendFailure(errCtx, acount_connect_messages.TypeError, cause)
	return nil
}

// sendFailure reports a background failure to the client, with the request id
// carried by ctx. It gives up if the client's context is cancelled.
func (t *CTrader) sendFailure(ctx context.Context, msgType acount_connect_messages.MessageType, cause error) {
	msg := messageutils.CreateFailureResponse(ctx, msgType, acount_connect_messages.Ctrader, t.AccountConnClient.ID, cause)
	msgB, err := json.Marshal(msg)
	if err != nil {
		log.Printf("failed to marshal failure response: %v", err)
		return
	}
	select {
	case t.AccountConnClient.Send <- msgB:
	case <-ctx.Done():
	}
}

// callReq is call with a caller-supplied pendingRequest, for requests that
// need metadata set first (for example Meta.silent).
// callReq becomes a thin wrapper so bulk calls can pick their own timeout.
func (t *CTrader) callReq(ctx context.Context, prefix string, payloadType uint32, msg proto.Message, req *pendingRequest) ([]byte, error) {
	return t.callReqTimeout(ctx, ctraderCallTimeout, prefix, payloadType, msg, req)
}

func (t *CTrader) callReqTimeout(ctx context.Context, timeout time.Duration, prefix string, payloadType uint32, msg proto.Message, req *pendingRequest) ([]byte, error) {
	key, err := t.send(prefix, payloadType, msg, req)
	if err != nil {
		return nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload, err := t.reqs.Await(waitCtx, key, req)
	if err != nil {
		t.reqs.Take(key)
		switch {
		case ctx.Err() != nil: // the caller's own context ended
			return nil, fmt.Errorf("%s: request context ended (%v): %w", prefix, context.Cause(ctx), err)
		case waitCtx.Err() == context.DeadlineExceeded:
			return nil, fmt.Errorf("ctrader did not answer %s within %s", prefix, timeout)
		}
		return nil, err
	}
	return payload, nil
}

// candleBuilder holds the per-(symbol, period) state needed to convert cTrader's live
// ProtoOATrendbar pushes into AccountConnectCandlestickBar messages and relay them onto
// the client's output stream. cTrader does the OHLC aggregation server-side; this type
// tracks scale and the last fully-seen bar so that, on rollover to a new timestamp, it can
// emit a clean IsFinal snapshot of the bar that just closed before relaying the new one.
type candleBuilder struct {
	ctid          int64
	symbolId      int64
	symbolName    string
	period        string                             // string form, used for output Interval field
	periodEnum    gen_messages.ProtoOATrendbarPeriod // enum form, used for matching incoming pushes
	periodSeconds int64
	scale         float64

	lastBar    acount_connect_messages.AccountConnectCandlestickBar
	hasSeenBar bool
	digits     int32

	out chan []byte
}

func newCandleBuilder(ctid, symbolId int64, symbolName, period string, digits int32, out chan []byte) (*candleBuilder, error) {
	d, err := mappers.PeriodStrToDuration(period)
	if err != nil {
		return nil, err
	}
	periodEnum, err := mappers.PeriodStrToBarPeriod(period)
	if err != nil {
		return nil, err
	}
	return &candleBuilder{
		ctid:          ctid,
		symbolId:      symbolId,
		symbolName:    symbolName,
		period:        period,
		periodEnum:    periodEnum,
		periodSeconds: int64(d.Seconds()),
		digits:        digits,
		out:           out,
	}, nil
}

// onTrendbar converts a live ProtoOATrendbar push into an AccountConnectCandlestickBar.
// If the push's timestamp differs from the last one seen, the previous bar is first emitted
// as final (using its own last-known OHLC, untouched by this new push), then the new bar is
// emitted as the start of an in-progress candle. Same-timestamp pushes just relay the
// updated in-progress bar.
func (cb *candleBuilder) onTrendbar(tb *gen_messages.ProtoOATrendbar) {
	if tb.Low == nil || tb.UtcTimestampInMinutes == nil {
		return
	}

	round := func(v float64) float64 {
		p := math.Pow(10, float64(cb.digits))
		return math.Round(v*p) / p
	}

	low := round(float64(*tb.Low) / ctraderPriceScale)
	open, high, close := low, low, low
	if tb.DeltaOpen != nil {
		open = round((float64(*tb.Low) + float64(*tb.DeltaOpen)) / ctraderPriceScale)
	}
	if tb.DeltaHigh != nil {
		high = round((float64(*tb.Low) + float64(*tb.DeltaHigh)) / ctraderPriceScale)
	}
	if tb.DeltaClose != nil {
		close = round((float64(*tb.Low) + float64(*tb.DeltaClose)) / ctraderPriceScale)
	}

	var volume int64
	if tb.Volume != nil {
		volume = *tb.Volume
	}

	ts := int64(*tb.UtcTimestampInMinutes) * 60

	newBar := acount_connect_messages.AccountConnectCandlestickBar{
		OpenTime:  mappers.SecondsToNanoseconds(ts),
		Open:      open,
		High:      high,
		Low:       low,
		Close:     close,
		Volume:    float64(volume),
		CloseTime: mappers.SecondsToNanoseconds(ts + cb.periodSeconds),
		IsFinal:   false,
	}

	if cb.hasSeenBar && cb.lastBar.OpenTime != mappers.SecondsToNanoseconds(ts) {
		finalBar := cb.lastBar
		finalBar.IsFinal = true
		cb.emitBar(finalBar)
	}

	cb.lastBar = newBar
	cb.hasSeenBar = true
	cb.emitBar(newBar)
}

func (cb *candleBuilder) emitBar(bar acount_connect_messages.AccountConnectCandlestickBar) {
	barRes := acount_connect_messages.AccountConnectCandlestickBarRes{
		Bars:     []acount_connect_messages.AccountConnectCandlestickBar{bar},
		Symbol:   cb.symbolName,
		Interval: cb.period,
	}
	barB, err := json.Marshal(barRes)
	if err != nil {
		log.Printf("Failed to marshal candlestick bar for symbol %d: %v", cb.symbolId, err)
		return
	}
	select {
	case cb.out <- barB:
	default:
		log.Printf("Stream channel full for symbol %d period %s, dropping update", cb.symbolId, cb.period)
	}
}

// newCtraderPending returns a pendingRequest bound to ctx with a buffered
// response channel, which is what almost every cTrader request needs.
func newCtraderPending(ctx context.Context) *pendingRequest {
	return reqtrack.NewPending[ctraderReqMeta](ctx)
}

// send marshals msg, wraps it in a ProtoMessage envelope with a fresh client
// message id, optionally registers req under that id, and writes it to the
// socket. If the write fails the registration is rolled back.
func (t *CTrader) send(prefix string, payloadType uint32, msg proto.Message, req *pendingRequest) (string, error) {
	payload, err := proto.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	key := t.reqs.NextID(prefix)
	envelope, err := proto.Marshal(&gen_messages.ProtoMessage{
		PayloadType: &payloadType,
		Payload:     payload,
		ClientMsgId: &key,
	})
	if err != nil {
		return "", fmt.Errorf("marshal envelope: %w", err)
	}

	if req != nil {
		t.reqs.Add(key, req)
	}
	if err := t.safeWriteMessage(envelope); err != nil {
		if req != nil {
			t.reqs.Take(key)
		}
		return "", fmt.Errorf("write: %w", err)
	}
	return key, nil
}

// call is send plus a context-aware wait for the response payload.
func (t *CTrader) call(ctx context.Context, prefix string, payloadType uint32, msg proto.Message) ([]byte, error) {
	return t.callReq(ctx, prefix, payloadType, msg, newCtraderPending(ctx))
}
