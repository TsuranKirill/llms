// Package profiles lists the models available in the Web UI, CLI and cloud image.
package profiles

const (
	Default    = "sc117-abliterated-iq3_xxs"
	GSQDFlash2 = "qwen4-gsq-rco-iq3xxs-uncensored"
)

type Profile struct {
	ID                 string
	Manifest           string
	DownloadGB         float64
	MinRAMGB           float64 // minimum host RAM in offer filter (GB on Vast / GiB on QuickPod)
	ContainerMinRAMGiB float64 // minimum container cgroup RAM checked by llmd inside the pod
	DiskGB             int     // container root disk size requested on Vast and required in offer filter
	Images             bool
	Reasoning          []string
	Title              string
}

// catalog holds the supported profiles shown in the Web UI, CLI and ZCode.
var catalog = [...]Profile{
	{
		ID:                 GSQDFlash2,
		Manifest:           "qwen4-gsq-dflash2.json",
		DownloadGB:         28.2,
		MinRAMGB:           30,
		ContainerMinRAMGiB: 28,
		DiskGB:             90,
		Images:             true,
		Reasoning:          []string{"high", "low", "xhigh", "none"},
		Title:              "Qwen4 35B-A3B Uncensored",
	},
	{
		ID:                 Default,
		Manifest:           "model.json",
		DownloadGB:         78,
		MinRAMGB:           62,
		ContainerMinRAMGiB: 58,
		DiskGB:             150,
		Images:             false,
		Reasoning:          []string{"medium", "low", "high", "none"},
		Title:              "Qwen3.8-Flash-Next 125B (SC117 Abliterated)",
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
	_, known := Lookup(id)
	return known && id != Default
}
