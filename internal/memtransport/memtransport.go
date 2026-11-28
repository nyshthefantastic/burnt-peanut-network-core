// Package memtransport provides in-memory transports for tests and in-process
// routing: a connected Pipe of two endpoints, and an Inbox whose receive side is
// fed by a dispatcher while sends go to an arbitrary function.
package memtransport

import (
	"context"
	"fmt"
	"sync"

	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
	"google.golang.org/protobuf/proto"
)

// Endpoint implements transfer.Transport (plus RecvContext).
type Endpoint struct {
	id     string
	send   func(*pb.Envelope) error
	mu     sync.Mutex
	queue  []*pb.Envelope
	signal chan struct{}
	closed bool

	sentMu sync.Mutex
	Sent   []*pb.Envelope
}

// NewInbox returns an endpoint whose Send calls send and whose receive queue is fed
// with Push.
func NewInbox(id string, send func(*pb.Envelope) error) *Endpoint {
	return &Endpoint{id: id, send: send, signal: make(chan struct{}, 1)}
}

// Pipe returns two endpoints wired to each other. Envelopes are cloned on the way
// through so the two sides never share message memory (as with a real wire).
func Pipe(aID, bID string) (*Endpoint, *Endpoint) {
	a := NewInbox(aID, nil)
	b := NewInbox(bID, nil)
	a.send = func(env *pb.Envelope) error { b.Push(proto.Clone(env).(*pb.Envelope)); return nil }
	b.send = func(env *pb.Envelope) error { a.Push(proto.Clone(env).(*pb.Envelope)); return nil }
	return a, b
}

// Push appends env to the receive queue.
func (e *Endpoint) Push(env *pb.Envelope) {
	if env == nil {
		return
	}
	e.mu.Lock()
	e.queue = append(e.queue, env)
	e.mu.Unlock()
	select {
	case e.signal <- struct{}{}:
	default:
	}
}

func (e *Endpoint) Send(env *pb.Envelope) error {
	if env == nil {
		return fmt.Errorf("nil envelope")
	}
	e.sentMu.Lock()
	e.Sent = append(e.Sent, env)
	e.sentMu.Unlock()
	if e.send == nil {
		return nil
	}
	return e.send(env)
}

// SentCopy returns a snapshot of envelopes sent from this endpoint.
func (e *Endpoint) SentCopy() []*pb.Envelope {
	e.sentMu.Lock()
	defer e.sentMu.Unlock()
	return append([]*pb.Envelope(nil), e.Sent...)
}

func (e *Endpoint) TryRecv() (*pb.Envelope, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.queue) == 0 {
		return nil, false
	}
	env := e.queue[0]
	e.queue = e.queue[1:]
	return env, true
}

func (e *Endpoint) RecvContext(ctx context.Context) (*pb.Envelope, error) {
	for {
		if env, ok := e.TryRecv(); ok {
			return env, nil
		}
		e.mu.Lock()
		closed := e.closed
		e.mu.Unlock()
		if closed {
			return nil, fmt.Errorf("transport closed")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.signal:
		}
	}
}

func (e *Endpoint) Recv() (*pb.Envelope, error) {
	return e.RecvContext(context.Background())
}

func (e *Endpoint) PutBack(env *pb.Envelope) {
	if env == nil {
		return
	}
	e.mu.Lock()
	e.queue = append([]*pb.Envelope{env}, e.queue...)
	e.mu.Unlock()
	select {
	case e.signal <- struct{}{}:
	default:
	}
}

func (e *Endpoint) PeerID() string { return e.id }

func (e *Endpoint) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	select {
	case e.signal <- struct{}{}:
	default:
	}
	return nil
}
