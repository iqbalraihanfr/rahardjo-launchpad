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

  // Static dictionary: never render arbitrary ?authError= text from the URL.
  const AUTH_ERROR_TEXT = {
    google_disabled: 'Login Google belum diaktifkan. Gunakan username dan password.',
    google_denied: 'Login Google dibatalkan. Silakan coba lagi atau gunakan username dan password.',
    pkce_invalid: 'Sesi login Google kedaluwarsa. Silakan mulai lagi.',
    google_verify_failed: 'Verifikasi akun Google gagal. Silakan coba lagi.',
    account_save_failed: 'Akun Google belum dapat disimpan. Silakan coba lagi sebentar lagi.',
    session_failed: 'Sesi belum dapat dibuat. Silakan coba masuk lagi.',
  };
  const AUTH_ERROR_GENERIC = 'Login belum berhasil. Silakan coba lagi atau gunakan username dan password.';
  const KIND_LABEL = {
    starter_grant: 'Kredit awal',
    topup: 'Top-up',
    pod_deploy: 'Deploy pod',
    pod_refund: 'Refund pod',
    ai_reserve: 'Reservasi AI',
    ai_settle: 'Pemakaian AI',
    ai_settle_refund: 'Pengembalian selisih AI',
    ai_refund: 'Refund AI',
  };
  const PROVIDER_LABEL = { sumopod: 'SumoPod QRIS', sandbox: 'Sandbox' };
  const POD_STATUS_LABEL = {
    running: 'Berjalan',
    starting: 'Memulai',
    stopped: 'Dihentikan',
    failed: 'Gagal',
    simulated: 'Sandbox',
  };
  const POD_STATUS_TONE = {
    running: 'green', starting: 'amber', stopped: 'neutral', failed: 'red', simulated: 'blue',
  };
  const LOW_BALANCE_TEXT = 'Saldo tidak cukup — isi saldo di menu Saldo & Pembayaran';

  // Ordered [pattern, Indonesian text]; first match wins.
  const API_ERROR_RULES = [
    [/^Username already exists/i, 'Username sudah dipakai. Pilih username lain.'],
    [/^Invalid username or password/i, 'Username atau password salah.'],
    [/^Username must be/i, 'Username harus 3 sampai 24 huruf kecil, angka, atau tanda hubung.'],
    [/^Password must be/i, 'Password harus 8 sampai 72 karakter.'],
    [/^Pod name/i, 'Nama pod harus 3 sampai 24 huruf kecil, angka, atau tanda hubung.'],
    [/^Insufficient.*deploy pod/i, 'Saldo tidak cukup untuk deploy pod. Isi saldo terlebih dahulu.'],
    [/^Insufficient/i, 'Saldo tidak cukup untuk menjalankan permintaan ini.'],
    [/^API key budget limit exceeded/i, 'Batas kredit API key terlampaui. Naikkan batas atau gunakan key lain.'],
    [/^Runner capacity limit reached/i, 'Kapasitas worker penuh; kredit dikembalikan. Coba lagi nanti.'],
    [/^Container runner offline/i, 'Worker pod sedang offline. Coba lagi sebentar lagi.'],
    [/^Container runtime unavailable/i, 'Runtime container tidak tersedia; kredit dikembalikan.'],
    [/^Runner rejected pod stop/i, 'Worker menolak permintaan menghentikan pod. Coba lagi nanti.'],
    [/^Runner rejected pod spec/i, 'Worker menolak spesifikasi pod; kredit dikembalikan.'],
    [/^Unsupported model/i, 'Model tidak didukung.'],
    [/^Too many auth attempts/i, 'Terlalu banyak percobaan masuk. Tunggu sebentar lalu coba lagi.'],
    [/^Rate limit exceeded/i, 'Terlalu banyak permintaan. Tunggu sebentar lalu coba lagi.'],
    [/^SumoPod Sandbox rejected payment/i, 'SumoPod Sandbox menolak pembuatan pembayaran. Coba lagi nanti.'],
    [/^Top-up amount must be between (\d+) and (\d+)/i, (m) =>
      `Nominal top-up harus antara ${Number(m[1]).toLocaleString('id-ID')} dan ${Number(m[2]).toLocaleString('id-ID')} kredit.`],
    [/^Template not in allowlist/i, 'Template pod tidak tersedia.'],
    [/^Demo limit: max (\d+) active pods/i, (m) => `Batas demo: maksimal ${m[1]} pod aktif per akun.`],
    [/^Pod is still starting/i, 'Pod masih dimulai; coba lagi sebentar lagi.'],
    [/^Pod state changed/i, 'Status pod berubah saat dimulai. Muat ulang lalu coba lagi.'],
    [/^(Authentication required|Session expired)/i, 'Sesi berakhir. Silakan masuk lagi.'],
    [/^(Invalid or revoked API key|Empty API key|Missing Authorization)/i, 'API key tidak valid atau sudah dicabut.'],
    [/^(Origin|Host) not allowed/i, 'Permintaan ditolak karena asal tidak diizinkan.'],
    [/^Order not found/i, 'Order tidak ditemukan.'],
    [/^Pod not found/i, 'Pod tidak ditemukan.'],
    [/^API key not found/i, 'API key tidak ditemukan.'],
    [/^Amount mismatch/i, 'Nominal pembayaran tidak sesuai.'],
    [/^Sandbox simulator is disabled/i, 'Simulator sandbox tidak aktif.'],
    [/^Only local sandbox/i, 'Hanya order sandbox lokal yang dapat dikonfirmasi lewat simulator.'],
    [/^Invalid API key parameters/i, 'Parameter API key tidak valid.'],
    [/^(Invalid JSON|Trailing JSON|Invalid webhook)/i, 'Format permintaan tidak valid.'],
    [/refund pending/i, 'Layanan AI upstream bermasalah; pengembalian kredit sedang diproses.'],
    [/^AI upstream error|simulated upstream|^upstream \d+/i, 'Layanan AI upstream bermasalah; kredit dikembalikan otomatis.'],
    [/^(Failed to fetch|NetworkError|Load failed)/i, 'Tidak dapat terhubung ke server. Periksa koneksi lalu coba lagi.'],
  ];

  function translateApiError(status, msg) {
    const text = String(msg || '').trim();
    for (const [re, out] of API_ERROR_RULES) {
      const m = re.exec(text);
      if (m) return typeof out === 'function' ? out(m) : out;
    }
    if (status === 0) return 'Tidak dapat terhubung ke server. Periksa koneksi lalu coba lagi.';
    if (status === 401) return 'Sesi berakhir. Silakan masuk lagi.';
    if (status === 402) return 'Saldo tidak cukup untuk menjalankan permintaan ini.';
    if (status === 429) return 'Terlalu banyak permintaan. Tunggu sebentar lalu coba lagi.';
    if (status >= 500) return 'Terjadi gangguan pada server. Silakan coba lagi sebentar lagi.';
    return 'Permintaan tidak dapat diproses. Periksa input lalu coba lagi.';
  }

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
    lastAIReplyText: '',
    starterCredits: 0,
  };
  let sessionRequests = new AbortController();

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

  const toast = $('toast');
  let toastTimer;
  let toastReturnFocus;

  function dismissToast() {
    clearTimeout(toastTimer);
    if (toast.contains(document.activeElement)) toastReturnFocus?.focus();
    toast.hidden = true;
    $('toastStatus').textContent = '';
    toastReturnFocus = null;
  }

  function scheduleToastDismiss() {
    clearTimeout(toastTimer);
    if (!toast.hidden && !toast.matches(':hover, :focus-within')) {
      toastTimer = setTimeout(dismissToast, toast.dataset.tone === 'red' ? 6000 : 4500);
    }
  }

  function showToast(msg, tone = 'green') {
    $('toastMessage').textContent = msg;
    $('toastStatus').textContent = msg;
    toast.dataset.tone = tone;
    toast.hidden = false;
    scheduleToastDismiss();
  }
  $('toastDismiss').addEventListener('click', dismissToast);
  toast.addEventListener('pointerenter', (e) => {
    if (e.pointerType === 'mouse') clearTimeout(toastTimer);
  });
  toast.addEventListener('pointerleave', scheduleToastDismiss);
  toast.addEventListener('focusin', (e) => {
    toastReturnFocus = e.relatedTarget;
    clearTimeout(toastTimer);
  });
  toast.addEventListener('focusout', () => queueMicrotask(scheduleToastDismiss));
  toast.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    e.stopPropagation();
    dismissToast();
  });

  function throwIfAborted(signal) {
    if (signal.aborted) {
      const err = new Error('Request aborted');
      err.name = 'AbortError';
      throw err;
    }
  }

  async function api(path, payload) {
    const signal = sessionRequests.signal;
    const request = new AbortController();
    const abortRequest = () => request.abort();
    signal.addEventListener('abort', abortRequest, { once: true });
    // Allow AI failover and settlement to finish within the Go server's 60s write timeout.
    const timeout = setTimeout(abortRequest, payload === undefined ? 15000 : 65000);
    const opts = payload === undefined
      ? { method: 'GET', credentials: 'same-origin', signal: request.signal }
      : {
          method: 'POST',
          credentials: 'same-origin',
          signal: request.signal,
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
        };
    let res, data;
    try {
      res = await fetch(path, opts);
      data = await res.json().catch((err) => {
        if (res.ok || err.name !== 'SyntaxError') throw err;
        return {};
      });
      throwIfAborted(signal);
      throwIfAborted(request.signal);
    } catch (_) {
      throwIfAborted(signal);
      const err = new Error(request.signal.aborted ? 'Server belum memberi respons. Waktu tunggu habis.' : translateApiError(0, ''));
      err.status = 0;
      err.network = true;
      err.payload = {};
      throw err;
    } finally {
      clearTimeout(timeout);
      signal.removeEventListener('abort', abortRequest);
    }
    if (!res.ok) {
      const err = new Error(translateApiError(res.status, data.error));
      err.status = res.status;
      err.rawMessage = data.error || '';
      err.payload = data;
      throw err;
    }
    return data;
  }

  function setButtonState(btn, label, disabled) {
    if (btn.hasAttribute('aria-busy')) {
      btn.dataset.idleLabel = label;
      if (disabled !== undefined) btn.dataset.idleDisabled = String(disabled);
    } else {
      btn.textContent = label;
      if (disabled !== undefined) btn.disabled = disabled;
    }
  }

  async function withBusy(btn, busyText, fn) {
    btn.dataset.idleLabel = btn.textContent;
    btn.disabled = true;
    btn.setAttribute('aria-busy', 'true');
    btn.textContent = busyText;
    try {
      return await fn();
    } finally {
      btn.removeAttribute('aria-busy');
      setButtonState(btn, btn.dataset.idleLabel, btn.dataset.idleDisabled === 'true');
      delete btn.dataset.idleLabel;
      delete btn.dataset.idleDisabled;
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

  function emptyStateEl(line1, line2, actionLabel, onAction) {
    const box = document.createElement('div');
    box.className = 'empty-panel';
    const p1 = document.createElement('p');
    p1.textContent = line1;
    const p2 = document.createElement('p');
    p2.className = 'meta';
    p2.textContent = line2;
    box.append(p1, p2);
    if (actionLabel && typeof onAction === 'function') {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'btn btn-secondary';
      btn.textContent = actionLabel;
      btn.addEventListener('click', onAction);
      box.appendChild(btn);
    }
    return box;
  }

  function currentBalance() {
    return state.dashboard && state.dashboard.user ? state.dashboard.user.balance : 0;
  }

  function goTopup() {
    navigate('billing');
    const inp = $('topupAmount');
    if (inp) inp.focus();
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
    setButtonState($('authSubmitBtn'), isReg ? 'Buat akun' : 'Masuk');
    $('authPass').setAttribute('autocomplete', isReg ? 'new-password' : 'current-password');
    setFieldError('authUser', 'authUserErr', '');
    setFieldError('authPass', 'authPassErr', '');
    clearAuthError();
    updateStarterHint();
  }

  function showAuthError(msg, withRetry = false) {
    $('authFormErr').textContent = msg;
    $('authFormErr').hidden = false;
    $('btnRetryBoot').hidden = !withRetry;
  }

  function clearAuthError() {
    $('authFormErr').hidden = true;
    $('btnRetryBoot').hidden = true;
  }

  function updateStarterHint() {
    const n = state.starterCredits;
    const hint = $('authStarterHint');
    if (state.authMode === 'register' && n > 0) {
      hint.textContent = `Akun baru otomatis mendapat ${n.toLocaleString('id-ID')} kredit awal untuk mencoba Pod dan AI Gateway.`;
      hint.hidden = false;
    } else {
      hint.hidden = true;
    }
  }

  document.querySelectorAll('[data-auth-mode]').forEach((b) => {
    b.addEventListener('click', () => setAuthMode(b.dataset.authMode));
  });

  async function loadPublicHealth() {
    const googleBtn = $('btnGoogleAuth');
    const divider = $('authOAuthDivider');
    try {
      const h = await api('/healthz');
      const showGoogle = Boolean(h && h.googleAuth);
      state.starterCredits = Math.max(0, Number(h && h.starterCredits) || 0);
      updateStarterHint();
      if (googleBtn && divider) {
        googleBtn.hidden = !showGoogle;
        divider.hidden = !showGoogle;
      }
    } catch (_) {
      if (googleBtn && divider) {
        googleBtn.hidden = true;
        divider.hidden = true;
      }
    }
  }

  function resetGoogleBtn() {
    const btn = $('btnGoogleAuth');
    btn.disabled = false;
    const lbl = btn.querySelector('span');
    if (lbl) lbl.textContent = 'Lanjutkan dengan Google';
  }
  // Returning via browser back/bfcache would leave the button stuck on "Mengarahkan…".
  window.addEventListener('pageshow', resetGoogleBtn);

  $('btnRetryBoot').addEventListener('click', () => {
    withBusy($('btnRetryBoot'), 'Memeriksa…', loadDashboard).catch(() => {});
  });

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
    clearAuthError();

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

    const registering = state.authMode === 'register';
    const endpoint = registering ? '/api/register' : '/api/login';
    const busyText = registering ? 'Membuat akun…' : 'Memasuki konsol…';
    try {
      await withBusy($('authSubmitBtn'), busyText, async () => {
        const res = await api(endpoint, { username, password });
        if (registering && typeof res.apiKey === 'string') state.revealedKey = res.apiKey;
        $('authPass').value = '';
        await loadDashboard().catch(() => {});
      });
    } catch (err) {
      if (err.name === 'AbortError') return;
      showAuthError(err.message);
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

  // Drop per-account state so a logout or expired session never shows the previous user's key, order or reply.
  function resetSession() {
    sessionRequests.abort();
    sessionRequests = new AbortController();
    dismissToast();
    stopPolling();
    state.dashboard = null;
    state.activeOrderId = '';
    state.lastPaidOrderId = '';
    state.flashLedgerRef = '';
    state.revealedKey = '';
    state.drawerPodId = '';
    state.confirmAction = null;
    state.lastFocused = null;
    state.lastAIReplyText = '';
    $('keyModalBackdrop').hidden = true;
    $('modalKeyValue').textContent = '';
    $('createKeyBackdrop').hidden = true;
    $('confirmBackdrop').hidden = true;
    $('logsDrawerBackdrop').hidden = true;
    $('drawerLogsPre').textContent = '';
    $('checkoutPanel').hidden = true;
    $('checkoutTitle').textContent = '';
    $('checkoutMeta').textContent = '';
    $('checkoutPayLink').removeAttribute('href');
    $('checkoutQRText').textContent = '';
    $('checkoutQRVisual').replaceChildren();
    $('checkoutFeedback').textContent = '';
    $('aiPrompt').value = $('aiPrompt').defaultValue;
    setAIStatus('');
    $('aiOutput').hidden = false;
    $('aiOutput').textContent = 'Belum ada request pada sesi ini.';
    $('aiReceiptBar').hidden = true;
    $('aiReceiptBar').replaceChildren();
    $('btnCopyAIReply').hidden = true;
    renderSnippet();
  }

  function showAuthView() {
    resetSession();
    $('consoleView').hidden = true;
    $('authView').hidden = false;
    loadPublicHealth();
  }

  async function performLogout() {
    stopPolling();
    try { await api('/api/logout', {}); } catch (_) {}
    showAuthView();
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
    const signal = sessionRequests.signal;
    try {
      const res = await withBusy($('btnCreateKeySubmit'), 'Membuat…', () =>
        api('/api/keys', { name, budgetLimit })
      );
      closeCreateKeyModal();
      await loadDashboard();
      throwIfAborted(signal);
      if (res.rawKey) openKeyRevealModal(res.rawKey, `API key "${res.apiKey.name}" siap`);
    } catch (err) {
      if (err.name === 'AbortError') return;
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
      if (err.name === 'AbortError') return;
      closeConfirm();
      showNotice(err.message, 'Gagal memproses tindakan');
    }
  });

  async function openPodDrawer(dep) {
    state.lastFocused = document.activeElement;
    state.drawerPodId = dep.id;
    $('drawerPodTitle').textContent = `Log pod: ${dep.name}`;
    $('drawerPodMeta').textContent = `Template ${dep.template} · Status ${POD_STATUS_LABEL[dep.status] || dep.status} · ID ${dep.id}`;

    const factsBox = $('drawerHardeningFacts');
    factsBox.replaceChildren();
    const h = dep.hardening || {};
    const facts = [
      h.readOnlyRootfs ? 'read-only rootfs' : null,
      h.capDropAll ? 'cap-drop ALL' : null,
      h.networkMode ? `net ${h.networkMode}` : null,
      h.pidsLimit ? `pids ${h.pidsLimit}` : null,
      h.memoryLimit ? `mem ${h.memoryLimit}` : null,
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
      if (err.name === 'AbortError') return;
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
    $('railBalance').textContent = formatCredits(d.user.balance);
    $('mobileBalance').textContent = formatCredits(d.user.balance);
    $('railUsername').textContent = `@${d.user.username}`;
    $('accountMenuMeta').textContent = `Masuk sebagai @${d.user.username}`;
    $('mobileAccountBtn').textContent = `@${d.user.username}`;
    $('mobileAccountMeta').textContent = `Masuk sebagai @${d.user.username}`;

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

    const modelName = cfg.aiModel || 'gemini-4-hydrogen';
    $('factAI').textContent = modelName;
    $('factPay').textContent = 'QRIS';
    $('factEndpoint').textContent = '/v1/chat/completions';
    $('factStatus').textContent = 'Operasional';

    // State-driven Next Step
    let nextLabel = 'Top up saldo';
    let nextView = 'billing';
    let nextTitle = 'Mulai dengan mengisi saldo';
    let nextDesc = 'Buat order top-up untuk mulai menggunakan pod dan AI gateway.';
    if (d.user.balance >= cfg.podDeployCost && (d.deployments || []).length === 0) {
      nextLabel = 'Deploy pod pertama';
      nextView = 'pods';
      nextTitle = 'Saldo siap, coba deploy pod';
      nextDesc = `Deploy template pilihan (${cfg.podDeployCost} kredit) untuk menjalankan workload.`;
    } else if (d.user.balance >= cfg.aiRequestCost && !(d.ledger || []).some((l) => l.kind === 'ai_settle' || l.kind === 'ai_reserve')) {
      nextLabel = 'Buka AI playground';
      nextView = 'ai';
      nextTitle = 'Uji AI gateway';
      nextDesc = `Kirim prompt ke ${modelName} dan lihat rincian pemakaian token.`;
    } else if (d.user.balance > 0) {
      nextLabel = 'Buka AI playground';
      nextView = 'ai';
      nextTitle = 'Semua layanan siap digunakan';
      nextDesc = 'Jalankan pod baru atau kirim request ke /v1/chat/completions.';
    }

    const usedAI = (d.ledger || []).some((l) => l.kind === 'ai_settle' || l.kind === 'ai_reserve');
    const usedPod = (d.ledger || []).some((l) => l.kind === 'pod_deploy');
    $('quickGuide').hidden = (d.deployments || []).length > 0 || usedAI || usedPod;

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
      return currentBalance() <= 0
        ? emptyStateEl('Belum ada transaksi.', 'Isi saldo untuk mulai menggunakan pod dan AI gateway.', 'Isi saldo', goTopup)
        : emptyStateEl('Belum ada transaksi.', 'Transaksi akan muncul setelah Anda memakai pod atau AI gateway.');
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
      td1.textContent = KIND_LABEL[e.kind] || e.kind;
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

    $('billingSub').textContent = 'Isi saldo kredit dengan konfirmasi pembayaran otomatis.';
    $('topupRangeHelp').textContent = `Minimal ${Number(minAmt).toLocaleString('id-ID')} kredit per transaksi.`;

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
      $('checkoutMeta').textContent = `Nominal: ${formatCredits(activeOrder.amount)}`;

      const statusWrap = $('checkoutStatusLabel');
      statusWrap.replaceWith(
        isPaid
          ? statusLabelEl('Pembayaran diterima', 'green', false)
          : statusLabelEl('Menunggu pembayaran…', 'amber', true)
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

      $('checkoutSandboxNote').hidden = !(activeOrder.provider === 'sumopod' && !isPaid);
      $('simulatorControls').hidden = !(cfg.allowSandboxSimulator && activeOrder.provider === 'sandbox');
    }

    $('paymentsTableContainer').replaceChildren(buildPaymentsTable(payments));
    $('fullLedgerContainer').replaceChildren(buildLedgerTable(d.ledger || []));
  }

  function buildPaymentsTable(rows) {
    if (!rows || rows.length === 0) {
      return currentBalance() <= 0
        ? emptyStateEl('Belum ada order pembayaran.', 'Buat order top-up di atas untuk mendapatkan tautan pembayaran.', 'Isi saldo', goTopup)
        : emptyStateEl('Belum ada order pembayaran.', 'Buat order top-up di atas untuk mendapatkan tautan pembayaran.');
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
      td2.textContent = PROVIDER_LABEL[p.provider] || p.provider;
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
      if (err.name === 'AbortError') return;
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
      if (err.name === 'AbortError') return;
      showNotice(err.message, 'Gagal mengirim webhook simulasi');
    }
  }
  $('btnSimConfirm').addEventListener('click', () => triggerSimWebhook($('btnSimConfirm'), 'Mengirim…'));
  $('btnSimReplay').addEventListener('click', () => triggerSimWebhook($('btnSimReplay'), 'Menguji…'));

  /* ---------------- Render Pods & Security ---------------- */
  function shortImageName(image) {
    const s = String(image || '').trim();
    if (!s) return 'busybox';
    const at = s.indexOf('@');
    return at > 0 ? s.slice(0, at) : s;
  }

  function renderPodsView(d) {
    const cfg = d.config;
    const offline = cfg.runnerMode === 'remote-docker' && cfg.runnerOnline === false;
    const lowPodCredit = d.user.balance < cfg.podDeployCost;
    $('podsOfflineNotice').hidden = !offline;
    setButtonState($('btnDeployPod'), offline ? 'Worker pod sedang offline' : `Deploy pod (${cfg.podDeployCost} kredit)`, offline);
    $('btnPodTopup').hidden = !lowPodCredit;
    $('podsDeployDesc').textContent = lowPodCredit
      ? `Saldo belum cukup: deploy pod butuh ${cfg.podDeployCost} kredit. Isi saldo terlebih dahulu.`
      : 'Biaya per deploy dipotong dari saldo; otomatis dikembalikan jika deploy gagal.';
    $('podsSub').textContent = offline
      ? 'Worker runtime sedang offline sementara — pod berjalan tetap terjaga hingga worker kembali.'
      : 'Kelola pod terisolasi dan pantau standar keamanannya.';

    const sel = $('podTemplate');
    if (sel.options.length === 0) {
      for (const t of (d.templates || [])) {
        const opt = document.createElement('option');
        opt.value = t.id;
        opt.textContent = `${t.name} (${shortImageName(t.image)})`;
        sel.appendChild(opt);
      }
    }

    $('podsTableContainer').replaceChildren(buildPodsTable(d.deployments || [], offline));

    const sec = d.securityAdvisor || {};
    const checks = sec.checks || [];
    const passedCount = checks.filter((c) => c.passed).length;
    $('secSummary').textContent = `${passedCount} dari ${checks.length} pemeriksaan keamanan lulus · Temuan terbuka: ${sec.openIssues ?? 0}`;
    const secBox = $('secChecksContainer');
    secBox.replaceChildren();
    for (const c of checks) {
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
        : statusLabelEl('Perlu tindakan', 'red', false);
      row.append(left, status);
      secBox.appendChild(row);
    }
  }

  function buildPodsTable(rows, offline) {
    if (!rows || rows.length === 0) {
      return currentBalance() <= 0
        ? emptyStateEl('Belum ada pod aktif.', 'Isi saldo dahulu, lalu deploy pod pertama Anda.', 'Isi saldo', goTopup)
        : emptyStateEl('Belum ada pod aktif.', 'Pilih template di atas untuk mendeploy pod pertama Anda.');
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
      const hd = dep.hardening || {};
      const chipTexts = [
        hd.readOnlyRootfs ? 'read-only' : null,
        hd.capDropAll ? 'cap-drop' : null,
        hd.networkMode ? `net=${hd.networkMode}` : null,
      ].filter(Boolean);
      if (chipTexts.length) {
        const chips = document.createElement('div');
        chips.className = 'pod-chips';
        chipTexts.forEach((t) => {
          const chip = document.createElement('span');
          chip.className = 'badge';
          chip.textContent = t;
          chips.appendChild(chip);
        });
        td2.appendChild(chips);
      }
      const td3 = document.createElement('td');
      td3.appendChild(
        offline && dep.status === 'running'
          ? statusLabelEl('Worker offline', 'amber', false)
          : statusLabelEl(
              POD_STATUS_LABEL[dep.status] || dep.status,
              POD_STATUS_TONE[dep.status] || 'neutral',
              dep.status === 'running'
            )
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
            'Pod akan dihentikan dan container terkait akan dibersihkan.',
            'Hentikan pod',
            async () => {
              const res = await api(`/api/projects/${encodeURIComponent(dep.id)}/stop`, {});
              await loadDashboard();
              showToast(
                res && res.cleanup === 'deferred'
                  ? `Pod ${dep.name} dihentikan; pembersihan container menyusul saat worker online.`
                  : `Pod ${dep.name} dihentikan.`
              );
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
      showToast(`Pod ${res.deployment.name} berstatus ${POD_STATUS_LABEL[res.deployment.status] || res.deployment.status}.`);
    } catch (err) {
      if (err.name === 'AbortError') return;
      setFieldError('podName', 'podNameErr', err.message);
      loadDashboard().catch(() => {});
    }
  });

  /* ---------------- Render AI & API Keys ---------------- */
  function renderAIView(d) {
    const cfg = d.config;
    const modelName = cfg.aiModel || 'gpt-4o-mini';
    $('aiActiveBadge').textContent = `Model: ${modelName}`;
    const lowAICredit = d.user.balance < cfg.aiRequestCost;
    $('aiModelSubtitle').textContent = lowAICredit
      ? `Saldo belum cukup: request AI butuh minimal ${cfg.aiRequestCost} kredit. Isi saldo terlebih dahulu.`
      : `Biaya menyesuaikan pemakaian token (batas reservasi ${cfg.aiRequestCost} kredit/request).`;
    $('btnAITopup').hidden = !lowAICredit;
    setButtonState($('btnSendAI'), `Kirim prompt (maks ${cfg.aiRequestCost} kredit)`);
    $('btnTestRefund').hidden = !cfg.allowSandboxSimulator;

    $('keysTableContainer').replaceChildren(buildKeysTable(d.apiKeys || []));
    renderSnippet();
  }

  function buildKeysTable(rows) {
    if (!rows || rows.length === 0) {
      return emptyStateEl('Belum ada API key.', 'Buat API key baru untuk memanggil endpoint /v1/chat/completions.', 'Buat API key', openCreateKeyModal);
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

  function aiFailureReceipt(err, label) {
    const bal = err.payload && typeof err.payload.balance === 'number' ? err.payload.balance : null;
    if (err.payload?.refunded === true) {
      return [label, '0 kredit ditagih (auto-refund)'].concat(bal === null ? [] : [`saldo ${formatCredits(bal)}`]);
    }
    if (err.status === 502 && err.payload?.refunded === false) {
      return [label, 'Pengembalian kredit sedang diproses'];
    }
    if (err.status === 402) return ['Permintaan dibatalkan', LOW_BALANCE_TEXT];
    if (err.network || err.status >= 500) {
      return ['Status kredit belum terkonfirmasi', 'Periksa saldo dan riwayat sebelum mengirim ulang.'];
    }
    return ['Permintaan dibatalkan', '0 kredit ditagih'];
  }

  function setAIStatus(message, pending = false) {
    const status = $('aiStatus');
    status.className = pending ? 'code-box ai-pending' : 'sr-only';
    status.textContent = message;
  }

  async function runPlayground(prompt, simulateError = false) {
    const send = $('btnSendAI');
    const test = $('btnTestRefund');
    if (send.disabled || test.disabled) return;
    const [button, other] = simulateError ? [test, send] : [send, test];
    const output = $('aiOutput');
    const copy = $('btnCopyAIReply');
    const signal = sessionRequests.signal;
    other.disabled = true;
    state.lastAIReplyText = '';
    copy.hidden = true;
    output.hidden = true;
    setAIReceipt([]);
    setAIStatus(simulateError ? 'Menguji pengembalian kredit…' : 'Model sedang menyiapkan respons…', true);
    const slow = setTimeout(() => {
      button.textContent = 'Masih diproses…';
      setAIStatus('Permintaan masih diproses. Anda bisa membuka menu lain sambil menunggu.', true);
    }, 10000);
    let statusMessage, tone;
    try {
      const res = await withBusy(button, simulateError ? 'Menguji…' : 'Menyiapkan respons…', () =>
        api('/api/ai', { prompt, simulateError })
      );
      state.lastAIReplyText = res.reply || '';
      output.textContent = state.lastAIReplyText || '(respons kosong)';
      copy.hidden = !state.lastAIReplyText;
      statusMessage = 'Respons model siap.';
      const u = res.usage || {};
      const modelLabel = res.failover && res.requestedModel
        ? `model ${res.model} (failover dari ${res.requestedModel})`
        : `model ${res.model}`;
      setAIReceipt([
        modelLabel,
        `${u.prompt_tokens || 0}/${u.completion_tokens || 0} token`,
        `-${res.charged} kredit`,
        `saldo ${formatCredits(res.balance)}`,
      ]);
    } catch (err) {
      if (err.name === 'AbortError') return;
      const simulatedRefund = simulateError && err.payload?.refunded === true;
      output.textContent = simulatedRefund ? 'Simulasi berhasil. Kredit dikembalikan.' : err.message;
      setAIReceipt(aiFailureReceipt(err, simulatedRefund ? 'Uji auto-refund' : 'Permintaan gagal'));
      statusMessage = output.textContent;
      tone = simulatedRefund ? 'green' : 'red';
    } finally {
      clearTimeout(slow);
      other.disabled = false;
      if (!signal.aborted) {
        setAIStatus(statusMessage);
        output.hidden = false;
        if (state.view !== 'ai') showToast(statusMessage, tone);
      }
    }
    await loadDashboard().catch(() => {});
  }

  $('aiPrompt').addEventListener('input', () => setFieldError('aiPrompt', 'aiPromptErr', ''));
  $('aiForm').addEventListener('submit', (e) => {
    e.preventDefault();
    const prompt = $('aiPrompt').value.trim();
    if (!prompt) {
      setFieldError('aiPrompt', 'aiPromptErr', 'Masukkan prompt terlebih dahulu.');
      $('aiPrompt').focus();
      return;
    }
    setFieldError('aiPrompt', 'aiPromptErr', '');
    runPlayground(prompt);
  });
  $('btnTestRefund').addEventListener('click', () => {
    runPlayground($('aiPrompt').value.trim() || 'Uji refund atomik', true);
  });

  copyWithFeedback($('btnCopyAIReply'), () => state.lastAIReplyText);
  $('btnPodTopup').addEventListener('click', goTopup);
  $('btnAITopup').addEventListener('click', goTopup);

  copyWithFeedback($('btnCopyAICurl'), () => {
    const prompt = $('aiPrompt').value.trim();
    if (!prompt) return '';
    const model = (state.dashboard && state.dashboard.config && state.dashboard.config.aiModel) || 'gpt-4o-mini';
    const key = state.revealedKey || 'sk-rlp-YOUR_KEY';
    const body = JSON.stringify({ model, messages: [{ role: 'user', content: prompt }] }).replace(/'/g, "'\\''");
    return `curl ${window.location.origin}/v1/chat/completions \\\n  -H "Content-Type: application/json" \\\n  -H "Authorization: Bearer ${key}" \\\n  -d '${body}'`;
  });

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
      if (err.name === 'AbortError') return;
      if (err.status === 401) {
        showAuthView();
        return;
      }
      if (state.dashboard) {
        // Already signed in: keep the console, just surface the failure.
        showNotice(err.message, 'Gagal memuat dashboard');
      } else {
        // Cold boot: never leave a blank screen; offer a retry from the auth view.
        stopPolling();
        $('consoleView').hidden = true;
        $('authView').hidden = false;
        showAuthError(
          err.network
            ? 'Tidak dapat terhubung ke server. Periksa koneksi lalu coba lagi.'
            : 'Layanan sedang memulai atau belum siap. Tunggu sebentar lalu coba lagi.',
          true
        );
        loadPublicHealth();
      }
      throw err;
    }

    clearAuthError();
    state.dashboard = d;
    $('authView').hidden = true;
    $('consoleView').hidden = false;
    navigate(readHashView());
    renderDashboard(d);
  }

  (() => {
    try {
      const sp = new URLSearchParams(window.location.search);
      const errCode = sp.get('authError');
      if (errCode !== null && $('authFormErr')) {
        showAuthError(Object.prototype.hasOwnProperty.call(AUTH_ERROR_TEXT, errCode)
          ? AUTH_ERROR_TEXT[errCode]
          : AUTH_ERROR_GENERIC);
        sp.delete('authError');
        const nextUrl = window.location.pathname + (sp.toString() ? `?${sp.toString()}` : '') + (window.location.hash || '');
        window.history.replaceState({}, '', nextUrl);
      }
    } catch (_) {}
  })();

  loadDashboard().catch(() => {}).finally(() => { $('bootStatus').hidden = true; });
})();
