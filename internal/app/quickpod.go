package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// QuickPod is the api.quickpod.org client implementing Provider.
type QuickPod struct {
	Key   func() string
	Base  string
	HTTP  *http.Client
	Pause time.Duration
	Debug func(format string, a ...any)
	Sleep func(context.Context, time.Duration) error
}

func newQuickPod(key func() string, debug func(string, ...any)) *QuickPod {
	return &QuickPod{
		Key:   key,
		Base:  "https://api.quickpod.org",
		HTTP:  &http.Client{Timeout: 40 * time.Second},
		Pause: 3 * time.Second,
		Debug: debug,
		Sleep: pauseContext,
	}
}

func (q *QuickPod) SetTestEndpoints(baseURL string, pause time.Duration) {
	if baseURL != "" {
		q.Base = baseURL
	}
	if pause > 0 {
		q.Pause = pause
	}
}

// call retries a GET on network errors, 5xx and 429 (4 attempts); any other answer is final. A POST is never repeated:
// a createpod whose answer was lost may still have created the machine, and a second one would run unseen.
func (q *QuickPod) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	sleepFn := q.Sleep
	if sleepFn == nil {
		sleepFn = pauseContext
	}
	var last error
	for try := 1; ; try++ {
		started := time.Now()
		status, text, err := q.once(ctx, method, path, body)
		switch {
		case err != nil:
			if q.HTTP != nil {
				q.HTTP.CloseIdleConnections()
			}
			last = err
			q.Debug("quickpod %s %s ошибка: %v", method, path, err)
		case status/100 == 2:
			q.Debug("quickpod %s %s -> %d за %d мс, попытка %d", method, path, status, time.Since(started).Milliseconds(), try)
			if out == nil || len(bytes.TrimSpace(text)) == 0 {
				return nil
			}
			return json.Unmarshal(text, out)
		default:
			if q.HTTP != nil && (status == http.StatusForbidden || status >= 500) {
				q.HTTP.CloseIdleConnections()
			}
			message := string(text)
			if key := q.Key(); key != "" {
				message = strings.ReplaceAll(message, key, "[скрыто]")
			}
			last = &HTTPError{status, message}
			q.Debug("quickpod %s %s -> %d", method, path, status)
			// A long-lived keep-alive socket opened before a VPN comes up keeps hitting a geo/WAF 403 HTML page;
			// dropping idle connections and retrying an idempotent GET once switches onto the active route.
			if status == http.StatusForbidden && isHTMLBody(message) && method == http.MethodGet && try == 1 {
				continue
			}
			if status < 500 && status != http.StatusTooManyRequests {
				return last
			}
		}
		if try == 4 || method != http.MethodGet {
			return last
		}
		if err := sleepFn(ctx, q.Pause*time.Duration(try)); err != nil {
			return err
		}
	}
}

func (q *QuickPod) once(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, q.Base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "LLMS/4.0.0")
	if key := q.Key(); key != "" {
		req.Header.Set("X-API-Key", key)
		req.Header.Set("Authorization", "ApiKey "+key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := q.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	return resp.StatusCode, text, err
}

func (q *QuickPod) Name() string    { return "QuickPod" }
func (q *QuickPod) Owns(p Pod) bool { return p.ours() }

func (q *QuickPod) SSHAddress(p Pod) (string, error) {
	port := p.sshPort()
	if p.IP == "" || port < 1 || port > 65535 {
		return "", fmt.Errorf("прямой SSH ещё не доступен")
	}
	return net.JoinHostPort(p.IP, strconv.Itoa(port)), nil
}

// ours: the machines of this program carry Label, or Label and the nonce of the Up that rented them.
func (p Pod) ours() bool { return p.Name == Label || strings.HasPrefix(p.Name, Label+"-") }

var ipInMapping = regexp.MustCompile(`\b(\d{1,3}(?:\.\d{1,3}){3}):\d+`)

func podFrom(m map[string]any) Pod {
	machine, offer := object(m["_machines"]), object(m["_offers"])
	ports := str(m["Ports"]) // Docker's "0.0.0.0:57450->22/tcp" first: port_mappings is HTML with the host's IP in it
	if p := str(m["port_mappings"]); p != "" {
		ports += " " + p
	}
	// the gpu_pods of the real API have no pod_uuid: the container's name is it ("Names", Docker may prefix a "/")
	names := m["Names"]
	if list, ok := names.([]any); ok && len(list) > 0 {
		names = list[0]
	}
	ip := cmp.Or(str(m["public_ipaddr"]), str(m["public_ipaddress"]), str(machine["public_ipaddr"]))
	if ip == "" {
		if found := ipInMapping.FindStringSubmatch(str(m["port_mappings"])); found != nil {
			ip = found[1]
		}
	}
	return Pod{
		UUID:      cmp.Or(str(m["pod_uuid"]), strings.TrimPrefix(str(names), "/")),
		Name:      str(m["altname"]),
		State:     strings.ToLower(str(m["State"])),
		Intended:  strings.ToLower(str(m["intended_state"])),
		StatusMsg: strings.TrimSpace(cmp.Or(str(m["Status"]), str(m["status_msg"]), str(m["status_message"]))),
		IP:        ip,
		Machine:   int64(num(m["machines_id"])),
		Offer:     int64(num(m["offers_id"])),
		GPU:       shortGPU(str(offer["gpu_type"])),
		VRAMGiB:   num(offer["gpu_vram"]) / 1024,
		RAMGB:     num(cmp.Or(str(offer["memory"]), str(machine["memory"]))),
		Geo:       str(machine["geolocation"]),
		Dph:       num(m["hourly_cost"]),
		Ports:     ports,
	}
}

// Offers lists the GPU machines QuickPod has free (the public API: no key needed).
func (q *QuickPod) Offers(ctx context.Context) ([]Offer, error) {
	var raw []map[string]any
	if err := q.call(ctx, http.MethodGet, "/rentable", nil, &raw); err != nil {
		return nil, err
	}
	offers := make([]Offer, 0, len(raw))
	for _, m := range raw {
		machine := object(m["_machines"])
		occupied, _ := m["occupied"].(bool)
		verification := str(machine["verification"])
		verified := strings.EqualFold(verification, "true") || strings.EqualFold(verification, "verified")
		offers = append(offers, Offer{
			ID:          str(m["id"]),
			Provider:    "quickpod",
			VRAMMiB:     num(m["gpu_vram"]),
			CUDA:        parseCUDA(machine["max_cuda"]),
			DownloadUSD: modelGB * 0.004,
			DirectPorts: offerPorts(m, machine),
			Machine:     int64(num(m["machines_id"])),
			Dph:         num(m["hourly_cost"]),
			GPU:         shortGPU(str(m["gpu_type"])),
			RAM:         num(m["memory"]),
			Threads:     int(num(m["cpus"])),
			CPU:         strings.TrimSpace(str(machine["cpu_name"])),
			PCIe:        str(m["gpu_pcie"]),
			Lanes:       str(m["gpu_lanes"]),
			Geo:         str(machine["geolocation"]),
			Inet:        num(machine["inet_down"]),
			FreeDisk:    offerDisk(m, machine),
			Reliability: num(machine["reliability"]),
			Verified:    verified,
			GPUs:        int(num(m["num_gpus"])),
			Occupied:    occupied,
		})
	}
	return offers, nil
}

// Pods lists the account's GPU pods that still exist.
func (q *QuickPod) Pods(ctx context.Context) ([]Pod, error) {
	var raw []map[string]any
	if err := q.call(ctx, http.MethodGet, "/update/api/gpu_pods", nil, &raw); err != nil {
		return nil, err
	}
	var pods []Pod
	for _, m := range raw {
		if destroyed, _ := m["destroyed"].(bool); !destroyed {
			pods = append(pods, podFrom(m))
		}
	}
	return pods, nil
}

// Pod returns nil when QuickPod no longer lists the machine.
func (q *QuickPod) Pod(ctx context.Context, uuid string) (*Pod, error) {
	all, err := q.Pods(ctx)
	for i := range all {
		if all[i].UUID == uuid {
			return &all[i], err
		}
	}
	return nil, err
}

// Credit is the account balance in dollars; QuickPod stops every pod when it runs out.
func (q *QuickPod) Credit(ctx context.Context) (float64, error) {
	var u map[string]any
	err := q.call(ctx, http.MethodGet, "/update/api/me", nil, &u)
	if err != nil {
		return 0, err
	}
	value, ok := u["credit"]
	credit, parseErr := strconv.ParseFloat(strings.TrimSpace(str(value)), 64)
	if !ok || parseErr != nil || !validNumber(credit) || credit < 0 {
		return 0, fmt.Errorf("QuickPod не вернул корректный баланс")
	}
	return credit, nil
}

// Rent creates a pod from the account's template with the altname `name` and returns its UUID. The request is sent
// once: when it fails or its answer has no UUID, the pod may exist all the same, so it is looked up by name - otherwise
// it would run and be billed unseen.
func (q *QuickPod) Rent(ctx context.Context, offer Offer, options RentOptions) (string, error) {
	env, err := modelEnvironment(offer.Model)
	if err != nil {
		return "", err
	}
	id, parseErr := strconv.ParseInt(offer.ID, 10, 64)
	if parseErr != nil || id <= 0 {
		return "", fmt.Errorf("неверный ID предложения")
	}
	template, pubKeyB64, name := options.Template, options.PublicKeyB64, options.Name
	reqDisk := max(diskGB, profiles.Requirements(offer.Model).DiskGB)
	body := map[string]any{
		"offers_id":      id,
		"template_uuid":  template,
		"disk_size":      strconv.Itoa(reqDisk),
		"altname":        name,
		"docker_options": "-p 22:22 -e PUBKEY_B64=" + pubKeyB64 + env,
	}
	var r map[string]any
	err = q.call(ctx, http.MethodPost, "/update/api/createpod", body, &r)
	if uuid := cmp.Or(str(r["pod_uuid"]), str(object(r["data"])["pod_uuid"])); err == nil && uuid != "" {
		return uuid, nil
	}
	var response *HTTPError
	if errors.As(err, &response) && (response.Status == 406 || response.Status == 409) {
		return "", fmt.Errorf("%w: %w", ErrOfferUnavailable, err)
	}
	sleepFn := q.Sleep
	if sleepFn == nil {
		sleepFn = pauseContext
	}
	look, cancel := context.WithTimeout(context.Background(), 40*time.Second) // also when ctx was cancelled by Down
	defer cancel()
	for try := 0; try < 3; try++ {
		if pods, lerr := q.Pods(look); lerr == nil {
			for _, p := range pods {
				if p.Name == name && p.UUID != "" {
					return p.UUID, nil
				}
			}
		}
		if try < 2 {
			if err := sleepFn(look, q.Pause); err != nil {
				break
			}
		}
	}
	if err != nil {
		if errors.As(err, &response) && response.Status >= 400 && response.Status < 500 && response.Status != 408 {
			return "", err
		}
		return "", fmt.Errorf("%w: %w", errRentalUnconfirmed, err)
	}
	return "", fmt.Errorf("%w: QuickPod не вернул pod_uuid, машины %s в списке нет; повторная аренда не выполнялась", errRentalUnconfirmed, name)
}

func (q *QuickPod) Destroy(ctx context.Context, uuid string) error {
	return q.call(ctx, http.MethodGet, "/update/api/destroypod?pod_uuid="+url.QueryEscape(uuid), nil, nil)
}

func offerPorts(m, machine map[string]any) int {
	if open, ok := machine["port_open"].(bool); ok && !open {
		return 0
	}
	if s := strings.ToLower(strings.TrimSpace(str(machine["port_open"]))); s == "false" || s == "0" {
		return 0
	}
	if n := int(num(m["ports_count"])); n > 0 {
		return n
	}
	if end, start := int(num(m["open_port_end"])), int(num(m["open_port_start"])); start > 0 && end > start {
		return end - start
	}
	return int(num(machine["direct_port_count"]))
}

func offerDisk(m, machine map[string]any) float64 {
	available := num(machine["avail_disk_space"])
	if limit := num(m["max_disk_size"]); limit > 0 && (available <= 0 || limit < available) {
		available = limit
	}
	return available
}

var (
	_ Provider                 = (*QuickPod)(nil)
	_ TestEndpointConfigurable = (*QuickPod)(nil)
)
