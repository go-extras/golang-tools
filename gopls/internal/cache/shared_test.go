package cache

import (
	"testing"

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
	var pkgs []*syntaxPackage // keep the cores alive while the test inspects them
	for i := range 3 {
		pkg := &syntaxPackage{compiledGoFiles: []*parsego.File{{Src: make([]byte, 30)}, {Src: make([]byte, 10)}}}
		pkgs = append(pkgs, pkg)
		registerSharedCore(file.Hash{0xfe, byte(i)}, pkg, "file:///work/a")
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

	SetSharingRetention(1)
	if stats := GetSharingStats(); stats.Retained != 1 || stats.RetainedBytes != 40 {
		t.Fatalf("with a count limit of 1: retained %d, %d bytes; want 1, 40", stats.Retained, stats.RetainedBytes)
	}
	SetSharingRetentionBytes(39)
	if stats := GetSharingStats(); stats.Retained != 0 || stats.RetainedBytes != 0 {
		t.Fatalf("with a budget below one core: retained %d, %d bytes; want 0, 0", stats.Retained, stats.RetainedBytes)
	}
}
