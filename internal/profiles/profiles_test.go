package profiles

import (
	"strings"
	"testing"
)

func TestCatalogHasClearFullTitlesAndRequirements(t *testing.T) {
	ids := IDs()
	if len(ids) != 4 {
		t.Fatalf("expected 4 profiles, got %d: %v", len(ids), ids)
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
	if !qwen4.Images || qwen4.MinRAMGB != 30 || qwen4.DiskGB != 90 || qwen4.MinInetMbps != 300 || qwen4.MinDiskBWMBs != 0 || len(qwen4.Reasoning) != 1 || qwen4.Reasoning[0] != "xhigh" {
		t.Fatalf("unexpected Qwen4 requirements: %+v", qwen4)
	}
	if !IsQwen4(GSQDFlash2) || IsNemochonk(GSQDFlash2) || IsGlimmer(GSQDFlash2) || IsDSV41(GSQDFlash2) {
		t.Fatalf("unexpected engine helpers for %q", GSQDFlash2)
	}

	mistral, ok := Lookup(Mistral5Nano)
	if !ok {
		t.Fatalf("missing profile %q", Mistral5Nano)
	}
	if mistral.Title != "Mistral 5 Nano Ultra 95B" || mistral.Engine != EngineNemochonk {
		t.Fatalf("unexpected Mistral 5 profile: %+v", mistral)
	}
	if !mistral.Images || mistral.MinRAMGB != 60 || mistral.ContainerMinRAMGiB != 54 || mistral.DiskGB != 100 || mistral.MinInetMbps != 300 || mistral.MinDiskBWMBs != 0 || len(mistral.Reasoning) != 1 || mistral.Reasoning[0] != "max" {
		t.Fatalf("unexpected Mistral 5 requirements: %+v", mistral)
	}
	if !IsNemochonk(Mistral5Nano) || IsQwen4(Mistral5Nano) || IsGlimmer(Mistral5Nano) || IsDSV41(Mistral5Nano) {
		t.Fatalf("unexpected engine helpers for %q", Mistral5Nano)
	}

	muse, ok := Lookup(MuseGlimmer)
	if !ok {
		t.Fatalf("missing profile %q", MuseGlimmer)
	}
	if muse.Title != "Muse Glimmer 1.5 30B Uncensored" || muse.Engine != EngineGlimmer {
		t.Fatalf("unexpected Muse Glimmer profile: %+v", muse)
	}
	if !muse.Images || muse.MinRAMGB != 30 || muse.ContainerMinRAMGiB != 20 || muse.DiskGB != 90 || muse.MinInetMbps != 300 || muse.MinDiskBWMBs != 0 || len(muse.Reasoning) != 1 || muse.Reasoning[0] != "xhigh" {
		t.Fatalf("unexpected Muse Glimmer requirements: %+v", muse)
	}
	if !IsGlimmer(MuseGlimmer) || IsQwen4(MuseGlimmer) || IsNemochonk(MuseGlimmer) || IsDSV41(MuseGlimmer) {
		t.Fatalf("unexpected engine helpers for %q", MuseGlimmer)
	}

	ds, ok := Lookup(DeepSeekV41Flash)
	if !ok {
		t.Fatalf("missing profile %q", DeepSeekV41Flash)
	}
	if ds.Title != "DeepSeek-V4.1-Flash-1214 Uncensored" || ds.Engine != EngineDSV41 {
		t.Fatalf("unexpected DeepSeek profile: %+v", ds)
	}
	if !ds.Images || ds.MinRAMGB != 120 || ds.ContainerMinRAMGiB != 110 || ds.DiskGB != 280 || ds.MinInetMbps != 1000 || ds.MinDiskBWMBs != 1500 || len(ds.Reasoning) != 1 || ds.Reasoning[0] != "max" {
		t.Fatalf("unexpected DeepSeek requirements: %+v", ds)
	}
	if !IsDSV41(DeepSeekV41Flash) || IsQwen4(DeepSeekV41Flash) || IsNemochonk(DeepSeekV41Flash) || IsGlimmer(DeepSeekV41Flash) {
		t.Fatalf("unexpected engine helpers for %q", DeepSeekV41Flash)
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
