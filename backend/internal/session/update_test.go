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
