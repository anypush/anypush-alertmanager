package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type group struct{ AskID int64 }

func TestInboxSurvivesARestartInOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for _, b := range []string{"a", "b", "c"} {
		if _, err := s.Enqueue([]byte(b), at); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.Retry(2); n != 1 {
		t.Fatalf("attempts %d", n)
	}
	if err := s.Done(1, "g1", group{AskID: 7}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	items, err := s.Pending(10)
	if err != nil || len(items) != 2 || string(items[0].Body) != "b" || items[0].Attempts != 1 ||
		string(items[1].Body) != "c" || !items[0].Received.Equal(at) || s.InboxLen() != 2 {
		t.Fatalf("%v %+v", err, items)
	}
	var g group
	if found, err := s.GetGroup("g1", &g); !found || err != nil || g.AskID != 7 {
		t.Fatalf("%v %v %+v", found, err, g)
	}
	// Retry on a finished item is harmless.
	if n, err := s.Retry(1); n != 0 || err != nil {
		t.Fatal(n, err)
	}
}

func TestStateIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "state.db"): 0o600} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", path, err, st.Mode())
		}
	}
}

func TestOneBridgePerStateDir(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Open(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second open: %v", err)
	}
}

func TestMetaAndGroups(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v string
	if found, _ := s.GetMeta("x", &v); found {
		t.Fatal("found nothing")
	}
	_ = s.PutMeta("x", "y")
	if found, _ := s.GetMeta("x", &v); !found || v != "y" {
		t.Fatal(v)
	}
	_ = s.DeleteMeta("x")
	if found, _ := s.GetMeta("x", &v); found {
		t.Fatal("deleted")
	}
	_ = s.PutGroup("a", group{1})
	_ = s.PutGroup("b", group{2})
	_ = s.DeleteGroup("a")
	var keys []string
	_ = s.Groups(func(k string, _ []byte) error { keys = append(keys, k); return nil })
	if len(keys) != 1 || keys[0] != "b" {
		t.Fatal(keys)
	}
}
