(() => {
  const csrf = document.querySelector('meta[name="llms-csrf"]')?.content || "";

  const state = {
    status: null,
    offers: null,
    logs: [],
    configs: null,
    blocked: {},
    pendingRent: null,
    pendingDown: null,
    remoteTarget: null,
    offersLoadedOnce: false,
  };

  const $ = (id) => document.getElementById(id);

  function esc(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  }

  function toast(msg, kind = "ok") {
    const el = document.createElement("div");
    el.className = `toast toast-${kind}`;
    el.textContent = msg;
    $("toastStack").appendChild(el);
    setTimeout(() => el.remove(), 4200);
  }

  async function api(path, opts = {}) {
    const headers = { ...(opts.headers || {}) };
    if (opts.method && opts.method !== "GET") {
      headers["X-LLMS-Token"] = csrf;
      if (opts.body !== undefined) {
        headers["Content-Type"] = "application/json";
      }
    }
    const resp = await fetch(path, {
      ...opts,
      headers,
      body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    });
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok || data.ok === false) {
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function phaseClass(phase) {
    if (phase === "ready") return "pill-ok";
    if (phase === "error" || phase === "unverified") return "pill-err";
    if (phase === "off") return "pill-muted";
    return "pill-warn";
  }

  function phaseLabel(phase) {
    const map = {
      off: "Выключено", checking: "Проверка", selecting: "Выбор", renting: "Аренда",
      booting: "Запуск", downloading: "Скачивание", loading: "Загрузка",
      ready: "Работает", stopping: "Удаление", error: "Ошибка", unverified: "Не проверено",
    };
    return map[phase] || phase || "—";
  }

  function fmtRUB(v) {
    if (v === null || v === undefined || Number.isNaN(Number(v))) return "—";
    return `${Math.round(Number(v))} ₽`;
  }

  function fmtRUB1(v) {
    if (v === null || v === undefined || Number.isNaN(Number(v))) return "—";
    return `${Number(v).toFixed(1)} ₽`;
  }

  async function copyText(text, label) {
    try {
      await navigator.clipboard.writeText(text);
      toast(`${label} скопирован`);
    } catch {
      toast(`Не удалось скопировать: ${text}`, "err");
    }
  }

  // Tabs
  document.querySelectorAll(".tab").forEach((btn) => {
    btn.addEventListener("click", () => {
      document.querySelectorAll(".tab").forEach((b) => b.classList.remove("active"));
      document.querySelectorAll(".panel").forEach((p) => p.classList.remove("active"));
      btn.classList.add("active");
      $(`tab-${btn.dataset.tab}`).classList.add("active");
      if (btn.dataset.tab === "market" && !state.offersLoadedOnce) {
        loadOffers();
      }
      if (btn.dataset.tab === "settings" && !state.configs) {
        loadConfigs();
      }
    });
  });

  $("btnGoMarket").addEventListener("click", () => {
    document.querySelector('.tab[data-tab="market"]').click();
  });

  $("btnRefreshAll").addEventListener("click", async () => {
    try {
      const res = await api("/api/v1/refresh", { method: "POST", body: { cloud: "all" } });
      if (res.status) renderStatus(res.status);
      toast("Статус облаков обновлён");
    } catch (e) {
      toast(e.message, "err");
    }
  });

  $("rateChip").addEventListener("click", async () => {
    try {
      const res = await api("/api/v1/rate", { method: "POST", body: {} });
      if (res.status) renderStatus(res.status);
      toast("Курс ЦБ РФ обновлён");
    } catch (e) {
      toast(e.message, "err");
    }
  });

  function renderStatus(st) {
    state.status = st;
    $("appVersion").textContent = st.version ? `v${st.version}` : "";
    $("rateVal").textContent = st.usd_rub > 0 ? `${st.usd_rub.toFixed(2)} ₽/$` : "нет курса";
    if (st.usd_rub_date) $("rateChip").title = `Курс ЦБ от ${st.usd_rub_date} (нажмите для обновления)`;

    const vast = st.clouds?.vast;
    const qp = st.clouds?.quickpod;
    $("balVast").textContent = vast?.credit_rub != null ? fmtRUB(vast.credit_rub) : (vast?.credit_error ? "ошибка" : "—");
    $("balQuickpod").textContent = qp?.credit_rub != null ? fmtRUB(qp.credit_rub) : (qp?.credit_error ? "ошибка" : "—");

    // Populate model selector once
    const modelSel = $("offerModel");
    if (modelSel.options.length === 0 && Array.isArray(st.models)) {
      st.models.forEach((m) => {
        const opt = document.createElement("option");
        opt.value = m.id;
        opt.textContent = `${m.label} · ${m.id} (${m.download_gb} ГБ${m.vision ? ", Vision" : ""})`;
        modelSel.appendChild(opt);
      });
    }

    // Router & ZCode unified endpoint bar
    const rt = st.router || {};
    const routerURL = rt.base_url || (st.router_addr ? `http://${st.router_addr}/v1` : "http://127.0.0.1:17841/v1");
    const activeModels = rt.active_models || [];
    const upstreamsByKey = {};
    (rt.upstreams || []).forEach((u) => { upstreamsByKey[u.key] = u; });

    const zBadge = st.zcode_error
      ? `<span class="pill pill-err" title="${esc(st.zcode_error)}">ZCode: ошибка</span>`
      : st.zcode_pending
        ? `<span class="pill pill-warn">ZCode: ждёт закрытия для синка</span>`
        : `<span class="pill pill-ok">ZCode: провайдер LLMS</span>`;
    const modelsHtml = activeModels.length > 0
      ? activeModels.map((m) => `<span class="pill pill-ok mono">${esc(m.id)} · ${m.ready} серв.${m.inflight ? ` · занято ${m.inflight}` : ""}</span>`).join("")
      : `<span class="muted">Готовых моделей пока нет - выберите GPU во вкладке «Арендовать GPU»</span>`;

    $("routerBar").innerHTML = `
      <div class="router-info">
        <div class="router-title-row">
          <strong>Единый роутер ZCode</strong>
          <span class="pill ${rt.running ? "pill-ok" : "pill-err"}">${rt.running ? "Работает" : "Остановлен"}</span>
          <code class="mono">${esc(routerURL)}</code>
          ${zBadge}
        </div>
        <div class="router-models">${modelsHtml}</div>
      </div>
      <div class="btn-row">
        <button class="btn btn-sm" id="btnCopyRouterURL">Копировать URL</button>
        <button class="btn btn-sm" id="btnSyncZCode">Синхронизировать ZCode</button>
      </div>
    `;
    $("btnCopyRouterURL").addEventListener("click", () => copyText(routerURL, "URL роутера"));
    $("btnSyncZCode").addEventListener("click", async () => {
      try {
        const res = await api("/api/v1/zcode/sync", { method: "POST", body: {} });
        if (res.status) renderStatus(res.status);
        if (res.pending) toast("Закройте ZCode - синхронизация выполнится автоматически", "ok");
        else if (res.changed) toast("Конфиг ZCode обновлён на единый роутер LLMS");
        else toast("ZCode уже синхронизирован");
      } catch (e) { toast(e.message, "err"); }
    });

    // Cloud summary bars
    const barsEl = $("cloudBars");
    barsEl.innerHTML = "";
    const activeCards = [];

    (st.cloud_order || ["vast", "quickpod"]).forEach((cloudId) => {
      const rep = st.clouds?.[cloudId];
      if (!rep) return;
      const machines = rep.machines || [];
      const servers = (rep.servers || []).filter((srv) => srv.id || srv.phase !== "off");

      const bar = document.createElement("div");
      bar.className = "cloud-bar";
      bar.innerHTML = `
        <div>
          <span class="pill pill-${cloudId}">${esc(rep.cloud || cloudId)}</span>
          <span class="pill ${phaseClass(rep.phase)}">${esc(phaseLabel(rep.phase))}</span>
          <div class="muted" style="margin-top:6px;font-size:12px;">
            Баланс: <strong class="mono">${rep.credit_rub != null ? fmtRUB(rep.credit_rub) : "—"}</strong>
            ${rep.credit_usd != null ? `($${rep.credit_usd.toFixed(2)})` : ""} ·
            Машин: <strong class="mono">${machines.length}</strong>
            ${rep.blocked_count ? ` · Заблокировано: ${rep.blocked_count}` : ""}
          </div>
        </div>
        <div class="btn-row">
          ${machines.length > 0 ? `<button class="btn btn-danger btn-sm" data-down-all="${cloudId}">Погасить все</button>` : ""}
        </div>
      `;
      barsEl.appendChild(bar);

      servers.forEach((srv) => {
        const mach = machines.find((m) => m.pod_uuid === srv.id) || {};
        const routerKey = srv.router_key || `${cloudId}/${srv.number}`;
        const uStats = upstreamsByKey[routerKey] || {};
        const grafURL = `http://127.0.0.1:${srv.grafana_port}/d/llm-metrics`;
        const dphRub = st.usd_rub > 0 && srv.usd_per_hour > 0 ? `${(srv.usd_per_hour * st.usd_rub).toFixed(1)} ₽/ч ($${srv.usd_per_hour.toFixed(3)})` : "—";
        const inflightText = `${uStats.inflight || 0} в работе · ${uStats.requests_total || 0} всего`;
        activeCards.push(`
          <div class="server-card">
            <div class="server-top">
              <div>
                <span class="pill pill-${cloudId}">${esc(rep.cloud)} · #${srv.number}</span>
                <strong class="mono" style="margin-left:6px;">${esc(srv.gpu || mach.gpu || "GPU")}</strong>
                <span class="muted">${esc(mach.geo || "")}</span>
              </div>
              <span class="pill ${phaseClass(srv.phase)}">${esc(phaseLabel(srv.phase))}</span>
            </div>
            <div class="status-msg">${esc(srv.message || rep.message || "—")}</div>
            <div class="server-meta">
              <div><div class="kv-k">Модель</div><div class="kv-v mono">${esc(srv.model || rep.model)}</div></div>
              <div><div class="kv-k">Стоимость</div><div class="kv-v mono">${esc(dphRub)}</div></div>
              <div><div class="kv-k">Роутер (${esc(routerKey)})</div><div class="kv-v mono">${esc(inflightText)}</div></div>
              <div><div class="kv-k">ID машины</div><div class="kv-v mono">${esc(srv.id || "—")}</div></div>
            </div>
            <div class="btn-row">
              <button class="btn btn-sm" data-copy="${esc(srv.model || rep.model)}" data-copy-label="Имя модели">Копировать модель</button>
              <a class="btn btn-sm" href="${esc(grafURL)}" target="_blank" rel="noopener">Grafana :${srv.grafana_port}</a>
              <button class="btn btn-sm" data-remote-cloud="${cloudId}" data-remote-inst="${esc(srv.id || `slot-${srv.number}`)}">Логи / SSH</button>
              <button class="btn btn-sm" data-reconn-cloud="${cloudId}" data-reconn-inst="${esc(srv.id || `slot-${srv.number}`)}">Переподключить</button>
              <button class="btn btn-danger btn-sm" data-down-cloud="${cloudId}" data-down-inst="${esc(srv.id || `slot-${srv.number}`)}" data-down-label="${esc(rep.cloud)} #${srv.number} (${esc(srv.gpu || srv.id)})">Погасить</button>
            </div>
          </div>
        `);
      });
    });

    $("serversCount").textContent = String(st.active_machines || activeCards.length);
    const grid = $("serversGrid");
    if (activeCards.length === 0) {
      grid.innerHTML = `
        <div class="empty-state">
          <div style="font-size:16px;font-weight:600;margin-bottom:6px;">Активных GPU-серверов сейчас нет</div>
          <div class="muted" style="margin-bottom:14px;">Оплата облаков не идёт. Выберите GPU во вкладке «Арендовать GPU».</div>
          <button class="btn btn-primary" id="emptyGoMarket">Открыть рынок GPU</button>
        </div>`;
      $("emptyGoMarket").addEventListener("click", () => document.querySelector('.tab[data-tab="market"]').click());
    } else {
      grid.innerHTML = activeCards.join("");
    }

    // Wire dynamic buttons
    barsEl.querySelectorAll("[data-down-all]").forEach((b) => {
      b.addEventListener("click", () => openDownModal(b.dataset.downAll, "", true, `ВСЕ серверы в ${b.dataset.downAll}`));
    });
    grid.querySelectorAll("[data-copy]").forEach((b) => {
      b.addEventListener("click", () => copyText(b.dataset.copy, b.dataset.copyLabel));
    });
    grid.querySelectorAll("[data-reconn-cloud]").forEach((b) => {
      b.addEventListener("click", async () => {
        try {
          await api("/api/v1/reconnect", { method: "POST", body: { cloud: b.dataset.reconnCloud, instance: b.dataset.reconnInst } });
          toast("Запущено переподключение туннеля");
        } catch (e) { toast(e.message, "err"); }
      });
    });
    grid.querySelectorAll("[data-down-cloud]").forEach((b) => {
      b.addEventListener("click", () => openDownModal(b.dataset.downCloud, b.dataset.downInst, false, b.dataset.downLabel));
    });
    grid.querySelectorAll("[data-remote-cloud]").forEach((b) => {
      b.addEventListener("click", () => openRemoteModal(b.dataset.remoteCloud, b.dataset.remoteInst));
    });
  }

  // GPU Market
  async function loadOffers() {
    state.offersLoadedOnce = true;
    const cloud = $("offerCloud").value;
    const model = $("offerModel").value;
    $("offersSummary").textContent = "Запрашиваю предложения в облаках…";
    $("btnLoadOffers").disabled = true;
    try {
      const qs = new URLSearchParams({ cloud, model, limit: "300", rejected: "0" });
      const data = await api(`/api/v1/offers?${qs}`);
      state.offers = data;
      populateGPUFilter(data.offers || []);
      renderOffers();
    } catch (e) {
      $("offersSummary").textContent = "Ошибка загрузки предложений: " + e.message;
      toast(e.message, "err");
    } finally {
      $("btnLoadOffers").disabled = false;
    }
  }

  function populateGPUFilter(offers) {
    const sel = $("offerGPU");
    const prev = sel.value;
    const gpus = [...new Set(offers.map((o) => o.gpu))].sort();
    sel.innerHTML = `<option value="">Все GPU (${gpus.length})</option>` + gpus.map((g) => `<option value="${esc(g)}">${esc(g)}</option>`).join("");
    if (gpus.includes(prev)) sel.value = prev;
  }

  function renderOffers() {
    const data = state.offers;
    if (!data) return;
    const gpuFilter = $("offerGPU").value;
    const sortBy = $("offerSort").value;
    let rows = [...(data.offers || [])];
    if (gpuFilter) rows = rows.filter((o) => o.gpu === gpuFilter);
    rows.sort((a, b) => {
      if (sortBy === "gpu") {
        const cmp = String(a.gpu || "").localeCompare(String(b.gpu || ""), undefined, { numeric: true, sensitivity: "base" });
        if (cmp !== 0) return cmp;
        return (a.dph_rub || 0) - (b.dph_rub || 0);
      }
      if (sortBy === "bw") return (b.memory_bw_gbs || 0) - (a.memory_bw_gbs || 0) || (a.dph_rub || 0) - (b.dph_rub || 0);
      if (sortBy === "vram") return (b.vram_gib || 0) - (a.vram_gib || 0) || (a.dph_rub || 0) - (b.dph_rub || 0);
      if (sortBy === "inet") return (b.inet_mbps || 0) - (a.inet_mbps || 0) || (a.dph_rub || 0) - (b.dph_rub || 0);
      return (a.dph_rub || 0) - (b.dph_rub || 0);
    });

    $("offersSummary").textContent = `Показано: ${rows.length} из ${data.accepted_count} подходящих (всего опрошено ${data.total_raw}, отсеяно ${data.rejected_count}). Курс: ${data.usd_rub ? data.usd_rub.toFixed(2) + " ₽/$" : "—"}`;

    const errsEl = $("offersErrors");
    errsEl.innerHTML = Object.entries(data.errors || {})
      .map(([cl, msg]) => `<div class="alert-err">${esc(cl)}: ${esc(msg)}</div>`).join("");

    const tbody = $("offersBody");
    if (rows.length === 0) {
      tbody.innerHTML = `<tr><td colspan="11" class="muted" style="text-align:center;padding:24px;">Подходящих предложений не найдено.</td></tr>`;
    } else {
      tbody.innerHTML = rows.map((o) => `
        <tr>
          <td><span class="pill pill-${esc(o.cloud)}">${esc(o.cloud_name)}</span></td>
          <td><strong>${esc(o.gpu)}</strong><span class="subline mono">#${esc(o.id)}</span></td>
          <td class="mono"><strong>${fmtRUB1(o.dph_rub)}/ч</strong><span class="subline">$${o.dph_usd.toFixed(3)}/ч</span></td>
          <td class="mono">≈ ${fmtRUB(o.download_rub)}${esc(o.download_note || "")}</td>
          <td class="mono">${o.hours_left != null ? `${o.hours_left.toFixed(1)} ч` : "—"}</td>
          <td class="mono">${o.vram_gib.toFixed(0)} ГБ<span class="subline">${o.memory_bw_gbs ? Math.round(o.memory_bw_gbs) + " ГБ/с" : ""}</span></td>
          <td>${Math.round(o.ram_gb)} ${esc(o.ram_unit)} · ${o.threads}п<span class="subline">${esc(o.cpu)}</span></td>
          <td class="mono">${o.pcie ? `PCIe ${esc(o.pcie)} x${esc(o.lanes)}` : "—"}<span class="subline">${Math.round(o.inet_mbps)} Мбит/с</span></td>
          <td class="mono">${o.reliability_pct.toFixed(1)}%<span class="subline">CUDA ${o.cuda.toFixed(1)}</span></td>
          <td>${esc(o.geo)}</td>
          <td><button class="btn btn-primary btn-sm" data-rent-cloud="${esc(o.cloud)}" data-rent-id="${esc(o.id)}">Арендовать</button></td>
        </tr>
      `).join("");

      tbody.querySelectorAll("[data-rent-id]").forEach((b) => {
        b.addEventListener("click", () => {
          const offer = rows.find((x) => x.cloud === b.dataset.rentCloud && x.id === b.dataset.rentId);
          if (offer) openRentModal(offer);
        });
      });
    }

    // Rejections summary
    const rejBox = $("rejectionsBox");
    const rejBody = $("rejectionsBody");
    const parts = Object.entries(data.clouds || {}).map(([cl, rep]) => {
      const reasons = (rep.reasons || []).map((r) => `<li>${esc(r.reason)}: <strong class="mono">${r.count}</strong></li>`).join("");
      return `<div><strong>${esc(rep.cloud || cl)}</strong> (отсеяно ${rep.rejected_count} из ${rep.total_raw})<ul>${reasons || "<li class='muted'>нет</li>"}</ul></div>`;
    });
    if (parts.length > 0) {
      rejBody.innerHTML = parts.join("");
      rejBox.classList.remove("hidden");
    } else {
      rejBox.classList.add("hidden");
    }
  }

  $("btnLoadOffers").addEventListener("click", loadOffers);
  $("offerModel").addEventListener("change", loadOffers);
  $("offerCloud").addEventListener("change", loadOffers);
  $("offerGPU").addEventListener("change", renderOffers);
  $("offerSort").addEventListener("change", renderOffers);

  // Rent Modal (allows picking any compatible model and staying on the market tab to launch multiple GPUs in parallel)
  function openRentModal(offer) {
    const models = state.status?.models || [];
    const currentModel = $("offerModel").value;
    const isCompat = (m) => {
      const minRam = m.min_ram_gb || 0;
      const minDisk = offer.cloud === "quickpod" ? Math.max(m.disk_gb || 0, 150) : (m.disk_gb || 0);
      if (minRam > 0 && offer.ram_gb < minRam) return `нужно ≥${minRam} ГБ RAM`;
      if (minDisk > 0 && offer.free_disk_gb < minDisk) return `нужно ≥${minDisk} ГБ диска`;
      return "";
    };
    let selectedModel = currentModel;
    const currentInfo = models.find((m) => m.id === currentModel);
    if (currentInfo && isCompat(currentInfo)) {
      const firstOk = models.find((m) => !isCompat(m));
      if (firstOk) selectedModel = firstOk.id;
    }
    state.pendingRent = { offer, model: selectedModel };
    const modelOptions = models.map((m) => {
      const why = isCompat(m);
      return `<option value="${esc(m.id)}" ${m.id === selectedModel ? "selected" : ""} ${why ? "disabled" : ""}>${esc(m.label)} · ${esc(m.id)} (${m.download_gb} ГБ${m.vision ? ", Vision" : ""}${why ? " · " + esc(why) : ""})</option>`;
    }).join("");
    $("rentModalBody").innerHTML = `
      <div>Облако: <span class="pill pill-${esc(offer.cloud)}">${esc(offer.cloud_name)}</span></div>
      <label class="field">
        <span>Модель для запуска на этом сервере</span>
        <select id="rentModalModel">${modelOptions || `<option value="${esc(selectedModel)}">${esc(selectedModel)}</option>`}</select>
      </label>
      <div>Сервер: <strong>${esc(offer.gpu)}</strong> (${esc(offer.geo)}, #${esc(offer.id)})</div>
      <div>CPU / RAM / Диск: ${esc(offer.cpu)} · ${offer.threads} потоков · ${Math.round(offer.ram_gb)} ${esc(offer.ram_unit)} · ${Math.round(offer.free_disk_gb)} ГБ</div>
      <div class="status-msg">
        Аренда: <strong class="mono">${fmtRUB1(offer.dph_rub)}/ч</strong> ·
        Скачивание: <strong class="mono">≈ ${fmtRUB(offer.download_rub)}</strong>
        ${offer.hours_left != null ? ` · Баланса хватит на <strong class="mono">~${offer.hours_left.toFixed(1)} ч</strong>` : ""}
      </div>
    `;
    const sel = $("rentModalModel");
    if (sel) sel.addEventListener("change", () => { if (state.pendingRent) state.pendingRent.model = sel.value; });
    $("rentModal").classList.remove("hidden");
  }
  $("rentCancel").addEventListener("click", () => $("rentModal").classList.add("hidden"));
  $("rentConfirm").addEventListener("click", async () => {
    const p = state.pendingRent;
    if (!p) return;
    $("rentConfirm").disabled = true;
    try {
      const res = await api("/api/v1/up", {
        method: "POST",
        body: { cloud: p.offer.cloud, offer_id: p.offer.id, model: p.model },
      });
      if (res.status) renderStatus(res.status);
      $("rentModal").classList.add("hidden");
      toast(`Аренда запущена: ${p.offer.gpu} · ${p.model} (${p.offer.cloud_name}). Можно заказать ещё сервер или перейти на «Серверы».`);
    } catch (e) {
      toast(e.message, "err");
    } finally {
      $("rentConfirm").disabled = false;
    }
  });

  // Down Modal
  function openDownModal(cloud, instance, all, label) {
    state.pendingDown = { cloud, instance, all };
    $("downModalBody").innerHTML = `<div>Будет удалён: <strong>${esc(label)}</strong>.</div><div class="muted">Оплата остановится после подтверждения через API облака.</div>`;
    $("downModal").classList.remove("hidden");
  }
  $("downCancel").addEventListener("click", () => $("downModal").classList.add("hidden"));
  $("downConfirm").addEventListener("click", async () => {
    const p = state.pendingDown;
    if (!p) return;
    $("downConfirm").disabled = true;
    try {
      const res = await api("/api/v1/down", { method: "POST", body: p });
      if (res.status) renderStatus(res.status);
      $("downModal").classList.add("hidden");
      toast("Машина удалена, оплата остановлена");
    } catch (e) {
      toast(e.message, "err");
    } finally {
      $("downConfirm").disabled = false;
    }
  });

  // Remote Logs / SSH Modal
  async function fetchRemoteLogs() {
    if (!state.remoteTarget) return;
    const { cloud, instance } = state.remoteTarget;
    $("remoteConsole").textContent = "Читаю логи внутри контейнера…";
    try {
      const qs = new URLSearchParams({ cloud, instance, tail: "80" });
      const res = await api(`/api/v1/remote-logs?${qs}`);
      $("remoteConsole").textContent = res.output || "(пусто)";
    } catch (e) {
      $("remoteConsole").textContent = "Ошибка: " + e.message;
    }
  }
  function openRemoteModal(cloud, instance) {
    state.remoteTarget = { cloud, instance };
    $("remoteModalTitle").textContent = `Контейнер · ${cloud} · ${instance}`;
    $("remoteModal").classList.remove("hidden");
    fetchRemoteLogs();
  }
  $("remoteClose").addEventListener("click", () => $("remoteModal").classList.add("hidden"));
  $("remoteRefreshLogs").addEventListener("click", fetchRemoteLogs);
  $("remoteRunSsh").addEventListener("click", async () => {
    const cmd = $("remoteSshCmd").value.trim();
    if (!cmd || !state.remoteTarget) return;
    $("remoteConsole").textContent = `$ ${cmd}\n…`;
    try {
      const res = await api("/api/v1/ssh", { method: "POST", body: { ...state.remoteTarget, command: cmd } });
      $("remoteConsole").textContent = `$ ${cmd}\n${res.output || "(нет вывода)"}`;
    } catch (e) {
      $("remoteConsole").textContent = `$ ${cmd}\nОшибка: ${e.message}`;
    }
  });

  // Live Logs
  function renderLogs() {
    const cl = $("logCloudFilter").value;
    const q = $("logSearch").value.trim().toLowerCase();
    const lines = state.logs
      .filter((e) => cl === "all" || e.cloud === cl)
      .filter((e) => !q || e.line.toLowerCase().includes(q) || e.cloud.includes(q))
      .map((e) => `${e.time ? e.time + " " : ""}[${e.cloud}] ${e.line}`);
    const pre = $("logConsole");
    pre.textContent = lines.join("\n");
    if ($("logAutoScroll").checked) pre.scrollTop = pre.scrollHeight;
  }
  $("logCloudFilter").addEventListener("change", renderLogs);
  $("logSearch").addEventListener("input", renderLogs);
  $("btnClearLogs").addEventListener("click", () => { state.logs = []; renderLogs(); });

  // Doctor & Settings
  $("btnRunDoctor").addEventListener("click", async () => {
    $("btnRunDoctor").disabled = true;
    $("doctorGrid").innerHTML = `<div class="card muted">Выполняю проверки…</div>`;
    try {
      const res = await api("/api/v1/doctor?cloud=all");
      const cards = [];
      if (Array.isArray(res.global) && res.global.length > 0) {
        const gOK = res.global.every((c) => c.ok);
        cards.push(`
          <div class="card">
            <div class="section-head">
              <span class="pill pill-muted">Роутер и ZCode</span>
              <span class="pill ${gOK ? "pill-ok" : "pill-err"}">${gOK ? "ВСЕ OK" : "ЕСТЬ ПРОБЛЕМЫ"}</span>
            </div>
            ${res.global.map((c) => `
              <div class="check-row">
                <span class="pill ${c.ok ? "pill-ok" : "pill-err"}">${c.ok ? "OK" : "FAIL"}</span>
                <div><strong class="mono">${esc(c.name)}</strong><div class="muted">${esc(c.detail)}</div></div>
              </div>
            `).join("")}
          </div>
        `);
      }
      Object.entries(res.clouds || {}).forEach(([cl, rep]) => {
        cards.push(`
          <div class="card">
            <div class="section-head">
              <span class="pill pill-${esc(cl)}">${esc(rep.cloud || cl)}</span>
              <span class="pill ${rep.ok ? "pill-ok" : "pill-err"}">${rep.ok ? "ВСЕ OK" : "ЕСТЬ ПРОБЛЕМЫ"}</span>
            </div>
            ${(rep.checks || []).map((c) => `
              <div class="check-row">
                <span class="pill ${c.ok ? "pill-ok" : "pill-err"}">${c.ok ? "OK" : "FAIL"}</span>
                <div><strong class="mono">${esc(c.name)}</strong><div class="muted">${esc(c.detail)}</div></div>
              </div>
            `).join("")}
          </div>
        `);
      });
      $("doctorGrid").innerHTML = cards.join("");
    } catch (e) {
      $("doctorGrid").innerHTML = `<div class="alert-err">${esc(e.message)}</div>`;
    } finally {
      $("btnRunDoctor").disabled = false;
    }
  });

  async function loadConfigs() {
    try {
      const res = await api("/api/v1/config?cloud=all");
      state.configs = res.configs || {};
      state.blocked = res.blocked || {};
      renderSettings();
    } catch (e) {
      toast(e.message, "err");
    }
  }

  function renderSettings() {
    const grid = $("settingsGrid");
    grid.innerHTML = ["vast", "quickpod"].map((cl) => {
      const cfg = state.configs?.[cl];
      if (!cfg) return "";
      const bl = state.blocked?.[cl] || [];
      return `
        <div class="card" data-cfg-cloud="${cl}">
          <div class="section-head">
            <span class="pill pill-${cl}">${esc(cfg.cloud)}</span>
            <span class="pill ${cfg.api_key_set ? "pill-ok" : "pill-err"}">Ключ: ${esc(cfg.api_key_status)}</span>
          </div>
          <div class="muted mono" style="font-size:11px;">${esc(cfg.path)}</div>
          <div class="form-grid">
            <label class="field form-full">
              <span>API-ключ (${esc(cfg.api_key_field)}) — оставьте пустым, чтобы не менять</span>
              <input type="password" data-k="${esc(cfg.api_key_field)}" placeholder="Новый ключ…">
            </label>
            ${cl === "quickpod" ? `
              <label class="field form-full">
                <span>UUID шаблона QuickPod</span>
                <input type="text" data-k="quickpod_template_uuid" value="${esc(cfg.quickpod_template_uuid || "")}">
              </label>` : ""}
            <label class="field">
              <span>Локальный порт API</span>
              <input type="number" data-k="local_port" value="${cfg.local_port}">
            </label>
            <label class="field">
              <span>Локальный порт Grafana</span>
              <input type="number" data-k="grafana_port" value="${cfg.grafana_port}">
            </label>
            <label class="field">
              <span>Хранение логов (дней)</span>
              <input type="number" data-k="log_retention_days" value="${cfg.log_retention_days}">
            </label>
            <label class="field">
              <span>Подробный debug-лог</span>
              <select data-k="debug_log">
                <option value="true" ${cfg.debug_log ? "selected" : ""}>Включён</option>
                <option value="false" ${!cfg.debug_log ? "selected" : ""}>Выключен</option>
              </select>
            </label>
          </div>
          <div class="btn-row" style="margin-top:12px;">
            <button class="btn btn-primary btn-sm" data-save-cfg="${cl}">Сохранить настройки</button>
          </div>
          <div class="blocked-list">
            <div class="section-head" style="margin-bottom:6px;">
              <span class="muted">Чёрный список хостов (${bl.length})</span>
              ${bl.length > 0 ? `<button class="btn btn-ghost btn-sm" data-unblock-all="${cl}">Очистить все</button>` : ""}
            </div>
            ${bl.length === 0 ? `<div class="muted" style="font-size:12px;">Заблокированных хостов нет.</div>` :
              bl.map((b) => `
                <div class="blocked-item">
                  <span><strong class="mono">#${b.Machine}</strong> · ${esc(b.Reason)}</span>
                  <button class="btn btn-ghost btn-sm" data-unblock-one="${cl}" data-mid="${b.Machine}">Снять</button>
                </div>
              `).join("")}
          </div>
        </div>
      `;
    }).join("");

    grid.querySelectorAll("[data-save-cfg]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        const cl = btn.dataset.saveCfg;
        const card = grid.querySelector(`[data-cfg-cloud="${cl}"]`);
        const inputs = card.querySelectorAll("[data-k]");
        try {
          for (const inp of inputs) {
            const k = inp.dataset.k;
            const v = inp.value.trim();
            if (inp.type === "password" && !v) continue;
            await api("/api/v1/config", { method: "POST", body: { cloud: cl, key: k, value: v } });
            if (inp.type === "password") inp.value = "";
          }
          toast(`Настройки ${cl} сохранены`);
          await loadConfigs();
        } catch (e) {
          toast(e.message, "err");
        }
      });
    });

    grid.querySelectorAll("[data-unblock-all]").forEach((b) => {
      b.addEventListener("click", async () => {
        await api("/api/v1/unblock", { method: "POST", body: { cloud: b.dataset.unblockAll, all: true } });
        toast("Блокировки сняты");
        loadConfigs();
      });
    });
    grid.querySelectorAll("[data-unblock-one]").forEach((b) => {
      b.addEventListener("click", async () => {
        await api("/api/v1/unblock", { method: "POST", body: { cloud: b.dataset.unblockOne, machine_id: Number(b.dataset.mid) } });
        toast(`Хост #${b.dataset.mid} разблокирован`);
        loadConfigs();
      });
    });
  }

  // Initial load + SSE
  async function boot() {
    try {
      const [st, lg] = await Promise.all([api("/api/v1/status"), api("/api/v1/logs?cloud=all&tail=200")]);
      renderStatus(st);
      state.logs = lg.logs || [];
      renderLogs();
    } catch (e) {
      toast("Не удалось загрузить статус: " + e.message, "err");
    }

    const es = new EventSource("/api/v1/events");
    es.onopen = () => {
      const b = $("sseBadge");
      b.className = "pill pill-ok";
      b.textContent = "● Live";
    };
    es.onerror = () => {
      const b = $("sseBadge");
      b.className = "pill pill-warn";
      b.textContent = "○ Переподключение…";
    };
    es.addEventListener("status", (ev) => {
      try { renderStatus(JSON.parse(ev.data)); } catch {}
    });
    es.addEventListener("log", (ev) => {
      try {
        state.logs.push(JSON.parse(ev.data));
        if (state.logs.length > 800) state.logs = state.logs.slice(-800);
        renderLogs();
      } catch {}
    });
  }

  boot();
})();
