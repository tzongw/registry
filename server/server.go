package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	log "github.com/sirupsen/logrus"
	"github.com/tzongw/registry/base"
	"github.com/tzongw/registry/common"
)

const (
	readWait              = common.WsTimeout
	writeWait             = time.Second
	maxMessageReadSize    = 100 * 1024
	maxMessageBufReuseCap = 8
	maxMessageSendCount   = 1024
	groupShards           = 32
	maxSyncBroadcast      = 128
)

var clients = base.NewMap[string, *Client](base.StringHash[string], 128)
var clientCount atomic.Int64

var errNotExist = errors.New("not exist")

func findClient(connId string) (*Client, error) {
	v, ok := clients.Load(connId)
	if !ok {
		return nil, errNotExist
	}
	return v, nil
}

type message struct {
	typ     int
	content []byte
}

// var pongMessage = &message{typ: websocket.PongMessage}

type Client struct {
	id      string
	conn    *websocket.Conn
	mu      sync.Mutex
	ctx     map[string]string
	groups  map[string]struct{}
	step    int8 // ping step
	exiting bool // client is exiting

	// guarded by sendMu
	sendMu   sync.Mutex // fix broadcast deadlock
	sendCond sync.Cond
	messages []*message
	stopping bool // no more message accepted
}

func newClient(id string, conn *websocket.Conn) *Client {
	c := &Client{id: id, conn: conn}
	c.sendCond.L = &c.sendMu
	return c
}

func (c *Client) Serve() {
	ctx := base.WithHint(context.Background(), c.id)
	defer func() {
		c.Stop()
		_ = common.UserClient.Disconnect(ctx, rpcAddr, c.id, c.context())
	}()
	go c.writer()
	c.conn.SetReadLimit(maxMessageReadSize)
	c.conn.SetPingHandler(func(appData string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(readWait))
		c.handlePing(ctx)
		return nil
	})
	_ = c.conn.SetReadDeadline(time.Now().Add(readWait))
	for {
		typ, content, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		switch typ {
		case websocket.BinaryMessage:
			if err = common.UserClient.RecvBinary(ctx, rpcAddr, c.id, c.context(), content); err != nil {
				log.Errorf("service not available %v", err)
				return
			}
		case websocket.TextMessage:
			if err = common.UserClient.RecvText(ctx, rpcAddr, c.id, c.context(), base.BytesToString(content)); err != nil {
				log.Errorf("service not available %v", err)
				return
			}
		default:
			log.Errorf("unknown message %d, %q", typ, content)
		}
	}
}

func (c *Client) Stop() {
	// send nil msg as close
	c.sendMessage(nil)
}

func (c *Client) handlePing(ctx context.Context) {
	// pong or no pong?
	// c.sendMessage(pongMessage)
	c.step++
	if c.step < common.RpcPingStep {
		return
	}
	c.step = 0
	if err := common.UserClient.Ping(ctx, rpcAddr, c.id, c.context()); err != nil {
		log.Errorf("service not available %v", err)
		return
	}
}

func (c *Client) context() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ctx
}

func (c *Client) SetContext(key string, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := maps.Clone(c.ctx) // make a copy, DONT modify content
	if m == nil {
		m = make(map[string]string)
	}
	m[key] = value
	c.ctx = m
}

func (c *Client) UnsetContext(key string, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value == "" || c.ctx[key] == value {
		m := maps.Clone(c.ctx) // make a copy, DONT modify content
		delete(m, key)
		c.ctx = m
	}
}

func (c *Client) SendText(content string) {
	msg := &message{typ: websocket.TextMessage, content: base.StringToBytes(content)}
	c.sendMessage(msg)
}

func (c *Client) SendBinary(content []byte) {
	msg := &message{typ: websocket.BinaryMessage, content: content}
	c.sendMessage(msg)
}

func (c *Client) sendMessage(msg *message) {
	c.sendCond.L.Lock()
	defer c.sendCond.L.Unlock()
	if c.stopping {
		return
	}
	c.messages = append(c.messages, msg)
	if msg == nil {
		c.stopping = true
	} else if len(c.messages) >= maxMessageSendCount {
		log.Warnf("client %s message buffer full (%d), close", c.id, len(c.messages))
		c.messages = []*message{nil}
		c.stopping = true
	}
	c.sendCond.Signal()
}

func (c *Client) writer() {
	var buf []*message
	for {
		c.sendCond.L.Lock()
		if c.messages == nil && buf != nil && cap(buf) <= maxMessageBufReuseCap {
			clear(buf)
			c.messages = buf[:0]
		}
		buf = nil
		for len(c.messages) == 0 {
			c.sendCond.Wait()
		}
		buf = c.messages
		c.messages = nil
		c.sendCond.L.Unlock()
		for _, m := range buf {
			if m == nil { // stop
				_ = c.conn.Close()
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(m.typ, m.content); err != nil {
				_ = c.conn.Close()
				return
			}
		}
	}
}

type Group struct {
	count   int // member count, guarded by groupsMu
	members *base.Map[*Client, struct{}]
}

var groupsMu sync.Mutex
var groups = make(map[string]*Group)

var errAlreadyInGroup = errors.New("already in group")
var errNotInGroup = errors.New("not in group")
var errClientExiting = errors.New("client exiting")

func joinGroup(connId, group string) error {
	c, err := findClient(connId)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.exiting {
		return errClientExiting
	}
	if _, ok := c.groups[group]; ok {
		return errAlreadyInGroup // maybe join multi times
	}
	if c.groups == nil {
		c.groups = make(map[string]struct{})
	}
	c.groups[group] = struct{}{}
	groupsMu.Lock()
	g, ok := groups[group]
	if !ok {
		g = &Group{members: base.NewMap[*Client, struct{}](base.PointerHash[Client], groupShards)}
		groups[group] = g
	}
	g.count++ // keep g alive outside lock
	groupsMu.Unlock()
	g.members.Store(c, struct{}{})
	return nil
}

func leaveGroup(connId, group string) error {
	c, err := findClient(connId)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.groups[group]; !ok {
		return errNotInGroup // maybe leave multi times
	}
	delete(c.groups, group)
	removeFromGroup(c, group)
	return nil
}

// ONLY used by leaveGroup & cleanClient; c MUST in group, so g MUST exist
func removeFromGroup(c *Client, group string) {
	groupsMu.Lock()
	g := groups[group]
	g.count--
	if g.count == 0 {
		delete(groups, group)
	}
	groupsMu.Unlock()
	g.members.Delete(c) // outside lock; harmless if group deleted
}

func broadcastText(group string, exclude []string, content string) {
	broadcastMessage(group, exclude, &message{typ: websocket.TextMessage, content: base.StringToBytes(content)})
}

func broadcastBinary(group string, exclude []string, content []byte) {
	broadcastMessage(group, exclude, &message{typ: websocket.BinaryMessage, content: content})
}

func broadcastMessage(group string, exclude []string, msg *message) {
	if group == "" { // broadcast to all clients
		go clients.Range(func(_ string, c *Client) bool {
			if !slices.Contains(exclude, c.id) {
				c.sendMessage(msg)
			}
			return true
		})
		return
	}
	groupsMu.Lock()
	g, ok := groups[group]
	var count int
	if ok {
		count = g.count
	}
	groupsMu.Unlock()
	if !ok {
		return
	}
	send := func(c *Client, _ struct{}) bool {
		if !slices.Contains(exclude, c.id) {
			c.sendMessage(msg)
		}
		return true
	}
	if count <= maxSyncBroadcast {
		g.members.Range(send) // small group: skip goroutine overhead
	} else {
		go g.members.Range(send) // large group: don't block the RPC loop
	}
}

func cleanClient(c *Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.exiting = true // NO joinGroup after this
	for group := range c.groups {
		removeFromGroup(c, group)
	}
	c.groups = nil // NO leaveGroup after this
}
