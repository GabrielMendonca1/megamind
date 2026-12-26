package engine

import "time"

// InFlight is the work a daemon restart (an mm self-update) would cut short.
// Held outbox items, local inboxes and Agent hosts survive a restart and are
// not counted.
type InFlight struct {
	Deliveries    int  // handed to a session, lease alive, not acknowledged
	OutboxSending int  // held replies being sent right now
	Commands      int  // hub device commands executing
	Login         bool // a browser sign-in waiting for its callback
}

// InFlight counts the work in progress.
func (e *Engine) InFlight() InFlight {
	var f InFlight
	now := time.Now()
	e.delivery.mu.Lock()
	for _, d := range e.delivery.sessions {
		if d.pending != nil && now.Before(d.pending.until) {
			f.Deliveries++
		}
	}
	e.delivery.mu.Unlock()
	e.outbox.mu.Lock()
	for _, entry := range e.outbox.items {
		if entry.sending {
			f.OutboxSending++
		}
	}
	e.outbox.mu.Unlock()
	f.Commands = int(e.commands.Load())
	e.mu.Lock()
	f.Login = e.login.State == "pending"
	e.mu.Unlock()
	return f
}
