package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

var legacyZCodeProviderRe = regexp.MustCompile(`^llms-(vast|quickpod)(-\d+)?$`)

type zEndpoint struct {
	cloud            Cloud
	n, port, grafana int
}

func (c *Core) zEndpoints() ([]zEndpoint, error) {
	var result []zEndpoint
	for _, cloud := range AllClouds() {
		dir := c.Dir
		if cloud != c.cloud {
			dir = filepath.Join(filepath.Dir(dir), string(cloud))
		}
		graf := cloud.Spec().DefaultGrafanaPort
		base := cloud.Spec().DefaultLocalPort
		var cfg struct {
			Grafana int `json:"grafana_port"`
			Port    int `json:"local_port"`
		}
		raw, err := os.ReadFile(filepath.Join(dir, string(cloud)+".config.json"))
		if err == nil {
			if err = json.Unmarshal(raw, &cfg); err != nil {
				return nil, err
			}
			if cfg.Grafana > 0 {
				graf = cfg.Grafana
			}
			if cfg.Port > 0 {
				base = cfg.Port
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		grafPorts := map[int]int{1: graf, 2: graf + 2}
		ports := map[int]int{1: base, 2: base + 2}
		files, _ := filepath.Glob(filepath.Join(dir, string(cloud)+".server-*.state.json"))
		files = append(files, filepath.Join(dir, string(cloud)+".state.json"))
		for _, file := range files {
			var st State
			r, e := os.ReadFile(file)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return nil, e
			}
			if e = json.Unmarshal(r, &st); e != nil {
				return nil, e
			}
			if st.APIPort == 0 {
				continue
			}
			n := 1
			if strings.Contains(filepath.Base(file), ".server-") {
				_, e = fmt.Sscanf(filepath.Base(file), string(cloud)+".server-%d.state.json", &n)
				if e != nil {
					return nil, e
				}
			}
			ports[n] = st.APIPort
			grafPorts[n] = st.GrafanaPort
		}
		var nums []int
		for n := range ports {
			nums = append(nums, n)
		}
		slices.Sort(nums)
		for _, n := range nums {
			result = append(result, zEndpoint{cloud, n, ports[n], grafPorts[n]})
		}
	}
	return result, nil
}

func zMap(m map[string]any, k string) (map[string]any, error) {
	if v, ok := m[k]; ok {
		r, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("ZCode: неверное поле %s", k)
		}
		return r, nil
	}
	r := map[string]any{}
	m[k] = r
	return r, nil
}

func zList(m map[string]any, k string) ([]any, error) {
	if m[k] == nil {
		return nil, nil
	}
	r, ok := m[k].([]any)
	if !ok {
		return nil, fmt.Errorf("ZCode: неверное поле %s", k)
	}
	return r, nil
}

func zRule(rows *[]any, provider, model string) map[string]any {
	for _, v := range *rows {
		r, _ := v.(map[string]any)
		if r["providerId"] == provider && (model == "" || r["modelId"] == model) {
			return r
		}
	}
	r := map[string]any{"providerId": provider}
	if model != "" {
		r["modelId"] = model
	}
	*rows = append(*rows, r)
	return r
}

func isLegacyZCodeProvider(id string) bool {
	return legacyZCodeProviderRe.MatchString(strings.TrimSpace(id))
}

// updateZCodeRouter migrates ZCode's provider_config.json to a single unified "llms"
// provider pointing to the local Go router and removes obsolete per-slot llms-vast*/llms-quickpod*
// entries while leaving all third-party providers untouched.
func updateZCodeRouter(raw []byte, routerBaseURL, apiKey string) ([]byte, error) {
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !json.Valid(raw) {
		return nil, fmt.Errorf("повреждён JSON настроек ZCode")
	}
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, fmt.Errorf("неверный документ ZCode")
	}
	before, _ := json.Marshal(doc)

	cfg, e := zMap(doc, "config")
	if e != nil {
		return nil, e
	}
	providers, e := zMap(cfg, "providerConfigRules")
	if e != nil {
		return nil, e
	}
	models, e := zMap(cfg, "modelConfigRules")
	if e != nil {
		return nil, e
	}
	pr, e := zList(providers, "providerRules")
	if e != nil {
		return nil, e
	}
	mr, e := zList(models, "providerModelRules")
	if e != nil {
		return nil, e
	}
	order, e := zList(cfg, "providerOrder")
	if e != nil {
		return nil, e
	}

	// Remove legacy per-cloud / per-slot providers (llms-vast, llms-vast-2, llms-quickpod, ...).
	filteredPR := make([]any, 0, len(pr)+1)
	for _, row := range pr {
		m, _ := row.(map[string]any)
		id, _ := m["providerId"].(string)
		if isLegacyZCodeProvider(id) {
			continue
		}
		filteredPR = append(filteredPR, row)
	}
	pr = filteredPR

	filteredMR := make([]any, 0, len(mr)+len(profiles.IDs()))
	for _, row := range mr {
		m, _ := row.(map[string]any)
		id, _ := m["providerId"].(string)
		if isLegacyZCodeProvider(id) {
			continue
		}
		filteredMR = append(filteredMR, row)
	}
	mr = filteredMR

	filteredOrder := make([]any, 0, len(order)+1)
	for _, item := range order {
		id, _ := item.(string)
		if isLegacyZCodeProvider(id) {
			continue
		}
		filteredOrder = append(filteredOrder, item)
	}
	order = filteredOrder

	if strings.TrimSpace(apiKey) == "" {
		apiKey = "llms-local"
	}

	// Upsert single unified "llms" provider.
	r := zRule(&pr, RouterProviderID, "")
	r["providerName"] = "LLMS"
	r["enabled"] = true
	pc, e := zMap(r, "config")
	if e != nil {
		return nil, e
	}
	pc["group"] = "standard-personal"
	pc["visibility"] = "visible"
	pc["personalModelIds"] = profiles.IDs()
	access, e := zMap(pc, "access")
	if e != nil {
		return nil, e
	}
	access["type"] = "api-key"
	access["apiKey"] = apiKey
	api, e := zMap(pc, "api")
	if e != nil {
		return nil, e
	}
	api["type"] = "openai-chat-completions"
	api["baseUrl"] = routerBaseURL

	if !slices.Contains(order, any(RouterProviderID)) {
		order = append([]any{RouterProviderID}, order...)
	}

	for _, mid := range profiles.IDs() {
		p, _ := profiles.Lookup(mid)
		m := zRule(&mr, RouterProviderID, mid)
		mc, e := zMap(m, "config")
		if e != nil {
			return nil, e
		}
		mc["enabled"] = true
		props, e := zMap(mc, "properties")
		if e != nil {
			return nil, e
		}
		props["contextWindow"] = 262144
		props["supportsToolCall"] = true
		props["supportsJsonSchemaOutput"] = false
		props["supportsNativeWebSearch"] = false
		props["inputFormat"] = map[string]any{
			"supportsText":  true,
			"supportsImage": p.Images,
			"supportsVideo": false,
			"supportsAudio": false,
			"supportsPdf":   false,
		}
		opts, e := zMap(mc, "optionSpecs")
		if e != nil {
			return nil, e
		}
		if _, exists := opts["maxOutputTokens"]; !exists {
			opts["maxOutputTokens"] = map[string]any{"max": 131072}
		}
		opts["reasoningLevel"] = map[string]any{
			"values": p.Reasoning,
			"map":    "{ \"reasoning_effort\": reasoningLevel }",
		}
	}

	providers["providerRules"] = pr
	models["providerModelRules"] = mr
	cfg["providerOrder"] = order
	if sel, ok := cfg["defaultModelSelection"].(map[string]any); ok {
		if pid, _ := sel["providerId"].(string); isLegacyZCodeProvider(pid) {
			sel["providerId"] = RouterProviderID
		}
	}
	after, _ := json.Marshal(doc)
	if bytes.Equal(before, after) {
		return raw, nil
	}
	return json.MarshalIndent(doc, "", "  ")
}

func zPath() (string, error) {
	home, e := os.UserHomeDir()
	return filepath.Join(home, ".zcode", "v2", "provider_config.json"), e
}

// CheckZCodeRouter verifies whether ZCode's provider_config.json matches the unified router config.
func CheckZCodeRouter(routerBaseURL, apiKey string) (ok bool, msg string) {
	path, err := zPath()
	if err != nil {
		return false, "путь настроек ZCode недоступен: " + err.Error()
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return true, "ZCode не установлен (provider_config.json отсутствует)"
	}
	if err != nil {
		return false, "ошибка чтения настроек ZCode: " + err.Error()
	}
	updated, err := updateZCodeRouter(raw, routerBaseURL, apiKey)
	if err != nil {
		return false, err.Error()
	}
	if bytes.Equal(raw, updated) {
		return true, fmt.Sprintf("провайдер LLMS -> %s синхронизирован (все модели)", routerBaseURL)
	}
	if zcodeRunning() {
		return false, fmt.Sprintf("ожидается синхронизация провайдера LLMS -> %s (закройте ZCode)", routerBaseURL)
	}
	return false, fmt.Sprintf("требуется синхронизация провайдера LLMS -> %s (llms-cli zcode sync)", routerBaseURL)
}

// SyncZCodeRouterFile safely backs up and updates provider_config.json when ZCode is closed.
func SyncZCodeRouterFile(path, routerBaseURL, apiKey string, isRunning func() bool) (pending bool, changed bool, err error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	updated, err := updateZCodeRouter(raw, routerBaseURL, apiKey)
	if err != nil {
		return false, false, err
	}
	if bytes.Equal(raw, updated) {
		return false, false, nil
	}
	if isRunning() {
		return true, false, nil
	}
	backup := filepath.Join(filepath.Dir(path), "provider_config.before-router-"+time.Now().Format("20060102-150405.000000000")+".json")
	if err = os.WriteFile(backup, raw, 0o600); err != nil {
		return false, false, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".provider-config-*")
	if err != nil {
		return false, false, err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(updated); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return false, false, err
	}
	if ce != nil {
		return false, false, ce
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return false, false, err
	}
	if !bytes.Equal(current, raw) || isRunning() {
		return isRunning(), false, nil
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return false, false, err
	}
	return false, true, nil
}

// SyncZCodeRouter acquires the cross-process mutex and updates the user's ZCode config.
func SyncZCodeRouter(routerBaseURL, apiKey string) (pending bool, changed bool, err error) {
	path, err := zPath()
	if err != nil {
		return false, false, err
	}
	unlock, busy, err := zcodeGuard()
	if err != nil || busy {
		return busy, false, err
	}
	defer unlock()
	return SyncZCodeRouterFile(path, routerBaseURL, apiKey, zcodeRunning)
}

func (c *Core) SyncZCode() error {
	rootDir := filepath.Dir(c.Dir)
	key, err := EnsureRouterKey(rootDir)
	if err != nil {
		return err
	}
	pending, changed, err := SyncZCodeRouter("http://"+DefaultRouterAddr+"/v1", key)
	if err != nil {
		return err
	}
	c.setZCodePending(pending)
	if changed {
		c.Log("Подключение ZCode синхронизировано на единый роутер LLMS")
	}
	return nil
}

func (c *Core) setZCodePending(v bool) {
	c.mu.Lock()
	changed := c.zcodePending != v
	c.zcodePending = v
	c.mu.Unlock()
	if changed && v {
		c.Log("Подключение ZCode (провайдер LLMS) обновится автоматически после закрытия ZCode")
	}
	if changed {
		c.changed()
	}
}

func (c *Core) ZCodePending() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.zcodePending }
