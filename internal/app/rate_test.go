package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func bankXML(value string) string {
	return `<ValCurs Date="10.10.2026"><Valute ID="R01235"><CharCode>USD</CharCode><Nominal>1</Nominal><Value>` + value + `</Value></Valute></ValCurs>`
}

func TestDollarRateCannotUseAnotherCurrencyOrInvalidData(t *testing.T) {
	for _, tc := range []struct {
		name, xml string
		want      float64
	}{
		{"USD", bankXML("84,9048"), 84.9048},
		{"nominal", strings.Replace(bankXML("849,048"), "<Nominal>1", "<Nominal>10", 1), 84.9048},
		{"windows1251 names", strings.Replace(bankXML("84,9048"), "<CharCode>", "<Name>\xc4\xee\xeb\xeb\xe0\xf0</Name><CharCode>", 1), 84.9048},
		{"missing USD value before EUR", `<ValCurs Date="10.10.2026"><Valute><CharCode>USD</CharCode><Nominal>1</Nominal></Valute><Valute><CharCode>EUR</CharCode><Nominal>1</Nominal><Value>99,10</Value></Valute></ValCurs>`, 0},
		{"no USD", strings.Replace(bankXML("84,9048"), "USD", "EUR", 1), 0},
		{"zero", bankXML("0"), 0},
		{"invalid value", bankXML("NaN"), 0},
		{"invalid nominal", strings.Replace(bankXML("84,9048"), "<Nominal>1", "<Nominal>0", 1), 0},
		{"missing date", strings.Replace(bankXML("84,9048"), ` Date="10.10.2026"`, "", 1), 0},
		{"invalid date", strings.Replace(bankXML("84,9048"), "10.10.2026", "31.02.2026", 1), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rate, date, err := parseDollarRate([]byte(tc.xml))
			if tc.want == 0 {
				if err == nil || rate != 0 {
					t.Fatalf("invalid bank data accepted: %v, %v", rate, err)
				}
			} else if err != nil || rate != tc.want || date != "10.10.2026" {
				t.Fatalf("rate %v date %q err %v", rate, date, err)
			}
		})
	}
}

func TestSelectionRefreshesRateAndMarksCache(t *testing.T) {
	var requests atomic.Int32
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if r.UserAgent() == "" || strings.HasPrefix(r.UserAgent(), "Go-http") {
			t.Error("CBR request has no application User-Agent")
		}
		if n == 3 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, bankXML(fmt.Sprintf("%d,00", 80+n)))
	}))
	defer bank.Close()
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.rates = bank.URL
	if hint := c.loadConfig(); hint != "" {
		t.Fatal(hint)
	}
	var previous time.Time
	for i, want := range []float64{81, 82, 82, 84} {
		d, err := c.selection(context.Background())
		if err != nil || d.Rate != want || d.RateDate != "10.10.2026" || d.RateChecked.IsZero() {
			t.Fatalf("refresh %d: %+v, %v", i, d, err)
		}
		if i == 2 {
			if d.RateError == "" || d.RateChecked != previous || !strings.Contains(d.RateSummary(), "сохранённый курс") {
				t.Fatal("failed refresh does not identify its last known fallback")
			}
		} else if d.RateError != "" || !strings.Contains(d.RateSummary(), "проверен в") {
			t.Fatal("successful refresh is not distinguished from the cache")
		}
		previous = d.RateChecked
	}
	if requests.Load() != 4 {
		t.Fatal("opening and each refresh must request CBR")
	}
	c.mu.Lock()
	c.lastRateAttempt = time.Now().Add(-2 * time.Hour)
	c.mu.Unlock()
	c.Tick()
	if requests.Load() != 5 || c.Config().UsdRub != 85 {
		t.Fatal("long-running application did not refresh the rate")
	}
}

func TestFirstStartHasNoPrefilledRateAndCannotRentWithoutOne(t *testing.T) {
	for _, cloud := range []Cloud{CloudVast, CloudQuickPod} {
		if defaultConfigFor(cloud).UsdRub != 0 {
			t.Fatal("first start has a fabricated rate")
		}
	}
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer bank.Close()
	rig := newRig(t, "", "ready")
	c := rig.core()
	c.rates = bank.URL
	c.Startup()
	c.tasks.Wait()
	c.Up()
	if v := c.View(); v.Cfg.UsdRub != 0 || v.Phase != "error" || !strings.Contains(v.Message, "курс ЦБ пока не получен") {
		t.Fatalf("first unavailable rate must offer a retry, not show zero prices: %+v", v)
	}
	rig.fake.mu.Lock()
	defer rig.fake.mu.Unlock()
	if len(rig.fake.rented) != 0 || len(rig.fake.pods) != 0 {
		t.Fatal("a machine was rented without a known rouble rate")
	}
}

func TestRateRefreshPreservesSettingsEditedWhileFetching(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			io.WriteString(w, bankXML("84,9048"))
		case <-r.Context().Done():
		}
	}))
	defer bank.Close()
	c := New(t.TempDir())
	c.rates = bank.URL
	done := make(chan error, 1)
	go func() { done <- c.refreshRate(context.Background()) }()
	<-started
	cfg := c.Config()
	cfg.LocalPort, cfg.Key, cfg.Autostart = 8189, "new-key", false
	c.setConfig(cfg)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := c.Config(); got.LocalPort != 8189 || got.Key != "new-key" || got.Autostart || got.UsdRub != 84.9048 {
		t.Fatal("rate refresh overwrote another setting")
	}
}

func TestRateRequestCanBeCancelled(t *testing.T) {
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer bank.Close()
	c := New(t.TempDir())
	c.rates = bank.URL
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.refreshRate(ctx); err == nil || ctx.Err() == nil || time.Since(start) > time.Second || c.Config().UsdRub != 0 {
		t.Fatal("cancelled request did not stop without inventing a rate")
	}
}
