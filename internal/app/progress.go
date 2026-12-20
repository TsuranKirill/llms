package app

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// TotalStartupSteps is the fixed number of startup stages shown in the UI and CLI.
const TotalStartupSteps = 5

// ServerProgress represents deterministic startup progress (1..5 steps, 0..100%) for one GPU server.
type ServerProgress struct {
	Step       int    `json:"step"`        // 1..5 during startup/ready, 0 during stopping
	TotalSteps int    `json:"total_steps"` // always TotalStartupSteps (5)
	Label      string `json:"label"`       // short human-readable stage name
	Percent    int    `json:"percent"`     // monotonic 0..100
	Detail     string `json:"detail,omitempty"`
}

var (
	imagePctRe      = regexp.MustCompile(`образ\s+(\d+)%(?:\s*\(([^)]+)\))?`)
	downloadModelRe = regexp.MustCompile(`(\d+(?:[.,]\d+)?)\s+из\s+(\d+(?:[.,]\d+)?)\s*(?:ГБ|GB)(?:[,\s]+(\d+(?:[.,]\d+)?)\s*(?:МБ/с|MB/s))?`)
)

// ComputeProgress maps a worker's phase and status message into a 5-step progress snapshot.
// Returns nil for idle/error states where a progress bar should not be shown.
func ComputeProgress(phase, msg string) *ServerProgress {
	trimmed := strings.TrimSpace(msg)
	low := strings.ToLower(trimmed)

	switch phase {
	case "", "off", "checking", "selecting", "error", "unverified":
		return nil

	case "stopping":
		return &ServerProgress{
			Step:       0,
			TotalSteps: TotalStartupSteps,
			Label:      "Остановка сервера",
			Percent:    0,
			Detail:     trimmed,
		}

	case "renting":
		return &ServerProgress{
			Step:       1,
			TotalSteps: TotalStartupSteps,
			Label:      "Аренда GPU",
			Percent:    10,
			Detail:     "создание машины в облаке",
		}

	case "booting":
		// Step 3: container is running, connecting over SSH or waiting for llmd agent.
		if strings.Contains(low, "контейнер запускается") {
			return &ServerProgress{
				Step:       3,
				TotalSteps: TotalStartupSteps,
				Label:      "Запуск агента",
				Percent:    44,
				Detail:     "ожидание старта llmd в контейнере",
			}
		}
		if strings.Contains(low, "контейнер запущен") ||
			strings.Contains(low, "подключаюсь") ||
			strings.Contains(low, "ssh") ||
			strings.Contains(low, "туннел") {
			return &ServerProgress{
				Step:       3,
				TotalSteps: TotalStartupSteps,
				Label:      "Подключение по SSH",
				Percent:    42,
				Detail:     trimmed,
			}
		}

		// Step 2: pulling container image (15..40%).
		if m := imagePctRe.FindStringSubmatch(trimmed); m != nil {
			imgPct, _ := strconv.Atoi(m[1])
			imgPct = clampInt(imgPct, 0, 100)
			overall := 15 + (imgPct*25)/100
			detail := strings.TrimSpace(m[2])
			if detail == "" {
				detail = fmt.Sprintf("образ %d%%", imgPct)
			}
			return &ServerProgress{
				Step:       2,
				TotalSteps: TotalStartupSteps,
				Label:      "Скачивание образа",
				Percent:    overall,
				Detail:     detail,
			}
		}
		return &ServerProgress{
			Step:       2,
			TotalSteps: TotalStartupSteps,
			Label:      "Скачивание образа",
			Percent:    15,
			Detail:     trimmed,
		}

	case "downloading":
		// Step 4: downloading model weights (45..85%).
		if m := downloadModelRe.FindStringSubmatch(trimmed); m != nil {
			done, err1 := parseFloatLocale(m[1])
			total, err2 := parseFloatLocale(m[2])
			speed := strings.TrimSpace(m[3])
			if err1 == nil && err2 == nil && total > 0 {
				ratio := done / total
				if ratio < 0 {
					ratio = 0
				}
				if ratio > 1 {
					ratio = 1
				}
				overall := 45 + int(math.Round(ratio*40))
				detail := fmt.Sprintf("%.1f / %.1f ГБ", done, total)
				if speed != "" {
					detail += " · " + speed + " МБ/с"
				}
				return &ServerProgress{
					Step:       4,
					TotalSteps: TotalStartupSteps,
					Label:      "Скачивание модели",
					Percent:    overall,
					Detail:     detail,
				}
			}
		}
		detail := strings.TrimSpace(strings.TrimPrefix(trimmed, "качаю модель:"))
		if detail == "" {
			detail = trimmed
		}
		return &ServerProgress{
			Step:       4,
			TotalSteps: TotalStartupSteps,
			Label:      "Скачивание модели",
			Percent:    45,
			Detail:     detail,
		}

	case "loading":
		// Step 5a/5b: preparing weights (88%) -> loading into RAM/VRAM (94%).
		if strings.Contains(low, "готовлю") || strings.Contains(low, "подготов") {
			return &ServerProgress{
				Step:       5,
				TotalSteps: TotalStartupSteps,
				Label:      "Подготовка весов",
				Percent:    88,
				Detail:     "оптимизация весов (~2 мин)",
			}
		}
		return &ServerProgress{
			Step:       5,
			TotalSteps: TotalStartupSteps,
			Label:      "Загрузка в VRAM",
			Percent:    94,
			Detail:     "загрузка модели в память и GPU",
		}

	case "ready":
		return &ServerProgress{
			Step:       5,
			TotalSteps: TotalStartupSteps,
			Label:      "Готово",
			Percent:    100,
			Detail:     trimmed,
		}

	default:
		return nil
	}
}

func parseFloatLocale(s string) (float64, error) {
	return strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(s), ",", "."), 64)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
