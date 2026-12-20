package app

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestComputeProgressStagesAndParsing(t *testing.T) {
	cases := []struct {
		name       string
		phase      string
		msg        string
		wantNil    bool
		wantStep   int
		wantPct    int
		wantLabel  string
		wantDetail string
	}{
		{name: "off", phase: "off", msg: "машин нет", wantNil: true},
		{name: "error", phase: "error", msg: "SSH недоступен", wantNil: true},
		{name: "unverified", phase: "unverified", msg: "offline", wantNil: true},
		{name: "checking", phase: "checking", msg: "проверяю машины облака", wantNil: true},
		{name: "selecting", phase: "selecting", msg: "выберите машину", wantNil: true},
		{name: "unknown", phase: "mystery", msg: "x", wantNil: true},

		{
			name:       "stopping",
			phase:      "stopping",
			msg:        "проверяю и удаляю машины (вручную)",
			wantStep:   0,
			wantPct:    0,
			wantLabel:  "Остановка сервера",
			wantDetail: "проверяю и удаляю машины",
		},
		{
			name:       "step1_renting",
			phase:      "renting",
			msg:        "арендую выбранную RTX 3090",
			wantStep:   1,
			wantPct:    10,
			wantLabel:  "Аренда GPU",
			wantDetail: "создание машины",
		},
		{
			name:       "step2_booting_initial",
			phase:      "booting",
			msg:        "машина качает образ и запускается (~5 мин)",
			wantStep:   2,
			wantPct:    15,
			wantLabel:  "Скачивание образа",
			wantDetail: "машина качает образ",
		},
		{
			name:       "step2_booting_image_0pct",
			phase:      "booting",
			msg:        "Vast #66959954: образ 0% (0.00/7.85 ГиБ · слоёв 0/16) · Pulling",
			wantStep:   2,
			wantPct:    15,
			wantLabel:  "Скачивание образа",
			wantDetail: "0.00/7.85 ГиБ · слоёв 0/16",
		},
		{
			name:       "step2_booting_image_50pct",
			phase:      "booting",
			msg:        "Vast #66959954: образ 50% (3.92/7.85 ГиБ · слоёв 8/16) · Download complete",
			wantStep:   2,
			wantPct:    27,
			wantLabel:  "Скачивание образа",
			wantDetail: "3.92/7.85 ГиБ · слоёв 8/16",
		},
		{
			name:       "step2_booting_image_100pct",
			phase:      "booting",
			msg:        "QuickPod #abc: образ 100% (7.85/7.85 ГиБ · слоёв 16/16)",
			wantStep:   2,
			wantPct:    40,
			wantLabel:  "Скачивание образа",
			wantDetail: "7.85/7.85 ГиБ · слоёв 16/16",
		},
		{
			name:       "step2_booting_image_clamped_over_100",
			phase:      "booting",
			msg:        "образ 140%",
			wantStep:   2,
			wantPct:    40,
			wantLabel:  "Скачивание образа",
			wantDetail: "образ 100%",
		},
		{
			name:       "step3_booting_ssh",
			phase:      "booting",
			msg:        "контейнер запущен, подключаюсь по SSH",
			wantStep:   3,
			wantPct:    42,
			wantLabel:  "Подключение по SSH",
			wantDetail: "подключаюсь по SSH",
		},
		{
			name:       "step3_booting_reconnect",
			phase:      "booting",
			msg:        "подключаюсь к машине 66959954",
			wantStep:   3,
			wantPct:    42,
			wantLabel:  "Подключение по SSH",
			wantDetail: "подключаюсь к машине",
		},
		{
			name:       "step3_booting_agent",
			phase:      "booting",
			msg:        "контейнер запускается",
			wantStep:   3,
			wantPct:    44,
			wantLabel:  "Запуск агента",
			wantDetail: "llmd",
		},
		{
			name:       "step4_downloading_zero",
			phase:      "downloading",
			msg:        "качаю модель: 0.0 из 28.2 ГБ, 0 МБ/с",
			wantStep:   4,
			wantPct:    45,
			wantLabel:  "Скачивание модели",
			wantDetail: "0.0 / 28.2 ГБ · 0 МБ/с",
		},
		{
			name:       "step4_downloading_mid",
			phase:      "downloading",
			msg:        "качаю модель: 14.1 из 28.2 ГБ, 145 МБ/с",
			wantStep:   4,
			wantPct:    65,
			wantLabel:  "Скачивание модели",
			wantDetail: "14.1 / 28.2 ГБ · 145 МБ/с",
		},
		{
			name:       "step4_downloading_full",
			phase:      "downloading",
			msg:        "качаю модель: 78.0 из 78.0 ГБ, 210 МБ/с",
			wantStep:   4,
			wantPct:    85,
			wantLabel:  "Скачивание модели",
			wantDetail: "78.0 / 78.0 ГБ · 210 МБ/с",
		},
		{
			name:       "step4_downloading_without_speed",
			phase:      "downloading",
			msg:        "качаю модель: 7.0 из 28.0 ГБ",
			wantStep:   4,
			wantPct:    55,
			wantLabel:  "Скачивание модели",
			wantDetail: "7.0 / 28.0 ГБ",
		},
		{
			name:       "step4_downloading_malformed_zero_total",
			phase:      "downloading",
			msg:        "качаю модель: 1.0 из 0.0 ГБ",
			wantStep:   4,
			wantPct:    45,
			wantLabel:  "Скачивание модели",
			wantDetail: "1.0 из 0.0 ГБ",
		},
		{
			name:       "step4_downloading_unparsed",
			phase:      "downloading",
			msg:        "качаю модель: подготовка потока",
			wantStep:   4,
			wantPct:    45,
			wantLabel:  "Скачивание модели",
			wantDetail: "подготовка потока",
		},
		{
			name:       "step5_preparing",
			phase:      "loading",
			msg:        "готовлю веса модели для движка (~2 мин)",
			wantStep:   5,
			wantPct:    88,
			wantLabel:  "Подготовка весов",
			wantDetail: "оптимизация",
		},
		{
			name:       "step5_loading_vram",
			phase:      "loading",
			msg:        "загружаю модель в память и GPU",
			wantStep:   5,
			wantPct:    94,
			wantLabel:  "Загрузка в VRAM",
			wantDetail: "GPU",
		},
		{
			name:       "step5_ready",
			phase:      "ready",
			msg:        "готово за 4м 12с",
			wantStep:   5,
			wantPct:    100,
			wantLabel:  "Готово",
			wantDetail: "готово за 4м 12с",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeProgress(tc.phase, tc.msg)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("ComputeProgress(%q, %q) = %+v, want nil", tc.phase, tc.msg, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ComputeProgress(%q, %q) = nil, want non-nil", tc.phase, tc.msg)
			}
			if got.TotalSteps != TotalStartupSteps {
				t.Fatalf("TotalSteps = %d, want %d", got.TotalSteps, TotalStartupSteps)
			}
			if got.Step != tc.wantStep {
				t.Fatalf("Step = %d, want %d", got.Step, tc.wantStep)
			}
			if got.Percent != tc.wantPct {
				t.Fatalf("Percent = %d, want %d", got.Percent, tc.wantPct)
			}
			if got.Label != tc.wantLabel {
				t.Fatalf("Label = %q, want %q", got.Label, tc.wantLabel)
			}
			if tc.wantDetail != "" && !strings.Contains(got.Detail, tc.wantDetail) {
				t.Fatalf("Detail = %q, want substring %q", got.Detail, tc.wantDetail)
			}
		})
	}
}

func TestComputeProgressIsMonotonicAcrossFullLifecycle(t *testing.T) {
	sequence := []struct{ phase, msg string }{
		{"renting", "арендую выбранную RTX 3090"},
		{"booting", "машина качает образ и запускается (~5 мин)"},
		{"booting", "Vast #1: образ 20% (1.50/7.50 ГиБ · слоёв 3/16)"},
		{"booting", "Vast #1: образ 80% (6.00/7.50 ГиБ · слоёв 13/16)"},
		{"booting", "Vast #1: образ 100% (7.50/7.50 ГиБ · слоёв 16/16)"},
		{"booting", "контейнер запущен, подключаюсь по SSH"},
		{"booting", "контейнер запускается"},
		{"downloading", "качаю модель: 0.0 из 28.2 ГБ, 50 МБ/с"},
		{"downloading", "качаю модель: 14.1 из 28.2 ГБ, 140 МБ/с"},
		{"downloading", "качаю модель: 28.2 из 28.2 ГБ, 160 МБ/с"},
		{"loading", "готовлю веса модели для движка (~2 мин)"},
		{"loading", "загружаю модель в память и GPU"},
		{"ready", "готово за 3м 40с"},
	}

	prevStep, prevPct := 0, -1
	for _, s := range sequence {
		p := ComputeProgress(s.phase, s.msg)
		if p == nil {
			t.Fatalf("unexpected nil progress for %s / %s", s.phase, s.msg)
		}
		if p.Step < prevStep {
			t.Fatalf("step regressed from %d to %d at %s / %s", prevStep, p.Step, s.phase, s.msg)
		}
		if p.Percent < prevPct {
			t.Fatalf("percent regressed from %d to %d at %s / %s", prevPct, p.Percent, s.phase, s.msg)
		}
		prevStep, prevPct = p.Step, p.Percent
	}
	if prevStep != 5 || prevPct != 100 {
		t.Fatalf("expected final progress step=5 pct=100, got step=%d pct=%d", prevStep, prevPct)
	}
}

func TestServerInfoPopulatesProgressAndHardwareMetadata(t *testing.T) {
	c := NewPanel(t.TempDir(), CloudVast)
	w := c.fleet.makeWorker(1)
	w.mu.Lock()
	w.st.ID = "66959954"
	w.st.Model = "qwen4-gsq-rco-iq3xxs-uncensored"
	w.st.GPU = "RTX 3090"
	w.st.Geo = "Germany, DE"
	w.st.VRAMGiB = 24
	w.st.RAMGB = 64
	w.st.Dph = 0.22
	w.phase = "downloading"
	w.message = "качаю модель: 14.1 из 28.2 ГБ, 120 МБ/с"
	w.mu.Unlock()

	info := w.serverInfo()
	if info.ModelLabel != "Qwen4 35B-A3B Uncensored" || !info.ModelVision {
		t.Fatalf("unexpected model metadata: label=%q vision=%v", info.ModelLabel, info.ModelVision)
	}
	if info.Geo != "Germany, DE" || info.VRAMGiB != 24 || info.RAMGB != 64 {
		t.Fatalf("unexpected hardware metadata: %+v", info)
	}
	if info.Progress == nil || info.Progress.Step != 4 || info.Progress.TotalSteps != 5 || info.Progress.Percent != 65 {
		t.Fatalf("unexpected progress: %+v", info.Progress)
	}

	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"progress":{`) || !strings.Contains(string(raw), `"vram_gib":24`) || !strings.Contains(string(raw), `"ram_gb":64`) {
		t.Fatalf("expected progress & hardware fields in JSON, got %s", string(raw))
	}
}
