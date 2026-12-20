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
	if Default != GSQDFlash2 {
		t.Fatalf("Default = %q, want %q", Default, GSQDFlash2)
	}

	qwen4, ok := Lookup(GSQDFlash2)
	if !ok {
		t.Fatalf("missing profile %q", GSQDFlash2)
	}
	if qwen4.Title != "Qwen4 35B-A3B Uncensored" || qwen4.Engine != EngineQwen4 {
		t.Fatalf("unexpected Qwen4 profile: %+v", qwen4)
	}
	if !qwen4.Images || qwen4.MinRAMGB != 30 || qwen4.DiskGB != 90 {
		t.Fatalf("unexpected Qwen4 requirements: %+v", qwen4)
	}
	if !IsQwen4(GSQDFlash2) || IsNemochonk(GSQDFlash2) {
		t.Fatalf("unexpected engine helpers for %q", GSQDFlash2)
	}

	mistral, ok := Lookup(Mistral5Nano)
	if !ok {
		t.Fatalf("missing profile %q", Mistral5Nano)
	}
	if mistral.Title != "Mistral 5 Nano Ultra 95B" || mistral.Engine != EngineNemochonk {
		t.Fatalf("unexpected Mistral 5 profile: %+v", mistral)
	}
	if !mistral.Images || mistral.MinRAMGB != 60 || mistral.ContainerMinRAMGiB != 54 || mistral.DiskGB != 100 {
		t.Fatalf("unexpected Mistral 5 requirements: %+v", mistral)
	}
	if !IsNemochonk(Mistral5Nano) || IsQwen4(Mistral5Nano) {
		t.Fatalf("unexpected engine helpers for %q", Mistral5Nano)
	}

	for _, id := range ids {
		p, _ := Lookup(id)
		if len(strings.TrimSpace(p.Title)) < 12 || strings.TrimSpace(p.Description) == "" {
			t.Fatalf("profile %q title/description incomplete: %+v", id, p)
		}
	}

	if got := Requirements("unknown-model-id").ID; got != Default {
		t.Fatalf("Requirements fallback = %q, want %q", got, Default)
	}
	if MinOfferRAMGB() != 30 || MinOfferDiskGB() != 90 {
		t.Fatalf("unexpected global offer floors: ram=%v disk=%d", MinOfferRAMGB(), MinOfferDiskGB())
	}
}
