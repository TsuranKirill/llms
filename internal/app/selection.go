package app

import (
	"context"
	"fmt"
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
	return c.selectionForModel(ctx, "")
}

func (c *Core) fetchOffers(ctx context.Context, model string) ([]Offer, error) {
	if mp, ok := c.p.(ModelOfferProvider); ok {
		return mp.OffersForModel(ctx, model)
	}
	return c.p.Offers(ctx)
}

func (c *Core) selectionForModel(ctx context.Context, model string) (SelectionData, error) {
	_ = c.refreshRate(ctx) // every Up and Refresh rechecks CBR; a marked cache may be used on failure
	if err := ctx.Err(); err != nil {
		return SelectionData{}, err
	}
	if c.Config().UsdRub <= 0 {
		return SelectionData{}, fmt.Errorf("курс ЦБ пока не получен. Проверьте интернет и повторите попытку, чтобы рассчитать цены в рублях")
	}
	c.mu.Lock()
	blocked := c.blockedLocked()
	c.mu.Unlock()
	all, err := c.fetchOffers(ctx, model)
	if err != nil {
		return SelectionData{}, err
	}
	cfg := c.Config()
	d := SelectionData{Cloud: c.p.Name(), List: FilterOffersForModel(all, blocked, model), Rate: cfg.UsdRub, RateDate: cfg.RateDate}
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

func Benchmark(o Offer) string {
	gpu := strings.ToUpper(shortGPU(o.GPU))
	model := o.Model
	if model == "" {
		model = Model
	}
	switch {
	case profiles.IsNemochonk(model):
		switch gpu {
		case "RTX 3090", "RTX 3090 TI":
			return "RTX 3090: ~80-87 ток/с · 256K KV 0.8 ГБ · Vision CPU"
		case "RTX 5090":
			return "RTX 5090: ~214 ток/с (замер Strata) · Vision CPU"
		default:
			return "для этого сочетания модели и GPU замера нет"
		}
	case profiles.IsGlimmer(model):
		switch gpu {
		case "RTX 3090", "RTX 3090 TI":
			return "RTX 3090: ~93 ток/с (правки до 405) · DFlash 2 · 256K Q8_0 · Vision CPU"
		case "RTX 4090":
			return "RTX 4090: ~137 ток/с (замер Strata) · DFlash 2 · Vision CPU"
		case "RTX 5090":
			return "RTX 5090: ~210 ток/с (замер Strata) · DFlash 2 · Vision CPU"
		default:
			return "для этого сочетания модели и GPU замера нет"
		}
	case profiles.IsDSV41(model):
		switch {
		case gpu == "RTX 3090" || gpu == "RTX 3090 TI":
			return "RTX 3090: ~22-27 ток/с · DSpark-3 · 256K FP4 KV · Vision CPU"
		case gpu == "RTX 4090" || gpu == "RTX 4090 D" || gpu == "RTX 4090D":
			return "RTX 4090: ~17-25 ток/с · DSpark-3 · 256K FP4 KV · Vision CPU"
		case gpu == "RTX 5090":
			return "RTX 5090: ~57-91 ток/с · DSpark-3 · 256K FP4 KV · Vision CPU"
		case strings.Contains(gpu, "PRO 6000"):
			return "RTX PRO 6000: ~117-211 ток/с · DSpark-3 · 256K FP4 KV · Vision CPU"
		default:
			return "для этого сочетания модели и GPU замера нет"
		}
	case profiles.IsQwen4(model):
		if gpu == "RTX 3090" || gpu == "RTX 3090 TI" {
			return "RTX 3090: ~307 ток/с (правки до 422) · DFlash 2 · Vision CPU"
		}
		return "для этого сочетания модели и GPU замера нет"
	default:
		return "не мерили"
	}
}
