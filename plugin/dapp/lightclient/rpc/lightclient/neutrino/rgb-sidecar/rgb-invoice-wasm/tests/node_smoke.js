#!/usr/bin/env node
// Smoke test for the wasm-bindgen output. Run `make wasm` first.
//
// The generated glue uses `--target no-modules` (a classic script that defines a global
// `wasm_bindgen`), which is what the demo's plain <script> loader expects. Here we evaluate it
// in a function scope, hand it the compiled wasm bytes, then exercise parse/build.
'use strict';

const fs = require('fs');
const path = require('path');

const dist = path.join(__dirname, '..', 'dist');
const fixture = path.join(__dirname, 'fixtures', 'sample_invoice.txt');

async function main() {
  const glue = fs.readFileSync(path.join(dist, 'rgb_invoice_wasm.js'), 'utf8');
  const wasmBindgen = new Function(glue + '\nreturn wasm_bindgen;')();
  await wasmBindgen({ module_or_path: fs.readFileSync(path.join(dist, 'rgb_invoice_wasm_bg.wasm')) });

  const invoice = fs.readFileSync(fixture, 'utf8').trim();
  const parsed = await wasmBindgen.parse(invoice);

  const scriptHex = '0020' + '09'.repeat(32);
  const checks = [
    ['amount', parsed.amount, '42'],
    ['chain_net', parsed.chain_net, 'bcrt'],
    ['beneficiary_script_hex', parsed.beneficiary_script_hex, scriptHex],
    ['witness_script_hex', parsed.witness_script_hex, scriptHex],
    ['beneficiary_type', parsed.beneficiary_type, 'witness-vout'],
    ['unsupported_beneficiary', parsed.unsupported_beneficiary, false],
    ['assignment_name', parsed.assignment_name, 'assetOwner'],
  ];
  for (const [name, actual, expected] of checks) {
    if (actual !== expected) {
      throw new Error(`${name}: expected ${JSON.stringify(expected)}, got ${JSON.stringify(actual)}`);
    }
  }
  if (!parsed.recipient_id.startsWith('bcrt:')) {
    throw new Error('recipient_id does not carry the regtest prefix: ' + parsed.recipient_id);
  }
  if (!Array.isArray(parsed.transport_endpoints) || parsed.transport_endpoints.length !== 1) {
    throw new Error('expected one transport endpoint, got ' + JSON.stringify(parsed.transport_endpoints));
  }
  if (!parsed.contract_id.startsWith('rgb:') || !parsed.schema_id.startsWith('rgb:sch:')) {
    throw new Error('missing contract/schema ids: ' + JSON.stringify(parsed));
  }

  // build() accepts string amounts and the demo's alias names.
  const rebuilt = await wasmBindgen.build({
    network: 'regtest',
    witness_script_hex: scriptHex,
    contract_id: parsed.contract_id,
    schema_id: parsed.schema_id,
    amount: '42',
    transport_endpoint: 'rpcs://gw.example.com/0.2/json-rpc',
  });
  if (rebuilt !== invoice) {
    throw new Error('build -> parse -> build round trip differs:\n  ' + rebuilt + '\n  ' + invoice);
  }

  let failed = false;
  try {
    await wasmBindgen.parse('not-an-invoice');
  } catch (e) {
    failed = true;
  }
  if (!failed) {
    throw new Error('parse() must reject invalid input');
  }

  console.log('node smoke test: OK');
}

main().catch((e) => {
  console.error('node smoke test: FAILED:', e.message);
  process.exit(1);
});
