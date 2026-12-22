package app

import (
	"context"
	"strings"
	"testing"

	"github.com/TsuranKirill/llms/internal/profiles"
)

func TestSelectionCancelAndRefreshRentNothing(t *testing.T) {
	for _, action := range []string{"cancel", "close", "refresh"} {
		t.Run(action, func(t *testing.T) {
			rig := newRig(t, "", "ready")
			c := rig.core()
			c.Startup()
			c.tasks.Wait()
			c.Choose = func(ctx context.Context, load func(context.Context) (SelectionData, error)) (Offer, bool, error) {
				if _, err := load(ctx); err != nil {
					t.Fatal(err)
				}
				if action == "refresh" {
					if _, err := load(ctx); err != nil {
						t.Fatal(err)
					}
				}
				return Offer{}, false, nil
			}
			c.Up()
			rig.fake.mu.Lock()
			defer rig.fake.mu.Unlock()
			if len(rig.fake.rented) != 0 || len(rig.fake.pods) != 0 || c.View().Phase != "off" {
				t.Fatalf("%s rented a machine", action)
			}
		})
	}
}

func TestSelectionBenchmark(t *testing.T) {
	o := goodOffer()
	if !strings.Contains(Benchmark(o), "307") {
		t.Fatalf("unexpected default (Qwen4) benchmark: %q", Benchmark(o))
	}
	o.Model = profiles.Mistral5Nano
	if !strings.Contains(Benchmark(o), "80-87") {
		t.Fatalf("unexpected Mistral 5 benchmark: %q", Benchmark(o))
	}
	o.Model = profiles.MuseGlimmer
	if !strings.Contains(Benchmark(o), "93 ток/с") || !strings.Contains(Benchmark(o), "DFlash 2") {
		t.Fatalf("unexpected Muse Glimmer RTX 3090 benchmark: %q", Benchmark(o))
	}
	o.GPU = "RTX 5090"
	if !strings.Contains(Benchmark(o), "210") {
		t.Fatalf("unexpected Muse Glimmer RTX 5090 benchmark: %q", Benchmark(o))
	}
	o.Model = profiles.Mistral5Nano
	if !strings.Contains(Benchmark(o), "214") {
		t.Fatalf("unexpected Mistral 5 RTX 5090 benchmark: %q", Benchmark(o))
	}
	o.Model = profiles.GSQDFlash2
	if !strings.Contains(Benchmark(o), "замера нет") {
		t.Fatalf("unknown GPU/model combo must not promise speed: %q", Benchmark(o))
	}
}
