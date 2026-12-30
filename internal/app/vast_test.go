package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

func testVast(t *testing.T, handler http.HandlerFunc) *Vast {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	v := newVast(func() string { return "private-key" }, func(string, ...any) {})
	v.Base = srv.URL
	v.Pause = time.Millisecond
	v.Sleep = func(context.Context, time.Duration) error { return nil }
	return v
}

func TestVastSearch(t *testing.T) {
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-key" || strings.Contains(r.Header.Get("User-Agent"), "Go-http") {
			t.Error("headers")
		}
		if r.Method != "POST" || r.URL.Path != "/v0/bundles/" {
			t.Errorf("search %s %s", r.Method, r.URL.Path)
		}
		var q map[string]any
		json.NewDecoder(r.Body).Decode(&q)
		if q["allocated_storage"] != float64(profiles.MinOfferDiskGB()) || num(q["limit"]) < 400 || num(object(q["reliability"])["gte"]) != .9 || q["type"] != "on-demand" {
			t.Errorf("query %v", q)
		}
		for _, field := range []string{"num_gpus", "rentable", "rented", "disk_space", "gpu_ram", "cpu_ram", "cpu_cores_effective", "cuda_max_good", "compute_cap", "inet_down", "direct_port_count"} {
			if q[field] == nil {
				t.Errorf("missing hard filter %s", field)
			}
		}
		io.WriteString(w, `{"offers":[{"id":123,"machine_id":7,"gpu_name":"RTX 3090 Ti","gpu_ram":24564,"gpu_mem_bw":1008,"cpu_ram":64000,"cpu_cores_effective":16,"cpu_name":"EPYC","cuda_max_good":13.1,"compute_cap":860,"pci_gen":4,"gpu_lanes":8,"inet_down":300,"reliability":0.9,"disk_space":150,"direct_port_count":1,"num_gpus":1,"geolocation":"SE","dph_total":0.3,"inet_down_cost":0.004}]}`)
	})
	all, err := v.Offers(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("offers %v %v", all, err)
	}
	o := all[0]
	if o.ID != "123" || o.RAM != 64 || o.Reliability != 90 || o.DownloadUSD != modelGB*0.004 || len(FilterOffers(all, nil).Offers) != 1 {
		t.Fatalf("normalized offer %+v", o)
	}
}

func TestVastSearchForDeepSeek(t *testing.T) {
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		var q map[string]any
		json.NewDecoder(r.Body).Decode(&q)
		req := profiles.Requirements(profiles.DeepSeekV41Flash)
		if num(q["allocated_storage"]) != float64(req.DiskGB) {
			t.Errorf("allocated_storage = %v, want %d", q["allocated_storage"], req.DiskGB)
		}
		if num(object(q["disk_space"])["gte"]) != float64(req.DiskGB) {
			t.Errorf("disk_space.gte = %v, want %d", q["disk_space"], req.DiskGB)
		}
		if num(object(q["cpu_ram"])["gte"]) != req.MinRAMGB*1000 {
			t.Errorf("cpu_ram.gte = %v, want %.0f", q["cpu_ram"], req.MinRAMGB*1000)
		}
		if num(object(q["inet_down"])["gte"]) != req.MinInetMbps {
			t.Errorf("inet_down.gte = %v, want %.0f", q["inet_down"], req.MinInetMbps)
		}
		if num(object(q["disk_bw"])["gte"]) != req.MinDiskBWMBs {
			t.Errorf("disk_bw.gte = %v, want %.0f", q["disk_bw"], req.MinDiskBWMBs)
		}
		io.WriteString(w, `{"offers":[{"id":456,"machine_id":9,"gpu_name":"RTX 3090","gpu_ram":24576,"gpu_mem_bw":936,"cpu_ram":128000,"cpu_cores_effective":16,"cpu_name":"EPYC","cuda_max_good":13.0,"compute_cap":860,"pci_gen":4,"gpu_lanes":16,"inet_down":2200,"disk_bw":3200,"reliability":0.98,"disk_space":400,"direct_port_count":2,"num_gpus":1,"geolocation":"CA","dph_total":0.45,"inet_down_cost":0.004}]}`)
	})
	all, err := v.OffersForModel(context.Background(), profiles.DeepSeekV41Flash)
	if err != nil || len(all) != 1 {
		t.Fatalf("offers %v %v", all, err)
	}
	if all[0].DiskBW != 3200 || len(FilterOffersForModel(all, nil, profiles.DeepSeekV41Flash).Offers) != 1 {
		t.Fatalf("normalized DeepSeek offer %+v", all[0])
	}
}

func TestVastAllPagesAndSSH(t *testing.T) {
	requests := 0
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v1/instances/" {
			t.Error(r.URL.Path)
		}
		if requests%2 == 1 {
			io.WriteString(w, `{"success":true,"next_token":"a+b/c=","instances":[{"id":1,"label":"foreign"}]}`)
		} else {
			if r.URL.Query().Get("after_token") != "a+b/c=" {
				t.Error("pagination token")
			}
			io.WriteString(w, `{"success":true,"next_token":null,"instances":[{"id":9007199254740993,"label":"llms-vast","actual_status":"running","public_ipaddr":"1.2.3.4","ports":{"22/tcp":[{"HostPort":"40022"}]}}]}`)
		}
	})
	all, err := v.Pods(context.Background())
	if err != nil || len(all) != 2 || all[1].UUID != "9007199254740993" {
		t.Fatalf("pages %v %v", all, err)
	}
	if v.Owns(all[0]) || !v.Owns(all[1]) {
		t.Error("ownership")
	}
	if addr, err := v.SSHAddress(all[1]); err != nil || addr != "1.2.3.4:40022" {
		t.Fatalf("SSH %s %v", addr, err)
	}
}

func TestVastPartialListFails(t *testing.T) {
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after_token") == "" {
			io.WriteString(w, `{"next_token":"two","instances":[]}`)
		} else {
			http.Error(w, "no", 401)
		}
	})
	if all, err := v.Pods(context.Background()); err == nil || all != nil {
		t.Fatalf("partial inventory %v %v", all, err)
	}
}

func TestVast429DeleteAnd404(t *testing.T) {
	for _, header := range []string{"", "2", "17"} {
		t.Run(header, func(t *testing.T) {
			calls := 0
			var waited time.Duration
			v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "DELETE" {
					t.Error(r.Method)
				}
				if calls == 1 {
					w.Header().Set("Retry-After", header)
					w.WriteHeader(429)
				} else {
					w.WriteHeader(404)
				}
			})
			v.Sleep = func(_ context.Context, d time.Duration) error { waited = d; return nil }
			if err := v.Destroy(context.Background(), "123"); err != nil || calls != 2 {
				t.Fatalf("delete %v attempts %d", err, calls)
			}
			want := 10 * time.Second
			if header == "17" {
				want = 17 * time.Second
			}
			if waited != want {
				t.Errorf("wait %s expected %s", waited, want)
			}
		})
	}
	now := time.Now().UTC().Truncate(time.Second)
	if retryAfter(now.Add(20*time.Second).Format(http.TimeFormat), now) != 20*time.Second {
		t.Error("HTTP date Retry-After")
	}
}

func TestVastRentRequestAndLostAnswer(t *testing.T) {
	_, pub, err := loadKey(filepath.Join(t.TempDir(), "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	opts := RentOptions{PublicKeyB64: base64.StdEncoding.EncodeToString([]byte(pub))}
	for _, status := range []int{200, 500, 0, 400} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			puts, lists := 0, 0
			v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v0/ssh":
					io.WriteString(w, `[]`)
				case "/v0/users/current/":
					io.WriteString(w, `{"credit":9}`)
				case "/v1/instances/":
					lists++
					if puts > 0 && status != 400 {
						io.WriteString(w, `{"instances":[{"id":22,"machine_id":1,"label":"llms-vast"}]}`)
					} else {
						io.WriteString(w, `{"instances":[]}`)
					}
				case "/v0/asks/101/":
					puts++
					var b map[string]any
					json.NewDecoder(r.Body).Decode(&b)
					if r.Method != "PUT" || b["runtype"] != "ssh_direc ssh_proxy" || b["image"] != defaultImage || b["label"] != VastLabel || b["disk"] != float64(profiles.Requirements(profiles.GSQDFlash2).DiskGB) || b["args"] != nil {
						t.Errorf("rent %v", b)
					}
					if !strings.Contains(str(b["onstart"]), "echo '"+pub+"'") || !strings.Contains(str(b["onstart"]), "export LLMS_MODEL="+profiles.GSQDFlash2+";") || !strings.Contains(str(b["onstart"]), "nohup /usr/local/bin/llmd") || b["env"] != "-e PUBKEY_B64="+opts.PublicKeyB64+" -e LLMS_MODEL="+profiles.GSQDFlash2 {
						t.Error("key or startup")
					}
					if status == 0 {
						conn, _, _ := w.(http.Hijacker).Hijack()
						conn.Close()
						return
					}
					w.WriteHeader(status)
					if status == 200 {
						io.WriteString(w, `{"success":true,"new_contract":22}`)
					} else if status == 400 {
						io.WriteString(w, `{"error":"no_such_ask"}`)
					}
				default:
					t.Error(r.URL.Path)
				}
			})
			o := goodOffer()
			o.Provider = "vast"
			id, err := v.Rent(context.Background(), o.forModel(profiles.GSQDFlash2), opts)
			if puts != 1 {
				t.Fatalf("paid request repeated %d times", puts)
			}
			if status == 400 {
				if !errors.Is(err, ErrOfferUnavailable) || id != "" {
					t.Fatalf("busy %s %v", id, err)
				}
			} else if id != "22" || err != nil {
				t.Fatalf("lost answer reconciliation %s %v lists %d", id, err, lists)
			}
		})
	}
}

func TestVastLowOrMissingCreditRentsNothing(t *testing.T) {
	for _, body := range []string{`{"credit":0.1}`, `{}`, `{"credit":"NaN"}`} {
		puts := 0
		v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PUT" {
				puts++
			}
			io.WriteString(w, body)
		})
		if _, err := v.Rent(context.Background(), goodOffer(), RentOptions{}); err == nil || puts != 0 {
			t.Fatalf("credit %s err %v puts %d", body, err, puts)
		}
	}
}

func TestVastLostAnswerWithoutInstanceDoesNotRetry(t *testing.T) {
	_, pub, _ := loadKey(filepath.Join(t.TempDir(), "key.pem"))
	puts := 0
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/ssh":
			io.WriteString(w, `[]`)
		case "/v0/users/current/":
			io.WriteString(w, `{"credit":9}`)
		case "/v1/instances/":
			io.WriteString(w, `{"instances":[]}`)
		default:
			puts++
			w.WriteHeader(500)
		}
	})
	if id, err := v.Rent(context.Background(), goodOffer(), RentOptions{PublicKeyB64: base64.StdEncoding.EncodeToString([]byte(pub))}); err == nil || id != "" || puts != 1 {
		t.Fatalf("%s %v puts %d", id, err, puts)
	}
}

func TestHTTPErrorHTMLFormatting(t *testing.T) {
	cf403 := &HTTPError{Status: 403, Body: "<!DOCTYPE html>\n<!--[if lt IE 7]> <html class=\"no-js ie6 oldie\" lang=\"en-US\"> <![endif]-->"}
	if got := cf403.Error(); !strings.Contains(got, "WAF") || strings.Contains(got, "<!DOCTYPE") {
		t.Fatalf("403 HTML must be summarized cleanly, got: %q", got)
	}
	html502 := &HTTPError{Status: 502, Body: "<html><body>502 Bad Gateway</body></html>"}
	if got := html502.Error(); !strings.Contains(got, "HTML") || strings.Contains(got, "<html>") {
		t.Fatalf("502 HTML must be summarized cleanly, got: %q", got)
	}
	json403 := &HTTPError{Status: 403, Body: `{"error":"invalid api key"}`}
	if got := json403.Error(); got != `HTTP 403: {"error":"invalid api key"}` {
		t.Fatalf("JSON 403 must stay intact, got: %q", got)
	}
}

func TestQuickPodAndVastRecoverOnStaleHTML403(t *testing.T) {
	const cfPage = "<!DOCTYPE html>\n<html class=\"no-js\" lang=\"en-US\"><body>Access denied</body></html>"

	// 1. QuickPod GET recovers on the 2nd attempt after dropping idle connections on HTML 403.
	qpHits := 0
	qpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qpHits++
		if qpHits == 1 {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, cfPage)
			return
		}
		io.WriteString(w, `{"credit":"4.22"}`)
	}))
	defer qpSrv.Close()
	qp := newQuickPod(func() string { return "secret" }, func(string, ...any) {})
	qp.Base = qpSrv.URL
	qp.HTTP = qpSrv.Client()
	qp.Sleep = func(context.Context, time.Duration) error { return nil }
	credit, err := qp.Credit(context.Background())
	if err != nil || credit != 4.22 || qpHits != 2 {
		t.Fatalf("QuickPod GET should recover once on HTML 403: credit=%v err=%v hits=%d", credit, err, qpHits)
	}

	// 2. QuickPod JSON 403 (bad key) must NOT retry.
	qpHits = 0
	qpJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qpHits++
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"detail":"bad key"}`)
	}))
	defer qpJSONSrv.Close()
	qp.Base = qpJSONSrv.URL
	qp.HTTP = qpJSONSrv.Client()
	if _, err := qp.Credit(context.Background()); err == nil || qpHits != 1 {
		t.Fatalf("QuickPod JSON 403 must fail immediately without retry: err=%v hits=%d", err, qpHits)
	}

	// 3. Vast GET recovers on the 2nd attempt after HTML 403; persistent HTML 403 stops at 2 attempts.
	vHits := 0
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		vHits++
		if vHits == 1 {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, cfPage)
			return
		}
		io.WriteString(w, `{"credit":1.5}`)
	})
	if got, err := v.Credit(context.Background()); err != nil || got != 1.5 || vHits != 2 {
		t.Fatalf("Vast GET should recover once on HTML 403: credit=%v err=%v hits=%d", got, err, vHits)
	}
	vHits = 0
	vFail := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		vHits++
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, cfPage)
	})
	if _, err := vFail.Credit(context.Background()); err == nil || vHits != 2 || !strings.Contains(err.Error(), "WAF") {
		t.Fatalf("Vast persistent HTML 403 must stop after 2 attempts with clean error: err=%v hits=%d", err, vHits)
	}
}
