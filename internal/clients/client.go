package clients

import (
	"account-connect/internal/adapters"
	"account-connect/internal/messages"
	"account-connect/internal/streams"
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/gorilla/websocket"
)

const (
	ClientSendBufferSize = 512
	StreamBufferSize     = 500
)

var connectionIDCounter atomic.Uint64

type AccountConnectClient struct {
	ConnectionID  uint64
	ID            string
	Conn          *websocket.Conn
	ProviderConns map[messages.Provider]adapters.ProvidersAdapter
	Send          chan []byte
	Streams       map[string]chan []byte
	StreamsMutex  sync.Mutex
	StreamMerger  *streams.StreamMerger
}

func NewAccountConnectClient(id string, conn *websocket.Conn) *AccountConnectClient {
	return &AccountConnectClient{
		ConnectionID:  connectionIDCounter.Add(1),
		ID:            id,
		Conn:          conn,
		Send:          make(chan []byte, ClientSendBufferSize),
		Streams:       make(map[string]chan []byte),
		ProviderConns: make(map[messages.Provider]adapters.ProvidersAdapter),
	}
}

func (c *AccountConnectClient) AddStream(ctx context.Context, streamId string) error {
	c.StreamsMutex.Lock()
	defer c.StreamsMutex.Unlock()

	if _, exists := c.Streams[streamId]; exists {
		return fmt.Errorf("stream %s already exists", streamId)
	}
	stream := make(chan []byte, 100)
	c.Streams[streamId] = stream

	return nil
}

func (c *AccountConnectClient) RemoveStream(streamID string) {
	c.StreamsMutex.Lock()
	defer c.StreamsMutex.Unlock()

	if stream, exists := c.Streams[streamID]; exists {
		close(stream)
		delete(c.Streams, streamID)
	}
}
