// Rebuild the creation bytecode exercised by TestPQVerifyERC1271.
const fs = require('node:fs');
const path = require('node:path');
const solc = require('solc');
const name = 'PQSignatureValidator';
const file = name + '.sol';
const source = fs.readFileSync(path.join(__dirname, file), 'utf8');
const output = JSON.parse(solc.compile(JSON.stringify({
    language: 'Solidity',
    sources: { [file]: { content: source } },
    settings: {
        optimizer: { enabled: true, runs: 200 },
        evmVersion: 'berlin',
        outputSelection: { '*': { '*': ['abi', 'evm.bytecode.object'] } },
    },
})));
for (const error of output.errors || []) {
    if (error.severity === 'error') throw Error(error.formattedMessage);
}
const artifact = output.contracts[file][name];
fs.writeFileSync(path.join(__dirname, name + '.abi'), JSON.stringify(artifact.abi) + '\n');
fs.writeFileSync(path.join(__dirname, name + '.bin'), artifact.evm.bytecode.object + '\n');
