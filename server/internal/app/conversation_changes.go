package app

import (
	"sync"

	"morde/server/internal/domain"
)

type conversationChangeScope struct {
	ownerID        string
	conversationID string
}

// ConversationChanges sends coalesced hints; the conversation store remains authoritative.
type ConversationChanges struct {
	mu          sync.Mutex
	subscribers map[conversationChangeScope]map[chan struct{}]struct{}
	ownerCounts map[string]int
	count       int
}

func NewConversationChanges() *ConversationChanges {
	return &ConversationChanges{subscribers: make(map[conversationChangeScope]map[chan struct{}]struct{}), ownerCounts: make(map[string]int)}
}

func (c *ConversationChanges) Subscribe(ownerID, conversationID string) (<-chan struct{}, func(), error) {
	if c == nil || !domain.ValidUserID(ownerID) || !domain.ValidConversationID(conversationID) {
		return nil, nil, domain.InvalidArgument("conversation", "conversation change scope is invalid")
	}
	scope := conversationChangeScope{ownerID: ownerID, conversationID: conversationID}
	updates := make(chan struct{}, 1)
	c.mu.Lock()
	if c.count >= HubMaxConnections || c.ownerCounts[ownerID] >= HubMaxConnectionsPerAccount {
		c.mu.Unlock()
		return nil, nil, domain.NewError(domain.CodeRateLimited, "conversation change stream capacity is full")
	}
	if c.subscribers[scope] == nil {
		c.subscribers[scope] = make(map[chan struct{}]struct{})
	}
	c.subscribers[scope][updates] = struct{}{}
	c.ownerCounts[ownerID]++
	c.count++
	c.mu.Unlock()
	var once sync.Once
	return updates, func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.subscribers[scope], updates)
			if len(c.subscribers[scope]) == 0 {
				delete(c.subscribers, scope)
			}
			c.ownerCounts[ownerID]--
			if c.ownerCounts[ownerID] == 0 {
				delete(c.ownerCounts, ownerID)
			}
			c.count--
			c.mu.Unlock()
		})
	}, nil
}

func (c *ConversationChanges) Notify(ownerID, conversationID string) {
	if c == nil {
		return
	}
	// shortcut: hints are process-local; reconnect and periodic reads recover missed changes.
	c.mu.Lock()
	defer c.mu.Unlock()
	for subscriber := range c.subscribers[conversationChangeScope{ownerID: ownerID, conversationID: conversationID}] {
		select {
		case subscriber <- struct{}{}:
		default:
		}
	}
}
