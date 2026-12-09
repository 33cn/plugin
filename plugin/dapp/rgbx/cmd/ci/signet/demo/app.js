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
      note: 'source: ' + expected.sealSource + (expected.sealError ? ' · ' + expected.sealError : ''),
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
  $('btc-address-meta').textContent = 'registered at height ' + item.height +
    ' · pkScript ' + item.pkScript + '\nchain33 user: ' + item.chain33;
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
  const feeRate = Number($('rgb-withdraw-feerate').value) || 1;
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

  const sel = $('user-select');
  sel.innerHTML = '';
  for (const u of cfg.users) {
    const opt = document.createElement('option');
    opt.value = u.id;
    opt.textContent = u.label + ' (' + u.address.slice(0, 10) + '…)';
    sel.appendChild(opt);
  }

  sel.addEventListener('change', onUserChange);
  $('refresh-all').addEventListener('click', async () => { await loadStatus(); await loadBalances().catch(() => {}); });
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
