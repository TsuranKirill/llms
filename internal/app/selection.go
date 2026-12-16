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
	all, err := c.p.Offers(ctx)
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
