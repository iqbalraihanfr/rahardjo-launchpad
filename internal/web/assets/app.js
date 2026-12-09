(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);
  const SLUG_RE = /^[a-z0-9][a-z0-9-]{2,23}$/;
  const VIEWS = new Set(['overview', 'billing', 'pods', 'ai']);
  const VIEW_TITLES = {
    overview: 'Ringkasan',
    billing: 'Saldo & Pembayaran',
    pods: 'Pod & Keamanan',
    ai: 'AI & API Key',
  };

  let state = {
    view: 'overview',
    authMode: 'login',
    snippetMode: 'curl',
    dashboard: null,
    activeOrderId: '',
    revealedKey: '',
    drawerPodId: '',
    lastPaidOrderId: '',
    flashLedgerRef: '',
    pollTimer: null,
    pollStartedAt: 0,
    confirmAction: null,
    lastFocused: null,
    toastTimer: null,
    lastAIReplyText: '',
  };

  /* ---------------- Helpers ---------------- */
  function showNotice(msg, title = 'Terjadi kendala', tone = 'red') {
    const box = $('globalNotice');
    box.className = `notice-box tone-${tone}`;
    $('globalNoticeTitle').textContent = title;
    $('globalNoticeMsg').textContent = msg;
    box.hidden = false;
  }

  function clearNotice() {
    $('globalNotice').hidden = true;
  }
  $('globalNoticeDismiss').addEventListener('click', clearNotice);

  function showToast(msg, tone = 'green') {
    const el = $('toast');
    el.textContent = msg;
    el.className = tone === 'red' ? 'toast tone-red' : 'toast';
    el.hidden = false;
    if (state.toastTimer) clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => { el.hidden = true; }, 5500);
  }

  async function api(path, payload) {
    const opts = payload === undefined
      ? { method: 'GET', credentials: 'same-origin' }
      : {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
        };
    const res = await fetch(path, opts);
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const err = new Error(data.error || `HTTP ${res.status}`);
      err.status = res.status;
      err.payload = data;
      throw err;
    }
    return data;
  }

  async function withBusy(btn, busyText, fn) {
    if (!btn) return fn();
    const orig = btn.textContent;
    btn.disabled = true;
    btn.textContent = busyText;
    try {
      return await fn();
    } finally {
      btn.disabled = false;
      btn.textContent = orig;
    }
  }

  function copyWithFeedback(btn, getText) {
    if (!btn) return;
    btn.addEventListener('click', () => {
      const text = typeof getText === 'function' ? getText() : getText;
      if (!text) return;
      const orig = btn.dataset.origLabel || btn.textContent;
      btn.dataset.origLabel = orig;
      btn.textContent = 'Tersalin';
      if (btn._copyTimer) clearTimeout(btn._copyTimer);
      btn._copyTimer = setTimeout(() => { btn.textContent = orig; }, 1400);

      if (!navigator.clipboard || !navigator.clipboard.writeText) {
        btn.textContent = 'Gagal salin';
        return;
      }
      navigator.clipboard.writeText(text).catch(() => {
        btn.textContent = 'Gagal salin';
      });
    });
  }

  function formatCredits(n) {
    return `${Number(n || 0).toLocaleString('id-ID')} kredit`;
  }

  function isPaidStatus(status) {
    return status === 'completed' || status === 'paid';
  }

  function safeExternalURL(raw) {
    try {
      const u = new URL(raw);
      if (u.protocol === 'https:') return u.href;
      if (u.protocol === 'http:' && (u.hostname === '127.0.0.1' || u.hostname === 'localhost')) return u.href;
    } catch (_) {}
    return '';
  }

  function statusLabelEl(text, tone, ping = false) {
    const span = document.createElement('span');
    span.className = `status-label tone-${tone}`;
    const dot = document.createElement('span');
    dot.className = ping ? 'dot live' : 'dot';
    dot.setAttribute('aria-hidden', 'true');
    const lbl = document.createElement('span');
    lbl.textContent = text;
    span.append(dot, lbl);
    return span;
  }

  function emptyStateEl(line1, line2) {
    const box = document.createElement('div');
    box.className = 'empty-panel';
    const p1 = document.createElement('p');
    p1.textContent = line1;
    const p2 = document.createElement('p');
    p2.className = 'meta';
    p2.textContent = line2;
    box.append(p1, p2);
    return box;
  }

  function setFieldError(inputId, errId, msg) {
    const inp = $(inputId);
    const err = $(errId);
    if (!err) return;
    if (msg) {
      if (inp) inp.setAttribute('aria-invalid', 'true');
      err.textContent = msg;
      err.hidden = false;
    } else {
      if (inp) inp.removeAttribute('aria-invalid');
      err.textContent = '';
      err.hidden = true;
    }
  }

  /* ---------------- Auth ---------------- */
  function setAuthMode(mode) {
    state.authMode = mode;
    document.querySelectorAll('[data-auth-mode]').forEach((b) => {
      b.setAttribute('aria-checked', b.dataset.authMode === mode ? 'true' : 'false');
    });
    const isReg = mode === 'register';
    $('authHeading').textContent = isReg ? 'Buat akun Launchpad' : 'Masuk ke Launchpad';
    $('authSubmitBtn').textContent = isReg ? 'Buat akun' : 'Masuk';
    $('authPass').setAttribute('autocomplete', isReg ? 'new-password' : 'current-password');
    setFieldError('authUser', 'authUserErr', '');
    setFieldError('authPass', 'authPassErr', '');
    $('authFormErr').hidden = true;
  }

  document.querySelectorAll('[data-auth-mode]').forEach((b) => {
    b.addEventListener('click', () => setAuthMode(b.dataset.authMode));
  });

  async function loadPublicHealth() {
    try {
      const h = await api('/healthz');
      const payText = h.sumoPodSandbox
        ? 'Pembayaran: SumoPod Managed Payment Sandbox (QRIS + webhook Svix).'
        : 'Pembayaran: simulator webhook HMAC bertanda tangan.';
      const runtimeText = h.runtime === 'local-docker'
        ? 'Pod: Docker lokal terisolasi (BusyBox non-root, tanpa akses jaringan).'
        : 'Pod: mode simulasi aman (tanpa Docker socket di VPS produksi).';
      const aiText = h.liveAIUpstream
        ? `AI: ${h.aiModel || 'model live'}.`
        : 'AI: mock upstream Rp0 untuk demo.';
      $('footPay').textContent = payText;
      $('footRuntime').textContent = `${runtimeText} ${aiText}`;
      const googleBtn = $('btnGoogleAuth');
      const divider = $('authOAuthDivider');
      if (googleBtn && divider) {
        googleBtn.hidden = !h.googleAuth;
        divider.hidden = !h.googleAuth;
      }
    } catch (_) {
      $('footPay').textContent = 'Pembayaran: SumoPod Sandbox / simulator webhook.';
      $('footRuntime').textContent = 'Pod & AI: kontrol ledger PostgreSQL.';
    }
  }

  $('btnGoogleAuth').addEventListener('click', () => {
    const btn = $('btnGoogleAuth');
    btn.disabled = true;
    const lbl = btn.querySelector('span');
    if (lbl) lbl.textContent = 'Mengarahkan ke Google…';
    window.location.assign('/api/auth/google/start');
  });

  $('authForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const username = $('authUser').value.trim().toLowerCase();
    const password = $('authPass').value;
    setFieldError('authUser', 'authUserErr', '');
    setFieldError('authPass', 'authPassErr', '');
    $('authFormErr').hidden = true;

    let invalid = false;
    if (!SLUG_RE.test(username)) {
      setFieldError('authUser', 'authUserErr', 'Gunakan 3 sampai 24 huruf kecil, angka, atau tanda hubung.');
      invalid = true;
    }
    if (password.length < 8 || password.length > 72) {
      setFieldError('authPass', 'authPassErr', 'Password harus 8 sampai 72 karakter.');
      invalid = true;
    }
    if (invalid) {
      ($('authUser').hasAttribute('aria-invalid') ? $('authUser') : $('authPass')).focus();
      return;
    }

    const endpoint = state.authMode === 'register' ? '/api/register' : '/api/login';
    const busyText = state.authMode === 'register' ? 'Membuat akun…' : 'Memasuki konsol…';
    try {
      const res = await withBusy($('authSubmitBtn'), busyText, () =>
        api(endpoint, { username, password })
      );
      $('authPass').value = '';
      if (res.apiKey) {
        state.revealedKey = res.apiKey;
        await loadDashboard();
        openKeyRevealModal(res.apiKey, 'Simpan API key Anda');
      } else {
        await loadDashboard();
      }
    } catch (err) {
      $('authFormErr').textContent = err.message;
      $('authFormErr').hidden = false;
    }
  });

  /* ---------------- Router & Navigation ---------------- */
  function readHashView() {
    const raw = (window.location.hash || '').replace(/^#\/?/, '').trim();
    return VIEWS.has(raw) ? raw : 'overview';
  }

  function navigate(view) {
    if (!VIEWS.has(view)) view = 'overview';
    state.view = view;
    if (window.location.hash !== `#/${view}`) {
      window.location.hash = `#/${view}`;
    }
    VIEWS.forEach((v) => {
      const sec = $(`view-${v}`);
      if (sec) sec.hidden = v !== view;
    });
    document.querySelectorAll('[data-nav]').forEach((el) => {
      if (el.dataset.nav === view) {
        el.setAttribute('aria-current', 'page');
      } else {
        el.removeAttribute('aria-current');
      }
    });
    $('stripPageTitle').textContent = VIEW_TITLES[view] || 'Ringkasan';
  }

  window.addEventListener('hashchange', () => {
    if (state.dashboard) navigate(readHashView());
  });

  document.querySelectorAll('[data-nav]').forEach((btn) => {
    btn.addEventListener('click', () => navigate(btn.dataset.nav));
  });

  /* ---------------- Account Menus & Logout ---------------- */
  function setupAccountMenu(triggerId, menuId) {
    const trigger = $(triggerId);
    const menu = $(menuId);
    trigger.addEventListener('click', (e) => {
      e.stopPropagation();
      const open = !menu.hidden;
      menu.hidden = open;
      trigger.setAttribute('aria-expanded', open ? 'false' : 'true');
    });
  }
  setupAccountMenu('accountBtn', 'accountMenu');
  setupAccountMenu('mobileAccountBtn', 'mobileAccountMenu');

  document.addEventListener('click', () => {
    $('accountMenu').hidden = true;
    $('accountBtn').setAttribute('aria-expanded', 'false');
    $('mobileAccountMenu').hidden = true;
    $('mobileAccountBtn').setAttribute('aria-expanded', 'false');
  });

  async function performLogout() {
    stopPolling();
    try { await api('/api/logout', {}); } catch (_) {}
    state.dashboard = null;
    state.activeOrderId = '';
    state.revealedKey = '';
    state.lastAIReplyText = '';
    $('consoleView').hidden = true;
    $('authView').hidden = false;
    loadPublicHealth();
  }
  $('btnLogoutDesktop').addEventListener('click', performLogout);
  $('btnLogoutMobile').addEventListener('click', performLogout);

  /* ---------------- Modals & Logs Drawer ---------------- */
  function openKeyRevealModal(rawKey, title) {
    state.lastFocused = document.activeElement;
    state.revealedKey = rawKey;
    $('keyModalTitle').textContent = title || 'Simpan API key Anda';
    $('modalKeyValue').textContent = rawKey;
    $('keyAckCheckbox').checked = false;
    $('btnKeyModalContinue').disabled = true;
    $('keyModalBackdrop').hidden = false;
    renderSnippet();
    $('btnCopyModalKey').focus();
  }

  $('keyAckCheckbox').addEventListener('change', (e) => {
    $('btnKeyModalContinue').disabled = !e.target.checked;
  });

  $('btnKeyModalContinue').addEventListener('click', () => {
    $('keyModalBackdrop').hidden = true;
    if (state.lastFocused && typeof state.lastFocused.focus === 'function') {
      state.lastFocused.focus();
    }
  });
  copyWithFeedback($('btnCopyModalKey'), () => $('modalKeyValue').textContent);

  function openCreateKeyModal() {
    state.lastFocused = document.activeElement;
    $('createKeyErr').hidden = true;
    $('createKeyBackdrop').hidden = false;
    $('newKeyName').focus();
  }

  function closeCreateKeyModal() {
    $('createKeyBackdrop').hidden = true;
    if (state.lastFocused && typeof state.lastFocused.focus === 'function') state.lastFocused.focus();
  }
  $('btnOpenCreateKey').addEventListener('click', openCreateKeyModal);
  $('btnCreateKeyCancel').addEventListener('click', closeCreateKeyModal);
  $('createKeyBackdrop').addEventListener('click', (e) => {
    if (e.target === $('createKeyBackdrop')) closeCreateKeyModal();
  });

  $('createKeyForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    $('createKeyErr').hidden = true;
    const name = $('newKeyName').value.trim() || 'cli-key';
    const budgetLimit = parseInt($('newKeyBudget').value, 10) || 0;
    try {
      const res = await withBusy($('btnCreateKeySubmit'), 'Membuat…', () =>
        api('/api/keys', { name, budgetLimit })
      );
      closeCreateKeyModal();
      await loadDashboard();
      if (res.rawKey) openKeyRevealModal(res.rawKey, `API key "${res.apiKey.name}" siap`);
    } catch (err) {
      $('createKeyErr').textContent = err.message;
      $('createKeyErr').hidden = false;
    }
  });

  function openConfirm(title, desc, confirmLabel, onConfirm) {
    state.lastFocused = document.activeElement;
    state.confirmAction = onConfirm;
    $('confirmTitle').textContent = title;
    $('confirmDesc').textContent = desc;
    $('btnConfirmOk').textContent = confirmLabel;
    $('confirmBackdrop').hidden = false;
    $('btnConfirmOk').focus();
  }

  function closeConfirm() {
    $('confirmBackdrop').hidden = true;
    state.confirmAction = null;
    if (state.lastFocused && typeof state.lastFocused.focus === 'function') state.lastFocused.focus();
  }
  $('btnConfirmCancel').addEventListener('click', closeConfirm);
  $('confirmBackdrop').addEventListener('click', (e) => {
    if (e.target === $('confirmBackdrop')) closeConfirm();
  });
  $('btnConfirmOk').addEventListener('click', async () => {
    if (!state.confirmAction) return;
    const action = state.confirmAction;
    try {
      await withBusy($('btnConfirmOk'), 'Memproses…', action);
      closeConfirm();
    } catch (err) {
      closeConfirm();
      showNotice(err.message, 'Gagal memproses tindakan');
    }
  });

  async function openPodDrawer(dep) {
    state.lastFocused = document.activeElement;
    state.drawerPodId = dep.id;
    $('drawerPodTitle').textContent = `Log pod: ${dep.name}`;
    $('drawerPodMeta').textContent = `Template ${dep.template} · Status ${dep.status} · ID ${dep.id}`;

    const factsBox = $('drawerHardeningFacts');
    factsBox.replaceChildren();
    const h = dep.hardening || {};
    const facts = [
      h.readOnlyRootfs ? 'read-only rootfs' : null,
      h.capDropAll ? 'cap-drop ALL' : null,
      h.networkMode ? `net ${h.networkMode}` : null,
      h.pidsLimit ? `pids ${h.pidsLimit}` : null,
      h.memoryLimit ? `mem ${h.memoryLimit}` : null,
      h.dockerSocketMounted === false ? 'docker.sock: tidak terpasang' : null,
    ].filter(Boolean);
    facts.forEach((f) => {
      const chip = document.createElement('span');
      chip.className = 'badge';
      chip.textContent = f;
      factsBox.appendChild(chip);
    });

    $('logsDrawerBackdrop').hidden = false;
    $('btnDrawerClose').focus();
    await fetchDrawerLogs();
  }

  async function fetchDrawerLogs() {
    if (!state.drawerPodId) return;
    $('drawerLogsPre').textContent = 'Memuat log runtime…';
    try {
      const res = await api(`/api/projects/${encodeURIComponent(state.drawerPodId)}/logs`);
      $('drawerLogsPre').textContent = res.logs || '(belum ada output log)';
    } catch (err) {
      $('drawerLogsPre').textContent = `Gagal memuat log: ${err.message}`;
    }
  }

  function closeLogsDrawer() {
    $('logsDrawerBackdrop').hidden = true;
    state.drawerPodId = '';
    if (state.lastFocused && typeof state.lastFocused.focus === 'function') state.lastFocused.focus();
  }
  $('btnDrawerClose').addEventListener('click', closeLogsDrawer);
  $('logsDrawerBackdrop').addEventListener('click', (e) => {
    if (e.target === $('logsDrawerBackdrop')) closeLogsDrawer();
  });
  $('btnDrawerRefresh').addEventListener('click', fetchDrawerLogs);
  copyWithFeedback($('btnDrawerCopy'), () => $('drawerLogsPre').textContent);

  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    if (!$('confirmBackdrop').hidden) closeConfirm();
    else if (!$('createKeyBackdrop').hidden) closeCreateKeyModal();
    else if (!$('logsDrawerBackdrop').hidden) closeLogsDrawer();
  });

  /* ---------------- Polling Pending Payment ---------------- */
  function startPollingIfPending(payments) {
    const list = payments || [];
    const pending = list.find((p) => p.orderId === state.activeOrderId && p.status === 'pending' && p.provider === 'sumopod')
      || list.find((p) => p.status === 'pending' && p.provider === 'sumopod');
    if (!pending) {
      stopPolling();
      return;
    }
    if (!state.pollStartedAt) state.pollStartedAt = Date.now();
    if (Date.now() - state.pollStartedAt > 5 * 60 * 1000) {
      stopPolling();
      return;
    }
    if (state.pollTimer) return;
    state.pollTimer = setInterval(async () => {
      if (!state.dashboard || Date.now() - state.pollStartedAt > 5 * 60 * 1000) {
        stopPolling();
        return;
      }
      try {
        const prevBalance = state.dashboard.user.balance;
        const fresh = await api('/api/dashboard');
        const settled = (fresh.payments || []).find((p) => p.orderId === pending.orderId && isPaidStatus(p.status));
        if (settled) {
          state.flashLedgerRef = settled.orderId;
          state.lastPaidOrderId = settled.orderId;
          stopPolling();
          if (fresh.user.balance > prevBalance) {
            showToast(`Pembayaran ${settled.orderId} diterima. Saldo menjadi ${formatCredits(fresh.user.balance)}.`);
          }
        }
        state.dashboard = fresh;
        renderDashboard(fresh);
      } catch (_) {}
    }, 3500);
  }

  function stopPolling() {
    if (state.pollTimer) {
      clearInterval(state.pollTimer);
      state.pollTimer = null;
    }
    state.pollStartedAt = 0;
  }

  /* ---------------- Render Views ---------------- */
  function renderDashboard(d) {
    const cfg = d.config;
    $('railBalance').textContent = formatCredits(d.user.balance);
    $('mobileBalance').textContent = formatCredits(d.user.balance);
    $('railUsername').textContent = `@${d.user.username}`;
    $('accountMenuMeta').textContent = `Masuk sebagai @${d.user.username}`;
    $('mobileAccountBtn').textContent = `@${d.user.username}`;
    $('mobileAccountMeta').textContent = `Masuk sebagai @${d.user.username}`;

    const modelName = cfg.aiModel || 'gpt-4o-mini';
    const upstreamDesc = cfg.liveAIUpstream ? `Live (${modelName})` : 'Mock Rp0';
    const payDesc = cfg.sumoPodSandbox ? 'SumoPod Sandbox' : 'Simulator Webhook';
    const podDesc = cfg.runnerMode === 'local-docker' ? 'Docker lokal' : 'Simulasi aman';
    $('stripStatus').textContent = `${payDesc} · ${podDesc} · AI: ${upstreamDesc}`;

    renderOverview(d);
    renderBilling(d);
    renderPodsView(d);
    renderAIView(d);
    startPollingIfPending(d.payments);
  }

  function renderOverview(d) {
    const cfg = d.config;
    $('overviewBalance').textContent = formatCredits(d.user.balance);
    const activePods = (d.deployments || []).filter((p) => p.status === 'running' || p.status === 'simulated').length;
    const activeKeys = (d.apiKeys || []).filter((k) => !k.revokedAt).length;
    $('overviewPodsCount').textContent = String(activePods);
    $('overviewKeysCount').textContent = String(activeKeys);
    $('overviewPaymentsCount').textContent = String((d.payments || []).length);

    $('factEnv').textContent = cfg.appEnv === 'production' ? 'Produksi (terisolasi tanpa Docker socket)' : cfg.appEnv;
    $('factPay').textContent = cfg.sumoPodSandbox
      ? 'SumoPod Managed Payment Sandbox (QRIS + webhook)'
      : 'Simulator webhook HMAC bertanda tangan';
    $('factRunner').textContent = cfg.runnerMode === 'local-docker'
      ? 'Docker lokal terisolasi (BusyBox 1.37)'
      : 'Simulasi aman (VPS produksi)';
    const modelName = cfg.aiModel || 'gpt-4o-mini';
    $('factAI').textContent = cfg.liveAIUpstream
      ? `${modelName} (${cfg.aiUpstreamName || 'openai-compatible'})`
      : `Mock Rp0 (${modelName})`;

    // State-driven Next Step
    let nextLabel = 'Top up saldo';
    let nextView = 'billing';
    let nextTitle = 'Mulai dengan mengisi saldo demo';
    let nextDesc = 'Buat order top-up untuk mencoba deploy pod dan request gateway AI.';
    if (d.user.balance >= cfg.podDeployCost && (d.deployments || []).length === 0) {
      nextLabel = 'Deploy pod pertama';
      nextView = 'pods';
      nextTitle = 'Saldo siap, coba deploy pod';
      nextDesc = `Deploy template allowlist tetap (${cfg.podDeployCost} kredit) dan periksa fakta isolasinya.`;
    } else if (d.user.balance >= cfg.aiRequestCost && !(d.ledger || []).some((l) => l.kind === 'ai_settle' || l.kind === 'ai_reserve')) {
      nextLabel = 'Buka AI playground';
      nextView = 'ai';
      nextTitle = 'Uji OpenAI-compatible AI gateway';
      nextDesc = `Kirim prompt ke ${modelName} (${cfg.aiRequestCost} kredit) dan lihat akunting ledger atomiknya.`;
    } else if (d.user.balance > 0) {
      nextLabel = 'Buka AI playground';
      nextView = 'ai';
      nextTitle = 'Semua alur inti tersedia';
      nextDesc = 'Coba request AI langsung lewat playground atau endpoint /v1/chat/completions.';
    }

    $('overviewPrimaryBtn').textContent = nextLabel;
    $('overviewPrimaryBtn').onclick = () => navigate(nextView);
    $('nextStepTitle').textContent = nextTitle;
    $('nextStepDesc').textContent = nextDesc;
    $('nextStepSecondaryBtn').textContent = nextLabel;
    $('nextStepSecondaryBtn').onclick = () => navigate(nextView);

    const container = $('overviewLedgerContainer');
    container.replaceChildren(buildLedgerTable((d.ledger || []).slice(0, 5)));
  }

  $('btnViewAllLedger').addEventListener('click', () => navigate('billing'));

  function buildLedgerTable(rows) {
    if (!rows || rows.length === 0) {
      return emptyStateEl('Belum ada mutasi ledger.', 'Buat order top-up untuk mencatat transaksi kredit pertama.');
    }
    const wrap = document.createElement('div');
    wrap.className = 'table-wrap';
    const table = document.createElement('table');
    table.innerHTML = '<thead><tr><th>Jenis</th><th>Perubahan</th><th>Saldo akhir</th><th>Referensi</th></tr></thead>';
    const tb = document.createElement('tbody');
    for (const e of rows) {
      const tr = document.createElement('tr');
      if (state.flashLedgerRef && e.refId === state.flashLedgerRef) {
        tr.className = 'row-flash';
      }
      const td1 = document.createElement('td');
      td1.textContent = e.kind;
      const td2 = document.createElement('td');
      td2.textContent = (e.delta > 0 ? '+' : '') + e.delta;
      td2.className = e.delta >= 0 ? 'delta-pos' : 'delta-neg';
      const td3 = document.createElement('td');
      td3.textContent = formatCredits(e.balanceAfter);
      const td4 = document.createElement('td');
      td4.className = 'mono truncate-32';
      td4.title = e.refId || '';
      td4.textContent = e.refId || '-';
      tr.append(td1, td2, td3, td4);
      tb.appendChild(tr);
    }
    state.flashLedgerRef = '';
    table.appendChild(tb);
    wrap.appendChild(table);
    return wrap;
  }

  function renderBilling(d) {
    const cfg = d.config;
    const minAmt = cfg.minTopupAmount || 10;
    const defAmt = cfg.defaultTopupAmount || 100;
    const isSumoPod = !!cfg.sumoPodSandbox;

    $('billingSub').textContent = isSumoPod
      ? `Terhubung ke SumoPod Managed Payment Sandbox (webhook: ${cfg.webhookUrl}).`
      : 'Top-up saldo dengan verifikasi tanda tangan webhook HMAC dan unique constraint idempoten.';
    $('topupRangeHelp').textContent = isSumoPod
      ? `Minimal ${Number(minAmt).toLocaleString('id-ID')} IDR/kredit untuk checkout QRIS SumoPod Sandbox.`
      : `Pilih nominal antara ${minAmt} sampai 100.000 kredit.`;

    const inp = $('topupAmount');
    inp.min = String(minAmt);
    inp.max = isSumoPod ? '1000000' : '100000';
    if (!inp.dataset.touched) {
      inp.value = String(defAmt);
    }

    const presets = isSumoPod ? [10000, 25000, 50000] : [50, 100, 500];
    const presetRow = $('topupPresets');
    presetRow.replaceChildren();
    presets.forEach((amt) => {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = 'pill-btn';
      b.dataset.presetAmt = String(amt);
      b.textContent = `${amt.toLocaleString('id-ID')} kredit`;
      b.addEventListener('click', () => {
        inp.value = String(amt);
        inp.dataset.touched = '1';
        setFieldError('topupAmount', 'topupAmountErr', '');
        syncPresetSelection();
      });
      presetRow.appendChild(b);
    });
    syncPresetSelection();

    // Checkout panel: show explicit activeOrderId or newest pending payment or recently paid order
    const payments = d.payments || [];
    let activeOrder = payments.find((p) => p.orderId === state.activeOrderId)
      || payments.find((p) => p.status === 'pending')
      || payments.find((p) => p.orderId === state.lastPaidOrderId);

    const cp = $('checkoutPanel');
    if (!activeOrder) {
      cp.hidden = true;
    } else {
      cp.hidden = false;
      state.activeOrderId = activeOrder.orderId;
      const isPaid = isPaidStatus(activeOrder.status);
      $('checkoutTitle').textContent = isPaid
        ? `Order ${activeOrder.orderId} lunas`
        : `Checkout ${activeOrder.orderId}`;
      $('checkoutMeta').textContent = `Provider: ${activeOrder.provider} · Nominal: ${formatCredits(activeOrder.amount)}`;

      const statusWrap = $('checkoutStatusLabel');
      statusWrap.replaceWith(
        isPaid
          ? statusLabelEl('Pembayaran diterima', 'green', false)
          : statusLabelEl('Menunggu webhook…', 'amber', true)
      );
      // Keep stable ID for subsequent updates
      const newStatus = cp.querySelector('.status-label');
      if (newStatus) newStatus.id = 'checkoutStatusLabel';

      const payUrl = safeExternalURL(activeOrder.paymentUrl || '');
      const payLink = $('checkoutPayLink');
      if (payUrl && !isPaid) {
        payLink.href = payUrl;
        payLink.hidden = false;
      } else {
        payLink.removeAttribute('href');
        payLink.hidden = true;
      }

      if (activeOrder.qrString && !isPaid) {
        $('checkoutQRText').textContent = activeOrder.qrString;
        const qrVisual = $('checkoutQRVisual');
        if (qrVisual && window.LaunchpadQR && window.LaunchpadQR.renderSVG(qrVisual, activeOrder.qrString)) {
          qrVisual.hidden = false;
        } else if (qrVisual) {
          qrVisual.hidden = true;
        }
        $('checkoutQRBox').hidden = false;
      } else {
        if ($('checkoutQRVisual')) $('checkoutQRVisual').hidden = true;
        $('checkoutQRBox').hidden = true;
      }

      $('simulatorControls').hidden = !(cfg.allowSandboxSimulator && activeOrder.provider === 'sandbox');
    }

    $('paymentsTableContainer').replaceChildren(buildPaymentsTable(payments));
    $('fullLedgerContainer').replaceChildren(buildLedgerTable(d.ledger || []));
  }

  function buildPaymentsTable(rows) {
    if (!rows || rows.length === 0) {
      return emptyStateEl('Belum ada order pembayaran.', 'Buat order top-up di atas untuk menghasilkan link/kode sandbox.');
    }
    const wrap = document.createElement('div');
    wrap.className = 'table-wrap';
    const table = document.createElement('table');
    table.innerHTML = '<thead><tr><th>Order ID</th><th>Provider</th><th>Jumlah</th><th>Status</th><th>Checkout</th></tr></thead>';
    const tb = document.createElement('tbody');
    for (const p of rows) {
      const tr = document.createElement('tr');
      const td1 = document.createElement('td');
      td1.className = 'mono';
      td1.textContent = p.orderId;
      const td2 = document.createElement('td');
      td2.textContent = p.provider;
      const td3 = document.createElement('td');
      td3.textContent = formatCredits(p.amount);
      const td4 = document.createElement('td');
      td4.appendChild(
        isPaidStatus(p.status)
          ? statusLabelEl('Lunas', 'green', false)
          : statusLabelEl('Menunggu', 'amber', true)
      );
      const td5 = document.createElement('td');
      const safeUrl = safeExternalURL(p.paymentUrl || '');
      if (safeUrl && !isPaidStatus(p.status)) {
        const a = document.createElement('a');
        a.href = safeUrl;
        a.target = '_blank';
        a.rel = 'noopener noreferrer';
        a.className = 'btn btn-secondary btn-inline';
        a.textContent = 'Bayar';
        td5.appendChild(a);
      } else {
        td5.textContent = '-';
      }
      tr.append(td1, td2, td3, td4, td5);
      tb.appendChild(tr);
    }
    table.appendChild(tb);
    wrap.appendChild(table);
    return wrap;
  }

  function syncPresetSelection() {
    const current = String($('topupAmount').value || '').trim();
    document.querySelectorAll('#topupPresets [data-preset-amt]').forEach((btn) => {
      btn.setAttribute('aria-pressed', btn.dataset.presetAmt === current ? 'true' : 'false');
    });
  }

  $('topupAmount').addEventListener('input', () => {
    $('topupAmount').dataset.touched = '1';
    setFieldError('topupAmount', 'topupAmountErr', '');
    syncPresetSelection();
  });

  $('topupForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    setFieldError('topupAmount', 'topupAmountErr', '');
    const amt = parseInt($('topupAmount').value, 10);
    const min = parseInt($('topupAmount').min, 10) || 10;
    const max = parseInt($('topupAmount').max, 10) || 1000000;
    if (!Number.isFinite(amt) || amt < min || amt > max) {
      setFieldError('topupAmount', 'topupAmountErr', `Masukkan nominal antara ${min.toLocaleString('id-ID')} dan ${max.toLocaleString('id-ID')}.`);
      $('topupAmount').focus();
      return;
    }
    try {
      const res = await withBusy($('btnCreateTopup'), 'Membuat order…', () =>
        api('/api/topups', { amount: amt })
      );
      state.activeOrderId = res.orderId;
      state.pollStartedAt = Date.now();
      $('checkoutFeedback').hidden = true;
      await loadDashboard();
    } catch (err) {
      setFieldError('topupAmount', 'topupAmountErr', err.message);
    }
  });

  copyWithFeedback($('btnCopyOrderId'), () => state.activeOrderId);
  copyWithFeedback($('btnCopyQR'), () => $('checkoutQRText').textContent);

  $('btnRefreshPayment').addEventListener('click', () =>
    withBusy($('btnRefreshPayment'), 'Memeriksa…', loadDashboard)
  );

  async function triggerSimWebhook(btn, busyText) {
    if (!state.activeOrderId) return;
    try {
      const res = await withBusy(btn, busyText, () =>
        api('/api/sandbox/confirm', { orderId: state.activeOrderId })
      );
      const fb = $('checkoutFeedback');
      fb.textContent = res.applied
        ? `Webhook bertanda tangan (${res.eventId}) diterima: saldo menjadi ${formatCredits(res.balance)}.`
        : `Replay duplikat (${res.eventId}) diabaikan oleh unique constraint Postgres: saldo tetap ${formatCredits(res.balance)}.`;
      fb.hidden = false;
      state.flashLedgerRef = state.activeOrderId;
      if (res.applied) state.lastPaidOrderId = state.activeOrderId;
      await loadDashboard();
    } catch (err) {
      showNotice(err.message, 'Gagal mengirim webhook simulasi');
    }
  }
  $('btnSimConfirm').addEventListener('click', () => triggerSimWebhook($('btnSimConfirm'), 'Mengirim…'));
  $('btnSimReplay').addEventListener('click', () => triggerSimWebhook($('btnSimReplay'), 'Menguji…'));

  /* ---------------- Render Pods & Security ---------------- */
  function renderPodsView(d) {
    const cfg = d.config;
    $('btnDeployPod').textContent = `Deploy pod (${cfg.podDeployCost} kredit)`;
    $('podsSub').textContent = cfg.runnerMode === 'local-docker'
      ? 'Menjalankan container Docker terisolasi di host lokal (tanpa akses jaringan & read-only).'
      : 'Berjalan di mode simulasi aman; VPS produksi tidak me-mount /var/run/docker.sock.';

    const sel = $('podTemplate');
    if (sel.options.length === 0) {
      for (const t of (d.templates || [])) {
        const opt = document.createElement('option');
        opt.value = t.id;
        opt.textContent = `${t.name} (${t.image})`;
        sel.appendChild(opt);
      }
    }

    $('podsTableContainer').replaceChildren(buildPodsTable(d.deployments || []));

    const sec = d.securityAdvisor || {};
    $('secSummary').textContent = `Environment ${sec.appEnv || '-'} · Runner ${sec.runnerMode || '-'} · Temuan terbuka: ${sec.openIssues ?? 0}`;
    const secBox = $('secChecksContainer');
    secBox.replaceChildren();
    for (const c of (sec.checks || [])) {
      const row = document.createElement('div');
      row.className = 'check-row';
      const left = document.createElement('div');
      const lbl = document.createElement('p');
      lbl.className = 'check-label';
      lbl.textContent = c.label;
      const det = document.createElement('p');
      det.className = 'check-detail';
      det.textContent = c.detail;
      left.append(lbl, det);

      const status = c.passed
        ? statusLabelEl('Lulus', 'green', false)
        : statusLabelEl('Perhatian', 'red', false);
      row.append(left, status);
      secBox.appendChild(row);
    }
  }

  function buildPodsTable(rows) {
    if (!rows || rows.length === 0) {
      return emptyStateEl('Belum ada pod yang dideploy.', 'Pilih template di atas untuk menguji isolasi dan log runtime.');
    }
    const wrap = document.createElement('div');
    wrap.className = 'table-wrap';
    const table = document.createElement('table');
    table.innerHTML = '<thead><tr><th>Nama pod</th><th>Template</th><th>Status</th><th>Biaya</th><th>Aksi</th></tr></thead>';
    const tb = document.createElement('tbody');
    for (const dep of rows) {
      const tr = document.createElement('tr');
      const active = dep.status === 'running' || dep.status === 'simulated';
      if (!active) tr.className = 'is-inactive';

      const td1 = document.createElement('td');
      td1.className = 'truncate-32';
      td1.textContent = dep.name;
      const td2 = document.createElement('td');
      td2.textContent = dep.template;
      const td3 = document.createElement('td');
      td3.appendChild(
        dep.status === 'running'
          ? statusLabelEl('Berjalan (Docker)', 'green', true)
          : dep.status === 'simulated'
            ? statusLabelEl('Simulasi aman', 'blue', false)
            : statusLabelEl(dep.status, 'neutral', false)
      );
      const td4 = document.createElement('td');
      td4.textContent = formatCredits(dep.costCredits);

      const td5 = document.createElement('td');
      const act = document.createElement('div');
      act.className = 'cell-actions';
      const btnLog = document.createElement('button');
      btnLog.type = 'button';
      btnLog.className = 'btn btn-secondary btn-inline';
      btnLog.textContent = 'Log';
      btnLog.addEventListener('click', () => openPodDrawer(dep));
      act.appendChild(btnLog);

      if (active) {
        const btnStop = document.createElement('button');
        btnStop.type = 'button';
        btnStop.className = 'btn btn-destructive-trigger btn-inline';
        btnStop.textContent = 'Hentikan';
        btnStop.addEventListener('click', () => {
          openConfirm(
            `Hentikan pod "${dep.name}"?`,
            'Pod akan dihentikan dan container lokal (jika ada) akan dibersihkan.',
            'Hentikan pod',
            async () => {
              await api(`/api/projects/${encodeURIComponent(dep.id)}/stop`, {});
              await loadDashboard();
              showToast(`Pod ${dep.name} dihentikan.`);
            }
          );
        });
        act.appendChild(btnStop);
      }
      td5.appendChild(act);
      tr.append(td1, td2, td3, td4, td5);
      tb.appendChild(tr);
    }
    table.appendChild(tb);
    wrap.appendChild(table);
    return wrap;
  }

  $('podName').addEventListener('input', () => setFieldError('podName', 'podNameErr', ''));
  $('deployForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    setFieldError('podName', 'podNameErr', '');
    const name = $('podName').value.trim().toLowerCase();
    if (!SLUG_RE.test(name)) {
      setFieldError('podName', 'podNameErr', 'Nama pod harus 3 sampai 24 huruf kecil, angka, atau tanda hubung.');
      $('podName').focus();
      return;
    }
    try {
      const res = await withBusy($('btnDeployPod'), 'Mendeploy…', () =>
        api('/api/projects', { name, template: $('podTemplate').value })
      );
      await loadDashboard();
      showToast(`Pod ${res.deployment.name} berstatus ${res.deployment.status}.`);
    } catch (err) {
      setFieldError('podName', 'podNameErr', err.message);
    }
  });

  /* ---------------- Render AI & API Keys ---------------- */
  function renderAIView(d) {
    const cfg = d.config;
    const modelName = cfg.aiModel || 'gpt-4o-mini';
    $('aiActiveBadge').textContent = `Model: ${modelName}`;
    $('aiModelSubtitle').textContent = cfg.liveAIUpstream
      ? `Reserve maks ${cfg.aiRequestCost} kredit · tagih sesuai token via ${cfg.aiUpstreamName || 'openai-compatible'}, sisa otomatis refund ke ledger.`
      : `Reserve maks ${cfg.aiRequestCost} kredit · tagih sesuai token (mock Rp0 lokal), sisa otomatis refund ke ledger.`;
    $('btnSendAI').textContent = `Kirim prompt (maks ${cfg.aiRequestCost} kredit)`;
    $('btnTestRefund').hidden = !cfg.allowSandboxSimulator;

    $('keysTableContainer').replaceChildren(buildKeysTable(d.apiKeys || []));
    renderSnippet();
  }

  function buildKeysTable(rows) {
    if (!rows || rows.length === 0) {
      return emptyStateEl('Belum ada API key.', 'Buat API key baru untuk memanggil endpoint /v1/chat/completions.');
    }
    const wrap = document.createElement('div');
    wrap.className = 'table-wrap';
    const table = document.createElement('table');
    table.innerHTML = '<thead><tr><th>Nama</th><th>Prefix</th><th>Terpakai / batas</th><th>Status</th><th>Aksi</th></tr></thead>';
    const tb = document.createElement('tbody');
    for (const k of rows) {
      const tr = document.createElement('tr');
      if (k.revokedAt) tr.className = 'is-inactive';

      const td1 = document.createElement('td');
      td1.className = 'truncate-32';
      td1.textContent = k.name;
      const td2 = document.createElement('td');
      td2.className = 'mono';
      td2.textContent = `${k.keyPrefix}…`;
      const td3 = document.createElement('td');
      td3.textContent = k.budgetLimit > 0 ? `${k.spent} / ${k.budgetLimit}` : `${k.spent} / Tanpa batas`;
      const td4 = document.createElement('td');
      td4.appendChild(
        k.revokedAt ? statusLabelEl('Dicabut', 'neutral', false) : statusLabelEl('Aktif', 'green', false)
      );
      const td5 = document.createElement('td');
      if (!k.revokedAt) {
        const btnRevoke = document.createElement('button');
        btnRevoke.type = 'button';
        btnRevoke.className = 'btn btn-destructive-trigger btn-inline';
        btnRevoke.textContent = 'Cabut';
        btnRevoke.addEventListener('click', () => {
          openConfirm(
            `Cabut API key "${k.name}"?`,
            `Klien yang memakai ${k.keyPrefix}… akan langsung ditolak dengan HTTP 401.`,
            'Cabut API key',
            async () => {
              await api(`/api/keys/${encodeURIComponent(k.id)}/revoke`, {});
              await loadDashboard();
              showToast(`API key ${k.name} dicabut.`);
            }
          );
        });
        td5.appendChild(btnRevoke);
      } else {
        td5.textContent = '-';
      }
      tr.append(td1, td2, td3, td4, td5);
      tb.appendChild(tr);
    }
    table.appendChild(tb);
    wrap.appendChild(table);
    return wrap;
  }

  function setAIReceipt(items) {
    const bar = $('aiReceiptBar');
    bar.replaceChildren();
    if (!items || items.length === 0) {
      bar.hidden = true;
      return;
    }
    items.forEach((txt, idx) => {
      if (idx > 0) {
        const sep = document.createElement('span');
        sep.setAttribute('aria-hidden', 'true');
        sep.textContent = '·';
        bar.appendChild(sep);
      }
      const sp = document.createElement('span');
      sp.textContent = txt;
      bar.appendChild(sp);
    });
    bar.hidden = false;
  }

  $('aiPrompt').addEventListener('input', () => setFieldError('aiPrompt', 'aiPromptErr', ''));
  $('aiForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    setFieldError('aiPrompt', 'aiPromptErr', '');
    const prompt = $('aiPrompt').value.trim();
    if (!prompt) {
      setFieldError('aiPrompt', 'aiPromptErr', 'Masukkan prompt terlebih dahulu.');
      $('aiPrompt').focus();
      return;
    }
    try {
      const res = await withBusy($('btnSendAI'), 'Mengirim…', () =>
        api('/api/ai', { prompt })
      );
      state.lastAIReplyText = res.reply || '';
      $('aiOutput').textContent = state.lastAIReplyText || '(respons kosong)';
      $('btnCopyAIReply').hidden = !state.lastAIReplyText;
      const u = res.usage || {};
      const modelLabel = res.failover && res.requestedModel
        ? `model ${res.model} (failover dari ${res.requestedModel})`
        : `model ${res.model}`;
      const billingLabel = typeof res.reserved === 'number'
        ? `reserve ${res.reserved} -> tagih ${res.charged} kredit${res.refundedCredits > 0 ? ` (refund +${res.refundedCredits})` : ''}`
        : `-${res.charged} kredit`;
      setAIReceipt([
        modelLabel,
        `upstream ${res.upstream}`,
        `${u.prompt_tokens || 0}/${u.completion_tokens || 0} token`,
        billingLabel,
        `saldo ${formatCredits(res.balance)}`,
      ]);
      await loadDashboard();
    } catch (err) {
      const bal = err.payload && typeof err.payload.balance === 'number' ? err.payload.balance : null;
      $('aiOutput').textContent = err.message;
      $('btnCopyAIReply').hidden = true;
      if (err.payload && err.payload.refunded && bal !== null) {
        setAIReceipt(['Upstream gagal', '0 kredit ditagih', `saldo tetap ${formatCredits(bal)}`]);
      } else {
        setAIReceipt([err.message]);
      }
      await loadDashboard().catch(() => {});
    }
  });

  $('btnTestRefund').addEventListener('click', async () => {
    const prompt = $('aiPrompt').value.trim() || 'Uji refund atomik';
    try {
      await withBusy($('btnTestRefund'), 'Menguji…', () =>
        api('/api/ai', { prompt, simulateError: true })
      );
    } catch (err) {
      const bal = err.payload && typeof err.payload.balance === 'number'
        ? err.payload.balance
        : (state.dashboard ? state.dashboard.user.balance : 0);
      $('aiOutput').textContent = `Simulasi gagal upstream: ${err.message}`;
      $('btnCopyAIReply').hidden = true;
      setAIReceipt(['Simulasi error upstream', '0 kredit ditagih (auto-refund)', `saldo tetap ${formatCredits(bal)}`]);
      await loadDashboard().catch(() => {});
    }
  });

  copyWithFeedback($('btnCopyAIReply'), () => state.lastAIReplyText);

  function renderSnippet() {
    const origin = window.location.origin;
    const model = (state.dashboard && state.dashboard.config && state.dashboard.config.aiModel) || 'gpt-4o-mini';
    const key = state.revealedKey || 'sk-rlp-YOUR_KEY';
    if (state.snippetMode === 'python') {
      $('snippetMeta').textContent = `Python OpenAI SDK (base_url=${origin}/v1)`;
      $('codeSnippet').textContent =
`from openai import OpenAI

client = OpenAI(
    base_url="${origin}/v1",
    api_key="${key}",
)

res = client.chat.completions.create(
    model="${model}",
    messages=[{"role": "user", "content": "Halo dari Launchpad"}],
)
print(res.choices[0].message.content)`;
    } else {
      $('snippetMeta').textContent = `POST ${origin}/v1/chat/completions`;
      $('codeSnippet').textContent =
`curl ${origin}/v1/chat/completions \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer ${key}" \\
  -d '{"model":"${model}","messages":[{"role":"user","content":"Halo dari Launchpad"}]}'`;
    }
  }

  document.querySelectorAll('[data-snippet]').forEach((b) => {
    b.addEventListener('click', () => {
      state.snippetMode = b.dataset.snippet;
      document.querySelectorAll('[data-snippet]').forEach((x) => {
        x.setAttribute('aria-checked', x === b ? 'true' : 'false');
      });
      renderSnippet();
    });
  });
  copyWithFeedback($('btnCopySnippet'), () => $('codeSnippet').textContent);

  /* ---------------- Bootstrap ---------------- */
  async function loadDashboard() {
    let d;
    try {
      d = await api('/api/dashboard');
    } catch (err) {
      if (err.status === 401) {
        stopPolling();
        $('consoleView').hidden = true;
        $('authView').hidden = false;
        loadPublicHealth();
        return;
      }
      showNotice(err.message, 'Gagal memuat dashboard');
      throw err;
    }

    state.dashboard = d;
    $('authView').hidden = true;
    $('consoleView').hidden = false;
    navigate(readHashView());
    renderDashboard(d);
  }

  (() => {
    try {
      const sp = new URLSearchParams(window.location.search);
      const errMsg = sp.get('authError');
      if (errMsg && $('authFormErr')) {
        $('authFormErr').textContent = errMsg;
        $('authFormErr').hidden = false;
        sp.delete('authError');
        const nextUrl = window.location.pathname + (sp.toString() ? `?${sp.toString()}` : '') + (window.location.hash || '');
        window.history.replaceState({}, '', nextUrl);
      }
    } catch (_) {}
  })();

  loadDashboard().catch(() => {});
})();
