// Package store keeps the bridge's state in one bbolt file. bbolt's file lock lets one process at a time open it,
// which is the rule: one bridge per state directory and per anypush connection.
package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

var (
	bMeta   = []byte("meta")
	bInbox  = []byte("inbox")
	bGroups = []byte("groups")
	bHooks  = []byte("hooks")
)

// ErrLocked means another bridge has the state file open.
var ErrLocked = errors.New("another anypush-alertmanager is running with this state directory")

// Store is the state file.
type Store struct {
	db *bolt.DB
}

// Open opens (or makes) the state in dir, which is made with mode 0700. The file is 0600.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	db, err := bolt.Open(filepath.Join(dir, "state.db"), 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		if errors.Is(err, berrors.ErrTimeout) {
			return nil, ErrLocked
		}
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bMeta, bInbox, bGroups, bHooks} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the file.
func (s *Store) Close() error { return s.db.Close() }

// GetMeta reads a value kept under name into v; found is false when there is none.
func (s *Store) GetMeta(name string, v any) (found bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bMeta).Get([]byte(name))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, v)
	})
	return found, err
}

// PutMeta keeps a value. The write is on disk when it returns.
func (s *Store) PutMeta(name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bMeta).Put([]byte(name), raw) })
}

// DeleteMeta removes a value.
func (s *Store) DeleteMeta(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bMeta).Delete([]byte(name)) })
}

// Item is one received webhook body, waiting to be worked.
type Item struct {
	Seq      uint64    `json:"-"`
	Received time.Time `json:"received"`
	Body     []byte    `json:"body"`
	Attempts int       `json:"attempts"`
}

// Enqueue keeps a webhook body; it is on disk when Enqueue returns.
func (s *Store) Enqueue(body []byte, at time.Time) (uint64, error) {
	var seq uint64
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bInbox)
		n, err := b.NextSequence()
		if err != nil {
			return err
		}
		seq = n
		raw, err := json.Marshal(Item{Received: at, Body: body})
		if err != nil {
			return err
		}
		return b.Put(key(n), raw)
	})
	return seq, err
}

// Pending returns up to n items, oldest first.
func (s *Store) Pending(n int) ([]Item, error) {
	var out []Item
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bInbox).Cursor()
		for k, v := c.First(); k != nil && len(out) < n; k, v = c.Next() {
			var it Item
			if err := json.Unmarshal(v, &it); err != nil {
				return fmt.Errorf("inbox item %d: %w", binary.BigEndian.Uint64(k), err)
			}
			it.Seq = binary.BigEndian.Uint64(k)
			out = append(out, it)
		}
		return nil
	})
	return out, err
}

// InboxLen counts waiting items.
func (s *Store) InboxLen() int {
	n := 0
	_ = s.db.View(func(tx *bolt.Tx) error { n = tx.Bucket(bInbox).Stats().KeyN; return nil })
	return n
}

// Retry counts a failed attempt on an item.
func (s *Store) Retry(seq uint64) (int, error) {
	attempts := 0
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bInbox)
		raw := b.Get(key(seq))
		if raw == nil {
			return nil
		}
		var it Item
		if err := json.Unmarshal(raw, &it); err != nil {
			return err
		}
		it.Attempts++
		attempts = it.Attempts
		raw, err := json.Marshal(it)
		if err != nil {
			return err
		}
		return b.Put(key(seq), raw)
	})
	return attempts, err
}

// Done removes an item and saves the group it changed, in one transaction.
func (s *Store) Done(seq uint64, groupKey string, g any) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		if g != nil {
			raw, err := json.Marshal(g)
			if err != nil {
				return err
			}
			if err := tx.Bucket(bGroups).Put([]byte(groupKey), raw); err != nil {
				return err
			}
		}
		return tx.Bucket(bInbox).Delete(key(seq))
	})
}

// PutGroup saves a group.
func (s *Store) PutGroup(groupKey string, g any) error {
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bGroups).Put([]byte(groupKey), raw) })
}

// GetGroup reads a group into g; found is false when there is none.
func (s *Store) GetGroup(groupKey string, g any) (found bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bGroups).Get([]byte(groupKey))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, g)
	})
	return found, err
}

// DeleteGroup removes a group.
func (s *Store) DeleteGroup(groupKey string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bGroups).Delete([]byte(groupKey)) })
}

// Groups calls f with every group's key and JSON.
func (s *Store) Groups(f func(key string, raw []byte) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bGroups).ForEach(func(k, v []byte) error { return f(string(k), append([]byte(nil), v...)) })
	})
}

func key(n uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, n)
	return b
}
