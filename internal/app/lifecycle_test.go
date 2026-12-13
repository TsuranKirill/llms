package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type hookedProvider struct {
	Provider
	rent func(context.Context, Offer, RentOptions) (string, error)
	pods func(context.Context) ([]Pod, error)
}

func (p hookedProvider) Rent(ctx context.Context, o Offer, opts RentOptions) (string, error) {
	if p.rent != nil {
		return p.rent(ctx, o, opts)
	}
	return p.Provider.Rent(ctx, o, opts)
}
func (p hookedProvider) Pods(ctx context.Context) ([]Pod, error) {
	if p.pods != nil {
		return p.pods(ctx)
	}
	return p.Provider.Pods(ctx)
}
func (p hookedProvider) Pod(ctx context.Context, id string) (*Pod, error) {
	all, err := p.Pods(ctx)
	if err != nil {
		return nil, err
	}
	for _, pod := range all {
		if pod.UUID == id {
			return &pod, nil
		}
	}
	return nil, nil
}

func TestDownCancelsSelectionWithoutRent(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.Startup()
	c.tasks.Wait()
	opened := make(chan struct{})
	c.Choose = func(ctx context.Context, _ func(context.Context) (SelectionData, error)) (Offer, bool, error) {
		close(opened)
		<-ctx.Done()
		return Offer{}, false, ctx.Err()
	}
	c.Go("Up", c.Up)
	<-opened
	c.Down("cancel selection")
	c.tasks.Wait()
	if c.View().Phase != "off" || len(rig.fake.rented) != 0 {
		t.Fatal("cancelled selection rented")
	}
}

func TestDownTracksRentCompletedAfterCancellation(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.Startup()
	c.tasks.Wait()
	created := make(chan struct{})
	p := c.p
	c.p = hookedProvider{Provider: p, rent: func(ctx context.Context, o Offer, opts RentOptions) (string, error) {
		id, err := p.Rent(ctx, o, opts)
		close(created)
		<-ctx.Done()
		return id, err
	}}
	c.Go("Up", c.Up)
	<-created
	c.Down("cancel in-flight rent")
	c.tasks.Wait()
	rig.fake.mu.Lock()
	defer rig.fake.mu.Unlock()
	if len(rig.fake.rented) != 1 || len(rig.fake.deleted) != 1 || len(rig.fake.pods) != 0 {
		t.Fatalf("late rent lost: rented %v deleted %v live %v", rig.fake.rented, rig.fake.deleted, rig.fake.pods)
	}
	if v := c.View(); v.Phase != "off" || len(v.Machines) != 0 || v.Tunnel {
		t.Fatalf("Down incomplete: %+v", v)
	}
}

func TestBusyOfferRequiresAnotherSelection(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.Startup()
	c.tasks.Wait()
	p := c.p
	calls, choices := 0, 0
	c.p = hookedProvider{Provider: p, rent: func(ctx context.Context, o Offer, opts RentOptions) (string, error) {
		calls++
		if calls == 1 {
			return "", ErrOfferUnavailable
		}
		return p.Rent(ctx, o, opts)
	}}
	c.Choose = func(ctx context.Context, load func(context.Context) (SelectionData, error)) (Offer, bool, error) {
		d, err := load(ctx)
		choices++
		if err != nil {
			return Offer{}, false, err
		}
		if choices == 2 && d.Notice == "" {
			t.Error("busy notice missing")
		}
		return d.Rows(AllGPUs)[choices-1], true, nil
	}
	c.Up()
	if choices != 2 || len(rig.fake.rented) != 1 || rig.fake.rented[0]["offers_id"] != float64(101) {
		t.Fatalf("choices %d rents %v", choices, rig.fake.rented)
	}
	c.Down("test")
}

func TestDownNeverConfirmsUnknownInventory(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.loadConfig()
	c.p = hookedProvider{Provider: c.p, pods: func(context.Context) ([]Pod, error) { return nil, errors.New("inventory unavailable") }}
	c.Down("test")
	if v := c.View(); v.Phase != "error" || strings.Contains(v.Message, "оплата остановлена") {
		t.Fatalf("false confirmation: %+v", v)
	}
}

func TestDownProtectsForeignMachineInState(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.loadConfig()
	c.st.ID = "foreign"
	rig.fake.pods["foreign"] = map[string]any{"Names": "foreign", "altname": "someone-else", "State": "running"}
	c.Down("test")
	if len(rig.fake.deleted) != 0 || len(rig.fake.pods) != 1 || c.View().Phase != "error" {
		t.Fatal("foreign instance removed or success reported")
	}
}

func TestReconcileAdoptsOnlyLabeledMachines(t *testing.T) {
	rig := newRig(t, "", "ready")
	rig.fake.pods["lost"] = map[string]any{"Names": "lost", "altname": Label + "-lost", "State": "running"}
	rig.fake.pods["foreign"] = map[string]any{"Names": "foreign", "altname": "foreign", "State": "running"}
	c := rig.core()
	c.loadConfig()
	c.reconcile()
	if machines := c.View().Machines; len(machines) != 1 || machines[0].ID != "lost" {
		t.Fatalf("adopted %v", machines)
	}
	c.Down("test")
}

func TestFailureClassification(t *testing.T) {
	for _, r := range []string{"AVX2", "мало памяти", "CUDA forward compatibility", "no kernel image", "architecture sm_80"} {
		if !permanentFailure(r) {
			t.Errorf("not permanent: %s", r)
		}
	}
	if permanentFailure("download failed") {
		t.Fatal("transient failure permanent")
	}
}

func TestVastUpAndDownThroughSSH(t *testing.T) {
	rig := newRig(t, "", "ready")
	key, err := os.ReadFile(filepath.Join(rig.dir, "quickpod.ssh_key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rig.dir, "vast.ssh_key.pem"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	live := false
	puts, deletes := 0, 0
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/ssh":
			io.WriteString(w, `[]`)
		case "/v0/users/current/":
			io.WriteString(w, `{"credit":10}`)
		case "/v0/bundles/":
			io.WriteString(w, `{"offers":[{"id":101,"machine_id":1,"dph_total":0.15,"gpu_name":"RTX 3090","gpu_ram":24576,"cpu_ram":64000,"cpu_cores_effective":16,"cpu_name":"EPYC","cuda_max_good":13,"compute_cap":860,"inet_down":900,"disk_space":150,"reliability":0.95,"direct_port_count":1,"num_gpus":1,"inet_down_cost":0.004}]}`)
		case "/v0/asks/101/":
			puts++
			live = true
			io.WriteString(w, `{"new_contract":1}`)
		case "/v1/instances/":
			if live {
				fmt.Fprintf(w, `{"instances":[{"id":1,"label":"llms-vast","actual_status":"running","public_ipaddr":"127.0.0.1","machine_id":1,"ports":{"22/tcp":[{"HostPort":%q}]}}]}`, rig.fake.sshPort)
			} else {
				io.WriteString(w, `{"instances":[]}`)
			}
		case "/v0/instances/1/":
			deletes++
			live = false
			io.WriteString(w, `{"success":true}`)
		default:
			t.Error(r.URL.Path)
		}
	})
	core := func() *Core {
		c := NewCloud(rig.dir, CloudVast)
		cfg := c.Config()
		cfg.Key, cfg.LocalPort, cfg.GrafanaPort = "test-key", rig.apiPort, freePort(t)
		c.setConfig(cfg)
		c.p, c.poll, c.rates = v, time.Millisecond, rig.srv.URL+"/rate"
		c.Choose = func(ctx context.Context, load func(context.Context) (SelectionData, error)) (Offer, bool, error) {
			d, err := load(ctx)
			if err != nil {
				return Offer{}, false, err
			}
			return d.Rows(AllGPUs)[0], true, nil
		}
		return c
	}
	c := core()
	c.Startup()
	c.tasks.Wait()
	c.Up()
	if c.View().Phase != "ready" || puts != 1 {
		t.Fatalf("Vast Up: %+v puts %d", c.View(), puts)
	}
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/models", rig.apiPort))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c.closeTunnel()
	again := core()
	again.Startup()
	again.tasks.Wait()
	if view := again.View(); view.Phase != "ready" || !view.Tunnel || view.Machines[0].ID != "1" || puts != 1 {
		t.Fatalf("Vast restart: %+v puts %d", view, puts)
	}
	again.Down("test")
	if again.View().Phase != "off" || live || deletes != 1 {
		t.Fatalf("Vast Down %+v", again.View())
	}
}
