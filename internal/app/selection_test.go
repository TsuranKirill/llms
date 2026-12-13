package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestSelectionLimitsAndGPU(t *testing.T) {
	for _, n := range []int{0, 1, 5, 7} {
		var offers []Offer
		for i := 0; i < n; i++ {
			o := goodOffer()
			o.ID = fmt.Sprint(i)
			o.Dph = float64(n - i)
			if i%2 == 0 {
				o.GPU = "RTX 4090"
			}
			offers = append(offers, o)
		}
		credit := 2.0
		s := SelectionData{Cloud: "QuickPod", List: FilterOffers(offers, nil), Credit: &credit, Rate: 85, RateDate: "11.10.2026"}
		rows := s.Rows(AllGPUs)
		if len(rows) != min(5, n) {
			t.Fatalf("%d offers -> %d rows", n, len(rows))
		}
		for i, o := range rows {
			if i > 0 && rows[i-1].Dph > o.Dph {
				t.Fatal("rows not in price order")
			}
		}
		for _, o := range s.Rows("RTX 4090") {
			if o.GPU != "RTX 4090" {
				t.Fatal("GPU filter")
			}
		}
		if len(s.Rows("absent")) != 0 {
			t.Fatal("absent GPU")
		}
	}
}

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

func TestSelectionPriceAndBenchmark(t *testing.T) {
	o := goodOffer()
	credit := 1.312
	s := SelectionData{Cloud: "QuickPod", Rate: 85, Credit: &credit, RateDate: "11.10.2026"}
	text := s.Summary(&o)
	if !strings.Contains(text, "6.7 ч") || !strings.Contains(text, "112 ₽") || !strings.Contains(text, "курс от 11.10.2026") {
		t.Fatalf("summary %q", text)
	}
	cells := OfferCells(o, 85)
	if !strings.Contains(cells[1], "нет данных") || cells[10] != "+27 ₽ на подъём" || !strings.Contains(cells[11], "похожей машине") {
		t.Fatalf("cells %v", cells)
	}
	o.GPU = "RTX 5090"
	if Benchmark(o) != "не мерили" {
		t.Fatal("unknown GPU must not promise speed")
	}
}
