package app

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/TsuranKirill/llms/internal/profiles"
)

const minReliablePc = 90

func supportedGPU(gpu string) int {
	g := strings.ToUpper(shortGPU(gpu))
	switch {
	case strings.HasPrefix(g, "RTX 30"), strings.HasPrefix(g, "RTX A"), g == "A6000", g == "A5000", g == "A4000", g == "A40", g == "A10", g == "A10G", g == "A16":
		return 860
	case strings.HasPrefix(g, "RTX 40"), strings.Contains(g, "ADA"), g == "L4", g == "L40", g == "L40S":
		return 890
	case strings.HasPrefix(g, "RTX 50"), strings.Contains(g, "BLACKWELL") && strings.Contains(g, "RTX"):
		return 1200
	}
	return 0
}

func nominal24GB(gpu string) bool {
	switch strings.ToUpper(shortGPU(gpu)) {
	case "RTX 3090", "RTX 3090 TI", "RTX 4090", "RTX 4090 D", "RTX 4090D", "RTX A5000", "A5000", "A10", "A10G":
		return true
	}
	return false
}

func validNumber(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }

func rejection(o Offer, blocked []int64) string {
	return rejectionForModel(o, blocked, "")
}

func rejectionForModel(o Offer, blocked []int64, model string) string {
	reasons := mismatchesForModel(o, blocked, model)
	if len(reasons) > 0 {
		return reasons[0]
	}
	return ""
}

type NearOffer struct {
	Offer   Offer
	Reasons []string
}

func (n NearOffer) Description() string {
	o := n.Offer
	return fmt.Sprintf("#%s · %d × %s · %.1f ГиБ VRAM · %.1f ГиБ RAM · %d CPU · %.0f Мбит/с · %.0f ГБ диск · %.1f %% · CUDA %g · %s", o.ID, o.GPUs, o.GPU, o.VRAMMiB/1024, o.RAM, o.Threads, o.Inet, o.FreeDisk, o.Reliability, o.CUDA, strings.Join(n.Reasons, ", "))
}

func mismatches(o Offer, blocked []int64) []string {
	return mismatchesForModel(o, blocked, "")
}

func mismatchesForModel(o Offer, blocked []int64, model string) []string {
	req := profiles.Requirements(model)
	ramMin := req.MinRAMGB
	diskMin := float64(req.DiskGB)
	inetMin := max(float64(minInet), req.MinInetMbps)
	diskBWMin := req.MinDiskBWMBs
	// QuickPod pods allocate at least the template's 150 GB disk, so QuickPod offers must have >= 150 GB free.
	if o.Provider == string(CloudQuickPod) && diskMin < diskGB {
		diskMin = diskGB
	}
	var reasons []string
	if o.ID == "" || o.Machine <= 0 {
		reasons = append(reasons, "нет данных: ID машины")
	}
	if !validNumber(o.Dph) || o.Dph <= 0 {
		reasons = append(reasons, "нет данных: цена")
	}
	if o.GPUs != 1 {
		reasons = append(reasons, "GPU не равно 1")
	}
	if o.Occupied {
		reasons = append(reasons, "предложение занято")
	}
	if o.GPU == "" {
		reasons = append(reasons, "нет данных: GPU")
	}
	cap := o.ComputeCap
	if cap == 0 && o.Provider != "vast" {
		cap = supportedGPU(o.GPU)
	}
	if cap != 860 && cap != 870 && cap != 890 && cap != 1200 {
		reasons = append(reasons, "архитектура GPU не поддерживается")
	}
	if !validNumber(o.VRAMMiB) || o.VRAMMiB <= 0 {
		reasons = append(reasons, "нет данных: видеопамять")
	}
	vramMin := float64(24 * 1024)
	if nominal24GB(o.GPU) {
		vramMin -= 64
	}
	if o.VRAMMiB > 0 && o.VRAMMiB < vramMin {
		reasons = append(reasons, "видеопамять < 24 ГБ")
	}
	if !validNumber(o.RAM) || o.RAM <= 0 {
		reasons = append(reasons, "нет данных: RAM")
	}
	if o.RAM > 0 && o.RAM < ramMin {
		reasons = append(reasons, fmt.Sprintf("RAM < %.0f ГБ", ramMin))
	}
	if o.Threads < 16 {
		reasons = append(reasons, "CPU < 16 потоков")
	}
	if strings.TrimSpace(o.CPU) == "" {
		reasons = append(reasons, "нет данных: CPU")
	}
	if lacksAVX2(o.CPU) {
		reasons = append(reasons, "процессор без AVX2")
	}
	if !validNumber(o.CUDA) || o.CUDA < 0 {
		reasons = append(reasons, "нет данных: CUDA")
	}
	if o.Provider == "quickpod" {
		if o.CUDA > 0 && o.CUDA < 13 {
			reasons = append(reasons, "CUDA < 13.0")
		}
	} else {
		if o.CUDA == 0 {
			reasons = append(reasons, "нет данных: CUDA")
		}
		if o.CUDA > 0 && o.CUDA < 13 {
			reasons = append(reasons, "CUDA < 13.0")
		}
	}
	if !validNumber(o.Inet) || o.Inet <= 0 {
		reasons = append(reasons, "нет данных: сеть")
	}
	if o.Inet > 0 && o.Inet < inetMin {
		reasons = append(reasons, fmt.Sprintf("сеть < %.0f Мбит/с", inetMin))
	}
	if !validNumber(o.Reliability) || o.Reliability <= 0 || o.Reliability > 100 {
		reasons = append(reasons, "нет данных: надёжность")
	}
	if o.Reliability > 0 && o.Reliability < 90 {
		reasons = append(reasons, "надёжность < 90 %")
	}
	if !validNumber(o.FreeDisk) || o.FreeDisk <= 0 {
		reasons = append(reasons, "нет данных: диск")
	}
	if o.FreeDisk > 0 && o.FreeDisk < diskMin {
		reasons = append(reasons, fmt.Sprintf("диск < %.0f ГБ", diskMin))
	}
	if diskBWMin > 0 {
		if !validNumber(o.DiskBW) || o.DiskBW < 0 {
			reasons = append(reasons, "нет данных: скорость диска")
		} else if o.Provider == string(CloudVast) && o.DiskBW == 0 {
			reasons = append(reasons, "нет данных: скорость диска")
		} else if o.DiskBW > 0 && o.DiskBW < diskBWMin {
			reasons = append(reasons, fmt.Sprintf("NVMe < %.0f МБ/с", diskBWMin))
		}
	}
	if o.DirectPorts < 1 {
		reasons = append(reasons, "нет прямого SSH-порта")
	}
	if slices.Contains(blocked, o.Machine) {
		reasons = append(reasons, "машина заблокирована")
	}
	return reasons
}

func FilterOffers(all []Offer, blocked []int64) OfferList {
	return FilterOffersForModel(all, blocked, "")
}

func FilterOffersForModel(all []Offer, blocked []int64, model string) OfferList {
	result := OfferList{}
	reasons := make(map[string]int)
	for _, offer := range all {
		if failures := mismatchesForModel(offer, blocked, model); len(failures) > 0 {
			result.Nearest = append(result.Nearest, NearOffer{offer, failures})
			reason := failures[0]
			result.Rejected++
			reasons[reason]++
		} else {
			result.Offers = append(result.Offers, offer)
		}
	}
	slices.SortStableFunc(result.Nearest, func(a, b NearOffer) int {
		if n := cmp.Compare(len(a.Reasons), len(b.Reasons)); n != 0 {
			return n
		}
		return cmp.Compare(a.Offer.Dph, b.Offer.Dph)
	})
	if len(result.Nearest) > 3 {
		result.Nearest = result.Nearest[:3]
	}
	slices.SortFunc(result.Offers, func(a, b Offer) int {
		if n := cmp.Compare(a.Dph, b.Dph); n != 0 {
			return n
		}
		bw := func(o Offer) float64 {
			if validNumber(o.MemoryBW) && o.MemoryBW > 0 {
				return o.MemoryBW
			}
			return 0
		}
		if n := cmp.Compare(bw(b), bw(a)); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	for reason, count := range reasons {
		result.Reasons = append(result.Reasons, RejectReason{reason, count})
	}
	slices.SortFunc(result.Reasons, func(a, b RejectReason) int {
		if n := cmp.Compare(b.Count, a.Count); n != 0 {
			return n
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return result
}

func readableRejection(reason string) string {
	switch reason {
	case "GPU не равно 1":
		return "Количество видеокарт: нужно ровно 1"
	case "видеопамять < 24 ГБ":
		return "Видеопамять: меньше 24 ГБ"
	case "CPU < 16 потоков":
		return "Процессор: меньше 16 потоков"
	case "CUDA < 13.0":
		return "Драйвер CUDA: версия ниже 13"
	case "сеть < 300 Мбит/с":
		return "Скорость сети: ниже 300 Мбит/с"
	case "надёжность < 90 %":
		return "Надёжность хоста: ниже 90 %"
	default:
		if strings.HasPrefix(reason, "сеть < ") {
			return "Скорость сети: " + strings.TrimPrefix(reason, "сеть ")
		}
		if strings.HasPrefix(reason, "NVMe < ") {
			return "Скорость NVMe-диска: " + strings.TrimPrefix(reason, "NVMe ")
		}
		if strings.HasPrefix(reason, "RAM < ") {
			return "Оперативная память: " + strings.TrimPrefix(reason, "RAM ")
		}
		if strings.HasPrefix(reason, "диск < ") {
			return "Свободный диск: " + strings.TrimPrefix(reason, "диск ")
		}
		return reason
	}
}
