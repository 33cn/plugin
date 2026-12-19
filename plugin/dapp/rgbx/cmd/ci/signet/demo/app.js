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
  faucetBtcDefault: '',
  faucetBtcExternalMode: false,
  evm: { account: null, chainId: null, assets: {}, wallets: [], walletId: null, provider: null, providerListeners: null, discoveryStarted: false, discoverySawEip6963: false, sending: false, claiming: false, assetClaiming: false, nativeBalance: null, nativePrecision: 8, nativeSymbol: 'BTY' },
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

// parseUnitsString converts a decimal amount string (e.g. "100.5") to base-10 minimum units
// without floating point. Returns null for invalid/zero/negative values.
function parseUnitsString(value, precision) {
  const s = String(value == null ? '' : value).trim();
  if (!/^\d+(\.\d+)?$/.test(s)) return null;
  const p = Number(precision) || 0;
  const parts = s.split('.');
  const frac = parts[1] || '';
  if (frac.length > p) return null;
  const padded = (frac + '0'.repeat(p)).slice(0, p);
  const units = BigInt(parts[0] || '0') * (10n ** BigInt(p)) + BigInt(padded || '0');
  if (units <= 0n) return null;
  return units.toString();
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

function setFaucetBtcDefault(addr) {
  const el = $('faucet-btc-address');
  if (!el) return;
  const prev = state.faucetBtcDefault || '';
  if (!el.value.trim() || el.value.trim() === prev) el.value = addr || '';
  state.faucetBtcDefault = addr || '';
}

function showBitcoinAddress(item) {
  state.btcAddress = item;
  setFaucetBtcDefault(item.address);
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
  state.btcAddress = null;
  setFaucetBtcDefault('');
  if (showErrors) setResult('btc-register-result', '该用户尚未注册：' + u.address, 'warn');
  return false;
}

async function registerBTCDeposit() {
  const u = currentUser();
  if (!u) return;
  stopPoll('btcRegister');
  setResult('btc-register-result', '正在注册 BTC 充值地址…');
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
      setResult('btc-register-result', '等待注册完成…');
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
  setResult(statusEl, '正在发送测试 BTC…');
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
          '\nXBTC 余额 ' + formatUnits(b.balance, b.precision) + '，等待铸币…');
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

function updateRGBXTransferHint() {
  const sel = $('rgbx-transfer-symbol');
  if (!sel) return;
  const symbol = sel.value;
  const u = currentUser();
  let precision = null;
  if (state.cfg) {
    for (const a of [state.cfg.assets.btc, state.cfg.assets.rgb20]) {
      if (a && a.mappedSymbol === symbol) precision = a.precision;
    }
  }
  const precText = precision != null ? '（precision=' + precision + ' 时，1 个资产 = 10^' + precision + ' 最小单位）' : '';
  $('rgbx-transfer-hint').textContent = '从当前演示用户 ' + (u ? u.address : '—') +
    ' 转出 ' + symbol + '；数量按最小单位填写' + precText + '。';
}

async function submitRGBXTransfer() {
  const u = currentUser();
  if (!u) return;
  const symbol = $('rgbx-transfer-symbol').value;
  const to = $('rgbx-transfer-to').value.trim();
  const amountText = $('rgbx-transfer-amount').value.trim();
  if (!to) {
    setResult('rgbx-transfer-status', '请填写收款地址（BTC 格式或 0x 格式）。', 'bad');
    return;
  }
  if (!/^[1-9][0-9]*$/.test(amountText) || !Number.isSafeInteger(Number(amountText))) {
    setResult('rgbx-transfer-status', '数量必须是大于 0 的整数（最小单位）。', 'bad');
    return;
  }
  const btn = $('rgbx-transfer-submit');
  btn.disabled = true;
  setResult('rgbx-transfer-status', '正在提交 RGBX 转账…');
  try {
    const r = await api('/api/rgbx/transfer', {
      method: 'POST',
      body: { user: u.id, symbol: symbol, to: to, amount: Number(amountText) },
    });
    let msg = 'RGBX 转账 ' + r.amount + ' ' + r.symbol + ' 到 ' + r.to + '\n交易哈希（txHash）：' + r.txHash;
    if (r.committed && r.execOk) {
      msg += '\n状态：已上链并执行成功。';
      setResult('rgbx-transfer-status', msg, 'ok');
      await loadBalances().catch(() => {});
      await loadUserHistory().catch(() => {});
    } else if (r.committed) {
      msg += '\n状态：交易已上链但执行失败（ExecErr）。';
      setResult('rgbx-transfer-status', msg, 'bad');
    } else {
      msg += '\n状态：交易已提交，等待出块确认后刷新余额与历史。';
      setResult('rgbx-transfer-status', msg, 'warn');
    }
  } catch (e) {
    setError('rgbx-transfer-status', 'RGBX 转账失败，请展开“详情”查看原始错误。', e);
  } finally {
    btn.disabled = false;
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
  setResult('btc-withdraw-status', '正在提交提现…');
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
        (networkLabelLower() === 'signet' ? '；signet 确认数门槛' : '') + '）');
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
          setResult(statusEl, '桥已拒绝（REJECTED）：' + (s.reason || '未给出原因'), 'bad');
          return true;
        }
        if (s.invoice) {
          const ok = await useInvoice(s.invoice, s.receive_id, s.recipient_id, amount, 'api', statusEl);
          return ok || true;
        }
        if (s.status === 'minted') {
          setResult(statusEl, '异常：发票尚未出现却已铸币', 'warn');
          await loadBalances();
          return true;
        }
        setResult(statusEl, '状态 ' + s.status + '，等待发票…');
      } catch (e) {
        setError(statusEl, '查询发票状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 150) {
        setResult(statusEl, '约 5 分钟后仍无发票。请检查桥 / 网关日志。', 'bad');
        return true;
      }
      return false;
    }, 2000);
  } catch (e) {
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
          setResult(statusEl, '已铸币（minted）✓ 余额 ' + formatUnits(before, b.precision) + ' → ' +
            formatUnits(b.balance, b.precision), 'ok');
          setResult('rgb-deposit-status', '已铸币（minted）✓', 'ok');
          await loadBalances();
          return true;
        }
        if (state.deposit.requestId) {
          const s = await api('/api/deposit/status?id=' + encodeURIComponent(state.deposit.requestId));
          if (s.status === 'minted') {
            setResult(statusEl, '已铸币（minted）✓（网关状态）', 'ok');
            await loadBalances();
            return true;
          }
          if (s.status === 'rejected') {
            setResult(statusEl, '已拒绝（REJECTED）：' + (s.reason || '未给出原因'), 'bad');
            return true;
          }
          setResult(statusEl, 'BTC 交易（tx）' + r.txid + ' 已广播；网关状态 ' + s.status +
            '，等待铸币…');
        }
      } catch (e) {
        setError(statusEl, '查询支付 / 铸币状态失败，请展开“详情”查看原始错误。', e);
      }
      if (tries > 240) {
        setResult(statusEl, '约 60 分钟后仍未铸币。请检查 BTC 确认数与桥日志。', 'bad');
        return true;
      }
      return false;
    }, 15000);
  } catch (e) {
    setError(statusEl, '模拟支付失败，请展开“详情”查看原始错误。', e);
    $('rgb-pay-test').disabled = false;
  }
}

// ---------- test faucet (pure BTC) ----------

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
  const btcBtn = $('faucet-btc-send');
  const url = cfg.btc && cfg.btc.faucetUrl ? String(cfg.btc.faucetUrl).trim() : '';
  const externalMode = network !== 'regtest';
  state.faucetBtcExternalMode = externalMode;
  if (url) {
    external.hidden = false;
    link.href = url;
    link.textContent = url;
  } else {
    external.hidden = true;
  }
  if (externalMode) {
    btcBtn.textContent = '获取外部水龙头链接';
    btcHint.textContent = url
      ? '当前网络（' + network + '）不直接从本地钱包发送测试 BTC：请点击按钮/打开上方外部水龙头链接领取，并发送到上面填写的 BTC 地址。'
      : '当前网络（' + network + '）不直接从本地钱包发送测试 BTC；未配置 btc.faucetUrl，请联系部署方配置外部水龙头链接。';
  } else {
    btcBtn.textContent = '领取测试币';
    btcHint.textContent = url
      ? '本地 regtest：点击按钮会从配置的测试水龙头钱包直接向上面填写的 BTC 地址发送测试 BTC 并自动挖矿确认；也可使用上方外部水龙头链接。'
      : '本地 regtest：点击按钮会从配置的测试水龙头钱包直接向上面填写的 BTC 地址发送测试 BTC 并自动挖矿确认；不会自动铸币 XBTC。';
  }
  const btyHint = $('faucet-bty-hint');
  if (btyHint) {
    const symbol = (cfg.evm && cfg.evm.nativeSymbol) || 'BTY';
    const cooldown = Number(cfg.evm && cfg.evm.faucetCooldownSeconds);
    const cooldownNote = Number.isFinite(cooldown) && cooldown > 0 ? '，按地址冷却 ' + cooldown + ' 秒' : '';
    btyHint.textContent = '测试环境：从测试水龙头账户发送 ' + symbol + ' 到填写的 chain33 地址（可用 BTC 格式或 0x 地址），单次最多 1000 ' + symbol + cooldownNote + '；仅用于 gas / fuel。';
  }
}

async function claimFaucetBTC() {
  const address = $('faucet-btc-address').value.trim();
  const sats = Number($('faucet-btc-sats').value);
  if (!address) {
    setResult('faucet-btc-status', '请填写 BTC 地址（默认是当前演示用户已注册的 BTC 充值地址；如尚未注册可手动填写任意测试 BTC 地址）。', 'warn');
    return;
  }
  if (!(sats > 0)) {
    setResult('faucet-btc-status', '数量必须大于 0。', 'bad');
    return;
  }
  const btn = $('faucet-btc-send');
  btn.disabled = true;
  setResult('faucet-btc-status', state.faucetBtcExternalMode ? '正在获取外部水龙头链接…' : '正在从纯 BTC 链水龙头发送测试 BTC 到 ' + address + '…');
  try {
    const r = await api('/api/btc/faucet', { method: 'POST', body: { address: address, sats: sats } });
    if (r.external) {
      let msg = '当前网络（' + r.network + '）使用外部 BTC 水龙头，不直接从本地钱包发送测试 BTC。';
      if (r.faucetUrl) {
        msg += '\n外部水龙头链接：' + r.faucetUrl +
          '\n请在该页面领取测试 BTC 并发送到 ' + r.address + '（' + r.sats + ' 聪）。';
        setResult('faucet-btc-status', msg, 'warn');
        try { window.open(r.faucetUrl, '_blank', 'noopener,noreferrer'); } catch (e) { /* link is shown above */ }
      } else {
        msg += '\n未配置 btc.faucetUrl，请联系部署方配置外部水龙头链接。';
        setResult('faucet-btc-status', msg, 'bad');
      }
      return;
    }
    setResult('faucet-btc-status',
      'BTC 交易（tx）' + r.txid + ' 已发送到 ' + r.address + '（' + r.sats + ' 聪）。' +
      '\n这是纯 BTC 链测试水龙头：不会注册充值脚本、不会自动铸币 XBTC；如需充值请在下方 BTC 充值卡片操作。', 'ok');
  } catch (e) {
    setError('faucet-btc-status', '领取测试币失败，请展开“详情”查看原始错误。', e);
  } finally {
    btn.disabled = false;
  }
}

async function claimFaucetBTY() {
  const address = $('faucet-bty-address').value.trim();
  const amountInput = $('faucet-bty-amount').value;
  const precision = (state.cfg && state.cfg.evm && state.cfg.evm.nativePrecision) || 8;
  const symbol = (state.cfg && state.cfg.evm && state.cfg.evm.nativeSymbol) || 'BTY';
  const units = parseUnitsString(amountInput, precision);
  if (!address) {
    setResult('faucet-bty-status', '请填写 chain33 地址（默认是当前演示用户地址，也可填写任意 BTC 格式或 0x 地址）。', 'warn');
    return;
  }
  if (!units) {
    setResult('faucet-bty-status', '数量必须是大于 0 的 ' + symbol + ' 数值（最多 ' + precision + ' 位小数）。', 'bad');
    return;
  }
  const btn = $('faucet-bty-send');
  btn.disabled = true;
  setResult('faucet-bty-status', '正在发送测试 ' + symbol + ' 到 ' + address + '…');
  try {
    const r = await api('/api/bty/faucet', { method: 'POST', body: { address: address, amount: Number(units) } });
    const amountText = formatUnits(r.amount, r.precision || precision);
    let msg = '已发送 ' + amountText + ' ' + (r.symbol || symbol) + ' 到 ' + r.address + '。\n交易哈希（txHash）：' + r.txHash;
    if (r.display != null) msg += '\n当前余额：' + r.display + ' ' + (r.symbol || symbol);
    if (!r.committed) msg += '\n交易已提交，等待出块确认后刷新余额。';
    msg += '\n这是 chain33 原生币测试水龙头（gas / fuel），不经过跨链桥。';
    setResult('faucet-bty-status', msg, 'ok');
  } catch (e) {
    setError('faucet-bty-status', '领取 BTY 失败，请展开“详情”查看原始错误。', e);
  } finally {
    btn.disabled = false;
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
    if (name === 'evm') evmOnTabShow();
  } else if (name === 'evm') {
    evmOnTabShow();
  }
}

// EVM wallet discovery/refresh is initialized on page load and refreshed whenever the EVM
// tab is shown (switching back should not require reloading the page).
function evmOnTabShow() {
  if (!evmConfigured()) return;
  evmRenderWalletPicker();
  evmDiscoverWallets();
  if (state.evm.provider) {
    evmAttachWalletEvents();
    if (!state.evm.account) {
      const eth = evmActiveProvider();
      if (eth && typeof eth.request === 'function') {
        eth.request({ method: 'eth_accounts' }).then(async (accounts) => {
          if (state.evm.provider !== eth) return;
          if (accounts && accounts[0]) {
            state.evm.account = String(accounts[0]).toLowerCase();
            evmRenderWallet();
            await evmRefreshChain().catch(() => {});
            await evmLoadAssets().catch(() => {});
            await evmLoadNativeBalance().catch(() => {});
          }
        }).catch(() => {});
      }
    } else {
      evmRefreshChain().catch(() => {});
      evmLoadAssets().catch(() => {});
      evmLoadNativeBalance().catch(() => {});
    }
  }
}


// ---------- EVM wallet / wrapped RGBX ERC20 ----------

function evmChainHex(id) {
  return '0x' + Number(id).toString(16);
}

function evmActiveProvider() {
  return state.evm.provider || null;
}

function evmProviderName(provider) {
  if (!provider) return '注入钱包';
  // OKX (and some other wallets) also set isMetaMask for compatibility; check specific flags first.
  if (provider.isOkxWallet || provider.isOkexWallet || provider.isOKExWallet) return 'OKX Wallet';
  if (provider.isMetaMask) return 'MetaMask';
  if (provider.isRabby) return 'Rabby';
  if (provider.isPhantom) return 'Phantom';
  if (provider.isCoinbaseWallet) return 'Coinbase Wallet';
  return '浏览器注入钱包（window.ethereum）';
}

function evmLegacyWalletEntries() {
  if (typeof window === 'undefined' || !window.ethereum) return [];
  const eth = window.ethereum;
  const providers = (Array.isArray(eth.providers) && eth.providers.length > 0) ? eth.providers : [eth];
  const entries = [];
  providers.forEach((provider, idx) => {
    if (!provider || typeof provider.request !== 'function') return;
    const name = evmProviderName(provider);
    entries.push({
      id: 'legacy:' + idx + ':' + name,
      uuid: '',
      rdns: 'legacy',
      name: name,
      icon: '',
      provider: provider,
      source: 'legacy',
    });
  });
  return entries;
}

function evmAutoSelectSingleWallet() {
  if (!state.evm.provider && state.evm.wallets.length === 1) {
    evmSelectWallet(state.evm.wallets[0], true);
  }
}

function evmRenderWalletPicker() {
  const wrap = $('evm-wallet-picker');
  const box = $('evm-wallet-buttons');
  if (!wrap || !box) return;
  box.innerHTML = '';
  if (!state.evm.wallets.length) {
    wrap.hidden = true;
    return;
  }
  wrap.hidden = false;
  for (const entry of state.evm.wallets) {
    const btn = document.createElement('button');
    btn.type = 'button';
    const selected = entry.id === state.evm.walletId;
    btn.className = selected ? '' : 'secondary';
    if (entry.icon) {
      const img = document.createElement('img');
      img.src = entry.icon;
      img.alt = '';
      img.width = 16;
      img.height = 16;
      img.style.cssText = 'vertical-align:middle;margin-right:6px';
      btn.appendChild(img);
    }
    btn.appendChild(document.createTextNode(entry.name + (selected ? '（已选择）' : '')));
    btn.title = entry.rdns || entry.name;
    btn.dataset.walletId = entry.id;
    btn.addEventListener('click', () => {
      const same = state.evm.provider === entry.provider;
      if (!same) {
        evmSelectWallet(entry);
      } else {
        state.evm.walletId = entry.id;
        evmRenderWalletPicker();
      }
      if (!state.evm.account || !same) {
        evmConnect();
      }
    });
    box.appendChild(btn);
  }
}

function evmDetachWalletEvents() {
  const eth = state.evm.provider;
  const h = state.evm.providerListeners;
  if (eth && h && typeof eth.removeListener === 'function') {
    try {
      eth.removeListener('accountsChanged', h.accountsChanged);
      eth.removeListener('chainChanged', h.chainChanged);
    } catch (e) { /* provider may not support removeListener */ }
  }
  state.evm.providerListeners = null;
}

function evmSelectWallet(entry, silent) {
  if (!entry || !entry.provider) return;
  if (state.evm.provider === entry.provider) {
    state.evm.walletId = entry.id;
    evmRenderWalletPicker();
    return;
  }
  evmDetachWalletEvents();
  state.evm.provider = entry.provider;
  state.evm.walletId = entry.id;
  state.evm.account = null;
  state.evm.chainId = null;
  state.evm.assets = {};
  state.evm.nativeBalance = null;
  evmAttachWalletEvents();
  evmRenderWalletPicker();
  evmRenderWallet();
  evmRenderAssets();
  evmRenderNativeBalance();
  if (!silent) {
    setResult('evm-wallet-status', '已选择钱包：' + entry.name + '；正在连接…');
  }
  evmRefreshChain().catch(() => {});
}

function evmDiscoverWallets() {
  if (state.evm.discoveryStarted) return;
  state.evm.discoveryStarted = true;
  const onAnnounce = (event) => {
    const detail = event && event.detail;
    if (!detail || !detail.provider || !detail.info) return;
    const info = detail.info;
    const rdns = info.rdns || '';
    const uuid = info.uuid || '';
    const id = 'eip6963:' + (uuid || rdns || ('wallet' + state.evm.wallets.length));
    if (!state.evm.discoverySawEip6963) {
      if (state.evm.wallets.some((w) => w.source === 'legacy') && (!state.evm.walletId || state.evm.walletId.indexOf('legacy:') === 0)) {
        evmDetachWalletEvents();
        state.evm.provider = null;
        state.evm.walletId = null;
        state.evm.account = null;
        state.evm.chainId = null;
      }
      state.evm.wallets = state.evm.wallets.filter((w) => w.source !== 'legacy');
      state.evm.discoverySawEip6963 = true;
    }
    if (state.evm.discoveryTimer) {
      clearTimeout(state.evm.discoveryTimer);
      state.evm.discoveryTimer = null;
    }
    const entry = {
      id: id,
      uuid: uuid,
      rdns: rdns || 'eip6963',
      name: info.name || rdns || '注入钱包',
      icon: info.icon || '',
      provider: detail.provider,
      source: 'eip6963',
    };
    const existing = state.evm.wallets.findIndex((w) =>
      w.source === 'eip6963' && ((uuid && w.uuid === uuid) || (rdns && w.rdns === rdns)));
    if (existing >= 0) {
      if (state.evm.provider === state.evm.wallets[existing].provider) {
        evmDetachWalletEvents();
        state.evm.provider = detail.provider;
        evmAttachWalletEvents();
      }
      state.evm.wallets[existing] = entry;
    } else {
      state.evm.wallets.push(entry);
    }
    evmAutoSelectSingleWallet();
    evmRenderWalletPicker();
  };
  window.addEventListener('eip6963:announceProvider', onAnnounce);
  try {
    window.dispatchEvent(new Event('eip6963:requestProvider'));
  } catch (e) { /* older browser */ }
  state.evm.discoveryTimer = setTimeout(() => {
    state.evm.discoveryTimer = null;
    if (state.evm.wallets.length > 0) return;
    state.evm.wallets = evmLegacyWalletEntries();
    evmAutoSelectSingleWallet();
    evmRenderWalletPicker();
    if (!state.evm.wallets.length) {
      setResult('evm-wallet-status', '未检测到注入钱包（EIP-6963 或 window.ethereum）。请安装 MetaMask / OKX 等 EIP-1193 钱包后刷新页面。', 'warn');
    } else if (state.evm.wallets.length > 1) {
      setResult('evm-wallet-status', '检测到多个旧式注入钱包（window.ethereum.providers），请在上方选择一个钱包后连接。', 'warn');
    }
  }, 350);
}

function evmConfigured() {
  return !!(state.cfg && state.cfg.evm && state.cfg.evm.configured);
}

function evmShort(addr) {
  return addr ? addr.slice(0, 6) + '…' + addr.slice(-4) : '—';
}

function evmWalletError(err, fallback) {
  if (!err) return fallback;
  if (err.code === 4001) return '用户拒绝了钱包请求（code 4001）';
  if (err.code === 4902) return '钱包中尚未添加该网络（code 4902），请点击“切换 / 添加网络”';
  if (err.code === -32603 || err.message) return err.message || fallback;
  return String(err);
}

function evmRenderWallet() {
  const cfg = state.cfg.evm;
  $('evm-account').textContent = state.evm.account || '未连接';
  const faucetTarget = $('evm-faucet-target');
  if (faucetTarget) faucetTarget.textContent = state.evm.account || '连接钱包后显示';
  const chain = state.evm.chainId ? parseInt(state.evm.chainId, 16) : null;
  $('evm-chain').textContent = chain ? String(chain) : '—';
  $('evm-expected').textContent = cfg.chainId + '（' + cfg.chainName + '）';
  if (state.evm.account && chain !== Number(cfg.chainId)) {
    setResult('evm-wallet-status', '钱包当前网络（chainId ' + chain + '）与演示网络（' + cfg.chainId + '）不一致，请先切换 / 添加网络再转账。', 'warn');
  }
}

function evmCopyButton(value, label) {
  const btn = document.createElement('button');
  btn.type = 'button';
  btn.className = 'secondary';
  btn.textContent = label || '复制';
  btn.disabled = !value;
  btn.addEventListener('click', async () => {
    if (!value) return;
    try {
      await copyText(value);
      btn.textContent = '已复制';
      setTimeout(() => { btn.textContent = label || '复制'; }, 1200);
    } catch (e) { /* clipboard may be unavailable */ }
  });
  return btn;
}

function evmAppendConfigRow(tbody, label, value) {
  const tr = document.createElement('tr');
  const tdLabel = document.createElement('td');
  tdLabel.textContent = label;
  const tdVal = document.createElement('td');
  const code = document.createElement('code');
  code.textContent = value || '—';
  tdVal.appendChild(code);
  const tdCopy = document.createElement('td');
  tdCopy.appendChild(evmCopyButton(value || '', '复制'));
  tr.append(tdLabel, tdVal, tdCopy);
  tbody.appendChild(tr);
}

function evmRenderNetworkInfo() {
  const netBody = $('evm-network-rows');
  if (!netBody) return;
  netBody.innerHTML = '';
  const cfg = (state.cfg && state.cfg.evm) || {};
  const nativePrecision = cfg.nativePrecision || 8;
  const rows = [
    ['网络名称（chainName）', cfg.chainName || ''],
    ['chainId', cfg.chainId ? String(cfg.chainId) : ''],
    ['RPC URL', cfg.rpcUrl || ''],
    ['原生币符号（nativeSymbol）', cfg.nativeSymbol || 'BTY'],
    ['原生币精度（chain33 / precision）', String(nativePrecision)],
    ['钱包 nativeCurrency decimals（MetaMask 添加网络）', '18'],
  ];
  for (const [label, value] of rows) evmAppendConfigRow(netBody, label, value);
}

function evmRenderAssets() {
  const tbody = $('evm-asset-rows');
  tbody.innerHTML = '';
  const cfg = state.cfg.evm;
  for (const asset of cfg.assets) {
    const info = state.evm.assets[asset.symbol] || {};
    const tr = document.createElement('tr');
    const decimals = info.decimals != null ? info.decimals : null;
    const fmt = (v) => {
      if (v == null) return '—';
      try { return decimals != null ? formatUnits(v, decimals) : String(v); } catch (e) { return String(v); }
    };
    tr.innerHTML =
      '<td><strong>' + esc(asset.symbol) + '</strong><br><span class="hint">' + esc(asset.name || '') + '</span></td>' +
      '<td><div class="copy-row"><code class="evm-wrapper-address">' + esc(asset.address) + '</code>' +
      '<button type="button" class="secondary evm-copy-address" title="复制包装合约地址">复制地址</button></div></td>' +
      '<td>' + (decimals != null ? esc(String(decimals)) : (info.error ? '读取失败' : '—')) + '</td>' +
      '<td>' + esc(fmt(info.totalSupply)) + '</td>' +
      '<td>' + (state.evm.account
        ? esc(info.error ? '读取失败' : fmt(info.balanceOf))
        : '<span class="hint">连接钱包后显示</span>') + '</td>';
    if (info.error) tr.title = info.error;
    const copyBtn = tr.querySelector('.evm-copy-address');
    if (copyBtn) copyBtn.addEventListener('click', () => copyText(asset.address));
    tbody.appendChild(tr);
  }
}

async function evmLoadAssets() {
  if (!evmConfigured()) return;
  const cfg = state.cfg.evm;
  $('evm-refresh').disabled = true;
  try {
    for (const asset of cfg.assets) {
      const qs = 'asset=' + encodeURIComponent(asset.symbol) +
        (state.evm.account ? '&address=' + encodeURIComponent(state.evm.account) : '');
      try {
        const data = await api('/api/evm/wrapper?' + qs);
        if (!data.configured) {
          state.evm.assets[asset.symbol] = { error: 'EVM 未配置' };
        } else {
          state.evm.assets[asset.symbol] = {
            decimals: data.decimals,
            totalSupply: data.totalSupply,
            balanceOf: data.balanceOf,
          };
        }
      } catch (e) {
        state.evm.assets[asset.symbol] = { error: e.message };
      }
    }
    evmRenderAssets();
    evmRenderNetworkInfo();
    evmUpdateTransferHint();
  } finally {
    $('evm-refresh').disabled = false;
  }
}

function evmUpdateTransferHint() {
  if (!evmConfigured()) return;
  const sym = $('evm-transfer-asset').value;
  const asset = state.cfg.evm.assets.find((a) => a.symbol === sym);
  const info = state.evm.assets[sym] || {};
  const d = info.decimals != null ? info.decimals : null;
  $('evm-transfer-hint').textContent =
    (asset ? '包装合约：' + asset.address + '。' : '') +
    (d != null ? '1 ' + sym + ' = 10^' + d + ' 最小单位（decimals=' + d + '）。' : '') +
    '数量按最小单位填写；钱包会从当前连接账户发起 wrapper.transfer。';
}

async function evmRefreshChain() {
  const eth = evmActiveProvider();
  if (!eth) return;
  try {
    state.evm.chainId = await eth.request({ method: 'eth_chainId' });
  } catch (e) { /* chainId unavailable until connected */ }
  evmRenderWallet();
}

function evmAttachWalletEvents() {
  const eth = evmActiveProvider();
  if (!eth || typeof eth.on !== 'function' || state.evm.providerListeners) return;
  const onAccounts = async (accounts) => {
    if (state.evm.provider !== eth) return;
    state.evm.account = (accounts && accounts[0]) ? String(accounts[0]).toLowerCase() : null;
    evmRenderWallet();
    setResult('evm-wallet-status', state.evm.account ? '钱包账户已切换。' : '钱包已断开连接。');
    await evmLoadAssets().catch(() => {});
    await evmLoadNativeBalance().catch(() => {});
  };
  const onChain = async (chainId) => {
    if (state.evm.provider !== eth) return;
    state.evm.chainId = chainId;
    evmRenderWallet();
    await evmLoadAssets().catch(() => {});
    await evmLoadNativeBalance().catch(() => {});
  };
  eth.on('accountsChanged', onAccounts);
  eth.on('chainChanged', onChain);
  state.evm.providerListeners = { accountsChanged: onAccounts, chainChanged: onChain };
}

async function evmConnect() {
  const eth = evmActiveProvider();
  if (!eth) {
    if (!state.evm.wallets.length) {
      setError('evm-wallet-status', '未检测到浏览器注入的钱包（EIP-6963 或 window.ethereum）。请安装 MetaMask / OKX 等 EIP-1193 钱包后刷新页面。');
    } else {
      setError('evm-wallet-status', '请先在上方“选择钱包（wallet provider）”中选择要连接的钱包（例如 MetaMask 或 OKX Wallet）。');
    }
    return;
  }
  $('evm-connect').disabled = true;
  try {
    const accounts = await eth.request({ method: 'eth_requestAccounts' });
    state.evm.account = (accounts && accounts[0]) ? String(accounts[0]).toLowerCase() : null;
    if (!state.evm.account) throw new Error('钱包未返回任何账户');
    evmAttachWalletEvents();
    await evmRefreshChain();
    setResult('evm-wallet-status', '已连接钱包：' + evmShort(state.evm.account), 'ok');
    await evmLoadAssets();
    await evmLoadNativeBalance();
    $('evm-transfer-submit').disabled = false;
  } catch (e) {
    setError('evm-wallet-status', evmWalletError(e, '连接钱包失败'), e);
  } finally {
    $('evm-connect').disabled = false;
  }
}

async function evmSwitchOrAddChain() {
  const eth = evmActiveProvider();
  if (!eth) {
    setError('evm-wallet-status', '请先在“选择钱包（wallet provider）”中选择并连接一个 EIP-1193 钱包。');
    return;
  }
  const cfg = state.cfg.evm;
  const chainId = evmChainHex(cfg.chainId);
  try {
    try {
      await eth.request({ method: 'wallet_switchEthereumChain', params: [{ chainId }] });
    } catch (e) {
      if (e && e.code === 4902) {
        const chainParams = {
          chainId,
          chainName: cfg.chainName,
          nativeCurrency: { name: cfg.nativeSymbol, symbol: cfg.nativeSymbol, decimals: 18 },
          rpcUrls: [cfg.rpcUrl],
        };
        if (cfg.explorerUrl) chainParams.blockExplorerUrls = [cfg.explorerUrl];
        await eth.request({ method: 'wallet_addEthereumChain', params: [chainParams] });
      } else {
        throw e;
      }
    }
    await evmRefreshChain();
    setResult('evm-wallet-status', '已切换到网络 ' + cfg.chainName + '（chainId ' + cfg.chainId + '）。', 'ok');
    await evmLoadAssets();
  } catch (e) {
    setError('evm-wallet-status', evmWalletError(e, '切换 / 添加网络失败'), e);
  }
}

async function evmWaitReceipt(txHash) {
  for (let i = 0; i < 60; i++) {
    const data = await api('/api/evm/receipt?hash=' + encodeURIComponent(txHash));
    if (data.receipt) return data.receipt;
    await sleep(2000);
  }
  return null;
}

async function evmSubmitTransfer() {
  if (!evmConfigured()) return;
  const eth = evmActiveProvider();
  if (!eth) {
    setError('evm-transfer-status', '请先选择并连接一个 EIP-1193 钱包（MetaMask / OKX 等）。');
    return;
  }
  if (!state.evm.account) {
    setError('evm-transfer-status', '请先点击“连接钱包”。');
    return;
  }
  if (state.evm.sending) return;
  const asset = $('evm-transfer-asset').value;
  const to = $('evm-transfer-to').value.trim();
  const amount = $('evm-transfer-amount').value.trim();
  if (!/^0x[0-9a-fA-F]{40}$/.test(to)) {
    setError('evm-transfer-status', '接收地址必须是 0x 开头的 20 字节十六进制地址。');
    return;
  }
  if (!/^[1-9][0-9]*$/.test(amount)) {
    setError('evm-transfer-status', '数量必须是大于 0 的整数（最小单位）。');
    return;
  }
  const cfg = state.cfg.evm;
  let chainHex;
  try {
    chainHex = await eth.request({ method: 'eth_chainId' });
  } catch (e) {
    setError('evm-transfer-status', evmWalletError(e, '读取钱包网络失败'), e);
    return;
  }
  if (parseInt(chainHex, 16) !== Number(cfg.chainId)) {
    setError('evm-transfer-status', '钱包网络不正确（当前 chainId ' + parseInt(chainHex, 16) +
      '，需要 ' + cfg.chainId + '）。请先点击“切换 / 添加网络”。');
    return;
  }
  state.evm.sending = true;
  $('evm-transfer-submit').disabled = true;
  setResult('evm-transfer-status', '正在构造交易并请求钱包签名…');
  try {
    const call = await api('/api/evm/transfer-calldata', {
      method: 'POST',
      body: { asset, to, amount },
    });
    const txHash = await eth.request({
      method: 'eth_sendTransaction',
      params: [{ from: state.evm.account, to: call.to, data: call.data }],
    });
    setResult('evm-transfer-status', '已提交交易，等待回执…\n交易哈希（txHash）：' + txHash);
    let receipt = null;
    try {
      receipt = await evmWaitReceipt(txHash);
    } catch (e) {
      setResult('evm-transfer-status', '交易已提交，但查询回执失败：' + e.message + '\n交易哈希：' + txHash, 'warn');
      return;
    }
    if (!receipt) {
      setResult('evm-transfer-status', '已提交但暂未拿到回执，请稍后在钱包或浏览器中确认。\n交易哈希：' + txHash, 'warn');
      return;
    }
    if (receipt.status === '0x1' || receipt.status === 1) {
      setResult('evm-transfer-status', '转账成功。\n交易哈希（txHash）：' + txHash + '\n区块：' + (receipt.blockNumber || '—'), 'ok');
      await evmLoadAssets();
    } else {
      setResult('evm-transfer-status', '交易已上链但执行失败（reverted）。\n交易哈希：' + txHash, 'bad');
    }
  } catch (e) {
    setError('evm-transfer-status', evmWalletError(e, 'EVM 转账失败'), e);
  } finally {
    state.evm.sending = false;
    $('evm-transfer-submit').disabled = false;
  }
}

function evmRenderNativeBalance() {
  const sym = (state.cfg && state.cfg.evm && state.cfg.evm.nativeSymbol) || 'BTY';
  state.evm.nativeSymbol = sym;
  const symEl = $('evm-native-symbol');
  if (symEl) symEl.textContent = sym;
  const el = $('evm-bty-balance');
  if (!el) return;
  if (!state.evm.account) {
    el.textContent = '—';
    return;
  }
  if (state.evm.nativeBalance == null) {
    el.textContent = '—';
    return;
  }
  try {
    el.textContent = formatUnits(state.evm.nativeBalance, state.evm.nativePrecision) + ' ' + sym;
  } catch (e) {
    el.textContent = String(state.evm.nativeBalance) + ' ' + sym;
  }
}

async function evmLoadNativeBalance() {
  if (!evmConfigured()) return;
  if (!state.evm.account) {
    state.evm.nativeBalance = null;
    evmRenderNativeBalance();
    return;
  }
  try {
    const data = await api('/api/evm/native-balance?address=' + encodeURIComponent(state.evm.account));
    state.evm.nativeBalance = data.balance;
    state.evm.nativePrecision = data.precision || 8;
    state.evm.nativeSymbol = data.symbol || 'BTY';
    evmRenderNativeBalance();
  } catch (e) {
    $('evm-bty-balance').textContent = '读取失败';
  }
}

async function evmClaimFaucet() {
  if (!evmConfigured()) return;
  const cfg = state.cfg.evm;
  if (!cfg.faucetEnabled) return;
  if (!state.evm.account) {
    setError('evm-faucet-status', '请先连接钱包，再领取测试 ' + (cfg.nativeSymbol || 'BTY') + '。');
    return;
  }
  if (state.evm.claiming) return;
  state.evm.claiming = true;
  const btn = $('evm-faucet');
  btn.disabled = true;
  setResult('evm-faucet-status', '正在从测试水龙头领取 ' + (cfg.nativeSymbol || 'BTY') + '…');
  try {
    const data = await api('/api/evm/faucet', {
      method: 'POST',
      body: { address: state.evm.account },
    });
    if (typeof data.balance === 'number') {
      state.evm.nativeBalance = data.balance;
      state.evm.nativePrecision = data.nativePrecision || state.evm.nativePrecision || 8;
      evmRenderNativeBalance();
    }
    const amountText = formatUnits(data.amount, data.nativePrecision || 8);
    const sym = data.nativeSymbol || cfg.nativeSymbol || 'BTY';
    let msg = '已领取 ' + amountText + ' ' + sym + '。\n交易哈希（txHash）：' + data.txHash;
    if (data.display != null) msg += '\n当前 ' + sym + ' 余额：' + data.display + ' ' + sym;
    if (!data.committed) {
      msg += '\n交易已提交，等待出块确认后刷新余额。';
      setTimeout(() => evmLoadNativeBalance().catch(() => {}), 3000);
    }
    setResult('evm-faucet-status', msg, 'ok');
    await evmLoadNativeBalance().catch(() => {});
  } catch (e) {
    setError('evm-faucet-status', '领取测试 ' + (cfg.nativeSymbol || 'BTY') + ' 失败：' + (e.message || e), e);
  } finally {
    state.evm.claiming = false;
    btn.disabled = false;
  }
}

async function evmClaimAssetFaucet() {
  if (!evmConfigured()) return;
  const cfg = state.cfg.evm;
  if (!cfg.assetFaucetEnabled) return;
  const sym = cfg.assetFaucetSymbol || 'XBTC';
  if (!state.evm.account) {
    setError('evm-asset-faucet-status', '请先连接钱包，再领取测试 ' + sym + '。');
    return;
  }
  if (state.evm.assetClaiming) return;
  state.evm.assetClaiming = true;
  const btn = $('evm-asset-faucet');
  btn.disabled = true;
  setResult('evm-asset-faucet-status', '正在从测试水龙头领取 ' + sym + '…');
  try {
    const data = await api('/api/evm/asset-faucet', {
      method: 'POST',
      body: { address: state.evm.account, asset: sym },
    });
    const decimals = data.decimals != null ? data.decimals : 8;
    const amountText = formatUnits(data.amount, decimals);
    let msg = '已领取 ' + amountText + ' ' + sym + '。\n交易哈希（txHash）：' + data.txHash;
    if (data.display != null) msg += '\n当前 ' + sym + ' 余额：' + data.display + ' ' + sym;
    if (!data.committed) {
      msg += '\n交易已提交，等待出块确认后刷新余额。';
      setTimeout(() => evmLoadAssets().catch(() => {}), 3000);
    }
    setResult('evm-asset-faucet-status', msg, 'ok');
    await evmLoadAssets().catch(() => {});
  } catch (e) {
    setError('evm-asset-faucet-status', '领取测试 ' + sym + ' 失败：' + (e.message || e), e);
  } finally {
    state.evm.assetClaiming = false;
    btn.disabled = false;
  }
}

function evmInit() {
  evmRenderNetworkInfo();
  if (!evmConfigured()) {
    $('evm-panel').hidden = false;
    $('evm-connect').disabled = true;
    $('evm-switch-chain').disabled = true;
    $('evm-refresh').disabled = true;
    $('evm-transfer-submit').disabled = true;
    setResult('evm-wallet-status', 'EVM 未配置：请先在 config.json 的 evm 区块填写 rpcUrl、chainId 与至少一个已部署的包装合约地址。', 'warn');
    return;
  }
  const cfg = state.cfg.evm;
  const sel = $('evm-transfer-asset');
  sel.innerHTML = '';
  for (const asset of cfg.assets) {
    const opt = document.createElement('option');
    opt.value = asset.symbol;
    opt.textContent = asset.symbol + (asset.name && asset.name !== asset.symbol ? ' — ' + asset.name : '');
    sel.appendChild(opt);
  }
  evmRenderWallet();
  evmRenderAssets();
  evmUpdateTransferHint();
  evmRenderWalletPicker();
  evmDiscoverWallets();
  if ($('tab-evm').classList.contains('active')) evmOnTabShow();
  state.evm.nativePrecision = cfg.nativePrecision || 8;
  state.evm.nativeSymbol = cfg.nativeSymbol || 'BTY';
  const faucetBtn = $('evm-faucet');
  faucetBtn.hidden = !cfg.faucetEnabled;
  faucetBtn.textContent = '领取测试 ' + state.evm.nativeSymbol;
  if (cfg.faucetEnabled) {
    faucetBtn.title = '向当前连接的钱包地址发送测试 ' + state.evm.nativeSymbol + '（仅测试环境，受频率限制）';
  }
  const assetFaucetBtn = $('evm-asset-faucet');
  const assetFaucetSymbol = cfg.assetFaucetSymbol || 'XBTC';
  assetFaucetBtn.hidden = !cfg.assetFaucetEnabled;
  assetFaucetBtn.textContent = '领取测试 ' + assetFaucetSymbol;
  if (cfg.assetFaucetEnabled) {
    assetFaucetBtn.title = '用测试发送账户向当前钱包地址转入测试 ' + assetFaucetSymbol + '（仅测试环境，受频率限制）';
  }
  evmRenderNativeBalance();
  $('evm-connect').addEventListener('click', evmConnect);
  $('evm-switch-chain').addEventListener('click', evmSwitchOrAddChain);
  $('evm-refresh').addEventListener('click', () => {
    evmLoadAssets().catch((e) => setError('evm-wallet-status', '刷新 EVM 余额失败', e));
    evmLoadNativeBalance().catch(() => {});
  });
  $('evm-faucet').addEventListener('click', evmClaimFaucet);
  $('evm-asset-faucet').addEventListener('click', evmClaimAssetFaucet);
  $('evm-transfer-asset').addEventListener('change', evmUpdateTransferHint);
  $('evm-transfer-submit').addEventListener('click', evmSubmitTransfer);
  evmLoadAssets().catch((e) => setResult('evm-wallet-status', '读取 EVM 资产失败：' + e.message, 'bad'));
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
  const faucetTargetUser = $('faucet-target-user');
  if (faucetTargetUser) faucetTargetUser.textContent = u.address;
  const rgbxFrom = $('rgbx-transfer-from');
  if (rgbxFrom) rgbxFrom.textContent = u.address;
  setResult('rgbx-transfer-status', '');
  updateRGBXTransferHint();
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
  $('faucet-bty-address').value = u.address;
  setResult('faucet-bty-status', '');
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
  evmInit();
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
  const rgbxAssetChoices = [
    { value: cfg.assets.btc.mappedSymbol, label: cfg.assets.btc.mappedSymbol + '（BTC 映射）' },
    { value: cfg.assets.rgb20.mappedSymbol, label: cfg.assets.rgb20.mappedSymbol + '（USDT 映射）' },
  ];
  fillSelect('rgbx-transfer-symbol', rgbxAssetChoices, cfg.assets.btc.mappedSymbol);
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
  $('faucet-bty-send').addEventListener('click', claimFaucetBTY);
  $('rgbx-transfer-submit').addEventListener('click', submitRGBXTransfer);
  $('rgbx-transfer-symbol').addEventListener('change', updateRGBXTransferHint);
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
