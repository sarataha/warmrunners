package ghapi

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestCache_SeparatesTokensAndEvictsOldest(t *testing.T) {
	c := NewCache(2)
	c.Put("a", "u1", CacheEntry{ETag: "1", Value: "a1"})
	if _, ok := c.Get("b", "u1"); ok {
		t.Fatal("token b read token a's entry")
	}
	if e, ok := c.Get("a\n", "u1"); !ok || e.Value != "a1" {
		t.Fatalf("Get = %+v, %v; want the entry for the same trimmed token", e, ok)
	}
	c.Put("b", "u1", CacheEntry{ETag: "2", Value: "b1"})
	c.Get("a", "u1")
	c.Put("a", "u2", CacheEntry{ETag: "3", Value: "a2"})
	if _, ok := c.Get("b", "u1"); ok {
		t.Fatal("least recently used entry was not evicted")
	}
	if _, ok := c.Get("a", "u1"); !ok {
		t.Fatal("recently used entry was evicted")
	}
	c.Put("a", "u3", CacheEntry{Value: "no etag"})
	if _, ok := c.Get("a", "u3"); ok {
		t.Fatal("kept a response that cannot be revalidated")
	}
}

func TestPass_SharesWithinOnePassAndToken(t *testing.T) {
	SetPassValue(context.Background(), "a", "u", CacheEntry{Value: 1}) // no pass: no effect
	ctx := WithPass(context.Background())
	SetPassValue(ctx, "a", "u", CacheEntry{Value: 1})
	if v, ok := PassValue(ctx, "a", "u"); !ok || v.Value != 1 {
		t.Fatalf("PassValue = %v, %v; want 1, true", v, ok)
	}
	if _, ok := PassValue(ctx, "b", "u"); ok {
		t.Fatal("token b read token a's response")
	}
	if _, ok := PassValue(WithPass(ctx), "a", "u"); ok {
		t.Fatal("a new pass reused the previous pass's response")
	}
}

func TestPass_DropsResponsesReadBeforeALongWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithPass(context.Background())
		SetPassValue(ctx, "a", "u", CacheEntry{ETag: "e", Value: 1})
		time.Sleep(passMaxAge + time.Second)
		if e, fresh := PassValue(ctx, "a", "u"); fresh || e.ETag != "e" {
			t.Fatalf("PassValue = %+v, %v; want an old entry that can only revalidate", e, fresh)
		}
	})
}
