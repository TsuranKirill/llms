package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

const AllGPUs = "Все GPU"

// Choose is called by Up in the background. Only an explicit acceptance permits a rent.
type Choose func(context.Context, func(context.Context) (SelectionData, error)) (Offer, bool, error)

type SelectionData struct {
	Notice      string
	Cloud       string
	List        OfferList
	Credit      *float64
	CreditError string
	Rate        float64
	RateDate    string
	RateChecked time.Time
	RateError   string
}

func (c *Core) selection(ctx context.Context) (SelectionData, error) {
	_ = c.refreshRate(ctx) // every Up and Refresh rechecks CBR; a marked cache may be used on failure
	if err := ctx.Err(); err != nil {
		return SelectionData{}, err
	}
	if c.Config().UsdRub <= 0 {
		return SelectionData{}, fmt.Errorf("курс ЦБ пока не получен. Проверьте интернет и нажмите «Обновить список», чтобы рассчитать цены в рублях")
	}
	c.mu.Lock()
	blocked := c.blockedLocked()
	c.mu.Unlock()
	all, err := c.p.Offers(ctx)
	if err != nil {
		return SelectionData{}, err
	}
	cfg := c.Config()
	d := SelectionData{Cloud: c.p.Name(), List: FilterOffers(all, blocked), Rate: cfg.UsdRub, RateDate: cfg.RateDate}
	c.mu.Lock()
	d.RateChecked, d.RateError = c.rateChecked, c.rateError
	c.mu.Unlock()
	credit, err := c.refreshCredit(ctx)
	if err != nil {
		d.CreditError = err.Error()
	} else {
		d.Credit = &credit
	}
	return d, nil
}

func (s SelectionData) GPUs() []string {
	names := []string{AllGPUs}
	for _, o := range s.List.Offers {
		if !slices.Contains(names, o.GPU) {
			names = append(names, o.GPU)
		}
	}
	slices.Sort(names[1:])
	return names
}

func (s SelectionData) Rows(gpu string) []Offer {
	var rows []Offer
	for _, o := range s.List.Offers {
		if gpu == "" || gpu == AllGPUs || o.GPU == gpu {
			rows = append(rows, o)
		}
		if len(rows) == 5 {
			break
		}
	}
	return rows
}

func (s SelectionData) Summary(selected *Offer) string {
	return strings.Join([]string{s.BalanceSummary(selected), s.RejectionsText(), s.RateSummary()}, "\r\n")
}

func (s SelectionData) BalanceSummary(selected *Offer) string {
	balance := "Баланс " + s.Cloud + ": нет данных"
	if s.Rate <= 0 {
		return "Баланс в рублях: ждём курс ЦБ"
	}
	if s.Credit != nil {
		balance = fmt.Sprintf("Баланс %s: %.0f ₽", s.Cloud, *s.Credit*s.Rate)
		if selected != nil && selected.Dph > 0 {
			hours := max(0, (*s.Credit-selected.DownloadUSD)/selected.Dph)
			balance += fmt.Sprintf("\r\nПосле скачивания хватит примерно на %.1f ч аренды", hours)
		}
	}
	return balance
}

func (s SelectionData) RequirementsText() string {
	ram := "RAM от 62 ГБ"
	if s.Cloud == CloudQuickPod.Name() {
		ram = "RAM от 62 ГиБ (≈ 64 ГБ)"
	}
	return "1 видеокарта · видеопамять от 24 ГБ · " + ram + " · CPU от 16 потоков\r\n" +
		"CUDA от 13 · сеть от 300 Мбит/с · надёжность от 90 % · диск от 150 ГБ\r\n" +
		"GPU sm_86/89/120 · процессор с AVX2 · прямой SSH. Нет обязательных данных — машина исключается."
}

func (s SelectionData) RejectionsText() string {
	if s.List.Rejected == 0 {
		if len(s.List.Offers) == 0 {
			return "Облако не вернуло предложений. Попробуйте обновить список позже."
		}
		return "Все полученные предложения прошли требования."
	}
	var reasons []string
	reasons = append(reasons, fmt.Sprintf("Не прошли требования: %d из %d предложений", s.List.Rejected, s.List.Rejected+len(s.List.Offers)))
	for _, r := range s.List.Reasons[:min(5, len(s.List.Reasons))] {
		reasons = append(reasons, fmt.Sprintf("%s — %d", readableRejection(r.Reason), r.Count))
	}
	return strings.Join(reasons, "\r\n")
}

func readableRejection(reason string) string {
	switch reason {
	case "GPU не равно 1":
		return "Количество видеокарт: нужно ровно 1"
	case "видеопамять < 24 ГБ":
		return "Видеопамять: меньше 24 ГБ"
	case "RAM < 64 ГБ":
		return "Оперативная память: меньше 64 ГБ"
	case "RAM < 62 ГБ":
		return "Оперативная память: меньше 62 ГиБ (≈ 64 ГБ)"
	case "CPU < 16 потоков":
		return "Процессор: меньше 16 потоков"
	case "CUDA < 13.0":
		return "Драйвер CUDA: версия ниже 13"
	case "сеть < 300 Мбит/с":
		return "Скорость сети: ниже 300 Мбит/с"
	case "надёжность < 90 %":
		return "Надёжность хоста: ниже 90 %"
	case "диск < 150 ГБ":
		return "Свободный диск: меньше 150 ГБ"
	default:
		return reason
	}
}

func (s SelectionData) RateSummary() string {
	if s.Rate <= 0 {
		return "Курс ЦБ: ещё не получен — цены в рублях пока недоступны"
	}
	date := s.RateDate
	if date == "" {
		date = "дата неизвестна"
	}
	text := fmt.Sprintf("ЦБ РФ: 1 $ = %.2f ₽ · курс от %s", s.Rate, date)
	if s.RateError != "" {
		return text + "\r\nЦБ недоступен — сохранённый курс. Запрос повторится автоматически и при обновлении списка."
	}
	if !s.RateChecked.IsZero() {
		return text + " · проверен в " + s.RateChecked.Local().Format("15:04")
	}
	return text + " · сохранённый курс, ожидается проверка ЦБ"
}

func Benchmark(o Offer) string {
	if o.Model != "" && o.Model != Model {
		if strings.EqualFold(shortGPU(o.GPU), "RTX 3090") && o.Model == profiles.GSQDFlash2 {
			return "RTX 3090: правки 498–625, код RU 363, текст RU 179 ток/с · Vision CPU"
		}
		return "для этого сочетания модели и GPU замера нет"
	}
	switch strings.ToUpper(shortGPU(o.GPU)) {
	case "RTX 3090 TI":
		return "замер на похожей машине: ~125 ток/с"
	case "RTX 3090":
		return "замер на похожей машине: ~117–118 ток/с"
	default:
		return "не мерили"
	}
}

func OfferCells(o Offer, rate float64) []string {
	bw := "нет данных"
	if validNumber(o.MemoryBW) && o.MemoryBW > 0 {
		bw = fmt.Sprintf("%.0f ГБ/с", o.MemoryBW)
	}
	pcie := "нет данных"
	if o.PCIe != "" && o.Lanes != "" {
		pcie = fmt.Sprintf("%s x%s", o.PCIe, strings.TrimPrefix(o.Lanes, "x"))
	}
	geo := o.Geo
	if geo == "" {
		geo = "нет данных"
	}
	ramUnit := "ГБ"
	if spec, ok := cloudSpecs[Cloud(o.Provider)]; ok {
		ramUnit = spec.RAMUnit
	}
	cuda := fmt.Sprintf("%.1f", o.CUDA)
	if o.CUDA <= 0 {
		cuda = "н/д"
	}
	return []string{o.GPU, fmt.Sprintf("%.1f ГБ · %s", o.VRAMMiB/1024, bw), fmt.Sprintf("%.0f %s", o.RAM, ramUnit),
		fmt.Sprintf("%d · %s", o.Threads, o.CPU), pcie, fmt.Sprintf("%.0f", o.Inet), fmt.Sprintf("%.1f %%", o.Reliability),
		cuda, geo, fmt.Sprintf("%.1f ₽/ч", o.Dph*rate), fmt.Sprintf("+%.0f ₽ на подъём", o.DownloadUSD*rate), Benchmark(o)}
}
