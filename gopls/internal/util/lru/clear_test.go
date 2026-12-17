package lru

import (
	"sync"
	"testing"
)

func TestClear(t *testing.T) {
	c := New[string, string](2)
	c.Set("a", "first", 1)
	c.Set("b", "last", 1)
	c.Clear()
	if len(c.impl.m) != 0 || c.impl.oldest != nil || c.impl.newest != nil || c.impl.used != 0 {
		t.Fatal("cleared cache retained entries or their sizes")
	}
	c.Set("x", "one", 1)
	c.Set("y", "two", 1)
	if v, ok := c.Get("x"); !ok || v != "one" {
		t.Fatal("capacity changed")
	}
	c.Set("z", "three", 1)
	if _, ok := c.Get("y"); ok {
		t.Fatal("eviction order changed")
	}
}

func TestClearConcurrent(t *testing.T) {
	c := New[int, int](8)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 500 {
				if i == 0 {
					c.Clear()
					continue
				}
				key := (n + i) % 16
				c.Set(key, key, 1)
				if v, ok := c.Get(key); ok && v != key {
					t.Errorf("key %d returned %d", key, v)
					return
				}
			}
		}()
	}
	wg.Wait()
}
