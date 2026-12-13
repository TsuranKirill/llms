package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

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
func updateZCode(raw []byte, endpoints []zEndpoint) ([]byte, error) {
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
	for _, ep := range endpoints {
		id := slotID(ep.cloud, ep.n)
		r := zRule(&pr, id, "")
		r["providerName"] = fmt.Sprintf("%s · Сервер %d", ep.cloud.Name(), ep.n)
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
		access["apiKey"] = "local"
		api, e := zMap(pc, "api")
		if e != nil {
			return nil, e
		}
		api["type"] = "openai-chat-completions"
		api["baseUrl"] = "http://127.0.0.1:" + strconv.Itoa(ep.port) + "/v1"
		if !slices.Contains(order, any(id)) {
			order = append(order, id)
		}
		for _, mid := range profiles.IDs() {
			p, _ := profiles.Lookup(mid)
			m := zRule(&mr, id, mid)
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
			props["inputFormat"] = map[string]any{"supportsText": true, "supportsImage": p.Images, "supportsVideo": false, "supportsAudio": false, "supportsPdf": false}
			opts, e := zMap(mc, "optionSpecs")
			if e != nil {
				return nil, e
			}
			if _, exists := opts["maxOutputTokens"]; !exists {
				opts["maxOutputTokens"] = map[string]any{"max": 131072}
			}
			opts["reasoningLevel"] = map[string]any{"values": p.Reasoning, "map": "{ \"reasoning_effort\": reasoningLevel }"}
		}
	}
	providers["providerRules"] = pr
	models["providerModelRules"] = mr
	cfg["providerOrder"] = order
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
func (c *Core) SyncZCode() error {
	path, err := zPath()
	if err != nil {
		return err
	}
	unlock, busy, err := zcodeGuard()
	if err != nil || busy {
		return err
	}
	defer unlock()
	return c.syncZCodeFile(path, zcodeRunning)
}

func (c *Core) syncZCodeFile(path string, isRunning func() bool) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	ep, err := c.zEndpoints()
	if err != nil {
		return err
	}
	updated, err := updateZCode(raw, ep)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, updated) {
		c.setZCodePending(false)
		return nil
	}
	if isRunning() {
		c.setZCodePending(true)
		return nil
	}
	backup := filepath.Join(filepath.Dir(path), "provider_config.before-multi-server-"+time.Now().Format("20060102-150405.000000000")+".json")
	if err = os.WriteFile(backup, raw, 0600); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".provider-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(updated); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, raw) || isRunning() {
		return nil
	}
	if err = os.Rename(f.Name(), path); err == nil {
		c.setZCodePending(false)
		c.Log("Подключения ZCode синхронизированы")
	}
	return err
}

func (c *Core) setZCodePending(v bool) {
	c.mu.Lock()
	changed := c.zcodePending != v
	c.zcodePending = v
	c.mu.Unlock()
	if changed && v {
		c.Log("Подключения будут подготовлены после закрытия ZCode")
	}
	if changed {
		c.changed()
	}
}
func (c *Core) ZCodePending() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.zcodePending }
