// Package profiles lists the models available in the Web UI, CLI and cloud image.
package profiles

// EngineKind selects which Strata backend binary and config layout llmd starts.
type EngineKind string

const (
	EngineQwen4     EngineKind = "qwen4"
	EngineNemochonk EngineKind = "nemochonk"
	EngineGlimmer   EngineKind = "glimmer"
)

const (
	GSQDFlash2   = "qwen4-gsq-rco-iq3xxs-uncensored"
	Mistral5Nano = "mistral5-nano-95b-ultra"
	MuseGlimmer  = "muse-glimmer-1.5-30b-uncensored"
	Default      = GSQDFlash2
)

type Profile struct {
	ID                 string
	Engine             EngineKind
	Manifest           string
	DownloadGB         float64
	MinRAMGB           float64 // minimum host RAM in offer filter (GB on Vast / GiB on QuickPod)
	ContainerMinRAMGiB float64 // minimum container cgroup RAM checked by llmd inside the pod
	DiskGB             int     // container root disk size requested on Vast and required in offer filter
	Images             bool
	Reasoning          []string
	Title              string
	Description        string
}

// catalog holds the supported profiles shown in the Web UI, CLI and ZCode.
var catalog = [...]Profile{
	{
		ID:                 GSQDFlash2,
		Engine:             EngineQwen4,
		Manifest:           "qwen4-gsq-dflash2.json",
		DownloadGB:         28.2,
		MinRAMGB:           30,
		ContainerMinRAMGiB: 28,
		DiskGB:             90,
		Images:             true,
		Reasoning:          []string{"xhigh"},
		Title:              "Qwen4 35B-A3B Uncensored",
		Description:        "Qwen4 35B-A3B · GSQ-RCO IQ3_XXS · DFlash 2 + Vision CPU + uncensored",
	},
	{
		ID:                 Mistral5Nano,
		Engine:             EngineNemochonk,
		Manifest:           "mistral5-nano-ultra.json",
		DownloadGB:         52.5, // Derisked Ultra.strata 50.70 + Vision.strata 1.74 + tokenizer 0.06
		MinRAMGB:           60,
		ContainerMinRAMGiB: 54,
		DiskGB:             100,
		Images:             true,
		Reasoning:          []string{"max"},
		Title:              "Mistral 5 Nano Ultra 95B",
		Description:        "Mistral 5 Nano 95B-A7B · Derisked Ultra.strata (4.26 bpw) · 256K KV 0.8 ГБ + Vision CPU + uncensored",
	},
	{
		ID:                 MuseGlimmer,
		Engine:             EngineGlimmer,
		Manifest:           "muse-glimmer-1.5-30b.json",
		DownloadGB:         20.7, // AtomicChat Q4_K_M 16.94 + DFlash-2 Q4_K 1.65 + mmproj Q8_0 2.06
		MinRAMGB:           30,
		ContainerMinRAMGiB: 20,
		DiskGB:             90,
		Images:             true,
		Reasoning:          []string{"xhigh"},
		Title:              "Muse Glimmer 1.5 30B Uncensored",
		Description:        "Muse Glimmer 1.5 30B · AtomicChat Q4_K_M · DFlash 2 + 256K Q8_0 KV + Vision CPU + uncensored",
	},
}

func Lookup(id string) (Profile, bool) {
	for _, p := range catalog {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// Requirements returns the hardware profile for id, falling back to Default when id is empty or unknown.
func Requirements(id string) Profile {
	if p, ok := Lookup(id); ok {
		return p
	}
	p, _ := Lookup(Default)
	return p
}

// MinOfferRAMGB returns the lowest host RAM floor across all supported models.
func MinOfferRAMGB() float64 {
	minRAM := catalog[0].MinRAMGB
	for _, p := range catalog[1:] {
		if p.MinRAMGB < minRAM {
			minRAM = p.MinRAMGB
		}
	}
	return minRAM
}

// MinOfferDiskGB returns the lowest disk floor across all supported models.
func MinOfferDiskGB() int {
	minDisk := catalog[0].DiskGB
	for _, p := range catalog[1:] {
		if p.DiskGB < minDisk {
			minDisk = p.DiskGB
		}
	}
	return minDisk
}

// IDs returns the supported profile IDs in UI display order.
func IDs() []string {
	ids := make([]string, 0, len(catalog))
	for _, p := range catalog {
		ids = append(ids, p.ID)
	}
	return ids
}

func IsQwen4(id string) bool {
	p, ok := Lookup(id)
	return ok && p.Engine == EngineQwen4
}

func IsNemochonk(id string) bool {
	p, ok := Lookup(id)
	return ok && p.Engine == EngineNemochonk
}

func IsGlimmer(id string) bool {
	p, ok := Lookup(id)
	return ok && p.Engine == EngineGlimmer
}
