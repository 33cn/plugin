// Verifies that the RgbxToken Solidity sources reproduce the committed artifacts and
// that the template constants used by the EVM rgbx precompile match the compiled bytecode.
// Requires solc 0.8.39 (see .github/workflows/build.yml) and runs in CI.
'use strict';
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const solc = require('solc');

const dir = __dirname;
const repoRoot = path.resolve(dir, '../../../../..');
const preSrc = fs.readFileSync(path.join(dir, 'PreRgbxToken.sol'), 'utf8');
const tokenSrc = fs.readFileSync(path.join(dir, 'RgbxToken.sol'), 'utf8');
const input = {
  language: 'Solidity',
  sources: {
    'PreRgbxToken.sol': { content: preSrc },
    'RgbxToken.sol': { content: tokenSrc },
  },
  settings: {
    optimizer: { enabled: true, runs: 200 },
    evmVersion: 'berlin',
    outputSelection: { '*': { '*': ['abi', 'evm.bytecode.object'] } },
  },
};
const output = JSON.parse(solc.compile(JSON.stringify(input)));
const errors = (output.errors || []).filter((e) => e.severity === 'error');
if (errors.length > 0) {
  for (const e of errors) console.error(e.formattedMessage);
  process.exit(1);
}
const contract = output.contracts['RgbxToken.sol'].RgbxToken;
const compiledBin = '0x' + contract.evm.bytecode.object;
const compiledAbi = JSON.stringify(contract.abi);

function fail(msg) {
  console.error('RGBX contract artifact check failed: ' + msg);
  process.exit(1);
}
function readTrim(rel) {
  return fs.readFileSync(path.join(repoRoot, rel), 'utf8').trim();
}

const committedBin = readTrim('plugin/dapp/evm/contracts/rgbx/RgbxToken.bin');
if (committedBin.toLowerCase() !== compiledBin.toLowerCase()) {
  fail('RgbxToken.bin does not match solc 0.8.39 output; recompile with optimizer runs=200, evmVersion=berlin');
}
const committedAbi = readTrim('plugin/dapp/evm/contracts/rgbx/RgbxToken.abi');
if (committedAbi !== compiledAbi) {
  fail('RgbxToken.abi does not match solc 0.8.39 output');
}

const generated = fs.readFileSync(path.join(repoRoot, 'plugin/dapp/evm/contracts/rgbx/generated/rgbx.go'), 'utf8').split('\n');
const metaIdx = generated.findIndex((l) => l.startsWith('var RgbxTokenMetaData = &bind.MetaData{'));
if (metaIdx < 0) fail('RgbxTokenMetaData not found in generated/rgbx.go');
const genAbiLine = generated[metaIdx + 1];
const genBinLine = generated[metaIdx + 2];
if (!genAbiLine.startsWith('\tABI: "') || !genAbiLine.endsWith('",')) fail('unexpected generated ABI line');
if (!genBinLine.startsWith('\tBin: "') || !genBinLine.endsWith('",')) fail('unexpected generated Bin line');
const genAbi = genAbiLine.slice('\tABI: "'.length, -2).replace(/\\"/g, '"');
const genBin = genBinLine.slice('\tBin: "'.length, -2);
if (genAbi !== compiledAbi) fail('generated/rgbx.go RgbxTokenMetaData.ABI is stale');
if (genBin.toLowerCase() !== compiledBin.toLowerCase()) fail('generated/rgbx.go RgbxTokenMetaData.Bin is stale');

const runtimeGo = fs.readFileSync(path.join(repoRoot, 'plugin/dapp/evm/executor/vm/runtime/rgbx.go'), 'utf8');
const lenMatch = runtimeGo.match(/creationCodePrefixLen:\s*(\d+)/);
const hashMatch = runtimeGo.match(/creationCodePrefixHash:\s*common\.BytesToHash\(common\.FromHex\("([0-9a-fA-F]+)"\)\)/);
if (!lenMatch || !hashMatch) fail('template length/hash constants not found in runtime/rgbx.go');
const raw = Buffer.from(compiledBin.slice(2), 'hex');
const sha256 = crypto.createHash('sha256').update(raw).digest('hex');
if (Number(lenMatch[1]) !== raw.length) {
  fail(`runtime creationCodePrefixLen ${lenMatch[1]} != compiled creation bytecode length ${raw.length}`);
}
if (hashMatch[1].toLowerCase() !== sha256) {
  fail(`runtime creationCodePrefixHash ${hashMatch[1]} != compiled creation bytecode sha256 ${sha256}`);
}
console.log(`ok: RgbxToken artifacts match solc ${solc.version()} (creation ${raw.length} bytes, sha256 ${sha256})`);
