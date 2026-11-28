package transfer

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

// ChainHead is the local device's current position in its own record chain.
type ChainHead struct {
	ID       []byte
	Index    uint64
	Sent     uint64
	Received uint64
}

// ChainLocker is optionally implemented by a ChainAppender. The engine holds the lock
// from the moment it reads the head to build a record until the record is appended,
// so two concurrent transfers can never claim the same chain index (a self-fork).
type ChainLocker interface {
	LockChain() (ChainHead, error)
	UnlockChain()
}

// StoreChain is the production ChainAppender: it persists co-signed records and
// advances the local identity's chain head in storage. One instance must be shared
// by every session of a node.
type StoreChain struct {
	store *storage.Store
	mu    sync.Mutex
}

func NewStoreChain(store *storage.Store) *StoreChain {
	return &StoreChain{store: store}
}

func (c *StoreChain) LockChain() (ChainHead, error) {
	c.mu.Lock()
	id, err := c.store.GetIdentity()
	if err != nil {
		c.mu.Unlock()
		return ChainHead{}, fmt.Errorf("load identity: %w", err)
	}
	return ChainHead{
		ID:       append([]byte(nil), id.ChainHead...),
		Index:    id.ChainIndex,
		Sent:     id.CumulativeSent,
		Received: id.CumulativeReceived,
	}, nil
}

func (c *StoreChain) UnlockChain() { c.mu.Unlock() }

// AppendRecord stores record and advances the chain head. Callers must hold the
// chain lock (the transfer engine does).
func (c *StoreChain) AppendRecord(record *pb.ShareRecord) error {
	id, err := c.store.GetIdentity()
	if err != nil {
		return fmt.Errorf("load identity: %w", err)
	}
	if !dag.IsParty(record, id.Pubkey) {
		return fmt.Errorf("record does not involve the local device")
	}
	prev, idx, totals := dag.ChainPosition(record, id.Pubkey)
	if idx != id.ChainIndex+1 || !bytes.Equal(prev, id.ChainHead) {
		return fmt.Errorf("record does not extend local chain head (index %d, head index %d)", idx, id.ChainIndex)
	}
	if err := c.store.InsertRecord(record); err != nil {
		return fmt.Errorf("insert record: %w", err)
	}
	return c.store.UpdateChainHead(record.GetId(), idx, totals.GetCumulativeSent(), totals.GetCumulativeReceived())
}
