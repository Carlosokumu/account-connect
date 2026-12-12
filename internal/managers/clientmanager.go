package managers

import (
	"account-connect/assetmeta"
	messageutils "account-connect/internal/accountconnectmessageutils"
	requestutils "account-connect/internal/accountconnectrequestutils"
	"account-connect/internal/clients"
	messages "account-connect/internal/messages"
	"account-connect/internal/streams"
	"account-connect/router"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	db "account-connect/persistence"

	"github.com/gorilla/websocket"
)

type clientContext struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type ClientMessage struct {
	Client  *clients.AccountConnectClient
	Payload []byte
}

type AccountConnectClientManager struct {
	clients                map[string]map[uint64]*clients.AccountConnectClient
	clientContexts         map[uint64]clientContext
	IncomingClientMessages chan ClientMessage
	Register               chan *clients.AccountConnectClient
	Unregister             chan *clients.AccountConnectClient
	msgRouter              *router.Router
	sync.RWMutex
}

// NewClientManager creates a new client manager instance
func NewClientManager(accdb db.AccountConnectCache, assetProvider assetmeta.Provider, profileProvider *assetmeta.ProfileProvider, iconResolver *assetmeta.IconResolver) *AccountConnectClientManager {
	r := router.NewRouter(accdb, assetProvider, profileProvider, iconResolver)

	return &AccountConnectClientManager{
		clients:                make(map[string]map[uint64]*clients.AccountConnectClient),
		clientContexts:         make(map[uint64]clientContext),
		IncomingClientMessages: make(chan ClientMessage),
		Register:               make(chan *clients.AccountConnectClient),
		Unregister:             make(chan *clients.AccountConnectClient),
		msgRouter:              r,
	}
}

// StartClientManagement  is responsible for handling client activities,
// from registering,unregistering clients and routing messages to the [Router.]
func (m *AccountConnectClientManager) StartClientManagement(ctx context.Context) {

	mgrCtx, cancelMgr := context.WithCancel(ctx)
	defer cancelMgr()

	defer func() {
		for _, cctx := range m.clientContexts {
			//cancel all client contexts
			cctx.cancel()
		}
	}()

	for {
		select {
		case <-mgrCtx.Done():
			log.Printf("Canceling signal received from app level")
			m.Lock()
			for _, connections := range m.clients {
				for _, client := range connections {
					disconnectMsg := messages.AccountConnectMsg{
						AccountConnectMessageType: messages.TypeDisconnect,
						Payload:                   nil,
					}
					if clientCtx, ok := m.clientContexts[client.ConnectionID]; ok {
						m.msgRouter.Route(clientCtx.ctx, client, disconnectMsg)
						clientCtx.cancel()
						delete(m.clientContexts, client.ConnectionID)
					}
				}
			}
			m.clients = make(map[string]map[uint64]*clients.AccountConnectClient)
			m.Unlock()
			return
		case client := <-m.Register:

			m.Lock()
			if m.clients[client.ID] == nil {
				m.clients[client.ID] = make(map[uint64]*clients.AccountConnectClient)
			}
			m.clients[client.ID][client.ConnectionID] = client
			cctx, cancel := context.WithCancel(mgrCtx)
			m.clientContexts[client.ConnectionID] = clientContext{ctx: cctx, cancel: cancel}
			client.StreamMerger = streams.NewStreamMerger(cctx)
			m.Unlock()
			go m.handleClientMessages(cctx, client)

		case client := <-m.Unregister:
			m.Lock()
			connections := m.clients[client.ID]
			registeredClient, exists := connections[client.ConnectionID]
			if !exists {
				m.Unlock()
				continue
			}
			if registeredClient != client {
				log.Printf("Ignoring stale unregister for client %s", client.ID)
				m.Unlock()
				continue
			}

			disconnectMsg := messages.AccountConnectMsg{
				AccountConnectMessageType: messages.TypeDisconnect,
				Payload:                   nil,
			}
			if clientCtx, ok := m.clientContexts[client.ConnectionID]; ok {
				m.msgRouter.Route(clientCtx.ctx, client, disconnectMsg)
				clientCtx.cancel()
				delete(m.clientContexts, client.ConnectionID)
			}

			delete(connections, client.ConnectionID)
			if len(connections) == 0 {
				delete(m.clients, client.ID)
			}
			m.Unlock()

			client.Conn.Close()

		case incomingMsg := <-m.IncomingClientMessages:
			var msg messages.AccountConnectMsg
			if err := json.Unmarshal(incomingMsg.Payload, &msg); err != nil {
				log.Printf("Invalid account-connect message %v:", err)
				continue
			}
			m.RLock()
			client := incomingMsg.Client
			if client == nil || m.clients[client.ID][client.ConnectionID] != client {
				m.RUnlock()
				log.Printf("Client connection is no longer registered")
				continue
			}
			clientCtx, exists := m.clientContexts[client.ConnectionID]
			m.RUnlock()
			if !exists {
				continue
			}
			err := m.msgRouter.Route(clientCtx.ctx, client, msg)
			if err != nil {
				res := messageutils.CreateErrorResponse(client.ID, []byte(err.Error()))
				res.RequestId = msg.RequestId
				res.Provider = msg.Provider

				resB, mErr := json.Marshal(res)
				if mErr != nil {
					log.Printf("Failed to marshal error response for client %s: %v", client.ID, mErr)
					continue
				}
				select {
				case client.Send <- resB:
				default:
					log.Printf("Failed to send error to client %s: channel blocked", client.ID)
				}
			}
		}
	}
}

func (m *AccountConnectClientManager) handleClientMessages(ctx context.Context, client *clients.AccountConnectClient) {
	var accountConnectMsgRes messages.AccountConnectMsgRes
	client.StreamMerger = streams.NewStreamMerger(ctx)

	for {
		select {
		case <-ctx.Done():
			log.Printf("Ctx canceled for client: %s", client.ID)
			return

		case msg, ok := <-client.Send:
			if !ok {
				log.Print("client msg read via send error")
				return
			}
			if err := json.Unmarshal(msg, &accountConnectMsgRes); err != nil {
				log.Printf("Failed to unmarshal account connect message: %v", err)
				continue
			}
			if accountConnectMsgRes.AccountConnectMessageType == messages.TypeConnect && accountConnectMsgRes.Status == messages.StatusSuccess {
				ctx = context.WithValue(ctx, requestutils.REQUEST_ID, accountConnectMsgRes.RequestId)
				if err := m.writeClientConnMessage(ctx, client, accountConnectMsgRes.Provider, messages.TypeConnect, accountConnectMsgRes.Payload); err != nil {
					log.Printf("Client: %s message write fail: %v", client.ID, err)
				}
			} else if accountConnectMsgRes.Status == messages.StatusFailure {
				if err := m.HandleClientError(client, accountConnectMsgRes); err != nil {
					log.Printf("client platform error return: %v", err)
				}
			} else {
				ctx = context.WithValue(ctx, requestutils.REQUEST_ID, accountConnectMsgRes.RequestId)
				if err := m.writeClientConnMessage(ctx, client, accountConnectMsgRes.Provider, accountConnectMsgRes.AccountConnectMessageType, accountConnectMsgRes.Payload); err != nil {
					log.Printf("Client: %s message write fail: %v", client.ID, err)
				}
			}

		case msg, ok := <-client.StreamMerger.Messages():
			if !ok {
				return
			}
			// TODO: unmarshal into typed envelope once stream payloads are wrapped in AccountConnectMsgRes
			ctx = context.WithValue(ctx, requestutils.REQUEST_ID, accountConnectMsgRes.RequestId)
			if err := m.writeClientConnMessage(ctx, client, accountConnectMsgRes.Provider, accountConnectMsgRes.AccountConnectMessageType, msg); err != nil {
				log.Printf("Client: %s stream write fail: %v", client.ID, err)
			}
		}
	}
}

// writeClientConnMessage will write an AccountConnectMsgRes to the client's conn using writeJSONWithTimeout
func (m *AccountConnectClientManager) writeClientConnMessage(ctx context.Context, client *clients.AccountConnectClient, platform messages.Provider, msgType messages.MessageType, payload []byte) error {
	msg := messageutils.CreateSuccessResponse(
		ctx,
		msgType,
		platform,
		client.ID,
		payload,
	)
	return m.writeJSONWithTimeout(client, msg)
}

func (m *AccountConnectClientManager) HandleClientError(client *clients.AccountConnectClient, failed messages.AccountConnectMsgRes) error {
	desc := string(failed.Payload)
	var inner messages.AccountConnectError
	if json.Unmarshal(failed.Payload, &inner) == nil && inner.Description != "" {
		desc = inner.Description
	}

	msg := messageutils.CreateErrorResponse(client.ID, []byte(desc))
	msg.RequestId = failed.RequestId
	msg.Provider = failed.Provider

	if err := m.writeJSONWithTimeout(client, msg); err != nil {
		return err
	}
	return fmt.Errorf("error condition: %s", desc)
}

func (m *AccountConnectClientManager) writeJSONWithTimeout(client *clients.AccountConnectClient, v interface{}) error {
	client.Conn.SetWriteDeadline(time.Now().Add(30 * time.Second))

	err := client.Conn.WriteJSON(v)
	if err != nil {
		if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
			return fmt.Errorf("connection closing")
		}
		log.Printf("Client %s: write failed: %v", client.ID, err)
		return err
	}
	return nil
}
