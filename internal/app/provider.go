package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// Shared hardware minimums and QuickPod template disk size (per-model RAM/disk floors live in internal/profiles).
const (
	diskGB     = 150
	minThreads = 16 // 8 physical cores: below that the answer slows down
	minInet    = 300
	modelGB    = 28.2
)

var errRentalUnconfirmed = errors.New("результат создания аренды не подтверждён")

var ErrOfferUnavailable = errors.New("предложение уже занято, обновите список")

// Provider supplies cloud operations; the core owns selection, state and SSH.
type Provider interface {
	Name() string
	Offers(context.Context) ([]Offer, error)
	Rent(context.Context, Offer, RentOptions) (string, error)
	Pods(context.Context) ([]Pod, error)
	Pod(context.Context, string) (*Pod, error)
	Destroy(context.Context, string) error
	Credit(context.Context) (float64, error)
	Owns(Pod) bool
	SSHAddress(Pod) (string, error)
}

// SSHKeyRegistrar is implemented by cloud providers that require registering the public SSH key at the account level.
type SSHKeyRegistrar interface {
	HasSSHKey(ctx context.Context, pubKey string) (bool, error)
}

// ModelOfferProvider is optionally implemented by providers whose offer search API supports
// server-side hardware and bandwidth filtering for a specific model profile (e.g. Vast.ai).
type ModelOfferProvider interface {
	OffersForModel(ctx context.Context, model string) ([]Offer, error)
}

// TestEndpointConfigurable is implemented by cloud providers to override their base URL and retry pause in tests.
type TestEndpointConfigurable interface {
	SetTestEndpoints(baseURL string, pause time.Duration)
}

type RentOptions struct {
	Template, PublicKeyB64, Name string
}

// Offer uses MiB for VRAM, GB for RAM and disk, Mbit/s for network, and percent
// for reliability. IDs stay strings across numeric Vast IDs and QuickPod UUIDs.
type Offer struct {
	Model                       string
	ID, Provider                string
	Machine                     int64
	Dph, DownloadUSD            float64
	GPU                         string
	VRAMMiB, MemoryBW           float64
	RAM                         float64
	Threads                     int
	CPU, PCIe, Lanes, Geo       string
	CUDA                        float64
	ComputeCap                  int
	Inet, FreeDisk, Reliability float64
	DiskBW                      float64 // host storage read/write speed in MB/s when reported by provider
	DirectPorts                 int
	Verified                    bool
	GPUs                        int
	Occupied                    bool
}

// forModel scales a provider download cost quote from the default profile's download size to model.
func (o Offer) forModel(model string) Offer {
	o.Model = model
	if p, ok := profiles.Lookup(model); ok {
		o.DownloadUSD *= p.DownloadGB / modelGB
	}
	return o
}

func modelEnvironment(model string) (string, error) {
	if model == "" {
		model = Model
	}
	if _, ok := profiles.Lookup(model); ok {
		return " -e LLMS_MODEL=" + model, nil
	}
	return "", fmt.Errorf("неизвестная модель %q", model)
}

func modelShellExport(model string) string {
	if model == "" {
		model = Model
	}
	return " export LLMS_MODEL=" + model + ";"
}

type RejectReason struct {
	Reason string
	Count  int
}

type OfferList struct {
	Nearest  []NearOffer
	Offers   []Offer
	Rejected int
	Reasons  []RejectReason
}

// Pod is a rented machine as reported by the cloud provider.
type Pod struct {
	UUID      string
	Name      string // instance label or altname
	State     string // container state: running, created, exited, ...
	Intended  string
	StatusMsg string // provider status details (e.g. pulling image, manifest unknown)
	IP        string
	Machine   int64
	Offer     int64
	GPU       string
	VRAMGiB   float64
	RAMGB     float64
	Geo       string
	Dph       float64
	Ports     string // port mappings; sshPort extracts the external port mapped to container port 22
}

// HTTPError is a non-2xx HTTP response returned by a cloud provider API with secret keys redacted.
type HTTPError struct {
	Status int
	Body   string
}

func isHTMLBody(body string) bool {
	s := strings.ToLower(strings.TrimSpace(body))
	return strings.HasPrefix(s, "<!doctype html") || strings.HasPrefix(s, "<html")
}

func (e *HTTPError) Error() string {
	if isHTMLBody(e.Body) {
		if e.Status == http.StatusForbidden {
			return "HTTP 403: доступ заблокирован защитой/WAF (проверьте VPN или сеть)"
		}
		return fmt.Sprintf("HTTP %d: сервер вернул HTML вместо JSON (проверьте VPN или сеть)", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %.300s", e.Status, e.Body)
}

func pauseContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func retryAfter(header string, now time.Time) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
		return max(0, time.Duration(seconds)*time.Second)
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}

// The cloud APIs' numbers and strings are not typed consistently, so str and num read either form.
func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func num(v any) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(str(v)), 64)
	return f
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// shortGPU turns "NVIDIA GeForce RTX 3090" into "RTX 3090".
func shortGPU(name string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(name, "NVIDIA "), "GeForce "))
}

var cudaVerRe = regexp.MustCompile(`\b(\d+(?:\.\d+)?)\b`)

func parseCUDA(v any) float64 {
	s := str(v)
	if m := cudaVerRe.FindStringSubmatch(s); m != nil {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil {
			return f
		}
	}
	return num(v)
}

var leadingNumber = regexp.MustCompile(`\d+(?:\.\d+)?`)

// numPrefix reads "4", "4.0" or "x16" as a number; 0 when there is none.
func numPrefix(s string) float64 {
	f, _ := strconv.ParseFloat(leadingNumber.FindString(s), 64)
	return f
}

var (
	// "E5-2697A v4", "E5-2630v2", "E5-2680 V2", "E5-2670 0", "E7- 4870", "E5-2630 v2 (12) @": the model's letter is
	// any but v, so a version written without a space is still read as one
	xeonE  = regexp.MustCompile(`(?i)\bE([357])-\s?(\d{4})[A-UW-Z]?\s*(?:\(\d+\))?\s*(?:v(\d)|0\b)?`)
	coreI  = regexp.MustCompile(`(?i)\bi[3579]-(\d{3,5})`)
	oldCPU = regexp.MustCompile(`(?i)\b[XLWE][35]\d{3}\b|\bFX(?:\(tm\))?\s?-|Phenom|Opteron|Athlon|Pentium|Celeron|Core(?:\(tm\))?\s*2\b`)
)

// lacksAVX2: the engine's expert kernels need AVX2, which the older CPUs matched below lack. llmd refuses such a machine
// too, but only after it is rented and has pulled the image (~5 min), so it is checked here.
func lacksAVX2(cpu string) bool {
	if m := xeonE.FindStringSubmatch(cpu); m != nil {
		gen, _ := strconv.Atoi(m[3])
		return gen < 3 // no suffix (or " 0") is the first generation
	}
	if m := coreI.FindStringSubmatch(cpu); m != nil {
		model := m[1]
		return len(model) == 3 || len(model) == 4 && (model[0] == '2' || model[0] == '3' || strings.HasPrefix(model, "48") || strings.HasPrefix(model, "49"))
	}
	return oldCPU.MatchString(cpu)
}

var sshMapping = []*regexp.Regexp{
	regexp.MustCompile(`(\d+)\s*->\s*22(?:/tcp)?\b`),                               // Docker's "0.0.0.0:40022->22/tcp"
	regexp.MustCompile(`\b22\s*->\s*<a[^>]*>[^<]*?:(\d+)\s*<`),                     // QuickPod's `22 -> <a href=...>1.2.3.4:40022</a>`
	regexp.MustCompile(`"22(?:/tcp)?"\s*:\s*\[\s*\{[^}]*"HostPort"\s*:\s*"(\d+)"`), // Docker's {"22/tcp":[{"HostPort":"40022"}]}
	regexp.MustCompile(`"22(?:/tcp)?"\s*:\s*"?(\d+)"?`),                            // {"22": 40022}
	regexp.MustCompile(`\b22(?:/tcp)?\s*(?:=>|:)\s*(\d+)\b`),                       // "22:40022"
}

// sshPort is the external port mapped to the container's own sshd, 0 while the cloud has not published it.
func (p Pod) sshPort() int {
	for _, re := range sshMapping {
		if m := re.FindStringSubmatch(p.Ports); m != nil {
			if port, _ := strconv.Atoi(m[1]); port > 0 && port != 22 {
				return port
			}
		}
	}
	return 0
}

func (p Pod) running() bool { return p.State == "running" && p.IP != "" }

// stopped: clouds stop (do not delete) pods when credit runs out; the disk is still billed.
func (p Pod) stopped() bool {
	return p.Intended == "stopped" || p.State == "exited" || p.State == "stopped" || p.State == "dead"
}

var fatalStatusPatterns = []struct{ marker, prefix, explanation string }{
	{"failed to inject cdi devices", "битый хост облака", "на узле сломан GPU/CDI (драйвер NVIDIA на стороне хоста)"},
	{"unresolvable cdi devices", "битый хост облака", "на узле сломан GPU/CDI (драйвер NVIDIA на стороне хоста)"},
	{"nvidia-container-cli", "битый хост облака", "на узле сломан nvidia-container-runtime"},
	{"manifest unknown", "ошибка образа контейнера", "реестр не нашёл указанный тег или версию образа"},
	{"not found: manifest", "ошибка образа контейнера", "реестр не нашёл манифест образа"},
	{"pull access denied", "ошибка образа контейнера", "реестр отказал в доступе к образу"},
	{"no such image", "ошибка образа контейнера", "облако не нашло образ"},
	{"image not found", "ошибка образа контейнера", "облако не нашло образ"},
	{"invalid reference", "ошибка образа контейнера", "неверно задан адрес образа"},
	{"failed to pull", "ошибка образа контейнера", "облаку не удалось скачать образ"},
	{"error response from daemon", "ошибка запуска контейнера на хосте", "служба контейнеров хоста вернула ошибку"},
}

// fatalBootError reports a non-recoverable container start/pull error reported by the cloud API.
func (p Pod) fatalBootError() string {
	msg := strings.TrimSpace(p.StatusMsg)
	low := strings.ToLower(msg)
	for _, pat := range fatalStatusPatterns {
		if strings.Contains(low, pat.marker) {
			return pat.prefix + ": " + pat.explanation + ". Ответ облака: " + strings.Join(strings.Fields(msg), " ")
		}
	}
	if p.stopped() {
		if msg != "" {
			return "облако остановило контейнер: " + msg
		}
		return fmt.Sprintf("облако остановило контейнер (state=%s, intended=%s)", cmp.Or(p.State, "н/д"), cmp.Or(p.Intended, "н/д"))
	}
	return ""
}
