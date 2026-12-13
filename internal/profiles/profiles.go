// Package profiles lists the models available in the rental dialog, CLI and cloud image.
package profiles

const (
	Default    = "sc117-abliterated-iq3_xxs"
	GSQDFlash2 = "qwen4-gsq-rco-iq3xxs-uncensored"
)

type Profile struct {
	ID         string
	Manifest   string
	DownloadGB float64
	Images     bool
	Reasoning  []string
	Title      string
}

// catalog holds the supported profiles shown in the GUI selection dialog, CLI and ZCode.
var catalog = [...]Profile{
	{GSQDFlash2, "qwen4-gsq-dflash2.json", 28.2, true, []string{"high", "low", "xhigh", "none"}, "Qwen GSQ"},
	{Default, "model.json", 78, false, []string{"medium", "low", "high", "none"}, "SC117"},
}

func Lookup(id string) (Profile, bool) {
	for _, p := range catalog {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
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
