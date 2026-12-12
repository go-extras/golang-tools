package cache

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
)

func TestSharingRetentionBudget(t *testing.T) {
	sharing.mu.Lock()
	retain, retainBytes := sharing.retain, sharing.retainBytes
	sharing.mu.Unlock()
	t.Cleanup(func() {
		SetSharingRetention(0)
		SetSharingRetentionBytes(0)
		SetSharingRetention(retain)
		SetSharingRetentionBytes(retainBytes)
	})
	SetSharingRetention(0)
	SetSharingRetentionBytes(0)

	SetSharingRetention(10)
	SetSharingRetentionBytes(100)
	nonce := rand.Text()      // keys of earlier runs may still be registered
	var pkgs []*syntaxPackage // keep the cores alive while the test inspects them
	for i := range 3 {
		pkg := &syntaxPackage{compiledGoFiles: []*parsego.File{{Src: make([]byte, 30)}, {Src: make([]byte, 10)}}}
		pkgs = append(pkgs, pkg)
		registerSharedCore(file.HashOf([]byte(fmt.Sprintf("%s %d", nonce, i))), pkg, "file:///work/a")
	}
	stats := GetSharingStats()
	if stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("after three cores of 40 bytes with a budget of 100: retained %d, %d bytes; want 2, 80", stats.Retained, stats.RetainedBytes)
	}
	sharing.mu.Lock()
	_, oldest := sharing.elements[pkgs[0].shared]
	sharing.mu.Unlock()
	if oldest {
		t.Error("the oldest core is still retained")
	}

	// A core that cannot enter the LRU can still be bound while a session
	// uses it. Neither registration nor lookup should evict unrelated cores.
	largeKey := file.HashOf([]byte(nonce + " large"))
	large := &syntaxPackage{compiledGoFiles: []*parsego.File{{Src: make([]byte, 101)}}}
	registerSharedCore(largeKey, large, "file:///work/a")
	if stats := GetSharingStats(); stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("registering an oversized core left %d retained cores and %d bytes; want 2 and 80", stats.Retained, stats.RetainedBytes)
	}
	core, release, err := claimSharedCheck(t.Context(), largeKey)
	if err != nil || release != nil || core != large.shared {
		t.Fatalf("claiming an oversized live core returned %v, %t, %v; want the live core", core, release != nil, err)
	}
	if stats := GetSharingStats(); stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("binding an oversized core left %d retained cores and %d bytes; want 2 and 80", stats.Retained, stats.RetainedBytes)
	}

	SetSharingRetention(1)
	if stats := GetSharingStats(); stats.Retained != 1 || stats.RetainedBytes != 40 {
		t.Fatalf("with a count limit of 1: retained %d, %d bytes; want 1, 40", stats.Retained, stats.RetainedBytes)
	}
	SetSharingRetentionBytes(39)
	if stats := GetSharingStats(); stats.Retained != 0 || stats.RetainedBytes != 0 {
		t.Fatalf("with a budget below one core: retained %d, %d bytes; want 0, 0", stats.Retained, stats.RetainedBytes)
	}

	empty := &syntaxPackage{}
	registerSharedCore(file.HashOf([]byte(nonce+" empty")), empty, "file:///work/a")
	if stats := GetSharingStats(); stats.Retained != 1 || stats.RetainedBytes != 0 {
		t.Fatalf("retaining a zero-byte core left %d retained cores and %d bytes; want 1 and 0", stats.Retained, stats.RetainedBytes)
	}
	SetSharingRetentionBytes(0)
	if stats := GetSharingStats(); stats.Retained != 0 || stats.RetainedBytes != 0 {
		t.Fatalf("disabling retention left %d retained cores and %d bytes; want 0 and 0", stats.Retained, stats.RetainedBytes)
	}
}

func TestClaimSharedCheck(t *testing.T) {
	key := file.HashOf([]byte(rand.Text())) // keys of earlier runs may still be registered
	ctx := t.Context()

	core, release, err := claimSharedCheck(ctx, key)
	if core != nil || release == nil || err != nil {
		t.Fatalf("first claim = %v, %v, %v; want a claim", core, release != nil, err)
	}

	// A waiter whose context ends stops waiting; the claim is unaffected.
	cancelled, cancel := context.WithCancel(ctx)
	waited := make(chan error, 1)
	go func() {
		_, _, err := claimSharedCheck(cancelled, key)
		waited <- err
	}()
	cancel()
	select {
	case err := <-waited:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled waiter kept waiting")
	}

	// When the check fails or is cancelled, the claimant releases without
	// registering a result, and a waiter checks the package itself.
	type claim struct {
		core    *sharedCore
		release func()
		err     error
	}
	next := make(chan claim, 1)
	go func() {
		core, release, err := claimSharedCheck(ctx, key)
		next <- claim{core, release, err}
	}()
	release()
	release() // a second release has no effect
	var second claim
	select {
	case second = <-next:
	case <-time.After(10 * time.Second):
		t.Fatal("a waiter did not take over a released claim")
	}
	if second.core != nil || second.release == nil || second.err != nil {
		t.Fatalf("claim after release = %+v; want a claim", second)
	}

	// A registered result is returned to later callers without a claim.
	pkg := &syntaxPackage{}
	registerSharedCore(key, pkg, "file:///work/a")
	second.release()
	got, release3, err := claimSharedCheck(ctx, key)
	if got != pkg.shared || release3 != nil || err != nil {
		t.Fatalf("claim after registration = %p, %v, %v; want the registered core", got, release3 != nil, err)
	}
	runtime.KeepAlive(pkg)
}
