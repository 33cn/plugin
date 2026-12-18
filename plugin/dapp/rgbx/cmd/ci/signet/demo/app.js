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
  faucetAutoPay: false,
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

function errorText(err) {
  if (err == null) return '';
  return err.message ? err.message : String(err);
}

// errorHtml renders a friendly Chinese sentence and keeps the raw backend text in a
// collapsible "详情" block so debugging information is never lost.
function errorHtml(message, raw) {
  return esc(message) + (raw
    ? '<details class="error-detail"><summary>详情</summary><pre>' + esc(raw) + '</pre></details>'
    : '');
}

function setError(el, message, err) {
  if (typeof el === 'string') el = $(el);
  el.className = 'result bad';
  el.innerHTML = errorHtml(message, errorText(err));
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
  try { data = await res.json(); } catch (e) { data = { error: '后端返回的 JSON 无效（invalid JSON from backend）' }; }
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
    .catch((e) => { el.textContent = '二维码生成失败（QR error）：' + e.message; });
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
        throw new Error('浏览器 WASM 解析器失败：' + e.message);
      }
      parseNote = '浏览器 WASM 解析器失败（' + e.message + '），改用本地侧车（sidecar）回退。';
    }
  }

  if (!parsed) {
    if (mode === 'local' && !state.cfg.localCompute.allowSidecarFallback) {
      throw new Error('未加载浏览器 WASM 发票解析器，拒绝显示未校验的发票。');
    }
    const res = await api('/api/invoice/parse', { method: 'POST', body: { invoice: invoice } });
    parsed = normalizeParsed(res.parsed);
    source = 'sidecar';
    if (mode === 'local' && !parseNote) {
      parseNote = '未加载浏览器 WASM 解析器：由本地 RGB 侧车（sidecar，独立于网关的进程）解析。';
    }
  }

  const checks = [];
  if (checkSeal) {
    const actual = parsed.witness_script_hex;
    checks.push({
      name: '收款封存 / 受益脚本（seal / beneficiary script）',
      ok: !!actual && actual === String(expected.scriptHex).toLowerCase(),
      expected: expected.scriptHex,
      actual: actual || '（封存被盲化或缺失，无法校验）',
      note: '来源（source）：' + expected.sealSource + (expected.legacyFallback ? '（兼容回退 LEGACY FALLBACK — 共享 TSS 脚本）' : '') +
        (expected.sealError ? ' · ' + expected.sealError : ''),
    });
  } else {
    checks.push({
      name: '收款封存（seal）',
      ok: true,
      expected: '（不适用）',
      actual: '提现发票付给用户本人，而不是桥的 TSS 脚本',
      note: '封存校验只适用于充值发票',
    });
  }
  checks.push({
    name: '合约 / 资产（contract / asset）',
    ok: !!parsed.contract_id && parsed.contract_id === expected.contractId,
    expected: expected.contractId,
    actual: parsed.contract_id || '（缺失）',
  });
  checks.push({
    name: '金额（amount）',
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
  const badge = result.ok ? '<span class="ok">校验通过（VERIFIED）</span>' : '<span class="bad">已拒绝（REFUSED）</span>';
  let html = '<div><strong>' + esc(title) + '</strong> — ' + badge +
    ' <span class="actual">（解析来源：' + esc(result.source) + '）</span></div>';
  for (const c of result.checks) {
    html += '<div class="check">' +
      '<span class="mark ' + (c.ok ? 'ok' : 'bad') + '">' + (c.ok ? '✓' : '✗') + '</span>' +
      '<span><strong>' + esc(c.name) + '</strong>' +
      (c.ok ? '' : '：期望 <code>' + esc(c.expected) + '</code>，实际 <code>' + esc(c.actual) + '</code>') +
      (c.note ? ' <span class="actual">（' + esc(c.note) + '）</span>' : '') +
      '</span></div>';
  }
  if (result.parseNote) html += '<div class="check"><span class="mark warn">!</span><span>' + esc(result.parseNote) + '</span></div>';
  el.className = 'verify';
  el.innerHTML = html;
}

// ---------- status / balances ----------

const COMPONENT_LABELS = {
  backend: '后端（backend）',
  chain33: 'chain33 链',
  sidecar: '侧车（sidecar）',
  gateway: '网关（gateway）',
  btc: 'BTC 节点',
};

function componentLabel(name) {
  if (COMPONENT_LABELS[name]) return COMPONENT_LABELS[name];
  if (String(name).startsWith('para:')) return '平行链（para）：' + String(name).slice(5);
  return name;
}

function renderStatus(status) {
  const grid = $('status-grid');
  grid.innerHTML = '';
  for (const [name, v] of Object.entries(status)) {
    const div = document.createElement('div');
    div.className = 'item';
    let detail = '';
    if (v.ok && v.value && v.value.height != null) detail = ' · 高度（height）：' + v.value.height + ' 块';
    if (v.ok && v.value && v.value.assets != null) detail = ' · 资产数：' + v.value.assets + ' 个';
    const err = v.ok ? '' : '<details class="error-detail"><summary>详情</summary><pre>' + esc(v.error) + '</pre></details>';
    div.innerHTML = '<strong>' + esc(componentLabel(name)) + '</strong><span class="' + (v.ok ? 'ok' : 'bad') + '">' +
      (v.ok ? '在线' : '离线') + '</span>' + esc(detail) + err;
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
    $('bal-xbtc').textContent = '读取失败';
    $('bal-rgb20').textContent = '读取失败';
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
  renderTable(table, ['用途（role）', '地址（address）', '脚本（pkScript）'], [
    ['BTC 充值地址（P2WSH — 向此支付 BTC）', item.address, item.pkScript],
    ['RGB 封存脚本（seal script；作为 RGB 发票收款方 — 不要向此发送 BTC）', item.rgbAddress || '（缺失）', item.rgbPkScript || '（缺失）'],
  ]);
  meta.appendChild(table);
  const note = document.createElement('p');
  note.className = 'hint';
  note.textContent = '注册高度（height）：' + item.height + ' 块 · chain33 用户：' + item.chain33 +
    '。两个脚本来自同一次 RegisterDepositScript 注册。如果缺少 RGB 封存字段，请在包含 #104 的链上重新注册；否则 RGB 发票会被拒绝。';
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
  if (showErrors) setResult('btc-register-result', '该用户尚未注册：' + u.address, 'warn');
  return false;
}

async function registerBTCDeposit() {
  const u = currentUser();
  if (!u) return;
  stopPoll('btcRegister');
  setResult('btc-register-result', '正在提交 RegisterDepositScript…');
  try {
    const r = await api('/api/btc/register', { method: 'POST', body: { user: u.id } });
    setResult('btc-register-result', '交易（tx）' + r.txHash + ' 已发送，等待上链与注册完成…');
    let tries = 0;
    startPoll('btcRegister', async () => {
      tries++;
      try {
        if (await refreshDepositAddress(false)) {
          setResult('btc-register-result', '注册成功，地址：' + state.btcAddress.address, 'ok');
          return true;
        }
      } catch (e) {
        setError('btc-register-result', '查询充值地址失败，请展开“详情”查看原始错误。', e);
        return true;
      }
      if (tries > 60) {
        setResult('btc-register-result', '2 分钟后仍看不到注册结果，请检查节点和注册交易。', 'bad');
        return true;
      }
      setResult('btc-register-result', '等待注册完成…（第 ' + tries + ' 次）');
      return false;
    }, 2000);
  } catch (e) {
    setError('btc-register-result', '注册充值脚本失败，请展开“详情”查看原始错误。', e);
  }
}

async function sendBTCDeposit(sats, statusEl) {
  statusEl = statusEl || 'btc-deposit-status';
  const u = currentUser();
  if (!u || !(sats > 0)) return;
  stopPoll('btcDeposit');
  setResult(statusEl, '正在广播水龙头（faucet）支付…');
  let before;
  try {
    before = (await loadBalance(state.cfg.assets.btc.mappedSymbol)).balance;
  } catch (e) {
    setError(statusEl, '无法读取 XBTC 余额，请展开“详情”查看原始错误。', e);
    return;
  }
  try {
    const r = await api('/api/btc/send-test-deposit', { method: 'POST', body: { user: u.id, sats: sats } });
    let tries = 0;
    setResult(statusEl,
      'BTC 交易（tx）' + r.txid + ' 已发送到 ' + r.address + '\n等待确认、中继与铸币' +
      (networkLabelLower() === 'signet' ? '（signet 出块约 10 分钟）' : '') + '…');
    startPoll('btcDeposit', async () => {
      tries++;
      try {
        const b = await loadBalance(state.cfg.assets.btc.mappedSymbol);
        const target = Number(before) + sats;
        if (Number(b.balance) >= target) {
          setResult(statusEl,
            '已铸币（minted）✓ XBTC ' + formatUnits(before, b.precision) + ' → ' + formatUnits(b.balance, b.precision) + ' XBTC' +
            '\nBTC 交易：' + r.txid, 'ok');
          await loadBalances();
          return true;
        }
        const rec = await api('/api/btc/received?address=' + encodeURIComponent(r.address));
        setResult(statusEl,
          'BTC 交易（tx）' + r.txid + ' 已广播；该地址累计收到 ' + rec.receivedSats + ' 聪（sats）。' +
          '\nXBTC 余额 ' + formatUnits(b.balance, b.precision) + '，等待铸币…（第 ' + tries + ' 次）');
      } catch (e) {
        setError(statusEl, '查询充值状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 240) {
        setResult(statusEl, '约 60 分钟后仍未铸币。请检查 BTC 确认数与桥日志。', 'bad');
        return true;
      }
      return false;
    }, 15000);
  } catch (e) {
    setError(statusEl, '充值失败，请展开“详情”查看原始错误。', e);
  }
}

function withdrawStatusLabel(s) {
  switch (s) {
    case 'pending': return '处理中（资产已锁定，等待桥处理）';
    case 'settled': return '已完成（已出款并完成链上销毁）';
    case 'released': return '已退回（提现失败，资产已解锁）';
    default: return '未知 / 该节点尚未可见';
  }
}

async function submitBTCWithdraw() {
  const u = currentUser();
  const amount = Number($('btc-withdraw-sats').value);
  const feeRate = Number($('btc-withdraw-feerate').value) || 1;
  const dest = $('btc-withdraw-dest').value.trim();
  if (!u || !(amount > 0) || !dest) {
    setResult('btc-withdraw-status', '提现数量、费率和目标地址都必须填写。', 'bad');
    return;
  }
  stopPoll('btcWithdraw');
  setResult('btc-withdraw-status', '正在提交提现（withdraw）…');
  try {
    const r = await api('/api/withdraw', {
      method: 'POST',
      body: { user: u.id, symbol: state.cfg.assets.btc.sourceSymbol, amount: amount, feeRate: feeRate, destination: dest },
    });
    setResult('btc-withdraw-status', 'chain33 交易（tx）：' + r.txHash + '\n资产已立即锁定，等待结算（settlement）…');
    await loadBalances();
    let tries = 0;
    startPoll('btcWithdraw', async () => {
      tries++;
      try {
        const s = await api('/api/withdraw/status?txHash=' + encodeURIComponent(r.txHash));
        const extra = s.pending ? '\n待处理数量：' + s.pending.amount + ' 聪（sats） · 目标地址：' + s.pending.targetAddress : '';
        setResult('btc-withdraw-status',
          '状态：' + s.status + ' — ' + withdrawStatusLabel(s.status) +
          '\n最终状态（finalState）：' + (s.finalState || '（无）') + extra +
          (s.consignmentHash ? '\n交割凭证（consignment）：' + s.consignmentHash : ''));
        if (s.status === 'settled' || s.status === 'released') {
          await loadBalances();
          return true;
        }
      } catch (e) {
        setError('btc-withdraw-status', '查询提现状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 360) {
        setResult('btc-withdraw-status', '约 30 分钟后仍未结算。请检查桥日志。', 'bad');
        return true;
      }
      return false;
    }, 5000);
  } catch (e) {
    setError('btc-withdraw-status', '提现失败，请展开“详情”查看原始错误。', e);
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
  setResult(statusEl, '正在校验发票（脚本、合约、金额）…');
  let result;
  try {
    result = await verifyInvoice(invoice, amount, mode, true);
  } catch (e) {
    hideInvoiceBox();
    resetFaucetAutoPay();
    setError(statusEl, '已拒绝（REFUSED）：无法校验发票，请展开“详情”查看原始错误。', e);
    return false;
  }
  state.lastVerify = result;
  if (result.ok && recipientId && result.parsed.recipient_id && recipientId !== result.parsed.recipient_id) {
    result.ok = false;
    result.checks.push({
      name: 'recipient_id（网关记录与发票对比）',
      ok: false,
      expected: recipientId,
      actual: result.parsed.recipient_id,
      note: '网关记录中的收款方与发票中的收款方不一致',
    });
  }
  renderVerification($('verify-details'), result, '充值发票（deposit invoice）');
  if (!result.ok) {
    hideInvoiceBox();
    renderVerification($('rgb-verify-result'), result, '充值发票（deposit invoice）');
    $('rgb-invoice-box').hidden = false; // show only the refusal, no QR/invoice
    $('rgb-invoice').value = '';
    $('rgb-pay-test').disabled = true;
    resetFaucetAutoPay();
    setResult(statusEl, '已拒绝（REFUSED）：发票与期望的封存 / 合约 / 金额不匹配，请勿支付。', 'bad');
    return false;
  }
  renderVerification($('rgb-verify-result'), result, '充值发票（deposit invoice）');
  $('rgb-invoice-box').hidden = false;
  $('rgb-invoice').value = invoice;
  renderQR($('rgb-qr'), invoice);
  $('rgb-pay-test').disabled = !(state.cfg.simulatedPayment && receiveId && recipientId);
  $('rgb-pay-test').title = state.cfg.simulatedPayment ? '' : '配置中已禁用模拟支付（simulated payment）';
  setResult(statusEl, '发票校验通过，可以支付。', 'ok');
  startMintPoll();
  if (state.faucetAutoPay) {
    state.faucetAutoPay = false;
    await simulateRGBPayment('faucet-usdt-status');
  }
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
        setResult('rgb-deposit-status', '已铸币（minted）✓ 请求 ' + id + (s.btc_txid ? ' · BTC 交易：' + s.btc_txid : ''), 'ok');
        await loadBalances();
        return true;
      }
      if (s.status === 'rejected') {
        setResult('rgb-deposit-status', '已拒绝（REJECTED）：' + (s.reason || '未给出原因'), 'bad');
        return true;
      }
      setResult('rgb-deposit-status', '请求 ' + id + '：状态 ' + s.status +
        ' — 等待支付 / 交割凭证 / 待铸（pending mint' +
        (networkLabelLower() === 'signet' ? '；signet 确认数门槛' : '') + '）。（第 ' + tries + ' 次）');
    } catch (e) {
      setError('rgb-deposit-status', '查询铸币状态失败，请展开“详情”查看原始错误。', e);
    }
    if (tries > 480) {
      setResult('rgb-deposit-status', '约 2 小时后仍无终态。请检查链上余额与桥日志。', 'bad');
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
  state.faucetAutoPay = false;
  if (state.cfg && state.cfg.simulatedPayment) $('faucet-usdt-claim').disabled = false;
  stopPoll('rgbRequest');
  stopPoll('rgbMint');
  hideInvoiceBox();
  setResult('rgb-request-status', '');
  setResult('rgb-local-status', '');
  setResult('rgb-deposit-status', '');
}

async function requestRGBInvoice(statusEl) {
  statusEl = statusEl || 'rgb-request-status';
  const u = currentUser();
  const amount = Number($('rgb-deposit-amount').value);
  if (!u || !(amount > 0)) {
    resetFaucetAutoPay();
    setResult(statusEl, '数量必须大于 0。', 'bad');
    return;
  }
  stopPoll('rgbRequest');
  hideInvoiceBox();
  setResult(statusEl, '正在签名充值请求并提交到网关（gateway）…');
  try {
    const r = await api('/api/deposit/request', { method: 'POST', body: { user: u.id, amount: amount } });
    state.deposit.requestId = r.request_id;
    setResult(statusEl,
      '请求 ' + r.request_id + ' 已被网关（gateway）保存（created=' + (r.gateway && r.gateway.created) + '）。' +
      '\n等待桥签发发票（invoice）…');
    let tries = 0;
    startPoll('rgbRequest', async () => {
      tries++;
      try {
        const s = await api('/api/deposit/status?id=' + encodeURIComponent(r.request_id));
        if (s.status === 'rejected') {
          resetFaucetAutoPay();
          setResult(statusEl, '桥已拒绝（REJECTED）：' + (s.reason || '未给出原因'), 'bad');
          return true;
        }
        if (s.invoice) {
          const ok = await useInvoice(s.invoice, s.receive_id, s.recipient_id, amount, 'api', statusEl);
          return ok || true;
        }
        if (s.status === 'minted') {
          resetFaucetAutoPay();
          setResult(statusEl, '异常：发票尚未出现却已铸币', 'warn');
          await loadBalances();
          return true;
        }
        setResult(statusEl, '状态 ' + s.status + '，等待发票…（第 ' + tries + ' 次）');
      } catch (e) {
        setError(statusEl, '查询发票状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 150) {
        resetFaucetAutoPay();
        setResult(statusEl, '约 5 分钟后仍无发票。请检查桥 / 网关日志。', 'bad');
        return true;
      }
      return false;
    }, 2000);
  } catch (e) {
    resetFaucetAutoPay();
    setError(statusEl, '申请发票失败，请展开“详情”查看原始错误。', e);
  }
}

async function verifyLocalInvoice() {
  const invoice = $('rgb-local-invoice').value.trim();
  const amount = Number($('rgb-deposit-amount').value);
  if (!invoice) {
    setResult('rgb-local-status', '请先粘贴发票。', 'bad');
    return;
  }
  await useInvoice(invoice, null, null, amount, 'local', 'rgb-local-status');
}

async function simulateRGBPayment(statusEl) {
  statusEl = statusEl || 'rgb-pay-status';
  const d = state.deposit;
  if (!d.invoice || !d.receiveId || !d.recipientId) {
    resetFaucetAutoPay();
    setResult(statusEl, '模拟支付需要 API 模式生成的发票（含 receiveId / recipientId）。', 'bad');
    return;
  }
  stopPoll('rgbMint');
  stopPoll('rgbDeposit');
  $('rgb-pay-test').disabled = true;
  setResult(statusEl, '正在执行仅测试用的支付流程：user_pay → TSS 签名 PSBT → 广播 → 等待 BTC 确认（signet 约 10 分钟）→ 交割（consignment）…');
  try {
    const before = (await loadBalance(state.cfg.assets.rgb20.mappedSymbol)).balance;
    const r = await api('/api/rgb/pay-test', {
      method: 'POST',
      body: { invoice: d.invoice, receiveId: d.receiveId, recipientId: d.recipientId },
    });
    setResult(statusEl, 'BTC 交易（tx）' + r.txid + '\n步骤：\n- ' + r.steps.join('\n- ') +
      '\n\n等待桥铸币' + (networkLabelLower() === 'signet' ? '（signet 出块约 10 分钟）' : '') + '…');
    let tries = 0;
    startPoll('rgbDeposit', async () => {
      tries++;
      try {
        const b = await loadBalance(state.cfg.assets.rgb20.mappedSymbol);
        const target = Number(before) + Number(d.amount);
        if (Number(b.balance) >= target) {
          resetFaucetAutoPay();
          setResult(statusEl, '已铸币（minted）✓ 余额 ' + formatUnits(before, b.precision) + ' → ' +
            formatUnits(b.balance, b.precision), 'ok');
          setResult('rgb-deposit-status', '已铸币（minted）✓', 'ok');
          await loadBalances();
          return true;
        }
        if (state.deposit.requestId) {
          const s = await api('/api/deposit/status?id=' + encodeURIComponent(state.deposit.requestId));
          if (s.status === 'minted') {
            resetFaucetAutoPay();
            setResult(statusEl, '已铸币（minted）✓（网关状态）', 'ok');
            await loadBalances();
            return true;
          }
          if (s.status === 'rejected') {
            resetFaucetAutoPay();
            setResult(statusEl, '已拒绝（REJECTED）：' + (s.reason || '未给出原因'), 'bad');
            return true;
          }
          setResult(statusEl, 'BTC 交易（tx）' + r.txid + ' 已广播；网关状态 ' + s.status +
            '，等待铸币…（第 ' + tries + ' 次）');
        }
      } catch (e) {
        setError(statusEl, '查询支付 / 铸币状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 240) {
        resetFaucetAutoPay();
        setResult(statusEl, '约 60 分钟后仍未铸币。请检查 BTC 确认数与桥日志。', 'bad');
        return true;
      }
      return false;
    }, 15000);
  } catch (e) {
    resetFaucetAutoPay();
    setError(statusEl, '模拟支付失败，请展开“详情”查看原始错误。', e);
    $('rgb-pay-test').disabled = false;
  }
}

// ---------- test faucet (BTC / USDT) ----------

function resetFaucetAutoPay() {
  state.faucetAutoPay = false;
  const btn = $('faucet-usdt-claim');
  if (btn && state.cfg && state.cfg.simulatedPayment) btn.disabled = false;
}

function networkLabelLower() {
  const cfg = state.cfg || {};
  return String((cfg.btc && cfg.btc.network) || 'signet').trim().toLowerCase() || 'signet';
}

function networkLabel() {
  const network = networkLabelLower();
  if (network === 'regtest') return 'Regtest';
  if (network === 'signet') return 'Signet';
  return network.charAt(0).toUpperCase() + network.slice(1);
}

function configureFaucet(cfg) {
  const network = String((cfg.btc && cfg.btc.network) || 'signet').toLowerCase();
  const external = $('faucet-btc-external');
  const link = $('faucet-btc-link');
  const btcHint = $('faucet-btc-hint');
  if (network === 'regtest') {
    external.hidden = true;
    btcHint.textContent = '当前为本地 regtest：直接点“领取测试 BTC”，从配置的测试水龙头钱包发送挖矿币，即时到账。';
  } else {
    const url = cfg.btc && cfg.btc.faucetUrl ? String(cfg.btc.faucetUrl).trim() : '';
    if (url) {
      external.hidden = false;
      link.href = url;
      link.textContent = url;
      btcHint.textContent = '可打开外部水龙头（faucet）领币，领到的 BTC 请发到下方 BTC 充值卡片注册得到的 P2WSH 充值地址；内置按钮仍可用（前提是配置的水龙头钱包有余额）。';
    } else {
      external.hidden = true;
      btcHint.textContent = '未配置外部水龙头链接；可使用内置按钮从配置的水龙头钱包领取测试 BTC（前提是该钱包有余额）。';
    }
  }
  const usdtHint = $('faucet-usdt-hint');
  if (cfg.simulatedPayment) {
    $('faucet-usdt-claim').disabled = false;
    usdtHint.textContent = '没有公开的 USDT 水龙头：点击后会自动申请网关充值发票 → 侧车模拟支付 → TSS 签名 → 广播 → 充值铸币（regtest 即时，signet 约 10 分钟一个块）。';
  } else {
    $('faucet-usdt-claim').disabled = true;
    usdtHint.textContent = '当前配置禁用了模拟支付（simulated payment）；请在下方 USDT 充值区申请发票，由真实钱包支付。';
  }
}

async function claimFaucetBTC() {
  if (!state.btcAddress || !state.btcAddress.address) {
    setResult('faucet-btc-status', '请先在 BTC 充值卡片点击注册充值脚本获取充值地址。', 'warn');
    return;
  }
  const sats = Number($('faucet-btc-sats').value);
  if (!(sats > 0)) {
    setResult('faucet-btc-status', '数量必须大于 0。', 'bad');
    return;
  }
  await sendBTCDeposit(sats, 'faucet-btc-status');
}

async function claimFaucetUSDT() {
  if (!state.cfg || !state.cfg.simulatedPayment) return;
  const amount = Number($('faucet-usdt-amount').value);
  if (!(amount > 0)) {
    setResult('faucet-usdt-status', '数量必须大于 0。', 'bad');
    return;
  }
  $('rgb-deposit-mode').value = 'api';
  setDepositMode();
  $('rgb-deposit-amount').value = amount;
  state.faucetAutoPay = true;
  $('faucet-usdt-claim').disabled = true;
  setResult('faucet-usdt-status', '');
  await requestRGBInvoice('faucet-usdt-status');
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
        '每笔提现手续费（withdrawFeeMinUnits）= ' + fee + ' 最小单位 · 暂停提现（pauseWithdraw）= ' + (eff.config.pauseWithdraw ? '是' : '否') +
        '\n发票所需金额 = 提现数量 − 手续费 = ' + payout + ' 最小单位', 'warn');
    } else {
      setResult('rgb-fee-info', '没有生效中的桥配置（手续费按 0 处理）。发票所需金额 = ' + payout + ' 最小单位');
    }
  } catch (e) {
    state.withdraw.fee = 0;
    state.withdraw.payout = (Number($('rgb-withdraw-amount').value) || 0);
    state.withdraw.verified = false;
    $('rgb-withdraw-submit').disabled = true;
    setError('rgb-fee-info', '无法读取生效中的桥配置，请刷新后再提现。', e);
  }
}

async function generateTestWithdrawInvoice() {
  const payout = state.withdraw.payout;
  if (!(payout > 0)) {
    setResult('rgb-withdraw-verify-result', '到账金额必须大于 0（提现数量需大于手续费）。', 'bad');
    return;
  }
  try {
    const r = await api('/api/rgb/user-invoice', { method: 'POST', body: { amount: payout } });
    $('rgb-withdraw-invoice').value = r.invoice;
    await verifyWithdrawInvoice();
  } catch (e) {
    setError('rgb-withdraw-verify-result', '无法生成测试发票。', e);
  }
}

async function verifyWithdrawInvoice() {
  const invoice = $('rgb-withdraw-invoice').value.trim();
  if (!invoice) {
    setVerify('rgb-withdraw-verify-result', '请先粘贴或生成发票。');
    return;
  }
  if (!(state.withdraw.payout > 0)) {
    setVerify('rgb-withdraw-verify-result', '提现数量必须大于手续费。');
    return;
  }
  const el = $('rgb-withdraw-verify-result');
  setVerify(el, '正在校验提现发票（合约 + 到账金额）…');
  try {
    // The beneficiary is the user's own seal, so the TSS seal check does not apply here.
    const result = await verifyInvoice(invoice, state.withdraw.payout, 'local', false);
    state.lastVerify = result;
    renderVerification(el, result, '提现发票（withdrawal invoice）');
    renderVerification($('verify-details'), result, '提现发票（withdrawal invoice）');
    state.withdraw.verified = result.ok;
    $('rgb-withdraw-submit').disabled = !result.ok;
    if (!result.ok) setVerify(el, '已拒绝（REFUSED）：发票与要求的合约 / 到账金额不匹配。');
  } catch (e) {
    state.withdraw.verified = false;
    $('rgb-withdraw-submit').disabled = true;
    setError(el, '已拒绝（REFUSED）：无法校验发票，请展开“详情”查看原始错误。', e);
  }
}

async function submitRGBWithdraw() {
  const u = currentUser();
  const amount = Number($('rgb-withdraw-amount').value);
  // RGB20 提现不接受用户费率：链上只接受 0，矿工费率由桥选择。
  const feeRate = 0;
  const invoice = $('rgb-withdraw-invoice').value.trim();
  if (!u || !state.withdraw.verified || !(amount > 0) || !invoice) {
    setResult('rgb-withdraw-status', '请先校验发票并填写数量。', 'bad');
    return;
  }
  stopPoll('rgbWithdraw');
  setResult('rgb-withdraw-status', '正在提交提现（invoice 金额必须等于 提现数量 − 手续费）…');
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
    setResult('rgb-withdraw-status', 'chain33 交易（tx）：' + r.txHash + '\n资产已立即锁定，等待结算（settlement）…');
    await loadBalances();
    let tries = 0;
    startPoll('rgbWithdraw', async () => {
      tries++;
      try {
        const s = await api('/api/withdraw/status?txHash=' + encodeURIComponent(r.txHash));
        setResult('rgb-withdraw-status',
          '状态：' + s.status + ' — ' + withdrawStatusLabel(s.status) +
          '\n最终状态（finalState）：' + (s.finalState || '（无）') +
          (s.consignmentHash ? '\n交割凭证（consignment）：' + s.consignmentHash : ''));
        if (s.status === 'settled' || s.status === 'released') {
          await loadBalances();
          return true;
        }
      } catch (e) {
        setError('rgb-withdraw-status', '查询提现状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 360) {
        setResult('rgb-withdraw-status', '约 30 分钟后仍未结算。请检查桥日志。', 'bad');
        return true;
      }
      return false;
    }, 5000);
  } catch (e) {
    setError('rgb-withdraw-status', '提现失败，请展开“详情”查看原始错误。', e);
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
    p.textContent = '暂无数据';
    el.appendChild(p);
    return;
  }
  const div = document.createElement('div');
  div.className = 'table-wrap';
  renderTable(div, headers, rows);
  el.appendChild(div);
}

function shortHex(s, n) {
  s = String(s || '');
  n = n || 10;
  if (s.length <= n * 2 + 1) return s;
  return s.slice(0, n) + '…' + s.slice(-n);
}

// ---------- User history ----------

async function loadUserHistory() {
  const u = currentUser();
  if (!u) return;
  const el = $('user-history');
  el.textContent = '正在加载…';
  try {
    const h = await api('/api/user/history?user=' + encodeURIComponent(u.id));
    renderUserHistory(el, h);
  } catch (e) {
    setError(el, '加载历史失败，请展开“详情”查看原始错误。', e);
  }
}

function renderUserHistory(el, h) {
  el.innerHTML = '';
  const ops = (h.operations || []).slice().sort((a, b) => (b.height || 0) - (a.height || 0));
  appendTableSection(el, '链上操作记录（本节点，每个资产 / 类型最近 200 条）', ['类型（kind）', '资产符号（symbol）', '数量（最小单位）', '所有者（owner）', '高度（块）', '已结算（settled）', 'chain33 交易（tx）'], ops.map((o) => [
    o.kind === 1 ? '铸币（mint）' : o.kind === 2 ? '销毁（burn）' : String(o.kind),
    o.symbol, o.amount, o.owner, o.height, o.settled ? '是' : '否', shortHex(b64ToHex(o.chain33TxHash), 12),
  ]));
  if (h.operationErrors && h.operationErrors.length) {
    appendTableSection(el, '操作查询错误', ['错误（error）'], h.operationErrors.map((e) => [e]));
  }

  const p = h.pending || {};
  if (p.available) {
    appendTableSection(el, '待处理提现（本地节点索引）', ['数量（最小单位）', '费率（sat/vB）', '资产（asset）', '目标地址（target）', '交易（tx）'], (p.items || []).map((x) => [
      x.amount, x.feeRate, x.assetSymbol, x.targetAddress, shortHex(b64ToHex(x.txHash), 12),
    ]));
  } else {
    appendTableSection(el, '待处理提现', ['错误（error）'], p.error ? [[p.error]] : []);
  }

  const ev = h.events || {};
  if (ev.available) {
    appendTableSection(el, '与该用户相关的网关事件', ['序号（seq）', '时间', '类型（type）', 'ID', '载荷（payload）'], (ev.items || []).map((e) => [
      e.seq, fmtTime(e.occurred_at), e.type, shortHex(e.id, 10), JSON.stringify(e.payload).slice(0, 300),
    ]), '匹配总数：' + ev.total);
  } else {
    appendTableSection(el, '网关事件', ['错误（error）'], ev.error ? [[ev.error]] : []);
  }
}

// ---------- Event ledger ----------

async function loadDevEvents() {
  const el = $('dev-events-table');
  const meta = $('dev-events-meta');
  meta.textContent = '正在加载…';
  const type = encodeURIComponent($('dev-events-type').value.trim());
  const contains = encodeURIComponent($('dev-events-contains').value.trim());
  const limit = Number($('dev-events-limit').value) || 100;
  try {
    const r = await api('/api/ops/events?type=' + type + '&contains=' + contains + '&limit=' + limit);
    if (!r.available) {
      meta.innerHTML = errorHtml('事件账本不可用。', r.error);
      el.innerHTML = '';
      return;
    }
    meta.textContent = '已加载 ' + r.total + ' 条事件；' + r.matched + ' 条匹配过滤条件；显示最近 ' + Math.min(limit, r.matched) + ' 条。最后游标（cursor）=' + r.last_cursor;
    renderTable(el, ['序号（seq）', '时间', '类型（type）', 'ID', '载荷（payload）'], (r.events || []).map((e) => [
      e.seq, fmtTime(e.occurred_at), e.type, shortHex(e.id, 12), JSON.stringify(e.payload).slice(0, 400),
    ]));
    const types = document.createElement('p');
    types.className = 'hint';
    types.textContent = '事件类型：' + Object.entries(r.types || {}).map(([k, v]) => k + '=' + v).join('，');
    meta.appendChild(types);
  } catch (e) {
    setError(meta, '加载事件失败，请展开“详情”查看原始错误。', e);
    el.innerHTML = '';
  }
}

// ---------- Grafana link ----------

function renderGrafanaLink() {
  const el = $('grafana-link');
  if (!el) return;
  const url = state.cfg && state.cfg.monitoring && state.cfg.monitoring.grafanaUrl;
  el.href = url || 'https://127.0.0.1:23000';
}

// ---------- Governance ----------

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
    setResult(elId, '交易（tx）' + txHash + ' 已提交，等待打包…');
  }
  let tries = 0;
  startPoll('tx-' + elId, async () => {
    tries++;
    try {
      const d = await api('/api/tx?hash=' + encodeURIComponent(txHash));
      let msg = '交易（tx）' + txHash + (d.committed ? '\n已提交，高度（块）：' + d.height : '\n尚未上链（在交易池 mempool 中）');
      if (d.committed) {
        if (d.execOk) msg += '\n执行结果：成功（OK，' + d.receiptTyName + '）';
        else if (d.execErr) msg += '\n执行失败（EXECUTION FAILED，' + d.receiptTyName + '）— 变更未生效';
        else msg += '\n执行结果：' + (d.receiptTyName || '未知');
        if (d.logs) msg += '\n回执日志（receipt logs）：' + JSON.stringify(d.logs).slice(0, 600);
      }
      if (elId) setResult(elId, msg, d.execErr ? 'bad' : d.execOk ? 'ok' : '');
      if (d.committed) return true;
    } catch (e) {
      if (elId) setError(elId, '查询交易状态失败，请展开“详情”查看原始错误。', e);
    }
    if (tries > 40) {
      if (elId) setResult(elId, '交易（tx）' + txHash + ' 约 2 分钟后仍未上链，请检查节点。', 'warn');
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
  setResult('gov-apply-result', '正在提交 BridgeConfigApply…');
  try {
    const r = await api('/api/gov/apply', { method: 'POST', body: body });
    $('gov-approve-apply-id').value = r.applyConfigId || r.txHash;
    setResult('gov-apply-result', '申请已提交：' + r.txHash + '\n' + (r.note || ''), 'ok');
    watchTx(r.txHash, 'gov-apply-result');
  } catch (e) {
    setError('gov-apply-result', '提交申请失败，请展开“详情”查看原始错误。', e);
  }
}

async function submitGovApprove() {
  const body = {
    user: $('gov-approve-user').value,
    applyConfigId: $('gov-approve-apply-id').value.trim(),
    autonomyItemId: $('gov-approve-item-id').value.trim(),
  };
  if (!body.applyConfigId || !body.autonomyItemId) {
    setResult('gov-approve-result', 'applyConfigId 和 autonomyItemId 都必须填写。', 'bad');
    return;
  }
  setResult('gov-approve-result', '正在提交 BridgeConfigApprove…');
  try {
    const r = await api('/api/gov/approve', { method: 'POST', body: body });
    setResult('gov-approve-result', '批准已提交：' + r.txHash + '\n' + (r.note || ''), 'ok');
    watchTx(r.txHash, 'gov-approve-result');
  } catch (e) {
    setError('gov-approve-result', '提交批准失败，请展开“详情”查看原始错误。', e);
  }
}

async function checkGovTx() {
  const hash = $('gov-tx-check-hash').value.trim();
  if (!hash) {
    setResult('gov-tx-check-result', '请输入交易哈希（tx hash）。', 'bad');
    return;
  }
  try {
    const d = await api('/api/tx?hash=' + encodeURIComponent(hash));
    setResult('gov-tx-check-result', JSON.stringify(d, null, 2), d.execErr ? 'bad' : d.execOk ? 'ok' : '');
  } catch (e) {
    setError('gov-tx-check-result', '检查交易回执失败，请展开“详情”查看原始错误。', e);
  }
}

async function loadDevSeal() {
  const symbol = $('dev-seal-symbol').value;
  const user = $('dev-seal-user').value.trim();
  const el = $('dev-seal-result');
  el.textContent = '正在加载…';
  try {
    const r = await api('/api/gov/seal?symbol=' + encodeURIComponent(symbol) + '&user=' + encodeURIComponent(user));
    el.innerHTML = '';
    renderTable(el, ['字段（field）', '值'], [
      ['资产（asset）', r.assetSymbol],
      ['包装符号（wrapped symbol）', r.wrappedSymbol],
      ['TSS 地址', r.tssAddress],
      ['TSS 公钥（pubkey）', r.pubkeyHex],
      ['TSS 脚本（pkScript）', r.pkScriptHex],
      ['资产类型（assetKind）', r.assetKind],
      ['精度（precision）', r.precision + ' 位小数'],
    ]);
    if (r.derived) {
      appendTableSection(el, '推导出的每用户脚本（基于链上 TSS 公钥）', ['字段（field）', '值'], [
        ['用户 ID（userID）', r.derived.userID],
        ['BTC 充值地址（P2WSH）', r.derived.address],
        ['BTC 充值脚本（pkScript）', r.derived.pkScript],
        ['BTC 充值见证脚本（witnessScript）', r.derived.witnessScript],
        ['RGB 封存地址（seal address）', r.derived.rgbSealAddress || ''],
        ['RGB 封存脚本（pkScript）', r.derived.rgbSealPkScript || ''],
        ['RGB 封存见证脚本（witnessScript）', r.derived.rgbSealWitnessScript || ''],
        ['规格（spec）', r.derived.spec],
      ]);
      if (r.derived.rgbSealError) {
        const p = document.createElement('p');
        p.className = 'result bad';
        p.innerHTML = errorHtml('RGB 封存推导错误。', r.derived.rgbSealError);
        el.appendChild(p);
      }
    }
    if (r.derivationError) {
      const p = document.createElement('p');
      p.className = 'result bad';
      p.innerHTML = errorHtml('脚本推导失败。', r.derivationError);
      el.appendChild(p);
    }
  } catch (e) {
    setError(el, '查询封存信息失败，请展开“详情”查看原始错误。', e);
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
      $('dev-query-result').textContent = '参数 JSON 无效（invalid JSON）：' + e.message;
      return;
    }
  }
  const body = { target: $('dev-query-target').value, name: $('dev-query-name').value, params: params };
  $('dev-query-result').textContent = '正在运行…';
  try {
    const r = await api('/api/dev/query', { method: 'POST', body: body });
    $('dev-query-result').textContent = r.error ? '错误（ERROR）：' + r.error : JSON.stringify(r.result, null, 2);
  } catch (e) {
    $('dev-query-result').textContent = '查询失败：' + e.message;
  }
}

async function devVerifyInvoice() {
  const invoice = $('dev-invoice').value.trim();
  const amount = Number($('dev-invoice-amount').value);
  const mode = $('dev-invoice-mode').value;
  if (!invoice) {
    setVerify('dev-invoice-result', '请先粘贴发票。');
    $('dev-invoice-json').textContent = '';
    return;
  }
  setVerify('dev-invoice-result', '正在解析并校验…');
  try {
    const result = await verifyInvoice(invoice, amount, mode, true);
    state.lastVerify = result;
    renderVerification($('dev-invoice-result'), result, '试验台发票（playground invoice）');
    $('dev-invoice-json').textContent = JSON.stringify({ source: result.source, parsed: result.parsed, expected: result.expected, checks: result.checks, parseNote: result.parseNote }, null, 2);
  } catch (e) {
    setError('dev-invoice-result', '已拒绝（REFUSED）：无法解析或校验发票，请展开“详情”查看原始错误。', e);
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
    appendDevLog('未配置 gateway.bridgeToken，SSE 不可用');
    return;
  }
  devEventSource = new EventSource('/api/dev/stream');
  devEventSource.addEventListener('stream-open', (ev) => appendDevLog('连接已打开（stream-open）：' + ev.data));
  devEventSource.addEventListener('stream-error', (ev) => appendDevLog('流错误（stream-error）：' + ev.data));
  devEventSource.onmessage = (ev) => appendDevLog('数据（data）：' + ev.data);
  devEventSource.onerror = () => appendDevLog('传输错误（EventSource 会自动重试）');
}

function stopDevStream() {
  if (devEventSource) {
    devEventSource.close();
    devEventSource = null;
    appendDevLog('已停止');
  }
}

// ---------- tabs ----------

const loadedTabs = {};

function switchTab(name) {
  document.querySelectorAll('.tab').forEach((b) => b.classList.toggle('active', b.dataset.tab === name));
  document.querySelectorAll('.tab-panel').forEach((p) => p.classList.toggle('active', p.id === 'tab-' + name));
  if (!loadedTabs[name]) {
    loadedTabs[name] = true;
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
    setResult('parser-status', '检测到浏览器 WASM 解析器（window.RGBInvoiceParser），本地计算模式将在浏览器内解析。', 'ok');
  } else {
    setResult('parser-status',
      '未加载浏览器 WASM 发票解析器。若配置允许，本地计算模式会改用本地侧车（sidecar）解析器并标注来源；' +
      '否则拒绝显示发票。解析器契约见 README.md。', 'warn');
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
  setResult('faucet-btc-status', '');
  setResult('faucet-usdt-status', '');
  resetFaucetAutoPay();
  try { await refreshDepositAddress(false); } catch (e) { /* ignore until register */ }
  await loadBalances().catch(() => {});
  await loadWithdrawalFee();
  $('dev-seal-user').value = u.address;
  await loadUserHistory();
}

function userLabel(u) {
  // config.json supplies the demo user's display label; translate the built-in default.
  return u.label === 'Demo user' ? '演示用户（demo user）' : u.label;
}

async function init() {
  try {
    state.cfg = await api('/api/config');
  } catch (e) {
    $('env-line').textContent = '无法加载配置（config）：' + e.message;
    return;
  }
  const cfg = state.cfg;
  $('env-line').textContent = '链标题（chain title）：' + cfg.chainTitle + ' · chain33：' + cfg.chain33Rpc +
    ' · 网关（gateway）：' + cfg.gatewayUrl;
  $('seal-source').textContent = cfg.expectedSealSource;
  $('btc-withdraw-dest').value = cfg.btc.fundingAddress || '';
  renderGrafanaLink();
  configureFaucet(cfg);
  const label = networkLabel();
  document.title = 'RGB / BTC 跨链桥 — ' + label + ' 测试控制台';
  $('page-title').textContent = 'RGB / BTC 跨链桥 — ' + label + ' 测试控制台';
  $('env-warn').textContent = '仅限测试环境（TEST ENVIRONMENT ONLY）· ' + label + ' 测试密钥 · 禁止用于生产';

  const sel = $('user-select');
  sel.innerHTML = '';
  for (const u of cfg.users) {
    const opt = document.createElement('option');
    opt.value = u.id;
    opt.textContent = userLabel(u) + ' (' + u.address.slice(0, 10) + '…)';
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
  fillSelect('dev-seal-symbol', symbols, cfg.assets.btc.sourceSymbol);
  const userChoices = cfg.users.map((u) => ({ value: u.id, label: userLabel(u) }));
  fillSelect('gov-apply-user', userChoices, cfg.users[0].id);
  fillSelect('gov-approve-user', userChoices, cfg.users[0].id);
  $('gov-apply-asset').value = cfg.assets.rgb20.sourceSymbol;
  $('dev-seal-user').value = cfg.users[0].address;

  document.querySelectorAll('.tab').forEach((btn) => {
    btn.addEventListener('click', () => switchTab(btn.dataset.tab));
  });

  $('refresh-all').addEventListener('click', async () => {
    await loadStatus();
    await loadBalances().catch(() => {});
    await loadUserHistory();
  });
  $('user-history-refresh').addEventListener('click', loadUserHistory);

  $('gov-apply-submit').addEventListener('click', submitGovApply);
  $('gov-approve-submit').addEventListener('click', submitGovApprove);
  $('gov-tx-check').addEventListener('click', checkGovTx);

  $('dev-query-target').addEventListener('change', populateDevQueries);
  $('dev-query-run').addEventListener('click', runDevQuery);
  $('dev-invoice-verify').addEventListener('click', devVerifyInvoice);
  $('dev-sse-start').addEventListener('click', startDevStream);
  $('dev-sse-stop').addEventListener('click', stopDevStream);
  $('dev-events-load').addEventListener('click', loadDevEvents);
  $('dev-seal-load').addEventListener('click', loadDevSeal);

  $('rgb-deposit-amount').addEventListener('change', () => {
    // The invoice is bound to the amount that was verified; changing the input invalidates it.
    state.deposit = { requestId: null, invoice: null, receiveId: null, recipientId: null, amount: 0 };
    stopPoll('rgbRequest');
    stopPoll('rgbMint');
    hideInvoiceBox();
    setResult('rgb-request-status', '数量已更改，请重新申请或校验发票。');
    setResult('rgb-local-status', '数量已更改，请重新校验发票。');
    setResult('rgb-deposit-status', '');
  });
  $('rgb-deposit-mode').addEventListener('change', setDepositMode);
  $('prefer-wasm').addEventListener('change', updateParserStatus);

  $('btc-register').addEventListener('click', registerBTCDeposit);
  $('btc-send-deposit').addEventListener('click', () => sendBTCDeposit(Number($('btc-deposit-sats').value), 'btc-deposit-status'));
  $('faucet-btc-send').addEventListener('click', claimFaucetBTC);
  $('faucet-usdt-claim').addEventListener('click', claimFaucetUSDT);
  $('btc-withdraw-submit').addEventListener('click', submitBTCWithdraw);
  $('btc-copy').addEventListener('click', () => state.btcAddress && copyText(state.btcAddress.address));

  $('rgb-request-invoice').addEventListener('click', () => requestRGBInvoice());
  $('rgb-local-verify').addEventListener('click', verifyLocalInvoice);
  $('rgb-pay-test').addEventListener('click', () => simulateRGBPayment());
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
