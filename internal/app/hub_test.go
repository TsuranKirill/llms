package app

import (
	"testing"
	"time"
)

func TestHubBlockedAndClearBlocksAcrossFleet(t *testing.T) {
	hub := NewHub(t.TempDir(), "5.5.0-test")
	p, err := hub.Panel(CloudVast)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnsureLoaded(); err != nil {
		t.Fatal(err)
	}

	// Add a temporary block on slot #1 and a permanent block (zero Until) on a second Fleet worker.
	p.mu.Lock()
	p.st.Blocked = []Block{{Machine: 101, Until: time.Now().Add(time.Hour).UTC(), Reason: "SSH"}}
	p.mu.Unlock()

	if p.fleet == nil {
		t.Fatal("expected Fleet on panel")
	}
	w2 := p.fleet.makeWorker(2)
	p.fleet.mu.Lock()
	p.fleet.slots = append(p.fleet.slots, w2)
	p.fleet.mu.Unlock()
	w2.mu.Lock()
	w2.st.Blocked = []Block{{Machine: 202, Reason: "no AVX2"}}
	w2.mu.Unlock()

	active := hub.Blocked(CloudVast)
	if len(active) != 2 {
		t.Fatalf("expected 2 active blocks (temp + permanent across fleet), got %+v", active)
	}

	removed, err := hub.ClearBlocks(CloudVast, 202)
	if err != nil || removed != 1 {
		t.Fatalf("ClearBlocks(202) = (%d, %v), want (1, nil)", removed, err)
	}
	if got := hub.Blocked(CloudVast); len(got) != 1 || got[0].Machine != 101 {
		t.Fatalf("expected only machine 101 left, got %+v", got)
	}

	removed, err = hub.ClearBlocks(CloudVast, 0)
	if err != nil || removed != 1 {
		t.Fatalf("ClearBlocks(0) = (%d, %v), want (1, nil)", removed, err)
	}
	if got := hub.Blocked(CloudVast); len(got) != 0 {
		t.Fatalf("expected 0 blocks left, got %+v", got)
	}
}
