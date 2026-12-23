package app

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/TsuranKirill/llms/internal/profiles"
)

func goodOffer() Offer {
	return Offer{ID: "101", Provider: "quickpod", Machine: 1, GPU: "RTX 3090", GPUs: 1,
		Dph: .15, DownloadUSD: .312, VRAMMiB: 24576, RAM: 62, Threads: 16,
		CPU: "AMD Ryzen 9 5900X", PCIe: "3", Lanes: "4", Inet: 300,
		FreeDisk: 150, Reliability: 90, CUDA: 13, DirectPorts: 1}
}

func TestOfferRequirements(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Offer)
		want   string
	}{
		{"at every boundary", func(*Offer) {}, ""},
		{"VRAM tolerance boundary", func(o *Offer) { o.VRAMMiB -= 64 }, ""},
		{"VRAM below tolerance", func(o *Offer) { o.VRAMMiB -= 65 }, "видеопамять"},
		{"no tolerance for unknown nominal VRAM", func(o *Offer) { o.GPU = "RTX 6000 Ada"; o.VRAMMiB -= 1 }, "видеопамять"},
		{"RAM QuickPod below", func(o *Offer) { o.RAM = 29 }, "RAM"},
		{"RAM Vast boundary", func(o *Offer) { o.Provider = "vast"; o.RAM = 30; o.ComputeCap = 860 }, ""},
		{"RAM Vast below", func(o *Offer) { o.Provider = "vast"; o.RAM = 29; o.ComputeCap = 860 }, "RAM"},
		{"CPU below", func(o *Offer) { o.Threads = 15 }, "CPU"},
		{"missing CPU", func(o *Offer) { o.CPU = "" }, "нет данных: CPU"},
		{"AVX2 absent", func(o *Offer) { o.CPU = "Intel Xeon E5-2630 v2" }, "без AVX2"},
		{"unknown CPU allowed by blacklist policy", func(o *Offer) { o.CPU = "Example CPU" }, ""},
		{"CUDA below", func(o *Offer) { o.CUDA = 12.9 }, "CUDA <"},
		{"CUDA missing QuickPod allowed", func(o *Offer) { o.CUDA = 0 }, ""},
		{"CUDA missing Vast", func(o *Offer) { o.Provider = "vast"; o.ComputeCap = 860; o.CUDA = 0 }, "нет данных: CUDA"},
		{"CUDA invalid", func(o *Offer) { o.CUDA = math.NaN() }, "нет данных: CUDA"},
		{"RTX 4090 D nominal 24GB tolerance", func(o *Offer) { o.GPU = "RTX 4090 D"; o.VRAMMiB = 24564 }, ""},
		{"A5000 without RTX prefix supported", func(o *Offer) { o.GPU = "A5000"; o.VRAMMiB = 24564 }, ""},
		{"network below", func(o *Offer) { o.Inet = 299 }, "сеть <"},
		{"network missing", func(o *Offer) { o.Inet = 0 }, "нет данных: сеть"},
		{"reliability below", func(o *Offer) { o.Reliability = 89 }, "надёжность <"},
		{"reliability missing", func(o *Offer) { o.Reliability = 0 }, "нет данных: надёжность"},
		{"reliability invalid", func(o *Offer) { o.Reliability = 101 }, "нет данных: надёжность"},
		{"disk below", func(o *Offer) { o.FreeDisk = 149 }, "диск <"},
		{"disk missing", func(o *Offer) { o.FreeDisk = 0 }, "нет данных: диск"},
		{"SSH missing", func(o *Offer) { o.DirectPorts = 0 }, "SSH"},
		{"two GPUs", func(o *Offer) { o.GPUs = 2 }, "GPU не равно"},
		{"occupied", func(o *Offer) { o.Occupied = true }, "занято"},
		{"unsupported architecture", func(o *Offer) { o.GPU = "A100" }, "архитектура"},
		{"missing Vast architecture", func(o *Offer) { o.Provider = "vast"; o.RAM = 64 }, "архитектура"},
		{"Vast 870 per specification", func(o *Offer) { o.Provider = "vast"; o.RAM = 64; o.ComputeCap = 870 }, ""},
		{"PCIe is display only", func(o *Offer) { o.PCIe = "2"; o.Lanes = "4" }, ""},
		{"memory bandwidth is display only", func(o *Offer) { o.MemoryBW = 0 }, ""},
		{"missing VRAM", func(o *Offer) { o.VRAMMiB = 0 }, "нет данных: видеопамять"},
		{"missing price", func(o *Offer) { o.Dph = 0 }, "нет данных: цена"},
		{"blocked", func(o *Offer) { o.Machine = 99 }, "заблокирована"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := goodOffer()
			tc.change(&o)
			got := rejection(o, []int64{99})
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOfferOrderingAndReasons(t *testing.T) {
	var all []Offer
	for _, x := range []struct {
		id        string
		price, bw float64
	}{{"1", .2, 0}, {"2", .1, 500}, {"3", .1, 900}, {"4", .1, 900}, {"5", .1, 0}} {
		o := goodOffer()
		o.ID, o.Dph, o.MemoryBW = x.id, x.price, x.bw
		all = append(all, o)
	}
	bad := goodOffer()
	bad.CUDA = 12.9
	all = append(all, bad, bad)
	result := FilterOffers(all, nil)
	var ids []string
	for _, o := range result.Offers {
		ids = append(ids, o.ID)
	}
	if fmt.Sprint(ids) != "[3 4 2 5 1]" || result.Rejected != 2 || len(result.Reasons) != 1 || result.Reasons[0].Count != 2 {
		t.Fatalf("%v %+v", ids, result)
	}
}

func TestQuickPodCUDAAndLimits(t *testing.T) {
	for _, version := range []string{"Version:", "", "12.9", "13.0\n", "-13"} {
		t.Run(version, func(t *testing.T) {
			q, srv := testQuickPod(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `[{"id":101,"machines_id":1,"gpu_type":"NVIDIA GeForce RTX 3090 Ti","gpu_vram":24564,"num_gpus":1,"memory":62,"cpus":16,"hourly_cost":0.15,"max_disk_size":149,"ports_count":2,"_machines":{"cpu_name":"Ryzen","max_cuda":%q,"inet_down":300,"reliability":90,"avail_disk_space":800}}]`, version)
			})
			defer srv.Close()
			offers, err := q.Offers(context.Background())
			if err != nil || len(offers) != 1 {
				t.Fatal(offers, err)
			}
			o := offers[0]
			if o.ID != "101" || o.VRAMMiB != 24564 || o.FreeDisk != 149 || o.DirectPorts != 2 || math.Abs(o.DownloadUSD-modelGB*0.004) > 1e-9 {
				t.Fatalf("%+v", o)
			}
			if version == "13.0\n" && o.CUDA != 13 || (version == "Version:" || version == "") && o.CUDA != 0 {
				t.Fatalf("CUDA %q = %v", version, o.CUDA)
			}
		})
	}
}

func TestOfferRequirementsPerModel(t *testing.T) {
	vastLight := goodOffer()
	vastLight.Provider = "vast"
	vastLight.ComputeCap = 860
	vastLight.RAM = 32
	vastLight.FreeDisk = 95

	if r := rejectionForModel(vastLight, nil, profiles.GSQDFlash2); r != "" {
		t.Fatalf("Qwen4 on Vast must accept 32 GB RAM / 95 GB disk, got %q", r)
	}
	if r := rejectionForModel(vastLight, nil, profiles.Mistral5Nano); !strings.Contains(r, "RAM < 60") {
		t.Fatalf("Mistral 5 Nano must reject 32 GB RAM, got %q", r)
	}
	vastMistral := vastLight
	vastMistral.RAM = 64
	vastMistral.FreeDisk = 105
	if r := rejectionForModel(vastMistral, nil, profiles.Mistral5Nano); r != "" {
		t.Fatalf("Mistral 5 Nano on Vast must accept 64 GB RAM / 105 GB disk, got %q", r)
	}
	vastMistralSmallDisk := vastMistral
	vastMistralSmallDisk.FreeDisk = 95
	if r := rejectionForModel(vastMistralSmallDisk, nil, profiles.Mistral5Nano); !strings.Contains(r, "диск < 100") {
		t.Fatalf("Mistral 5 Nano on Vast must reject 95 GB disk, got %q", r)
	}

	vastTooSmall := vastLight
	vastTooSmall.RAM = 29
	if r := rejectionForModel(vastTooSmall, nil, profiles.GSQDFlash2); !strings.Contains(r, "RAM < 30") {
		t.Fatalf("Qwen4 must reject 29 GB RAM, got %q", r)
	}
	vastSmallDisk := vastLight
	vastSmallDisk.FreeDisk = 89
	if r := rejectionForModel(vastSmallDisk, nil, profiles.GSQDFlash2); !strings.Contains(r, "диск < 90") {
		t.Fatalf("Qwen4 on Vast must reject 89 GB disk, got %q", r)
	}

	qpLight := goodOffer()
	qpLight.Provider = "quickpod"
	qpLight.RAM = 32
	qpLight.FreeDisk = 150
	if r := rejectionForModel(qpLight, nil, profiles.GSQDFlash2); r != "" {
		t.Fatalf("Qwen4 on QuickPod must accept 32 GiB RAM with 150 GB disk, got %q", r)
	}
	qpSmallDisk := qpLight
	qpSmallDisk.FreeDisk = 120
	if r := rejectionForModel(qpSmallDisk, nil, profiles.GSQDFlash2); !strings.Contains(r, "диск < 150") {
		t.Fatalf("QuickPod must keep 150 GB disk floor for template compatibility, got %q", r)
	}

	// Strict DeepSeek-V4.1-Flash-1214 requirements must apply ONLY to DeepSeek, leaving light models unaffected.
	vastDS := goodOffer()
	vastDS.Provider = "vast"
	vastDS.ComputeCap = 860
	vastDS.RAM = 128
	vastDS.FreeDisk = 300
	vastDS.Inet = 1200
	vastDS.DiskBW = 2500
	if r := rejectionForModel(vastDS, nil, profiles.DeepSeekV41Flash); r != "" {
		t.Fatalf("DeepSeek on Vast must accept 128 GB RAM / 300 GB disk / 1200 Mbps / 2500 MB/s NVMe, got %q", r)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Offer)
		want   string
	}{
		{"RAM below 120", func(o *Offer) { o.RAM = 96 }, "RAM < 120"},
		{"disk below 280", func(o *Offer) { o.FreeDisk = 250 }, "диск < 280"},
		{"inet below 1000", func(o *Offer) { o.Inet = 850 }, "сеть < 1000"},
		{"NVMe below 1500", func(o *Offer) { o.DiskBW = 900 }, "NVMe < 1500"},
		{"missing NVMe on Vast", func(o *Offer) { o.DiskBW = 0 }, "скорость диска"},
	} {
		t.Run("DeepSeek_"+tc.name, func(t *testing.T) {
			o := vastDS
			tc.mutate(&o)
			got := rejectionForModel(o, nil, profiles.DeepSeekV41Flash)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want substring %q", got, tc.want)
			}
			// Same host (when RAM>=60 & Disk>=100) must NOT be blocked by DeepSeek's network/NVMe floors for light models.
			if o.RAM >= 60 && o.FreeDisk >= 100 && o.Inet >= 300 {
				if r := rejectionForModel(o, nil, profiles.Mistral5Nano); r != "" {
					t.Fatalf("DeepSeek strict floor leaked into Mistral 5 Nano: %q", r)
				}
				if r := rejectionForModel(o, nil, profiles.MuseGlimmer); r != "" {
					t.Fatalf("DeepSeek strict floor leaked into Muse Glimmer: %q", r)
				}
			}
		})
	}

	// QuickPod does not report disk_bw in /rentable; enforce RAM, disk and inet without false-rejecting DiskBW == 0.
	qpDS := goodOffer()
	qpDS.Provider = "quickpod"
	qpDS.RAM = 120
	qpDS.FreeDisk = 400
	qpDS.Inet = 2000
	qpDS.DiskBW = 0
	if r := rejectionForModel(qpDS, nil, profiles.DeepSeekV41Flash); r != "" {
		t.Fatalf("DeepSeek on QuickPod must accept fast host with unreported disk_bw, got %q", r)
	}
	qpDS.Inet = 500
	if r := rejectionForModel(qpDS, nil, profiles.DeepSeekV41Flash); !strings.Contains(r, "сеть < 1000") {
		t.Fatalf("DeepSeek on QuickPod must reject slow 500 Mbps host, got %q", r)
	}
}

func TestAVX2OldCoreModels(t *testing.T) {
	for _, name := range []string{"Intel Core(TM)2 Quad Q9550", "Intel Core i7-920", "Intel Core i5-750", "Intel Core i7-2600"} {
		if !lacksAVX2(name) {
			t.Errorf("not blocked: %s", name)
		}
	}
}

var _ Provider = (*QuickPod)(nil)
