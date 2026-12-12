'use strict';

const $ = (id) => document.getElementById(id);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const state = {
  cfg: null,
  user: null,
  btcAddress: null,
  deposit: { requestId: null, invoice: null, receiveId: null, recipientId: null, amount: 0 },
  withdraw: { verified: false, payout: 0, fee: 0 },
  polls: {},
  lastVerify: null,
};

// ---------- small helpers ----------

function esc(v) {
  return String(v == null ? '' : v)
    .replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;').replaceAll("'", '&#39;');
}

function setResult(el, message, kind) {
  if (typeof el === 'string') el = $(el);
  el.className = 'result' + (kind ? ' ' + kind : '');
  el.textContent = message;
}

function setVerify(el, message) {
  if (typeof el === 'string') el = $(el);
  el.className = 'verify';
  el.textContent = message;
}

async function api(path, opts) {
  opts = opts || {};
  const init = { method: opts.method || 'GET', headers: {} };
  if (opts.body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch(path, init);
  let data;
  try { data = await res.json(); } catch (e) { data = { error: 'invalid JSON from backend' }; }
  if (!res.ok) throw new Error(data.error || (res.status + ' ' + res.statusText));
  return data;
}

function formatUnits(value, precision) {
  let s = BigInt(value).toString();
  const neg = s.startsWith('-');
  if (neg) s = s.slice(1);
  if (!precision) return (neg ? '-' : '') + s;
  s = s.padStart(precision + 1, '0');
  const cut = s.length - precision;
  return (neg ? '-' : '') + s.slice(0, cut) + '.' + s.slice(cut);
}

function renderQR(el, data) {
  el.innerHTML = '';
  if (!data || typeof QRCode === 'undefined') return;
  const canvas = document.createElement('canvas');
  el.appendChild(canvas);
  QRCode.toCanvas(canvas, data, { width: 220, margin: 1, errorCorrectionLevel: 'M' })
    .catch((e) => { el.textContent = 'QR error: ' + e.message; });
}

function currentUser() {
  return state.cfg.users.find((u) => u.id === $('user-select').value);
}

function stopPoll(name) {
  if (state.polls[name]) {
    clearTimeout(state.polls[name]);
    delete state.polls[name];
  }
}

function startPoll(name, fn, intervalMs) {
  stopPoll(name);
  const tick = async () => {
    let done = false;
    try {
      done = await fn();
    } catch (e) {
      // Keep the poll alive on transient transport errors; the UI shows the message.
      console.warn(name, e);
    }
    if (!done) state.polls[name] = setTimeout(tick, intervalMs);
    else delete state.polls[name];
  };
  tick();
}

async function copyText(value) {
  await navigator.clipboard.writeText(value);
}

function scriptHex(value) {
  if (!value) return '';
  const s = String(value).trim().toLowerCase();
  if (/^[0-9a-f]+$/.test(s) && s.length % 2 === 0) return s;
  try {
    const bin = atob(s);
    return Array.from(bin).map((c) => c.charCodeAt(0).toString(16).padStart(2, '0')).join('');
  } catch (e) {
    return s;
  }
}

function normalizeParsed(p) {
  return {
    contract_id: p.contract_id ?? p.contractId ?? '',
    schema_id: p.schema_id ?? p.schemaId ?? '',
    amount: String(p.amount ?? '0'),
    witness_script_hex: scriptHex(p.witness_script_hex ?? p.witnessScriptHex ?? p.witnessScript ?? p.witness_script ?? ''),
    secret_seal: p.secret_seal ?? p.secretSeal ?? '',
    transports: p.transports ?? [],
    expiry: Number(p.expiry ?? 0),
    assignment_name: p.assignment_name ?? p.assignmentName ?? '',
    recipient_id: p.recipient_id ?? p.recipientId ?? '',
  };
}

// ---------- invoice verification (mandatory) ----------

function sameAmount(a, b) {
  try { return BigInt(a) === BigInt(b); } catch (e) { return false; }
}

// verifyInvoice parses the invoice (browser WASM if available, otherwise the local sidecar)
// and compares the recipient script, contract and amount with values read from the chain.
// It never displays anything; callers must render only when result.ok is true.
async function verifyInvoice(invoice, amount, mode, checkSeal) {
  const u = currentUser();
  const symbol = state.cfg.assets.rgb20.sourceSymbol;
  const expected = await api('/api/invoice/expected?symbol=' + encodeURIComponent(symbol) +
    '&amount=' + encodeURIComponent(amount) + '&user=' + encodeURIComponent(u.id));

  let parsed = null;
  let source = '';
  let parseNote = '';
  const wantWasm = mode === 'local' && $('prefer-wasm').checked && window.RGBInvoiceParser;

  if (wantWasm) {
    try {
      parsed = normalizeParsed(await window.RGBInvoiceParser.parse(invoice));
      source = 'wasm-browser';
    } catch (e) {
      if (!state.cfg.localCompute.allowSidecarFallback) {
        throw new Error('browser WASM parser failed: ' + e.message);
      }
      parseNote = 'Browser WASM parser failed (' + e.message + '); using local sidecar fallback.';
    }
  }

  if (!parsed) {
    if (mode === 'local' && !state.cfg.localCompute.allowSidecarFallback) {
      throw new Error('No browser WASM invoice parser is loaded. Refusing to display an unverified invoice.');
    }
    const res = await api('/api/invoice/parse', { method: 'POST', body: { invoice: invoice } });
    parsed = normalizeParsed(res.parsed);
    source = 'sidecar';
    if (mode === 'local' && !parseNote) {
      parseNote = 'No browser WASM parser loaded: parsed by the local RGB sidecar (a separate process from the gateway).';
    }
  }

  const checks = [];
  if (checkSeal) {
    const actual = parsed.witness_script_hex;
    checks.push({
      name: 'Recipient seal / beneficiary script',
      ok: !!actual && actual === String(expected.scriptHex).toLowerCase(),
      expected: expected.scriptHex,
      actual: actual || '(blinded seal or missing — cannot verify)',
      note: 'source: ' + expected.sealSource + (expected.legacyFallback ? ' (LEGACY FALLBACK — shared TSS script)' : '') +
        (expected.sealError ? ' · ' + expected.sealError : ''),
    });
  } else {
    checks.push({
      name: 'Recipient seal',
      ok: true,
      expected: '(not applicable)',
      actual: 'withdrawal invoice pays the user, not the bridge TSS script',
      note: 'seal check applies to deposit invoices',
    });
  }
  checks.push({
    name: 'Contract / asset',
    ok: !!parsed.contract_id && parsed.contract_id === expected.contractId,
    expected: expected.contractId,
    actual: parsed.contract_id || '(missing)',
  });
  checks.push({
    name: 'Amount',
    ok: sameAmount(parsed.amount, amount),
    expected: String(amount),
    actual: String(parsed.amount),
  });

  return {
    ok: checks.every((c) => c.ok),
    parsed,
    expected,
    checks,
    source,
    parseNote,
  };
}

function renderVerification(el, result, title) {
  const badge = result.ok ? '<span class="ok">VERIFIED</span>' : '<span class="bad">REFUSED</span>';
  let html = '<div><strong>' + esc(title) + '</strong> — ' + badge +
    ' <span class="actual">(parsed by ' + esc(result.source) + ')</span></div>';
  for (const c of result.checks) {
    html += '<div class="check">' +
      '<span class="mark ' + (c.ok ? 'ok' : 'bad') + '">' + (c.ok ? '✓' : '✗') + '</span>' +
      '<span><strong>' + esc(c.name) + '</strong>' +
      (c.ok ? '' : ': expected <code>' + esc(c.expected) + '</code>, got <code>' + esc(c.actual) + '</code>') +
      (c.note ? ' <span class="actual">(' + esc(c.note) + ')</span>' : '') +
      '</span></div>';
  }
  if (result.parseNote) html += '<div class="check"><span class="mark warn">!</span><span>' + esc(result.parseNote) + '</span></div>';
  el.className = 'verify';
  el.innerHTML = html;
}

// ---------- status / balances ----------

function renderStatus(status) {
  const grid = $('status-grid');
  grid.innerHTML = '';
  for (const [name, v] of Object.entries(status)) {
    const div = document.createElement('div');
    div.className = 'item';
    let detail = '';
    if (v.ok && v.value && v.value.height != null) detail = ' · height ' + v.value.height;
    if (v.ok && v.value && v.value.assets != null) detail = ' · ' + v.value.assets + ' asset(s)';
    const err = v.ok ? '' : '<div class="mono">' + esc(v.error) + '</div>';
    div.innerHTML = '<strong>' + esc(name) + '</strong><span class="' + (v.ok ? 'ok' : 'bad') + '">' +
      (v.ok ? 'online' : 'offline') + '</span>' + esc(detail) + err;
    grid.appendChild(div);
  }
}

async function loadStatus() {
  try {
    renderStatus(await api('/api/status'));
  } catch (e) {
    renderStatus({ backend: { ok: false, error: e.message } });
  }
}

async function loadBalance(mapped) {
  const u = currentUser();
  const r = await api('/api/balance?user=' + encodeURIComponent(u.id) + '&symbol=' + encodeURIComponent(mapped));
  return r;
}

async function loadBalances() {
  try {
    const [btc, rgb] = await Promise.all([
      loadBalance(state.cfg.assets.btc.mappedSymbol),
      loadBalance(state.cfg.assets.rgb20.mappedSymbol),
    ]);
    $('bal-xbtc').textContent = formatUnits(btc.balance, btc.precision);
    $('bal-rgb20').textContent = formatUnits(rgb.balance, rgb.precision);
    return { btc, rgb };
  } catch (e) {
    $('bal-xbtc').textContent = 'error';
    $('bal-rgb20').textContent = 'error';
    throw e;
  }
}

// ---------- BTC ----------

function showBitcoinAddress(item) {
  state.btcAddress = item;
  $('btc-address-box').hidden = false;
  $('btc-address').textContent = item.address;
  const meta = $('btc-address-meta');
  meta.innerHTML = '';
  const table = document.createElement('div');
  table.className = 'table-wrap';
  renderTable(table, ['role', 'address', 'pkScript'], [
    ['BTC deposit address (P2WSH — pay BTC here)', item.address, item.pkScript],
    ['RGB seal script (RGB invoice beneficiary — do NOT send BTC here)', item.rgbAddress || '(missing)', item.rgbPkScript || '(missing)'],
  ]);
  meta.appendChild(table);
  const note = document.createElement('p');
  note.className = 'hint';
  note.textContent = 'registered at height ' + item.height + ' · chain33 user ' + item.chain33 +
    '. Both scripts come from the same RegisterDepositScript registration. If the RGB seal fields are missing, re-register on a chain with #104; RGB invoices will be refused.';
  meta.appendChild(note);
  renderQR($('btc-qr'), 'bitcoin:' + item.address);
}

async function refreshDepositAddress(showErrors) {
  const u = currentUser();
  const r = await api('/api/btc/deposit-address?user=' + encodeURIComponent(u.id));
  if (r.registered) {
    showBitcoinAddress(r);
    return true;
  }
  $('btc-address-box').hidden = true;
  if (showErrors) setResult('btc-register-result', 'not registered yet for ' + u.address, 'warn');
  return false;
}

async function registerBTCDeposit() {
  const u = currentUser();
  if (!u) return;
  stopPoll('btcRegister');
  setResult('btc-register-result', 'submitting RegisterDepositScript…');
  try {
    const r = await api('/api/btc/register', { method: 'POST', body: { user: u.id } });
    setResult('btc-register-result', 'tx ' + r.txHash + ' sent; waiting for chain commit and registration…');
    let tries = 0;
    startPoll('btcRegister', async () => {
      tries++;
      try {
        if (await refreshDepositAddress(false)) {
          setResult('btc-register-result', 'registered. address: ' + state.btcAddress.address, 'ok');
          return true;
        }
      } catch (e) {
        setResult('btc-register-result', 'query error: ' + e.message, 'bad');
        return true;
      }
      if (tries > 60) {
        setResult('btc-register-result', 'registration not visible after 2 minutes; check the node and the register tx.', 'bad');
        return true;
      }
      setResult('btc-register-result', 'waiting for registration… (' + tries + ')');
      return false;
    }, 2000);
  } catch (e) {
    setResult('btc-register-result', 'register failed: ' + e.message, 'bad');
  }
}

async function sendBTCDeposit() {
  const u = currentUser();
  const sats = Number($('btc-deposit-sats').value);
  if (!u || !(sats > 0)) return;
  stopPoll('btcDeposit');
  setResult('btc-deposit-status', 'broadcasting faucet payment…');
  let before;
  try {
    before = (await loadBalance(state.cfg.assets.btc.mappedSymbol)).balance;
  } catch (e) {
    setResult('btc-deposit-status', 'cannot read XBTC balance: ' + e.message, 'bad');
    return;
  }
  try {
    const r = await api('/api/btc/send-test-deposit', { method: 'POST', body: { user: u.id, sats: sats } });
    let tries = 0;
    setResult('btc-deposit-status',
      'BTC tx ' + r.txid + ' sent to ' + r.address + '\nwaiting for confirmations, relay and mint (signet blocks are ~10 min)…');
    startPoll('btcDeposit', async () => {
      tries++;
      try {
        const b = await loadBalance(state.cfg.assets.btc.mappedSymbol);
        const target = Number(before) + sats;
        if (Number(b.balance) >= target) {
          setResult('btc-deposit-status',
            'minted ✓  XBTC ' + formatUnits(before, b.precision) + ' → ' + formatUnits(b.balance, b.precision) +
            '\nBTC tx: ' + r.txid, 'ok');
          await loadBalances();
          return true;
        }
        const rec = await api('/api/btc/received?address=' + encodeURIComponent(r.address));
        setResult('btc-deposit-status',
          'BTC tx ' + r.txid + ' broadcast; address received ' + rec.receivedSats + ' sats total.' +
          '\nXBTC balance ' + formatUnits(b.balance, b.precision) + ', waiting for mint… (' + tries + ')');
      } catch (e) {
        setResult('btc-deposit-status', 'poll error: ' + e.message, 'bad');
      }
      if (tries > 240) {
        setResult('btc-deposit-status', 'still not minted after ~60 min. Check BTC confirmations and the bridge logs.', 'bad');
        return true;
      }
      return false;
    }, 15000);
  } catch (e) {
    setResult('btc-deposit-status', 'deposit failed: ' + e.message, 'bad');
  }
}

function withdrawStatusLabel(s) {
  switch (s) {
    case 'pending': return 'processing (assets locked, waiting for the bridge)';
    case 'settled': return 'completed (payout + on-chain burn confirmed)';
    case 'released': return 'refunded (withdrawal failed and assets were unlocked)';
    default: return 'unknown / not yet visible on this node';
  }
}

async function submitBTCWithdraw() {
  const u = currentUser();
  const amount = Number($('btc-withdraw-sats').value);
  const feeRate = Number($('btc-withdraw-feerate').value) || 1;
  const dest = $('btc-withdraw-dest').value.trim();
  if (!u || !(amount > 0) || !dest) {
    setResult('btc-withdraw-status', 'amount, fee rate and destination are required', 'bad');
    return;
  }
  stopPoll('btcWithdraw');
  setResult('btc-withdraw-status', 'submitting withdraw…');
  try {
    const r = await api('/api/withdraw', {
      method: 'POST',
      body: { user: u.id, symbol: state.cfg.assets.btc.sourceSymbol, amount: amount, feeRate: feeRate, destination: dest },
    });
    setResult('btc-withdraw-status', 'chain33 tx ' + r.txHash + '\nassets are locked immediately; waiting for settlement…');
    await loadBalances();
    let tries = 0;
    startPoll('btcWithdraw', async () => {
      tries++;
      try {
        const s = await api('/api/withdraw/status?txHash=' + encodeURIComponent(r.txHash));
        const extra = s.pending ? '\npending amount: ' + s.pending.amount + ' · target: ' + s.pending.targetAddress : '';
        setResult('btc-withdraw-status',
          'status: ' + s.status + ' — ' + withdrawStatusLabel(s.status) +
          '\nfinalState: ' + (s.finalState || '(none)') + extra +
          (s.consignmentHash ? '\nconsignment: ' + s.consignmentHash : ''));
        if (s.status === 'settled' || s.status === 'released') {
          await loadBalances();
          return true;
        }
      } catch (e) {
        setResult('btc-withdraw-status', 'status error: ' + e.message, 'bad');
      }
      if (tries > 360) {
        setResult('btc-withdraw-status', 'still not settled after ~30 min. Check the bridge logs.', 'bad');
        return true;
      }
      return false;
    }, 5000);
  } catch (e) {
    setResult('btc-withdraw-status', 'withdraw failed: ' + e.message, 'bad');
  }
}

// ---------- RGB / USDT deposit ----------

function hideInvoiceBox() {
  $('rgb-invoice-box').hidden = true;
  $('rgb-invoice').value = '';
  $('rgb-pay-test').disabled = true;
  renderQR($('rgb-qr'), '');
  setVerify('rgb-verify-result', '');
}

async function useInvoice(invoice, receiveId, recipientId, amount, mode, statusEl) {
  state.deposit.invoice = invoice;
  state.deposit.receiveId = receiveId || null;
  state.deposit.recipientId = recipientId || null;
  state.deposit.amount = amount;
  // Make the same invoice available to local-compute mode.
  $('rgb-local-invoice').value = invoice;
  setResult(statusEl, 'verifying invoice (script, contract, amount)…');
  let result;
  try {
    result = await verifyInvoice(invoice, amount, mode, true);
  } catch (e) {
    hideInvoiceBox();
    setResult(statusEl, 'REFUSED: ' + e.message, 'bad');
    return false;
  }
  state.lastVerify = result;
  if (result.ok && recipientId && result.parsed.recipient_id && recipientId !== result.parsed.recipient_id) {
    result.ok = false;
    result.checks.push({
      name: 'recipient_id (gateway vs invoice)',
      ok: false,
      expected: recipientId,
      actual: result.parsed.recipient_id,
      note: 'the gateway record points at a different recipient than the invoice',
    });
  }
  renderVerification($('verify-details'), result, 'Deposit invoice');
  if (!result.ok) {
    hideInvoiceBox();
    renderVerification($('rgb-verify-result'), result, 'Deposit invoice');
    $('rgb-invoice-box').hidden = false; // show only the refusal, no QR/invoice
    $('rgb-invoice').value = '';
    $('rgb-pay-test').disabled = true;
    setResult(statusEl, 'REFUSED: invoice does not match the expected seal/contract/amount. Do not pay it.', 'bad');
    return false;
  }
  renderVerification($('rgb-verify-result'), result, 'Deposit invoice');
  $('rgb-invoice-box').hidden = false;
  $('rgb-invoice').value = invoice;
  renderQR($('rgb-qr'), invoice);
  $('rgb-pay-test').disabled = !(state.cfg.simulatedPayment && receiveId && recipientId);
  $('rgb-pay-test').title = state.cfg.simulatedPayment ? '' : 'simulated payment is disabled in config';
  setResult(statusEl, 'invoice verified and ready to pay.', 'ok');
  startMintPoll();
  return true;
}

// startMintPoll follows the gateway status view until the bridge mints or rejects. It runs for
// API-mode invoices even when the payment is made by an external wallet.
function startMintPoll() {
  const id = state.deposit.requestId;
  if (!id) return;
  stopPoll('rgbMint');
  let tries = 0;
  startPoll('rgbMint', async () => {
    tries++;
    try {
      const s = await api('/api/deposit/status?id=' + encodeURIComponent(id));
      if (s.status === 'minted') {
        setResult('rgb-deposit-status', 'minted ✓  request ' + id + (s.btc_txid ? ' · BTC tx ' + s.btc_txid : ''), 'ok');
        await loadBalances();
        return true;
      }
      if (s.status === 'rejected') {
        setResult('rgb-deposit-status', 'REJECTED: ' + (s.reason || 'no reason given'), 'bad');
        return true;
      }
      setResult('rgb-deposit-status', 'request ' + id + ': ' + s.status +
        ' — waiting for payment / consignment / mint (signet confirmation gate). (' + tries + ')');
    } catch (e) {
      setResult('rgb-deposit-status', 'status poll error: ' + e.message, 'bad');
    }
    if (tries > 480) {
      setResult('rgb-deposit-status', 'no terminal status after ~2 h. Check chain balance and bridge logs.', 'bad');
      return true;
    }
    return false;
  }, 15000);
}

function setDepositMode() {
  const mode = $('rgb-deposit-mode').value;
  $('rgb-api-controls').hidden = mode !== 'api';
  $('rgb-local-controls').hidden = mode !== 'local';
  state.deposit = { requestId: null, invoice: null, receiveId: null, recipientId: null, amount: 0 };
  stopPoll('rgbRequest');
  stopPoll('rgbMint');
  hideInvoiceBox();
  setResult('rgb-request-status', '');
  setResult('rgb-local-status', '');
  setResult('rgb-deposit-status', '');
}

async function requestRGBInvoice() {
  const u = currentUser();
  const amount = Number($('rgb-deposit-amount').value);
  if (!u || !(amount > 0)) {
    setResult('rgb-request-status', 'amount must be positive', 'bad');
    return;
  }
  stopPoll('rgbRequest');
  hideInvoiceBox();
  setResult('rgb-request-status', 'signing deposit request and posting it to the gateway…');
  try {
    const r = await api('/api/deposit/request', { method: 'POST', body: { user: u.id, amount: amount } });
    state.deposit.requestId = r.request_id;
    setResult('rgb-request-status',
      'request ' + r.request_id + ' stored by the gateway (created=' + (r.gateway && r.gateway.created) + ').' +
      '\nwaiting for the bridge to issue the invoice…');
    let tries = 0;
    startPoll('rgbRequest', async () => {
      tries++;
      try {
        const s = await api('/api/deposit/status?id=' + encodeURIComponent(r.request_id));
        if (s.status === 'rejected') {
          setResult('rgb-request-status', 'REJECTED by the bridge: ' + (s.reason || 'no reason given'), 'bad');
          return true;
        }
        if (s.invoice) {
          const ok = await useInvoice(s.invoice, s.receive_id, s.recipient_id, amount, 'api', 'rgb-request-status');
          return ok || true;
        }
        if (s.status === 'minted') {
          setResult('rgb-request-status', 'unexpected: minted without a visible invoice', 'warn');
          await loadBalances();
          return true;
        }
        setResult('rgb-request-status', 'status ' + s.status + '; waiting for invoice… (' + tries + ')');
      } catch (e) {
        setResult('rgb-request-status', 'poll error: ' + e.message, 'bad');
      }
      if (tries > 150) {
        setResult('rgb-request-status', 'no invoice after ~5 min. Check the bridge/gateway logs.', 'bad');
        return true;
      }
      return false;
    }, 2000);
  } catch (e) {
    setResult('rgb-request-status', 'request failed: ' + e.message, 'bad');
  }
}

async function verifyLocalInvoice() {
  const invoice = $('rgb-local-invoice').value.trim();
  const amount = Number($('rgb-deposit-amount').value);
  if (!invoice) {
    setResult('rgb-local-status', 'paste an invoice first', 'bad');
    return;
  }
  await useInvoice(invoice, null, null, amount, 'local', 'rgb-local-status');
}

async function simulateRGBPayment() {
  const d = state.deposit;
  if (!d.invoice || !d.receiveId || !d.recipientId) {
    setResult('rgb-pay-status', 'simulated payment needs an API-mode invoice (receiveId/recipientId).', 'bad');
    return;
  }
  stopPoll('rgbMint');
  stopPoll('rgbDeposit');
  $('rgb-pay-test').disabled = true;
  setResult('rgb-pay-status', 'running test-only payment: user_pay → TSS sign-psbt → broadcast → consignment…');
  try {
    const before = (await loadBalance(state.cfg.assets.rgb20.mappedSymbol)).balance;
    const r = await api('/api/rgb/pay-test', {
      method: 'POST',
      body: { invoice: d.invoice, receiveId: d.receiveId, recipientId: d.recipientId },
    });
    setResult('rgb-pay-status', 'BTC tx ' + r.txid + '\nsteps:\n- ' + r.steps.join('\n- ') +
      '\n\nwaiting for the bridge mint (signet block ~10 min)…');
    let tries = 0;
    startPoll('rgbDeposit', async () => {
      tries++;
      try {
        const b = await loadBalance(state.cfg.assets.rgb20.mappedSymbol);
        const target = Number(before) + Number(d.amount);
        if (Number(b.balance) >= target) {
          setResult('rgb-pay-status', 'minted ✓  balance ' + formatUnits(before, b.precision) + ' → ' +
            formatUnits(b.balance, b.precision), 'ok');
          setResult('rgb-deposit-status', 'minted ✓', 'ok');
          await loadBalances();
          return true;
        }
        if (state.deposit.requestId) {
          const s = await api('/api/deposit/status?id=' + encodeURIComponent(state.deposit.requestId));
          if (s.status === 'minted') {
            setResult('rgb-pay-status', 'minted ✓ (gateway status)', 'ok');
            await loadBalances();
            return true;
          }
          if (s.status === 'rejected') {
            setResult('rgb-pay-status', 'REJECTED: ' + (s.reason || 'no reason'), 'bad');
            return true;
          }
          setResult('rgb-pay-status', 'BTC tx ' + r.txid + ' broadcast; gateway status ' + s.status +
            '; waiting for mint… (' + tries + ')');
        }
      } catch (e) {
        setResult('rgb-pay-status', 'poll error: ' + e.message, 'bad');
      }
      if (tries > 240) {
        setResult('rgb-pay-status', 'still not minted after ~60 min. Check BTC confirmations and bridge logs.', 'bad');
        return true;
      }
      return false;
    }, 15000);
  } catch (e) {
    setResult('rgb-pay-status', 'simulated payment failed: ' + e.message, 'bad');
    $('rgb-pay-test').disabled = false;
  }
}

// ---------- RGB / USDT withdraw ----------

async function loadWithdrawalFee() {
  try {
    const eff = await api('/api/effective-config?symbol=' + encodeURIComponent(state.cfg.assets.rgb20.sourceSymbol));
    const fee = Number(eff.withdrawFeeMinUnits || 0);
    const amount = Number($('rgb-withdraw-amount').value) || 0;
    const payout = amount - fee;
    state.withdraw.fee = fee;
    state.withdraw.payout = payout;
    state.withdraw.verified = false;
    $('rgb-withdraw-submit').disabled = true;
    setVerify('rgb-withdraw-verify-result', '');
    if (eff.configured && eff.config) {
      setResult('rgb-fee-info',
        'withdrawFeeMinUnits = ' + fee + ' · pauseWithdraw = ' + !!(eff.config.pauseWithdraw) +
        '\nRequired invoice amount = withdraw amount − fee = ' + payout, 'warn');
    } else {
      setResult('rgb-fee-info', 'no effective bridge config (fee treated as 0). Required invoice amount = ' + payout);
    }
  } catch (e) {
    state.withdraw.fee = 0;
    state.withdraw.payout = (Number($('rgb-withdraw-amount').value) || 0);
    state.withdraw.verified = false;
    $('rgb-withdraw-submit').disabled = true;
    setResult('rgb-fee-info', 'cannot read effective bridge config: ' + e.message + ' (reload before withdrawing)', 'bad');
  }
}

async function generateTestWithdrawInvoice() {
  const payout = state.withdraw.payout;
  if (!(payout > 0)) {
    setResult('rgb-withdraw-verify-result', 'payout must be positive (amount must exceed the fee)', 'bad');
    return;
  }
  try {
    const r = await api('/api/rgb/user-invoice', { method: 'POST', body: { amount: payout } });
    $('rgb-withdraw-invoice').value = r.invoice;
    await verifyWithdrawInvoice();
  } catch (e) {
    setResult('rgb-withdraw-verify-result', 'cannot generate test invoice: ' + e.message, 'bad');
  }
}

async function verifyWithdrawInvoice() {
  const invoice = $('rgb-withdraw-invoice').value.trim();
  if (!invoice) {
    setVerify('rgb-withdraw-verify-result', 'paste or generate an invoice first');
    return;
  }
  if (!(state.withdraw.payout > 0)) {
    setVerify('rgb-withdraw-verify-result', 'withdraw amount must exceed the fee');
    return;
  }
  const el = $('rgb-withdraw-verify-result');
  setVerify(el, 'verifying withdrawal invoice (contract + payout amount)…');
  try {
    // The beneficiary is the user's own seal, so the TSS seal check does not apply here.
    const result = await verifyInvoice(invoice, state.withdraw.payout, 'local', false);
    state.lastVerify = result;
    renderVerification(el, result, 'Withdrawal invoice');
    renderVerification($('verify-details'), result, 'Withdrawal invoice');
    state.withdraw.verified = result.ok;
    $('rgb-withdraw-submit').disabled = !result.ok;
    if (!result.ok) setVerify(el, 'REFUSED: invoice does not match the required contract/payout amount');
  } catch (e) {
    state.withdraw.verified = false;
    $('rgb-withdraw-submit').disabled = true;
    setResult(el, 'REFUSED: ' + e.message, 'bad');
  }
}

async function submitRGBWithdraw() {
  const u = currentUser();
  const amount = Number($('rgb-withdraw-amount').value);
  // RGB20 提现不接受用户费率：链上只接受 0，矿工费率由桥选择。
  const feeRate = 0;
  const invoice = $('rgb-withdraw-invoice').value.trim();
  if (!u || !state.withdraw.verified || !(amount > 0) || !invoice) {
    setResult('rgb-withdraw-status', 'verify the invoice and enter an amount first', 'bad');
    return;
  }
  stopPoll('rgbWithdraw');
  setResult('rgb-withdraw-status', 'submitting withdraw (invoice amount must equal amount − fee)…');
  try {
    const r = await api('/api/withdraw', {
      method: 'POST',
      body: {
        user: u.id,
        symbol: state.cfg.assets.rgb20.sourceSymbol,
        amount: amount,
        feeRate: feeRate,
        destination: invoice,
      },
    });
    setResult('rgb-withdraw-status', 'chain33 tx ' + r.txHash + '\nassets are locked immediately; waiting for settlement…');
    await loadBalances();
    let tries = 0;
    startPoll('rgbWithdraw', async () => {
      tries++;
      try {
        const s = await api('/api/withdraw/status?txHash=' + encodeURIComponent(r.txHash));
        setResult('rgb-withdraw-status',
          'status: ' + s.status + ' — ' + withdrawStatusLabel(s.status) +
          '\nfinalState: ' + (s.finalState || '(none)') +
          (s.consignmentHash ? '\nconsignment: ' + s.consignmentHash : ''));
        if (s.status === 'settled' || s.status === 'released') {
          await loadBalances();
          return true;
        }
      } catch (e) {
        setResult('rgb-withdraw-status', 'status error: ' + e.message, 'bad');
      }
      if (tries > 360) {
        setResult('rgb-withdraw-status', 'still not settled after ~30 min. Check the bridge logs.', 'bad');
        return true;
      }
      return false;
    }, 5000);
  } catch (e) {
    setResult('rgb-withdraw-status', 'withdraw failed: ' + e.message, 'bad');
  }
}


// ---------- role-based console: shared rendering ----------

function b64ToHex(s) {
  if (!s) return '';
  try {
    const bin = atob(s);
    return Array.from(bin).map((c) => c.charCodeAt(0).toString(16).padStart(2, '0')).join('');
  } catch (e) {
    return String(s);
  }
}

function fmtTime(unix) {
  const n = Number(unix);
  if (!n) return '';
  return new Date(n * 1000).toLocaleString();
}

function renderTable(container, headers, rows) {
  if (typeof container === 'string') container = $(container);
  container.innerHTML = '';
  const table = document.createElement('table');
  const thead = document.createElement('thead');
  const htr = document.createElement('tr');
  for (const h of headers) {
    const th = document.createElement('th');
    th.textContent = h;
    htr.appendChild(th);
  }
  thead.appendChild(htr);
  table.appendChild(thead);
  const tbody = document.createElement('tbody');
  if (!rows || rows.length === 0) rows = [['—'].concat(new Array(Math.max(0, headers.length - 1)).fill(''))];
  for (const row of rows) {
    const tr = document.createElement('tr');
    for (const c of row) {
      const td = document.createElement('td');
      if (c && typeof c === 'object' && 'text' in c) {
        td.textContent = c.text == null ? '' : String(c.text);
        if (c.cls) td.className = c.cls;
      } else {
        td.textContent = c == null ? '' : String(c);
      }
      tr.appendChild(td);
    }
    tbody.appendChild(tr);
  }
  table.appendChild(tbody);
  container.appendChild(table);
}

function appendTableSection(el, title, headers, rows, note) {
  const h = document.createElement('h4');
  h.textContent = title;
  el.appendChild(h);
  if (note) {
    const p = document.createElement('p');
    p.className = 'hint';
    p.textContent = note;
    el.appendChild(p);
  }
  if (!rows || rows.length === 0) {
    const p = document.createElement('p');
    p.className = 'hint';
    p.textContent = 'none';
    el.appendChild(p);
    return;
  }
  const div = document.createElement('div');
  div.className = 'table-wrap';
  renderTable(div, headers, rows);
  el.appendChild(div);
}

function renderPre(el, value) {
  if (typeof el === 'string') el = $(el);
  if (typeof value === 'string') el.textContent = value;
  else el.textContent = JSON.stringify(value, null, 2);
}

function shortHex(s, n) {
  s = String(s || '');
  n = n || 10;
  if (s.length <= n * 2 + 1) return s;
  return s.slice(0, n) + '…' + s.slice(-n);
}

function setTabStatus(id, message, kind) {
  setResult(id, message, kind);
}

// ---------- User history ----------

async function loadUserHistory() {
  const u = currentUser();
  if (!u) return;
  const el = $('user-history');
  el.textContent = 'loading…';
  try {
    const h = await api('/api/user/history?user=' + encodeURIComponent(u.id));
    renderUserHistory(el, h);
  } catch (e) {
    el.textContent = 'history error: ' + e.message;
  }
}

function renderUserHistory(el, h) {
  el.innerHTML = '';
  const ops = (h.operations || []).slice().sort((a, b) => (b.height || 0) - (a.height || 0));
  appendTableSection(el, 'On-chain operations (this node, last 200 per symbol/kind)', ['kind', 'symbol', 'amount', 'owner', 'height', 'settled', 'chain33 tx'], ops.map((o) => [
    o.kind === 1 ? 'mint' : o.kind === 2 ? 'burn' : String(o.kind),
    o.symbol, o.amount, o.owner, o.height, o.settled ? 'yes' : 'no', shortHex(b64ToHex(o.chain33TxHash), 12),
  ]));
  if (h.operationErrors && h.operationErrors.length) {
    appendTableSection(el, 'Operation query errors', ['error'], h.operationErrors.map((e) => [e]));
  }

  const p = h.pending || {};
  if (p.available) {
    appendTableSection(el, 'Pending withdrawals (local node index)', ['amount', 'feeRate', 'asset', 'target', 'tx'], (p.items || []).map((x) => [
      x.amount, x.feeRate, x.assetSymbol, x.targetAddress, shortHex(b64ToHex(x.txHash), 12),
    ]));
  } else {
    appendTableSection(el, 'Pending withdrawals', ['error'], p.error ? [[p.error]] : []);
  }

  const ev = h.events || {};
  if (ev.available) {
    appendTableSection(el, 'Gateway events tied to this user', ['seq', 'time', 'type', 'id', 'payload'], (ev.items || []).map((e) => [
      e.seq, fmtTime(e.occurred_at), e.type, shortHex(e.id, 10), JSON.stringify(e.payload).slice(0, 300),
    ]), 'total matching: ' + ev.total);
  } else {
    appendTableSection(el, 'Gateway events', ['error'], ev.error ? [[ev.error]] : []);
  }
}

// ---------- Ops ----------

async function loadOps() {
  $('ops-overview').textContent = 'loading…';
  try {
    renderOpsOverview(await api('/api/ops/overview'));
  } catch (e) {
    $('ops-overview').textContent = 'overview error: ' + e.message;
  }
  try {
    renderTreasury('ops-treasury', await api('/api/ops/treasury'));
  } catch (e) {
    $('ops-treasury').textContent = 'treasury error: ' + e.message;
  }
  try {
    renderSweep(await api('/api/ops/sweep'));
  } catch (e) {
    $('ops-sweep').textContent = 'sweep error: ' + e.message;
  }
  try {
    renderBridge(await api('/api/ops/bridge'));
  } catch (e) {
    $('ops-bridge').textContent = 'bridge error: ' + e.message;
  }
  await loadOpsMetrics();
  await loadOpsEvents();
  await loadOpsMonitoring();
}

function renderOpsOverview(ov) {
  const el = $('ops-overview');
  const rows = [];
  for (const key of ['chain33', 'sidecar', 'gateway', 'btc']) {
    const v = ov[key] || {};
    rows.push([key, v.ok ? 'online' : 'offline', v.height == null ? '' : v.height, v.assets == null ? '' : v.assets + ' asset(s)', v.error || '']);
  }
  for (const p of (ov.paras || [])) {
    rows.push(['para:' + p.name, p.ok ? 'online' : 'offline', p.height == null ? '' : p.height, '', p.error || '']);
  }
  renderTable(el, ['component', 'state', 'height', 'detail', 'error'], rows);
  if (ov.parasNote) {
    const p = document.createElement('p');
    p.className = 'hint';
    p.textContent = ov.parasNote;
    el.appendChild(p);
  }
  const b = ov.bridge || {};
  const bp = document.createElement('p');
  bp.className = 'hint';
  bp.textContent = b.available
    ? 'bridge snapshots: ' + b.summary.nodes + ' node(s), breaker=' + (b.summary.breakerTripped ? 'TRIPPED ' + b.summary.breakerReason : 'closed') + ', outbox pending=' + b.summary.outboxPending
    : 'bridge snapshots unavailable: ' + (b.error || '');
  el.appendChild(bp);
}

function renderTreasury(elId, t) {
  const el = typeof elId === 'string' ? $(elId) : elId;
  el.innerHTML = '';
  const rows = [];
  const mp = t.mainPool || {};
  rows.push(['main pool / TSS address', mp.address || 'unavailable', mp.available ? mp.balanceSats + ' sats (' + mp.utxos + ' utxos)' : 'unavailable', mp.error || '']);
  const seals = t.seals || {};
  rows.push(['RGB seal dust', seals.available ? seals.count + ' seal(s)' : 'unavailable', seals.available ? seals.btcSats + ' sats · ' + seals.assetMinUnits + ' asset min units' : '', seals.error || '']);
  const rgb = t.rgb || {};
  rows.push(['RGB treasury', rgb.available ? rgb.symbol : 'unavailable', rgb.available ? 'settled=' + rgb.settled + ' pending=' + rgb.pending : '', rgb.error || '']);
  const fr = t.feeReserve || {};
  rows.push(['fee reserve (estimate)', fr.available ? 'estimated' : 'unavailable', fr.available ? (fr.estimateSats == null ? 'n/a' : fr.estimateSats + ' sats') : '', fr.error || '']);
  rows.push(['pending BTC payout demand (estimate)', fr.available ? 'from ledger' : 'unavailable', fr.available ? (fr.pendingBtcPayoutSats || 0) + ' sats' : '', '']);
  renderTable(el, ['item', 'source', 'value', 'error'], rows);
  const note = document.createElement('p');
  note.className = 'hint';
  note.textContent = 'fee reserve = confirmed main-pool sats − estimated pending BTC payouts from withdraw.locked events. It is an estimate, not an accounting reserve. Main-pool UTXOs come from the BTC address index (searchrawtransactions, capped at 200 txs).';
  el.appendChild(note);
  if (t.errors && t.errors.length) appendTableSection(el, 'Unavailable inputs', ['error'], t.errors.map((e) => [e]));
}

function renderSweep(sw) {
  const el = $('ops-sweep');
  el.innerHTML = '';
  if (!sw.available) {
    el.textContent = 'unavailable: ' + (sw.error || '');
    return;
  }
  renderTable(el, ['metric', 'value'], [
    ['sweep.completed count', sw.count],
    ['total fee (sats)', sw.feeSats],
    ['total input value (sats)', sw.inputSats],
  ]);
  appendTableSection(el, 'Recent sweeps', ['seq', 'time', 'sweep txid', 'inputs', 'input sats', 'fee sats', 'fee rate'], (sw.events || []).map((e) => [
    e.seq, fmtTime(e.occurred_at), e.payload.sweep_txid, e.payload.input_count, e.payload.input_value, e.payload.fee, e.payload.fee_rate,
  ]));
  const p = document.createElement('p');
  p.className = 'hint';
  p.textContent = sw.note || '';
  el.appendChild(p);
}

function renderBridge(br) {
  const el = $('ops-bridge');
  el.innerHTML = '';
  if (!br.available) {
    el.textContent = 'unavailable: ' + (br.error || '');
    return;
  }
  renderTable(el, ['metric', 'value'], [
    ['nodes', br.summary.nodes],
    ['breaker tripped', br.summary.breakerTripped ? 'YES' : 'no'],
    ['breaker reason', br.summary.breakerReason || ''],
    ['outbox pending', br.summary.outboxPending],
  ]);
  const det = document.createElement('details');
  const sum = document.createElement('summary');
  sum.textContent = 'Raw bridge snapshots';
  det.appendChild(sum);
  const pre = document.createElement('pre');
  pre.className = 'result-pre';
  pre.textContent = JSON.stringify(br.snapshots, null, 2);
  det.appendChild(pre);
  el.appendChild(det);
}

async function loadOpsMetrics() {
  const el = $('ops-metrics-summary');
  el.textContent = 'loading /metrics…';
  try {
    const m = await api('/api/ops/metrics');
    renderTable(el, ['series', 'labels', 'value'], (m.series || []).slice(0, 300).map((s) => [s.name, JSON.stringify(s.labels || {}), s.value]));
    $('ops-metrics-raw').textContent = m.raw || '';
  } catch (e) {
    el.textContent = 'metrics error: ' + e.message;
  }
}

async function loadOpsEvents() {
  const el = $('ops-events-table');
  const meta = $('ops-events-meta');
  meta.textContent = 'loading…';
  const type = encodeURIComponent($('ops-events-type').value.trim());
  const contains = encodeURIComponent($('ops-events-contains').value.trim());
  const limit = Number($('ops-events-limit').value) || 100;
  try {
    const r = await api('/api/ops/events?type=' + type + '&contains=' + contains + '&limit=' + limit);
    if (!r.available) {
      meta.textContent = 'unavailable: ' + (r.error || '');
      el.innerHTML = '';
      return;
    }
    meta.textContent = 'loaded ' + r.total + ' event(s); ' + r.matched + ' matched the filter; showing the latest ' + Math.min(limit, r.matched) + '. last cursor=' + r.last_cursor;
    renderTable(el, ['seq', 'time', 'type', 'id', 'payload'], (r.events || []).map((e) => [
      e.seq, fmtTime(e.occurred_at), e.type, shortHex(e.id, 12), JSON.stringify(e.payload).slice(0, 400),
    ]));
    const types = document.createElement('p');
    types.className = 'hint';
    types.textContent = 'event types: ' + Object.entries(r.types || {}).map(([k, v]) => k + '=' + v).join(', ');
    meta.appendChild(types);
  } catch (e) {
    meta.textContent = 'events error: ' + e.message;
    el.innerHTML = '';
  }
}

// ---------- Monitoring (optional Alertmanager / Prometheus proxy) ----------

async function loadOpsMonitoring() {
  const statusEl = $('ops-monitoring-status');
  const alertsEl = $('ops-monitoring-alerts');
  const recEl = $('ops-monitoring-reconcile');
  const tgtEl = $('ops-monitoring-targets');
  alertsEl.innerHTML = '';
  recEl.innerHTML = '';
  tgtEl.innerHTML = '';

  const m = state.cfg && state.cfg.monitoring;
  if (!m || !m.configured) {
    statusEl.textContent = 'monitoring not enabled (set monitoring.alertmanagerUrl and/or monitoring.prometheusUrl in config.json)';
    return;
  }
  statusEl.textContent = 'loading monitoring…';
  const notes = [];

  if (!m.alerts) {
    alertsEl.textContent = 'monitoring not enabled (monitoring.alertmanagerUrl is empty)';
  } else {
    try {
      const r = await api('/api/monitoring/alerts');
      if (!r.available) {
        alertsEl.textContent = 'alerts unavailable: ' + (r.error || r.message || '');
      } else {
        renderMonitoringAlerts(alertsEl, r.alerts || []);
        notes.push((r.alerts || []).length + ' alert(s)');
      }
    } catch (e) {
      alertsEl.textContent = 'alerts error: ' + e.message;
    }
  }

  if (!m.reconcile) {
    recEl.textContent = 'monitoring not enabled (monitoring.prometheusUrl is empty)';
  } else {
    try {
      const r = await api('/api/monitoring/reconcile');
      renderMonitoringReconcile(recEl, r);
      if (r.available) notes.push('reconcile ' + (r.ok ? 'ok' : 'MISMATCH'));
    } catch (e) {
      recEl.textContent = 'reconcile error: ' + e.message;
    }
  }

  if (!m.targets) {
    tgtEl.textContent = 'monitoring not enabled (monitoring.prometheusUrl is empty)';
  } else {
    try {
      const r = await api('/api/monitoring/targets');
      if (!r.available) {
        tgtEl.textContent = 'targets unavailable: ' + (r.error || r.message || '');
      } else {
        renderMonitoringTargets(tgtEl, r.targets || []);
        notes.push((r.targets || []).length + ' target(s)');
      }
    } catch (e) {
      tgtEl.textContent = 'targets error: ' + e.message;
    }
  }

  statusEl.textContent = notes.length
    ? 'monitoring: ' + notes.join(' · ')
    : 'monitoring enabled; no data returned';
}

function severityClass(severity) {
  const s = String(severity || '').toLowerCase();
  if (s === 'critical') return 'sev-critical';
  if (s === 'warning') return 'sev-warning';
  return 'sev-info';
}

function renderMonitoringAlerts(el, alerts) {
  el.innerHTML = '';
  if (!alerts.length) {
    const p = document.createElement('p');
    p.className = 'hint';
    p.textContent = 'no active alerts';
    el.appendChild(p);
    return;
  }
  renderTable(el, ['alert', 'severity', 'state', 'active since', 'summary'], alerts.map((a) => [
    a.alertname || '—',
    { text: a.severity || 'unknown', cls: severityClass(a.severity) },
    { text: a.state || '', cls: a.state === 'active' ? 'sev-critical' : 'sev-warning' },
    a.activeSince ? new Date(a.activeSince).toLocaleString() : '',
    a.summary || '',
  ]));
}

function renderMonitoringReconcile(el, r) {
  el.innerHTML = '';
  if (!r.available) {
    const p = document.createElement('p');
    p.className = 'hint';
    p.textContent = 'reconcile unavailable: ' + (r.error || r.message || 'no data');
    el.appendChild(p);
    return;
  }
  const ok = r.ok === true;
  const bad = r.ok === false;
  renderTable(el, ['metric', 'value'], [
    ['reconcile ok', { text: r.ok == null ? 'unknown' : (ok ? 'ok' : 'MISMATCH'), cls: bad ? 'reconcile-bad' : (ok ? 'reconcile-ok' : '') }],
    ['diff count', { text: r.diffs == null ? '—' : String(r.diffs), cls: bad ? 'reconcile-bad' : '' }],
    ['last run', r.lastRun ? new Date(r.lastRun).toLocaleString() : '—'],
  ]);
  if (bad) {
    const p = document.createElement('p');
    p.className = 'result bad';
    p.textContent = 'reconciliation is NOT ok: ' +
      (r.diffs == null ? 'diff count unknown' : r.diffs + ' comparison(s) outside tolerance') +
      '. Treat as an accounting incident until explained.';
    el.appendChild(p);
  }
}

function renderMonitoringTargets(el, targets) {
  el.innerHTML = '';
  if (!targets.length) {
    const p = document.createElement('p');
    p.className = 'hint';
    p.textContent = 'no gateway/reconcile targets reported';
    el.appendChild(p);
    return;
  }
  renderTable(el, ['target', 'job', 'instance', 'health', 'last error'], targets.map((t) => [
    t.name || '',
    t.job || '',
    t.instance || '',
    { text: t.health || '', cls: t.health === 'up' ? 'reconcile-ok' : 'reconcile-bad' },
    t.lastError || '',
  ]));
}

function renderGrafanaLink() {
  const el = $('finance-grafana');
  el.innerHTML = '';
  const url = state.cfg && state.cfg.monitoring && state.cfg.monitoring.grafanaUrl;
  if (!url) {
    el.textContent = 'monitoring not enabled (set monitoring.grafanaUrl in config.json)';
    return;
  }
  const a = document.createElement('a');
  a.href = url;
  a.target = '_blank';
  a.rel = 'noopener noreferrer';
  a.textContent = 'Open Grafana dashboard';
  el.appendChild(a);
}

// ---------- Governance ----------

function flattenEffective(eff) {
  const out = {};
  if (!eff) return out;
  if (eff.error) {
    out.error = eff.error;
    return out;
  }
  out.configured = eff.configured;
  out.pendingActivationHeight = eff.pendingActivationHeight;
  out.withdrawFeeMinUnits = eff.withdrawFeeMinUnits;
  const c = eff.config || {};
  for (const k of ['limitsEnabled', 'pauseDeposit', 'pauseWithdraw', 'maxPerTx', 'maxPerWindow1h', 'maxPerWindow24h', 'maxMintPerWindow', 'largeDepositThreshold', 'largeDepositExtraConfirmations', 'withdrawMaxFeeRateSatPerVbyte', 'rgb20WithdrawFeeLockVbytes']) {
    out[k] = c[k];
  }
  out.rgb20WithdrawFee = (c.rgb20WithdrawFee || []).map((f) => f.symbol + '=' + f.feeMinUnits).join(', ');
  return out;
}

async function loadGov() {
  const asset = $('gov-asset').value;
  $('gov-status').textContent = 'loading…';
  try {
    const ov = await api('/api/gov/overview?asset=' + encodeURIComponent(asset));
    const pending = (ov.pending || []).map((p) => p.scope + ': activation height ' + p.pendingActivationHeight).join('; ');
    $('gov-status').textContent = (ov.note || '') + (pending ? ' | pending: ' + pending : '');
    const g = flattenEffective(ov.effectiveGlobal);
    const a = flattenEffective(ov.effectiveAsset);
    const keys = Array.from(new Set(Object.keys(g).concat(Object.keys(a))));
    renderTable('gov-effective', ['field', 'global (empty symbol)', a.error ? asset + ' (error)' : asset], keys.map((k) => [k, g[k], a[k]]));
    renderPre('gov-raw', { global: ov.rawGlobal, asset: ov.rawAsset });
    const cross = ov.crossChain || {};
    const rows = [];
    for (const [name, info] of Object.entries(cross)) {
      if (info && info.error) rows.push([name, 'error', '', '', '', '', info.error]);
      else rows.push([name, info.assetSymbol, info.tssAddress, shortHex(info.pubkeyHex, 12), shortHex(info.pkScriptHex, 12), info.assetKind, info.precision]);
    }
    renderTable('gov-crosschain', ['asset', 'symbol', 'TSS address', 'pubkey', 'pkScript', 'kind', 'precision'], rows);
    $('gov-apply-asset').value = asset;
  } catch (e) {
    $('gov-status').textContent = 'governance error: ' + e.message;
  }
}

function parseFeeList(raw) {
  const out = [];
  for (const part of String(raw || '').split(',')) {
    const s = part.trim();
    if (!s) continue;
    const eq = s.indexOf('=');
    if (eq <= 0) continue;
    out.push({ symbol: s.slice(0, eq).trim(), feeMinUnits: Number(s.slice(eq + 1).trim()) });
  }
  return out;
}

function watchTx(txHash, elId) {
  if (typeof elId !== 'undefined') {
    setResult(elId, 'tx ' + txHash + ' submitted; waiting for a block…');
  }
  let tries = 0;
  startPoll('tx-' + elId, async () => {
    tries++;
    try {
      const d = await api('/api/tx?hash=' + encodeURIComponent(txHash));
      let msg = 'tx ' + txHash + (d.committed ? '\ncommitted at height ' + d.height : '\nnot committed yet (mempool)');
      if (d.committed) {
        if (d.execOk) msg += '\nexecution: OK (' + d.receiptTyName + ')';
        else if (d.execErr) msg += '\nEXECUTION FAILED (' + d.receiptTyName + ') — the change was NOT applied';
        else msg += '\nexecution: ' + (d.receiptTyName || 'unknown');
        if (d.logs) msg += '\nreceipt logs: ' + JSON.stringify(d.logs).slice(0, 600);
      }
      if (elId) setResult(elId, msg, d.execErr ? 'bad' : d.execOk ? 'ok' : '');
      if (d.committed) return true;
    } catch (e) {
      if (elId) setResult(elId, 'tx check error: ' + e.message, 'bad');
    }
    if (tries > 40) {
      if (elId) setResult(elId, 'tx ' + txHash + ' still not committed after ~2 minutes; check the node.', 'warn');
      return true;
    }
    return false;
  }, 3000);
}

async function submitGovApply() {
  const body = {
    user: $('gov-apply-user').value,
    assetSymbol: $('gov-apply-asset').value.trim(),
    fields: $('gov-apply-fields').value.split(',').map((s) => s.trim()).filter(Boolean),
    limitsEnabled: $('gov-apply-limits').checked,
    pauseDeposit: $('gov-apply-pause-deposit').checked,
    pauseWithdraw: $('gov-apply-pause-withdraw').checked,
    maxPerTx: Number($('gov-apply-max-per-tx').value) || 0,
    maxPerWindow1h: Number($('gov-apply-max-1h').value) || 0,
    maxPerWindow24h: Number($('gov-apply-max-24h').value) || 0,
    maxMintPerWindow: Number($('gov-apply-max-mint').value) || 0,
    largeDepositThreshold: Number($('gov-apply-large-threshold').value) || 0,
    largeDepositExtraConfirmations: Number($('gov-apply-large-extra').value) || 0,
    withdrawMaxFeeRateSatPerVbyte: Number($('gov-apply-max-fee-rate').value) || 0,
    rgb20WithdrawFeeLockVbytes: Number($('gov-apply-lock-vbytes').value) || 0,
    rgb20WithdrawFee: parseFeeList($('gov-apply-fees').value),
  };
  setResult('gov-apply-result', 'submitting BridgeConfigApply…');
  try {
    const r = await api('/api/gov/apply', { method: 'POST', body: body });
    $('gov-approve-apply-id').value = r.applyConfigId || r.txHash;
    setResult('gov-apply-result', 'apply submitted: ' + r.txHash + '\n' + (r.note || ''), 'ok');
    watchTx(r.txHash, 'gov-apply-result');
  } catch (e) {
    setResult('gov-apply-result', 'apply failed: ' + e.message, 'bad');
  }
}

async function submitGovApprove() {
  const body = {
    user: $('gov-approve-user').value,
    applyConfigId: $('gov-approve-apply-id').value.trim(),
    autonomyItemId: $('gov-approve-item-id').value.trim(),
  };
  if (!body.applyConfigId || !body.autonomyItemId) {
    setResult('gov-approve-result', 'applyConfigId and autonomyItemId are required', 'bad');
    return;
  }
  setResult('gov-approve-result', 'submitting BridgeConfigApprove…');
  try {
    const r = await api('/api/gov/approve', { method: 'POST', body: body });
    setResult('gov-approve-result', 'approve submitted: ' + r.txHash + '\n' + (r.note || ''), 'ok');
    watchTx(r.txHash, 'gov-approve-result');
  } catch (e) {
    setResult('gov-approve-result', 'approve failed: ' + e.message, 'bad');
  }
}

async function checkGovTx() {
  const hash = $('gov-tx-check-hash').value.trim();
  if (!hash) {
    setResult('gov-tx-check-result', 'enter a tx hash', 'bad');
    return;
  }
  try {
    const d = await api('/api/tx?hash=' + encodeURIComponent(hash));
    setResult('gov-tx-check-result', JSON.stringify(d, null, 2), d.execErr ? 'bad' : d.execOk ? 'ok' : '');
  } catch (e) {
    setResult('gov-tx-check-result', 'check error: ' + e.message, 'bad');
  }
}

async function loadGovSeal() {
  const symbol = $('gov-seal-symbol').value;
  const user = $('gov-seal-user').value.trim();
  const el = $('gov-seal-result');
  el.textContent = 'loading…';
  try {
    const r = await api('/api/gov/seal?symbol=' + encodeURIComponent(symbol) + '&user=' + encodeURIComponent(user));
    el.innerHTML = '';
    renderTable(el, ['field', 'value'], [
      ['asset', r.assetSymbol],
      ['wrapped symbol', r.wrappedSymbol],
      ['TSS address', r.tssAddress],
      ['TSS pubkey', r.pubkeyHex],
      ['TSS pkScript', r.pkScriptHex],
      ['assetKind', r.assetKind],
      ['precision', r.precision],
    ]);
    if (r.derived) {
      appendTableSection(el, 'Derived per-user scripts (from the on-chain TSS pubkey)', ['field', 'value'], [
        ['userID', r.derived.userID],
        ['BTC deposit address (P2WSH)', r.derived.address],
        ['BTC deposit pkScript', r.derived.pkScript],
        ['BTC deposit witnessScript', r.derived.witnessScript],
        ['RGB seal address', r.derived.rgbSealAddress || ''],
        ['RGB seal pkScript', r.derived.rgbSealPkScript || ''],
        ['RGB seal witnessScript', r.derived.rgbSealWitnessScript || ''],
        ['spec', r.derived.spec],
      ]);
      if (r.derived.rgbSealError) {
        const p = document.createElement('p');
        p.className = 'result bad';
        p.textContent = 'RGB seal derivation error: ' + r.derived.rgbSealError;
        el.appendChild(p);
      }
    }
    if (r.derivationError) {
      const p = document.createElement('p');
      p.className = 'result bad';
      p.textContent = 'derivation error: ' + r.derivationError;
      el.appendChild(p);
    }
  } catch (e) {
    el.textContent = 'seal query error: ' + e.message;
  }
}

// ---------- Finance ----------

async function loadFinance() {
  const el = $('finance-ledger');
  el.textContent = 'loading…';
  try {
    const f = await api('/api/finance/summary');
    el.textContent = f.ledger && f.ledger.available
      ? 'ledger: ' + f.ledger.events + ' events (last cursor ' + f.ledger.last_cursor + ')'
      : 'ledger unavailable: ' + ((f.ledger && f.ledger.error) || '');
    if (f.revenue && f.revenue.available) {
      renderTable('finance-revenue', ['asset', 'settled withdrawals', 'locked amount', 'expected payout', 'fee revenue'], (f.revenue.assets || []).map((a) => [
        a.assetSymbol, a.settledWithdrawals, a.lockedAmount, a.expectedPayout, a.feeRevenue,
      ]));
      const note = document.createElement('p');
      note.className = 'hint';
      note.textContent = f.revenue.note || '';
      $('finance-revenue').appendChild(note);
    } else {
      $('finance-revenue').textContent = 'unavailable: ' + ((f.revenue && f.revenue.error) || '');
    }

    const costs = f.costs || {};
    if (costs.available) {
      const rows = [];
      const sw = costs.sweep || {};
      rows.push(['sweep miner fees', sw.available ? sw.feeSats + ' sats' : 'unavailable', sw.available ? sw.count + ' sweep(s), input ' + sw.inputSats + ' sats' : '']);
      const wm = costs.withdrawMiner || {};
      rows.push(['withdrawal / RGB anchor miner fees (derived)', wm.available ? wm.feeSats + ' sats' : 'unavailable', wm.note || '']);
      rows.push(['  of which BTC withdrawals', wm.feeSats == null ? '' : wm.btcFeeSats + ' sats', 'derived from ' + (wm.derivedCount || 0) + ' tx(s); failed ' + (wm.failedCount || 0)]);
      rows.push(['  of which RGB anchors', wm.feeSats == null ? '' : wm.rgbFeeSats + ' sats', '']);
      renderTable('finance-costs', ['cost', 'value', 'basis'], rows);
      if (wm.errors && wm.errors.length) {
        appendTableSection($('finance-costs'), 'Derivation errors', ['error'], wm.errors.map((e) => [e]));
      }
      if (wm.error) {
        const p = document.createElement('p');
        p.className = 'result bad';
        p.textContent = wm.error;
        $('finance-costs').appendChild(p);
      }
    } else {
      $('finance-costs').textContent = 'unavailable: ' + (costs.error || '');
    }

    renderTable('finance-coverage', ['asset', 'revenue units', 'costs (sats)', 'comparable', 'note'], (f.coverage || []).map((c) => [
      c.assetSymbol, c.revenueUnits, c.costsSats == null ? '' : c.costsSats, c.comparable ? 'yes' : 'no',
      (c.note || '') + (c.coverageRatio != null ? ' ratio=' + c.coverageRatio.toFixed(4) : ''),
    ]));
    renderTreasury('finance-treasury', f.treasury || {});
  } catch (e) {
    el.textContent = 'finance error: ' + e.message;
  }
}

// ---------- Developer / Integration ----------

const devQueries = {
  chain: ['GetCrossChainInfo', 'GetEffectiveBridgeConfig', 'GetBridgeConfig', 'GetAsset', 'GetWithdrawStatus', 'GetWithdrawFinalState', 'GetDepositAddress', 'ListPendingTxByFrom', 'ListOperations', 'GetBalance'],
  sidecar: ['ListAssets', 'ListSeals', 'GetBalance', 'ParseInvoice'],
  gateway: ['healthz', 'deposit-status', 'deposit-request', 'events', 'metrics', 'bridge-metrics'],
  btc: ['height', 'received', 'tx', 'fee'],
};

function populateDevQueries() {
  const target = $('dev-query-target').value;
  const sel = $('dev-query-name');
  sel.innerHTML = '';
  for (const name of (devQueries[target] || [])) {
    const opt = document.createElement('option');
    opt.value = name;
    opt.textContent = name;
    sel.appendChild(opt);
  }
}

async function runDevQuery() {
  let params = {};
  const raw = $('dev-query-params').value.trim();
  if (raw) {
    try {
      params = JSON.parse(raw);
    } catch (e) {
      $('dev-query-result').textContent = 'invalid params JSON: ' + e.message;
      return;
    }
  }
  const body = { target: $('dev-query-target').value, name: $('dev-query-name').value, params: params };
  $('dev-query-result').textContent = 'running…';
  try {
    const r = await api('/api/dev/query', { method: 'POST', body: body });
    $('dev-query-result').textContent = r.error ? 'ERROR: ' + r.error : JSON.stringify(r.result, null, 2);
  } catch (e) {
    $('dev-query-result').textContent = 'query error: ' + e.message;
  }
}

async function devVerifyInvoice() {
  const invoice = $('dev-invoice').value.trim();
  const amount = Number($('dev-invoice-amount').value);
  const mode = $('dev-invoice-mode').value;
  if (!invoice) {
    setVerify('dev-invoice-result', 'paste an invoice first');
    $('dev-invoice-json').textContent = '';
    return;
  }
  setVerify('dev-invoice-result', 'parsing and verifying…');
  try {
    const result = await verifyInvoice(invoice, amount, mode, true);
    state.lastVerify = result;
    renderVerification($('dev-invoice-result'), result, 'Playground invoice');
    $('dev-invoice-json').textContent = JSON.stringify({ source: result.source, parsed: result.parsed, expected: result.expected, checks: result.checks, parseNote: result.parseNote }, null, 2);
  } catch (e) {
    setResult('dev-invoice-result', 'REFUSED: ' + e.message, 'bad');
    $('dev-invoice-json').textContent = '';
  }
}

let devEventSource = null;

function appendDevLog(line) {
  const el = $('dev-sse-log');
  const lines = (el.textContent ? el.textContent.split('\n') : []);
  lines.push(new Date().toLocaleTimeString() + '  ' + line);
  while (lines.length > 200) lines.shift();
  el.textContent = lines.join('\n');
  el.scrollTop = el.scrollHeight;
}

function startDevStream() {
  stopDevStream();
  if (!state.cfg.capabilities.depositSse) {
    appendDevLog('gateway.bridgeToken is not configured; SSE is unavailable');
    return;
  }
  devEventSource = new EventSource('/api/dev/stream');
  devEventSource.addEventListener('stream-open', (ev) => appendDevLog('stream-open ' + ev.data));
  devEventSource.addEventListener('stream-error', (ev) => appendDevLog('stream-error ' + ev.data));
  devEventSource.onmessage = (ev) => appendDevLog('data ' + ev.data);
  devEventSource.onerror = () => appendDevLog('transport error (EventSource will retry)');
}

function stopDevStream() {
  if (devEventSource) {
    devEventSource.close();
    devEventSource = null;
    appendDevLog('stopped');
  }
}

// ---------- tabs ----------

const loadedTabs = {};

function switchTab(name) {
  document.querySelectorAll('.tab').forEach((b) => b.classList.toggle('active', b.dataset.tab === name));
  document.querySelectorAll('.tab-panel').forEach((p) => p.classList.toggle('active', p.id === 'tab-' + name));
  if (!loadedTabs[name]) {
    loadedTabs[name] = true;
    if (name === 'ops') loadOps();
    if (name === 'gov') loadGov();
    if (name === 'finance') loadFinance();
    if (name === 'dev') {
      populateDevQueries();
      if (!state.cfg.capabilities.depositSse) $('dev-sse-start').disabled = true;
    }
    if (name === 'user') loadUserHistory();
  }
}

// ---------- init ----------

function updateParserStatus() {
  if (window.RGBInvoiceParser) {
    setResult('parser-status', 'Browser WASM parser detected (window.RGBInvoiceParser). Local-compute mode will parse in the browser.', 'ok');
  } else {
    setResult('parser-status',
      'No browser WASM invoice parser loaded. Local-compute mode will use the local sidecar parser (labeled) if allowed, ' +
      'otherwise it refuses to display the invoice. See README.md for the parser contract.', 'warn');
  }
}

async function onUserChange() {
  const u = currentUser();
  if (!u) return;
  state.user = u;
  $('account-address').textContent = u.address;
  state.deposit = { requestId: null, invoice: null, receiveId: null, recipientId: null, amount: 0 };
  hideInvoiceBox();
  setResult('btc-deposit-status', '');
  setResult('btc-withdraw-status', '');
  setResult('rgb-request-status', '');
  setResult('rgb-local-status', '');
  setResult('rgb-deposit-status', '');
  setResult('rgb-pay-status', '');
  setResult('rgb-withdraw-status', '');
  try { await refreshDepositAddress(false); } catch (e) { /* ignore until register */ }
  await loadBalances().catch(() => {});
  await loadWithdrawalFee();
  $('gov-seal-user').value = u.address;
  await loadUserHistory();
}

async function init() {
  try {
    state.cfg = await api('/api/config');
  } catch (e) {
    $('env-line').textContent = 'cannot load config: ' + e.message;
    return;
  }
  const cfg = state.cfg;
  $('env-line').textContent = 'chain title: ' + cfg.chainTitle + ' · chain33: ' + cfg.chain33Rpc +
    ' · gateway: ' + cfg.gatewayUrl;
  $('seal-source').textContent = cfg.expectedSealSource;
  $('btc-withdraw-dest').value = cfg.btc.fundingAddress || '';
  renderGrafanaLink();

  const sel = $('user-select');
  sel.innerHTML = '';
  for (const u of cfg.users) {
    const opt = document.createElement('option');
    opt.value = u.id;
    opt.textContent = u.label + ' (' + u.address.slice(0, 10) + '…)';
    sel.appendChild(opt);
  }

  sel.addEventListener('change', onUserChange);

  const symbols = [cfg.assets.btc.sourceSymbol, cfg.assets.rgb20.sourceSymbol];
  const fillSelect = (id, values, selected) => {
    const el = $(id);
    el.innerHTML = '';
    for (const v of values) {
      const opt = document.createElement('option');
      opt.value = v.value || v;
      opt.textContent = v.label || v;
      el.appendChild(opt);
    }
    if (selected) el.value = selected;
  };
  fillSelect('gov-asset', symbols, cfg.assets.rgb20.sourceSymbol);
  fillSelect('gov-seal-symbol', symbols, cfg.assets.btc.sourceSymbol);
  const userChoices = cfg.users.map((u) => ({ value: u.id, label: u.label }));
  fillSelect('gov-apply-user', userChoices, cfg.users[0].id);
  fillSelect('gov-approve-user', userChoices, cfg.users[0].id);
  $('gov-apply-asset').value = cfg.assets.rgb20.sourceSymbol;
  $('gov-seal-user').value = cfg.users[0].address;

  document.querySelectorAll('.tab').forEach((btn) => {
    btn.addEventListener('click', () => switchTab(btn.dataset.tab));
  });

  $('refresh-all').addEventListener('click', async () => {
    await loadStatus();
    await loadBalances().catch(() => {});
    await loadUserHistory();
  });
  $('user-history-refresh').addEventListener('click', loadUserHistory);

  $('ops-refresh').addEventListener('click', loadOps);
  $('ops-metrics-load').addEventListener('click', loadOpsMetrics);
  $('ops-events-load').addEventListener('click', loadOpsEvents);
  $('ops-monitoring-refresh').addEventListener('click', loadOpsMonitoring);

  $('gov-refresh').addEventListener('click', loadGov);
  $('gov-asset').addEventListener('change', loadGov);
  $('gov-apply-submit').addEventListener('click', submitGovApply);
  $('gov-approve-submit').addEventListener('click', submitGovApprove);
  $('gov-tx-check').addEventListener('click', checkGovTx);
  $('gov-seal-load').addEventListener('click', loadGovSeal);

  $('finance-refresh').addEventListener('click', loadFinance);

  $('dev-query-target').addEventListener('change', populateDevQueries);
  $('dev-query-run').addEventListener('click', runDevQuery);
  $('dev-invoice-verify').addEventListener('click', devVerifyInvoice);
  $('dev-sse-start').addEventListener('click', startDevStream);
  $('dev-sse-stop').addEventListener('click', stopDevStream);

  $('rgb-deposit-amount').addEventListener('change', () => {
    // The invoice is bound to the amount that was verified; changing the input invalidates it.
    state.deposit = { requestId: null, invoice: null, receiveId: null, recipientId: null, amount: 0 };
    stopPoll('rgbRequest');
    stopPoll('rgbMint');
    hideInvoiceBox();
    setResult('rgb-request-status', 'amount changed; request or verify the invoice again.');
    setResult('rgb-local-status', 'amount changed; verify the invoice again.');
    setResult('rgb-deposit-status', '');
  });
  $('rgb-deposit-mode').addEventListener('change', setDepositMode);
  $('prefer-wasm').addEventListener('change', updateParserStatus);

  $('btc-register').addEventListener('click', registerBTCDeposit);
  $('btc-send-deposit').addEventListener('click', sendBTCDeposit);
  $('btc-withdraw-submit').addEventListener('click', submitBTCWithdraw);
  $('btc-copy').addEventListener('click', () => state.btcAddress && copyText(state.btcAddress.address));

  $('rgb-request-invoice').addEventListener('click', requestRGBInvoice);
  $('rgb-local-verify').addEventListener('click', verifyLocalInvoice);
  $('rgb-pay-test').addEventListener('click', simulateRGBPayment);
  $('rgb-copy').addEventListener('click', () => copyText($('rgb-invoice').value));

  $('rgb-withdraw-amount').addEventListener('change', loadWithdrawalFee);
  $('rgb-gen-invoice').addEventListener('click', generateTestWithdrawInvoice);
  $('rgb-withdraw-verify').addEventListener('click', verifyWithdrawInvoice);
  $('rgb-withdraw-submit').addEventListener('click', submitRGBWithdraw);

  updateParserStatus();
  setDepositMode();
  await loadStatus();
  await onUserChange();
}

document.addEventListener('DOMContentLoaded', init);
