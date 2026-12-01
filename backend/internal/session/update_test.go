package session

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func stores(t *testing.T) map[string]Store {
	mr := miniredis.RunT(t)
	mem := NewMemoryStore()
	t.Cleanup(mem.Close)
	return map[string]Store{"memory": mem, "redis": NewRedisStoreFromClient(redis.NewClient(&redis.Options{Addr: mr.Addr()}))}
}

// A write after revoke or rotation must not bring the session back.
func TestUpdateDoesNotRevive(t *testing.T) {
	for name, st := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			kr, _ := NewKeyring([]KeyMaterial{{ID: "k", Key: key(4)}})
			m := NewManager(st, kr, 30*time.Minute, time.Hour)
			s := &Session{User: User{Subject: "ldap:alice", Username: "alice"}}
			id, err := m.Create(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Update(ctx, id, s); err != nil {
				t.Fatalf("update of a live session: %v", err)
			}
			if err := m.Revoke(ctx, "ldap:alice", s.Handle); err != nil {
				t.Fatal(err)
			}
			if err := m.Update(ctx, id, s); err != ErrNotFound {
				t.Fatalf("update after revoke: %v", err)
			}
			if _, err := m.Load(ctx, id); err != ErrNotFound {
				t.Fatal("the revoked session came back")
			}
			if _, err := m.Rotate(ctx, id, s); err != ErrNotFound {
				t.Fatalf("rotate after revoke: %v", err)
			}
		})
	}
}

// A step-up late in one session must not shorten the index for the others.
func TestRotateKeepsIndexTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	st := NewRedisStoreFromClient(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()
	kr, _ := NewKeyring([]KeyMaterial{{ID: "k", Key: key(5)}})
	m := NewManager(st, kr, 12*time.Hour, 12*time.Hour)
	now := time.Now()
	m.nowFunc = func() time.Time { return now }
	a := &Session{User: User{Subject: "ldap:alice"}}
	idA, _ := m.Create(ctx, a)
	now = now.Add(10 * time.Hour)
	mr.FastForward(10 * time.Hour)
	b := &Session{User: User{Subject: "ldap:alice"}}
	if _, err := m.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	a.LastSeen = now
	if err := m.Update(ctx, idA, a); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Rotate(ctx, idA, a); err != nil {
		t.Fatal(err)
	}
	if ttl := mr.TTL(redisIndexPrefix + "ldap:alice"); ttl < 12*time.Hour {
		t.Fatalf("index TTL %s is shorter than session b's lifetime", ttl)
	}
}

func TestRotateRaces(t *testing.T) {
	for name, st := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			kr, _ := NewKeyring([]KeyMaterial{{ID: "k", Key: key(6)}})
			m := NewManager(st, kr, 30*time.Minute, time.Hour)
			s := &Session{User: User{Subject: "ldap:alice"}}
			id, _ := m.Create(ctx, s)
			// Two rotations of the same session: only one wins.
			if _, err := m.Rotate(ctx, id, s); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Rotate(ctx, id, s); err != ErrNotFound {
				t.Fatalf("second rotation of the same session: %v", err)
			}
			// Revoked while a rotation was under way (after it claimed the
			// old ID): the rotation must not leave a live session behind.
			s2 := &Session{User: User{Subject: "ldap:bob"}}
			id2, _ := m.Create(ctx, s2)
			m.markEnded(ctx, s2.Handle)
			if _, err := m.Rotate(ctx, id2, s2); err != ErrNotFound {
				t.Fatalf("rotation of a revoked session: %v", err)
			}
			if list, _ := m.List(ctx, "ldap:bob", ""); len(list) != 0 {
				t.Fatalf("the revoked session lives on: %+v", list)
			}
		})
	}
}

// Touch must not write back a stale copy over a concurrent renewal.
func TestTouchKeepsNewerCredentials(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	defer st.Close()
	kr, _ := NewKeyring([]KeyMaterial{{ID: "k", Key: key(7)}})
	m := NewManager(st, kr, 30*time.Minute, time.Hour)
	now := time.Now()
	m.nowFunc = func() time.Time { return now }
	id, _ := m.Create(ctx, &Session{User: User{Subject: "oidc:x"}, Creds: map[string]*Credentials{"a": {AccessKey: "old"}}})
	stale, _ := m.Load(ctx, id)
	fresh, _ := m.Load(ctx, id)
	fresh.Creds["a"] = &Credentials{AccessKey: "new"}
	_ = m.Update(ctx, id, fresh)
	now = now.Add(2 * time.Minute)
	if err := m.Touch(ctx, id, stale); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Load(ctx, id)
	if got.Creds["a"].AccessKey != "new" || !got.LastSeen.Equal(now) {
		t.Fatalf("touch wrote a stale session: %+v %v", got.Creds["a"], got.LastSeen)
	}
}
