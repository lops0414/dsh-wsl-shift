package cache

import (
	"testing"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

func TestStatTTL(t *testing.T) {
	s := New(30 * time.Millisecond)
	k := Key('D', "/Users/Foo/a.txt")
	if _, ok := s.GetStat(k); ok {
		t.Fatal("empty cache should miss")
	}
	s.PutStat(k, proto.Stat{Size: 7})
	if st, ok := s.GetStat(k); !ok || st.Size != 7 {
		t.Fatalf("want hit size 7, got %v %v", st, ok)
	}
	time.Sleep(40 * time.Millisecond)
	if _, ok := s.GetStat(k); ok {
		t.Fatal("expired entry should miss")
	}
}

func TestKeyCaseInsensitive(t *testing.T) {
	if Key('D', "/Users/Foo/A.txt") != Key('d', "/users/foo/a.txt") {
		t.Fatal("keys should be case-insensitive")
	}
	if Key('C', "/x") == Key('D', "/x") {
		t.Fatal("drive must participate in key")
	}
}

func TestInvalidate(t *testing.T) {
	s := New(time.Minute)
	k := Key('C', "/a/b")
	s.PutStat(k, proto.Stat{Size: 1})
	s.PutDir(k, []proto.DirEntry{{Name: "x"}})
	s.Invalidate(k)
	if _, ok := s.GetStat(k); ok {
		t.Fatal("stat should be invalidated")
	}
	if _, ok := s.GetDir(k); ok {
		t.Fatal("dir should be invalidated")
	}
}

func TestDisabledCache(t *testing.T) {
	s := New(0)
	k := Key('C', "/a")
	s.PutStat(k, proto.Stat{Size: 1})
	if _, ok := s.GetStat(k); ok {
		t.Fatal("disabled cache must never hit")
	}
}

func TestStatsCounters(t *testing.T) {
	s := New(time.Minute)
	k := Key('C', "/a")
	s.GetStat(k) // miss
	s.PutStat(k, proto.Stat{Size: 1})
	s.GetStat(k) // hit
	hits, misses, entries := s.Stats()
	if hits != 1 || misses != 1 || entries != 1 {
		t.Fatalf("hits=%d misses=%d entries=%d", hits, misses, entries)
	}
}

func TestDirIsolationFromStat(t *testing.T) {
	s := New(time.Minute)
	k := Key('C', "/dir")
	s.PutDir(k, []proto.DirEntry{{Name: "a"}})
	if _, ok := s.GetStat(k); ok {
		t.Fatal("dir entry must not satisfy stat lookup")
	}
	if entries, ok := s.GetDir(k); !ok || len(entries) != 1 || entries[0].Name != "a" {
		t.Fatalf("dir lookup failed: %v %v", entries, ok)
	}
}
