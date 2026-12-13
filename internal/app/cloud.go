package app

import "net/http"

type Cloud string

const (
	CloudVast     Cloud = "vast"
	CloudQuickPod Cloud = "quickpod"
)

// CloudSpec describes a cloud profile's metadata, default ports, display units, and provider factory.
// Adding a new cloud requires only registering its CloudSpec and Provider implementation.
type CloudSpec struct {
	Cloud              Cloud
	DisplayName        string
	DefaultLocalPort   int
	DefaultGrafanaPort int
	NeedsTemplate      bool
	AllowPublicOffers  bool
	RAMUnit            string
	DownloadNote       string
	NewProvider        func(key func() string, debug func(string, ...any)) (Provider, *http.Client)
}

var cloudSpecs = map[Cloud]CloudSpec{
	CloudVast: {
		Cloud:              CloudVast,
		DisplayName:        "Vast",
		DefaultLocalPort:   8080,
		DefaultGrafanaPort: 3001,
		NeedsTemplate:      false,
		AllowPublicOffers:  false,
		RAMUnit:            "ГБ",
		DownloadNote:       "",
		NewProvider: func(key func() string, debug func(string, ...any)) (Provider, *http.Client) {
			p := newVast(key, debug)
			return p, p.HTTP
		},
	},
	CloudQuickPod: {
		Cloud:              CloudQuickPod,
		DisplayName:        "QuickPod",
		DefaultLocalPort:   8081,
		DefaultGrafanaPort: 3002,
		NeedsTemplate:      true,
		AllowPublicOffers:  true,
		RAMUnit:            "ГиБ",
		DownloadNote:       " (по документации)",
		NewProvider: func(key func() string, debug func(string, ...any)) (Provider, *http.Client) {
			p := newQuickPod(key, debug)
			return p, p.HTTP
		},
	},
}

// AllClouds returns all registered cloud profiles in canonical order.
func AllClouds() []Cloud {
	return []Cloud{CloudVast, CloudQuickPod}
}

func (c Cloud) Spec() CloudSpec {
	if s, ok := cloudSpecs[c]; ok {
		return s
	}
	return cloudSpecs[CloudQuickPod]
}

func (c Cloud) Name() string            { return c.Spec().DisplayName }
func (c Cloud) Title() string           { return "LLMS · " + c.Name() }
func (c Cloud) KeyName() string         { return string(c) + "_api_key" }
func (c Cloud) RunName() string         { return "LLMS-" + string(c) }
func (c Cloud) RAMUnit() string         { return c.Spec().RAMUnit }
func (c Cloud) DownloadNote() string    { return c.Spec().DownloadNote }
func (c Cloud) NeedsTemplate() bool     { return c.Spec().NeedsTemplate }
func (c Cloud) AllowPublicOffers() bool { return c.Spec().AllowPublicOffers }
func (c *Core) Cloud() Cloud            { return c.cloud }

func defaultConfigFor(cloud Cloud) Config {
	spec := cloud.Spec()
	return Config{
		LocalPort:   spec.DefaultLocalPort,
		GrafanaPort: spec.DefaultGrafanaPort,
		Autostart:   true,
		LogDays:     30,
		Debug:       true,
	}
}

// New retains a convenient default for QuickPod; executables choose their profile explicitly.
func New(dir string) *Core { return NewCloud(dir, CloudQuickPod) }

func NewCloud(dir string, cloud Cloud) *Core {
	spec, ok := cloudSpecs[cloud]
	if !ok {
		panic("unknown cloud")
	}
	c := newCore(dir, cloud)
	key := func() string { return c.Config().Key }
	c.p, c.http = spec.NewProvider(key, c.debugf)
	return c
}
