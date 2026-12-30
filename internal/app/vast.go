package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/TsuranKirill/llms/internal/profiles"
)

const VastLabel = "llms-vast"

// Vast is the console.vast.ai/api client implementing Provider.
type Vast struct {
	Key   func() string
	Base  string
	HTTP  *http.Client
	Pause time.Duration
	Debug func(string, ...any)
	Sleep func(context.Context, time.Duration) error
}

func newVast(key func() string, debug func(string, ...any)) *Vast {
	return &Vast{
		Key:   key,
		Base:  "https://console.vast.ai/api",
		HTTP:  &http.Client{Timeout: 40 * time.Second},
		Pause: 3 * time.Second,
		Debug: debug,
		Sleep: pauseContext,
	}
}

func (v *Vast) SetTestEndpoints(baseURL string, pause time.Duration) {
	if baseURL != "" {
		v.Base = baseURL
	}
	if pause > 0 {
		v.Pause = pause
	}
}

func (v *Vast) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		body, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	// PUT creates a paid instance. It is never repeated, including 429 and a lost response.
	canRetry := method != http.MethodPut
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, v.Base+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+v.Key())
		req.Header.Set("User-Agent", "LLMS/4.0.0")
		req.Header.Set("Accept", "application/json")
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := v.HTTP.Do(req)
		status := 0
		var raw []byte
		wait := v.Pause * time.Duration(attempt)
		if err == nil {
			status = resp.StatusCode
			raw, err = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
			resp.Body.Close()
			if status == http.StatusTooManyRequests {
				wait = max(10*time.Second, retryAfter(resp.Header.Get("Retry-After"), time.Now()))
			}
			if err == nil && status/100 == 2 {
				v.Debug("vast %s %s -> %d", method, path, status)
				if out == nil {
					return nil
				}
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				return decoder.Decode(out)
			}
			if err == nil {
				text := string(raw)
				if key := v.Key(); key != "" {
					text = strings.ReplaceAll(text, key, "[скрыто]")
				}
				err = &HTTPError{status, text}
			}
		}
		if v.HTTP != nil && (err != nil || status == http.StatusForbidden || status >= 500) {
			v.HTTP.CloseIdleConnections()
		}
		v.Debug("vast %s %s -> %d", method, path, status)
		if status == http.StatusForbidden && method == http.MethodGet && attempt == 1 {
			var he *HTTPError
			if errors.As(err, &he) && isHTMLBody(he.Body) {
				continue
			}
		}
		if !canRetry || attempt >= 4 || status > 0 && status < 500 && status != 429 {
			return err
		}
		if err := v.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

func (v *Vast) Name() string { return "Vast" }
func (v *Vast) Owns(p Pod) bool {
	return p.Name == VastLabel || strings.HasPrefix(p.Name, VastLabel+"-")
}

func (v *Vast) SSHAddress(p Pod) (string, error) {
	port := p.sshPort()
	if p.IP == "" || port < 1 || port > 65535 {
		return "", errors.New("прямой SSH ещё не доступен")
	}
	return net.JoinHostPort(p.IP, strconv.Itoa(port)), nil
}

func (v *Vast) Offers(ctx context.Context) ([]Offer, error) {
	return v.OffersForModel(ctx, "")
}

func (v *Vast) OffersForModel(ctx context.Context, model string) ([]Offer, error) {
	gte := func(n any) map[string]any { return map[string]any{"gte": n} }
	eq := func(n any) map[string]any { return map[string]any{"eq": n} }
	minDisk := profiles.MinOfferDiskGB()
	minRAMMB := int(profiles.MinOfferRAMGB() * 1000)
	inetFloor := minInet
	diskBWFloor := 0.0
	if model != "" {
		req := profiles.Requirements(model)
		minDisk = req.DiskGB
		minRAMMB = int(req.MinRAMGB * 1000)
		if int(req.MinInetMbps) > inetFloor {
			inetFloor = int(req.MinInetMbps)
		}
		diskBWFloor = req.MinDiskBWMBs
	}
	query := map[string]any{
		"type": "on-demand", "limit": 500, "allocated_storage": minDisk, "order": [][]string{{"dph_total", "asc"}},
		"num_gpus": eq(1), "rentable": eq(true), "rented": eq(false), "disk_space": gte(minDisk),
		"gpu_ram": gte(24*1024 - 64), "cpu_ram": gte(minRAMMB), "cpu_cores_effective": gte(16), "cuda_max_good": gte(13),
		"compute_cap": map[string]any{"in": []int{860, 870, 890, 1200}}, "inet_down": gte(inetFloor), "reliability": gte(.90), "direct_port_count": gte(1),
	}
	if diskBWFloor > 0 {
		query["disk_bw"] = gte(diskBWFloor)
	}
	var r struct {
		Offers []map[string]any `json:"offers"`
	}
	if err := v.call(ctx, http.MethodPost, "/v0/bundles/", query, &r); err != nil {
		return nil, err
	}
	if r.Offers == nil {
		return nil, errors.New("Vast не вернул список предложений")
	}
	var offers []Offer
	for _, m := range r.Offers {
		o := Offer{
			ID:          str(m["id"]),
			Provider:    "vast",
			Machine:     int64(num(m["machine_id"])),
			Dph:         num(m["dph_total"]),
			GPU:         shortGPU(str(m["gpu_name"])),
			VRAMMiB:     num(m["gpu_ram"]),
			MemoryBW:    num(m["gpu_mem_bw"]),
			RAM:         num(m["cpu_ram"]) / 1000,
			Threads:     int(num(m["cpu_cores_effective"])),
			CPU:         strings.TrimSpace(str(m["cpu_name"])),
			CUDA:        num(m["cuda_max_good"]),
			ComputeCap:  int(num(m["compute_cap"])),
			PCIe:        str(m["pci_gen"]),
			Lanes:       str(m["gpu_lanes"]),
			Inet:        num(m["inet_down"]),
			Reliability: num(m["reliability"]) * 100,
			FreeDisk:    num(m["disk_space"]),
			DiskBW:      num(m["disk_bw"]),
			DirectPorts: int(num(m["direct_port_count"])),
			Geo:         str(m["geolocation"]),
			GPUs:        int(num(m["num_gpus"])),
			DownloadUSD: num(m["inet_down_cost"]) * modelGB,
		}
		o.Occupied, _ = m["rented"].(bool)
		offers = append(offers, o)
	}
	return offers, nil
}

func (v *Vast) Pods(ctx context.Context) ([]Pod, error) {
	var pods []Pod
	token := ""
	seen := map[string]bool{}
	for {
		path := "/v1/instances/"
		if token != "" {
			path += "?after_token=" + url.QueryEscape(token)
		}
		var r struct {
			Instances []map[string]any `json:"instances"`
			Next      string           `json:"next_token"`
			Success   *bool            `json:"success"`
		}
		if err := v.call(ctx, http.MethodGet, path, nil, &r); err != nil {
			return nil, err
		}
		if r.Instances == nil || r.Success != nil && !*r.Success {
			return nil, errors.New("Vast не подтвердил полный список машин")
		}
		for _, m := range r.Instances {
			pods = append(pods, Pod{
				UUID:      str(m["id"]),
				Name:      str(m["label"]),
				State:     strings.ToLower(str(m["actual_status"])),
				Intended:  strings.ToLower(str(m["intended_status"])),
				StatusMsg: strings.TrimSpace(str(m["status_msg"])),
				IP:        str(m["public_ipaddr"]),
				Machine:   int64(num(m["machine_id"])),
				GPU:       shortGPU(str(m["gpu_name"])),
				VRAMGiB:   num(m["gpu_ram"]) / 1024,
				RAMGB:     num(m["cpu_ram"]) / 1000,
				Geo:       str(m["geolocation"]),
				Dph:       num(m["dph_total"]),
				Ports:     str(m["ports"]),
			})
		}
		if r.Next == "" {
			return pods, nil
		}
		if seen[r.Next] {
			return nil, errors.New("Vast повторил токен страницы: полнота списка не подтверждена")
		}
		seen[r.Next] = true
		token = r.Next
	}
}

func (v *Vast) Pod(ctx context.Context, id string) (*Pod, error) {
	all, err := v.Pods(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		if p.UUID == id {
			return &p, nil
		}
	}
	return nil, nil
}

func (v *Vast) Credit(ctx context.Context) (float64, error) {
	var r map[string]any
	if err := v.call(ctx, http.MethodGet, "/v0/users/current/", nil, &r); err != nil {
		return 0, err
	}
	n, ok := r["credit"]
	credit, parseErr := strconv.ParseFloat(strings.TrimSpace(str(n)), 64)
	if !ok || parseErr != nil || !validNumber(credit) || credit < 0 {
		return 0, errors.New("Vast не вернул корректный баланс")
	}
	return credit, nil
}

// EnsureSSHKey checks that the program's public SSH key is present in the account's Vast.ai keys
// and uploads it via POST /v0/ssh if it is missing.
func (v *Vast) EnsureSSHKey(ctx context.Context, pubKey string) error {
	found, err := v.HasSSHKey(ctx, pubKey)
	if err != nil || found {
		return err
	}
	return v.call(ctx, http.MethodPost, "/v0/ssh", map[string]any{"ssh_key": strings.TrimSpace(pubKey)}, nil)
}

func (v *Vast) HasSSHKey(ctx context.Context, pubKey string) (bool, error) {
	var keys []struct {
		PublicKey string `json:"public_key"`
	}
	if err := v.call(ctx, http.MethodGet, "/v0/ssh", nil, &keys); err != nil {
		return false, err
	}
	clean := strings.TrimSpace(pubKey)
	parts := strings.Fields(clean)
	for _, k := range keys {
		kp := strings.Fields(strings.TrimSpace(k.PublicKey))
		if len(kp) >= 2 && len(parts) >= 2 && kp[0] == parts[0] && kp[1] == parts[1] {
			return true, nil
		}
	}
	return false, nil
}

func (v *Vast) Rent(ctx context.Context, o Offer, opts RentOptions) (string, error) {
	env, err := modelEnvironment(o.Model)
	if err != nil {
		return "", err
	}
	if id, err := strconv.ParseUint(o.ID, 10, 64); err != nil || id == 0 {
		return "", errors.New("неверный ID предложения Vast")
	}
	credit, err := v.Credit(ctx)
	if err != nil {
		return "", fmt.Errorf("проверка баланса Vast: %w", err)
	}
	if credit < o.Dph+o.DownloadUSD {
		return "", errors.New("пополните Vast: баланс меньше стоимости 1 ч и скачивания модели")
	}
	before, err := v.Pods(ctx)
	if err != nil {
		return "", fmt.Errorf("перед арендой не удалось сверить машины Vast: %w", err)
	}
	known := map[string]bool{}
	for _, p := range before {
		known[p.UUID] = true
	}
	pub, err := base64.StdEncoding.DecodeString(opts.PublicKeyB64)
	if err != nil {
		return "", errors.New("публичный SSH-ключ повреждён")
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey(pub); err != nil {
		return "", fmt.Errorf("публичный SSH-ключ повреждён: %w", err)
	}
	if strings.ContainsAny(string(pub), "'\r\n") {
		return "", errors.New("неверный формат публичного SSH-ключа")
	}
	if err := v.EnsureSSHKey(ctx, string(pub)); err != nil {
		v.Debug("vast ensure ssh key: %v", err)
	}
	start := "mkdir -p /root/.ssh && chmod 700 /root/.ssh && echo '" + string(pub) + "' >> /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys; export PUBKEY_B64=" + opts.PublicKeyB64 + ";" + modelShellExport(o.Model) + " pgrep -x llmd >/dev/null || nohup /usr/local/bin/llmd > /var/log/llmd-boot.log 2>&1 &"
	label := VastLabel
	if strings.HasPrefix(opts.Name, VastLabel+"-") {
		label = opts.Name
	}
	body := map[string]any{
		"image":          defaultImage,
		"label":          label,
		"disk":           profiles.Requirements(o.Model).DiskGB,
		"runtype":        "ssh_direc ssh_proxy",
		"env":            "-e PUBKEY_B64=" + opts.PublicKeyB64 + env,
		"target_state":   "running",
		"cancel_unavail": true,
		"onstart":        start,
	}
	var r map[string]any
	err = v.call(ctx, http.MethodPut, "/v0/asks/"+o.ID+"/", body, &r)
	if err == nil && num(r["new_contract"]) > 0 {
		return str(r["new_contract"]), nil
	}
	var response *HTTPError
	if errors.As(err, &response) && response.Status == 400 && strings.Contains(response.Body, "no_such_ask") {
		return "", fmt.Errorf("%w: %w", ErrOfferUnavailable, err)
	}
	if errors.As(err, &response) && response.Status >= 400 && response.Status < 500 && response.Status != 408 {
		return "", err
	}
	look, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	for attempt := 0; attempt < 3; attempt++ {
		all, lerr := v.Pods(look)
		if lerr == nil {
			var found []Pod
			for _, p := range all {
				if p.Name == label && !known[p.UUID] && (p.Machine == o.Machine || p.Machine == 0) {
					found = append(found, p)
				}
			}
			if len(found) == 1 {
				return found[0].UUID, nil
			}
			if len(found) > 1 {
				return "", fmt.Errorf("%w: найдены несколько машин Vast", errRentalUnconfirmed)
			}
		}
		if attempt < 2 {
			if err := v.Sleep(look, v.Pause); err != nil {
				break
			}
		}
	}
	if err != nil {
		return "", fmt.Errorf("%w: ответ аренды Vast не получен; повторная аренда не выполнялась: %w", errRentalUnconfirmed, err)
	}
	return "", fmt.Errorf("%w: Vast не вернул ID аренды", errRentalUnconfirmed)
}

func (v *Vast) Destroy(ctx context.Context, id string) error {
	if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 {
		return errors.New("неверный ID машины Vast")
	}
	err := v.call(ctx, http.MethodDelete, "/v0/instances/"+id+"/", nil, nil)
	var response *HTTPError
	if errors.As(err, &response) && response.Status == 404 {
		return nil
	}
	return err
}

var (
	_ Provider                 = (*Vast)(nil)
	_ ModelOfferProvider       = (*Vast)(nil)
	_ SSHKeyRegistrar          = (*Vast)(nil)
	_ TestEndpointConfigurable = (*Vast)(nil)
)
