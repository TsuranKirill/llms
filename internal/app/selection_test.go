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
	if !strings.Contains(Benchmark(o), "похожей машине") {
		t.Fatalf("unexpected default benchmark: %q", Benchmark(o))
	}
	o.Model = profiles.GSQDFlash2
	if !strings.Contains(Benchmark(o), "363") {
		t.Fatalf("unexpected qwen4 benchmark: %q", Benchmark(o))
	}
	o.Model = ""
	o.GPU = "RTX 5090"
	if Benchmark(o) != "не мерили" {
		t.Fatal("unknown GPU must not promise speed")
	}
}
