// Package eventbus provides a synchronous, typed in-process event bus.
//
// Handlers run in the caller's goroutine, sequentially. This preserves
// the existing locking discipline — callers already hold the right locks
// when they publish, and handlers execute in the same context.
package eventbus

import (
	"fmt"
	"sync"
)

// Event is the marker interface for all events.
type Event interface{ eventTag() }

// Bus is a synchronous in-process event bus.
// Handlers run in the publisher's goroutine, sequentially.
type Bus struct {
	mu       sync.RWMutex
	handlers map[string][]any // keyed by concrete type name
}

// New creates a new event bus.
func New() *Bus {
	return &Bus{handlers: make(map[string][]any)}
}

// Subscribe registers a handler for events of type E.
// The handler runs synchronously whenever Publish is called with that type.
func Subscribe[E Event](b *Bus, fn func(E)) {
	key := typeName[E]()
	b.mu.Lock()
	b.handlers[key] = append(b.handlers[key], fn)
	b.mu.Unlock()
}

// Publish sends an event to all registered handlers of that type.
// Handlers run sequentially in the caller's goroutine.
func Publish[E Event](b *Bus, e E) {
	key := typeName[E]()
	b.mu.RLock()
	handlers := b.handlers[key]
	b.mu.RUnlock()
	for _, h := range handlers {
		h.(func(E))(e)
	}
}

func typeName[E Event]() string {
	var zero E
	return fmt.Sprintf("%T", zero)
}
