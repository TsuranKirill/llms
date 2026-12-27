// Package profiles lists the models available in the Web UI, CLI and cloud image.
package profiles

// EngineKind selects which Strata backend binary and config layout llmd starts.
type EngineKind string

const (
	EngineQwen4     EngineKind = "qwen4"
	EngineNemochonk EngineKind = "nemochonk"
	EngineGlimmer   EngineKind = "glimmer"
	EngineDSV41     EngineKind = "dsv41"
)

const (
	GSQDFlash2       = "qwen4-gsq-rco-iq3xxs-uncensored"
	Mistral5Nano     = "mistral5-nano-95b-ultra"
	MuseGlimmer      = "muse-glimmer-1.5-30b-uncensored"
	DeepSeekV41Flash = "deepseek-v4.1-flash-1214-uncensored"
	Default          = GSQDFlash2
)

type Profile struct {
	ID                 string
	Engine             EngineKind
	Manifest           string
	DownloadGB         float64
	MinRAMGB           float64 // minimum host RAM in offer filter (GB on Vast / GiB on QuickPod)
	ContainerMinRAMGiB float64 // minimum container cgroup RAM checked by llmd inside the pod
	DiskGB             int     // container root disk size requested on Vast and required in offer filter
	MinInetMbps        float64 // minimum host download speed in offer filter (Mbit/s)
	MinDiskBWMBs       float64 // optional minimum host disk read/write bandwidth (MB/s, enforced on Vast)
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
		MinInetMbps:        300,
		Images:             true,
		Reasoning:          []string{"xhigh"},
		Title:              "Qwen4 35B-A3B Uncensored",
		Description:        "Qwen4 35B-A3B · GSQ-RCO IQ3_XXS · DFlash 2 + Vision CPU + uncensored",
	},
	{
		ID:                 Mistral5Nano,
		Engine:             EngineNemochonk,
		Manifest:           "mistral5-nano-ultra.json",
		DownloadGB:         53.6, // CHiPS-Abliterated Ultra.strata 50.70 + DMTP5.strata 1.08 + Vision.strata 1.74 + tokenizer 0.06
		MinRAMGB:           60,
		ContainerMinRAMGiB: 54,
		DiskGB:             100,
		MinInetMbps:        300,
		Images:             true,
		Reasoning:          []string{"max"},
		Title:              "Mistral 5 Nano Ultra 95B",
		Description:        "Mistral 5 Nano 95B-A7B · CHiPS-Abliterated Ultra.strata (4.26 bpw) · DMTP-5 + 256K KV + Vision CPU + uncensored",
	},
	{
		ID:                 MuseGlimmer,
		Engine:             EngineGlimmer,
		Manifest:           "muse-glimmer-1.5-30b.json",
		DownloadGB:         20.7, // AtomicChat Q4_K_M 16.94 + DFlash-2 Q4_K 1.65 + mmproj Q8_0 2.06
		MinRAMGB:           30,
		ContainerMinRAMGiB: 20,
		DiskGB:             90,
		MinInetMbps:        300,
		Images:             true,
		Reasoning:          []string{"xhigh"},
		Title:              "Muse Glimmer 1.5 30B Uncensored",
		Description:        "Muse Glimmer 1.5 30B · AtomicChat Q4_K_M · DFlash 2 + 256K Q8_0 KV + Vision CPU + uncensored",
	},
	{
		ID:                 DeepSeekV41Flash,
		Engine:             EngineDSV41,
		Manifest:           "deepseek-v4.1-flash-1214.json",
		DownloadGB:         240.5, // AtomicChat IQ1_M 7 shards (231.47 incl. IQ4_NL Engram) + DSpark-3 MXFP4 (8.51) + mmproj Q8_0 (0.52)
		MinRAMGB:           120,
		ContainerMinRAMGiB: 110,
		DiskGB:             280,
		MinInetMbps:        1000,
		MinDiskBWMBs:       1500,
		Images:             true,
		Reasoning:          []string{"max"},
		Title:              "DeepSeek-V4.1-Flash-1214 Uncensored",
		Description:        "DeepSeek-V4.1-Flash-1214 763B · AtomicChat GSQ-RCO IQ1_M (1.75 bpw) · DSpark-3 + 256K FP4 KV + Vision CPU + uncensored",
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

func IsDSV41(id string) bool {
	p, ok := Lookup(id)
	return ok && p.Engine == EngineDSV41
}
