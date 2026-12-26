package engine

import (
	"encoding/json"
	"sync"
)

// Message is one local event stream frame.
type Message struct {
	Kind string
	Data json.RawMessage
}

// Handle names a class of hub device commands an App subscriber executes.
const (
	// HandleInboxOpen takes inbox_open (§8).
	HandleInboxOpen = "inbox_open"
	// HandleOperator takes every other device command kind (open, close…).
	HandleOperator = "operator"
)

// Subscriber receives Messages. A subscriber with handles (the App) takes
// over the device commands it names; while one is connected mm does not
// execute those commands itself.
type Subscriber struct {
	C       chan Message
	Handles map[string]bool
}

// Takes reports whether the subscriber executes device commands of kind.
// A handle is a kind name, or "operator" for every kind but inbox_open and
// session_open (which only an App that names them takes).
func (s *Subscriber) Takes(kind string) bool {
	return s.Handles[kind] || (kind != HandleInboxOpen && kind != HandleSessionOpen && s.Handles[HandleOperator])
}

// Bus fans events out to local API subscribers. A slow subscriber loses
// frames rather than blocking the engine.
type Bus struct {
	mu   sync.Mutex
	subs map[*Subscriber]struct{}
}

// NewBus returns an empty bus.
func NewBus() *Bus { return &Bus{subs: map[*Subscriber]struct{}{}} }

// Subscribe registers a subscriber that handles the given command kinds.
func (b *Bus) Subscribe(handles ...string) *Subscriber {
	s := &Subscriber{C: make(chan Message, 64), Handles: map[string]bool{}}
	for _, h := range handles {
		s.Handles[h] = true
	}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Unsubscribe removes a subscriber.
func (b *Bus) Unsubscribe(s *Subscriber) {
	b.mu.Lock()
	delete(b.subs, s)
	b.mu.Unlock()
}

// Handlers counts connected subscribers that handle any command kind.
func (b *Bus) Handlers() int {
	return b.count(func(s *Subscriber) bool { return len(s.Handles) > 0 })
}

func (b *Bus) count(match func(*Subscriber) bool) (n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		if match(s) {
			n++
		}
	}
	return n
}

// HandlersFor counts connected subscribers that execute command kind.
func (b *Bus) HandlersFor(kind string) int {
	return b.count(func(s *Subscriber) bool { return s.Takes(kind) })
}

// publish sends event/data to every subscriber, or with command != "" only
// to the subscribers that execute that command kind. It returns how many
// subscribers accepted the frame.
func (b *Bus) publish(event string, data any, command string) int {
	raw, err := json.Marshal(data)
	if err != nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for s := range b.subs {
		if command != "" && !s.Takes(command) {
			continue
		}
		select {
		case s.C <- Message{Kind: event, Data: raw}:
			n++
		default:
		}
	}
	return n
}

// Publish sends an informational event to every subscriber.
func (b *Bus) Publish(kind string, data any) { b.publish(kind, data, "") }
