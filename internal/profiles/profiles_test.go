package profiles

import (
	"strings"
	"testing"
)

func TestCatalogHasClearFullTitlesAndRequirements(t *testing.T) {
	ids := IDs()
	if len(ids) != 2 {
		t.Fatalf("expected 2 profiles, got %d: %v", len(ids), ids)
	}

	qwen4, ok := Lookup(GSQDFlash2)
	if !ok {
		t.Fatalf("missing profile %q", GSQDFlash2)
	}
	if qwen4.Title != "Qwen4 35B-A3B Uncensored" {
		t.Fatalf("unexpected Qwen4 title: %q", qwen4.Title)
	}
	if !qwen4.Images || qwen4.MinRAMGB != 30 || qwen4.DiskGB != 90 {
		t.Fatalf("unexpected Qwen4 requirements: %+v", qwen4)
	}

	sc117, ok := Lookup(Default)
	if !ok {
		t.Fatalf("missing profile %q", Default)
	}
	if sc117.Title != "Qwen3.8-Flash-Next 125B (SC117 Abliterated)" {
		t.Fatalf("unexpected SC117 title: %q", sc117.Title)
	}
	if sc117.Images || sc117.MinRAMGB != 62 || sc117.DiskGB != 150 {
		t.Fatalf("unexpected SC117 requirements: %+v", sc117)
	}

	for _, id := range ids {
		p, _ := Lookup(id)
		if len(strings.TrimSpace(p.Title)) < 12 {
			t.Fatalf("profile %q title %q is too short/cryptic", id, p.Title)
		}
	}

	if got := Requirements("unknown-model-id").ID; got != Default {
		t.Fatalf("Requirements fallback = %q, want %q", got, Default)
	}
	if MinOfferRAMGB() != 30 || MinOfferDiskGB() != 90 {
		t.Fatalf("unexpected global offer floors: ram=%v disk=%d", MinOfferRAMGB(), MinOfferDiskGB())
	}
}
