changelog

## [1.77.9](https://github.com/33cn/plugin/compare/v1.77.8...v1.77.9) (2026-12-30)


### Bug Fixes

* **jsvm,wasm:** normalize eth addresses in execTransfer bindings behind dapp forks ([537274f](https://github.com/33cn/plugin/commit/537274f7bb5a130d23563dbac595c5db7c734245)), closes [33cn/chain33#1377](https://github.com/33cn/chain33/issues/1377) [33cn/chain33#1379](https://github.com/33cn/chain33/issues/1379)

## [1.77.8](https://github.com/33cn/plugin/compare/v1.77.7...v1.77.8) (2026-12-29)


### Bug Fixes

* **multisig:** recompute confirmation weights from current owners ([d3b5f44](https://github.com/33cn/plugin/commit/d3b5f44bb5a8ca3bd1eef7075e9bf0302cca9c6d))

## [1.77.7](https://github.com/33cn/plugin/compare/v1.77.6...v1.77.7) (2026-12-26)


### Bug Fixes

* **exchange:** reject int64 overflow in order cost and average price ([fcf6d1a](https://github.com/33cn/plugin/commit/fcf6d1a67124b30f1871ac16839155a9f253af2f))

## [1.77.6](https://github.com/33cn/plugin/compare/v1.77.5...v1.77.6) (2026-12-25)


### Bug Fixes

* **ci:** build chain33 image once and shrink compose context ([f98f8e5](https://github.com/33cn/plugin/commit/f98f8e5959d6148c3f8f2c272733c290c03b67a5))

## [1.77.5](https://github.com/33cn/plugin/compare/v1.77.4...v1.77.5) (2026-12-23)


### Bug Fixes

* **ci:** adapt Go 1.27 checks and new chain33 forks ([909b478](https://github.com/33cn/plugin/commit/909b47806b5c280a57d4c5e09b28987a82249296))
* **ci:** drop unused borrow assignment in bls12381 fallback ([5ae2bc4](https://github.com/33cn/plugin/commit/5ae2bc4b0a5f1b34884911bc29bee422bc0a8f44))
* **ci:** wait for rollup node group transactions to be mined ([ac2772c](https://github.com/33cn/plugin/commit/ac2772c37c7254a2038f2a26a0f3958bdd830b5b))

## [1.77.4](https://github.com/33cn/plugin/compare/v1.77.3...v1.77.4) (2026-12-01)


### Bug Fixes

* **lottery:** reject buy amount overflow ([efa2986](https://github.com/33cn/plugin/commit/efa29869425741932abb7603d861f90fe7d34995))

## [1.77.3](https://github.com/33cn/plugin/compare/v1.77.2...v1.77.3) (2026-11-30)


### Bug Fixes

* **trade:** reject order amount overflow and validate price symbol ([40c8c8a](https://github.com/33cn/plugin/commit/40c8c8a0dc43d342a59d1b47b321d4d0614f1013))

## [1.77.2](https://github.com/33cn/plugin/compare/v1.77.1...v1.77.2) (2026-11-27)


### Bug Fixes

* **retrieve:** clear retrieve relation after perform to prevent replay in ForkRetriveAsset branch ([4201663](https://github.com/33cn/plugin/commit/4201663fdcb31dafd1db398c246ef5231ed7010d))

## [1.77.1](https://github.com/33cn/plugin/compare/v1.77.0...v1.77.1) (2026-11-27)


### Bug Fixes

* **token:** check global symbol uniqueness in finishCreate to prevent duplicate mint ([7bb9a58](https://github.com/33cn/plugin/commit/7bb9a58f7d5117867c67d40a229b5cc78c85516f))

# [1.77.0](https://github.com/33cn/plugin/compare/v1.76.7...v1.77.0) (2026-11-23)


### Bug Fixes

* **ci:** assert the coins delta after the evm2 ticket withdraw ([c09b871](https://github.com/33cn/plugin/commit/c09b871f91b81b8b7b67eebe1516f23f29696394))
* **ci:** widen the evm2 withdraw balance check boundary ([1cb3010](https://github.com/33cn/plugin/commit/1cb3010833f4c64e37acda5cdd1e6abf85180f76))
* **dpos:** return instead of dereferencing a missing genesis document ([963de63](https://github.com/33cn/plugin/commit/963de63ffa87abc5dbc8d0197358c3bd842cb030))
* **evm:** align pre-fork contract nonces and the top-level create path ([18ecfb0](https://github.com/33cn/plugin/commit/18ecfb0b7ad0e308c4634348c06d59a771a31c5c))
* **evm:** derive internal CREATE addresses from caller nonce behind a fork ([f9e3ed5](https://github.com/33cn/plugin/commit/f9e3ed58909a1079acbe9c9ddd7eff14c05e6a89))


### Features

* **evm:** add PUSH0 and BASEFEE behind ForkEVMCompat ([c8f829d](https://github.com/33cn/plugin/commit/c8f829d8e6fe88c15d1c2d6ecf676e88c855ea5d))

## [1.76.7](https://github.com/33cn/plugin/compare/v1.76.6...v1.76.7) (2026-11-20)


### Bug Fixes

* **unfreeze:** bound the decay loop so a crafted StartTime cannot halt the chain ([5b204e1](https://github.com/33cn/plugin/commit/5b204e1de8cab386112d2a02296baff0a6c66017))
* **unfreeze:** match the legacy float round-trip when no period elapsed ([2e31c21](https://github.com/33cn/plugin/commit/2e31c21e8a5a9c3bf43b493e1ae24f788ea060ad))
* **unfreeze:** replace the loop cap with ForkUnfreezeDecayBound ([d7a0534](https://github.com/33cn/plugin/commit/d7a0534a49cfd52366f07648f59ab746ea8f450b))

## [1.76.6](https://github.com/33cn/plugin/compare/v1.76.5...v1.76.6) (2026-11-19)


### Bug Fixes

* **collateralize,issuance:** keep repay record index with record owner ([d9eda59](https://github.com/33cn/plugin/commit/d9eda593a420e0c367d1ee21c321092b08f19162))
* **collateralize,issuance:** return repaid collateral to borrow record owner ([98b41c8](https://github.com/33cn/plugin/commit/98b41c8e0db168d7436b4fc094ca0adc0c5a1256))

## [1.76.5](https://github.com/33cn/plugin/compare/v1.76.4...v1.76.5) (2026-11-17)


### Bug Fixes

* **hashlock:** reject a lock with an empty hash ([f42456f](https://github.com/33cn/plugin/commit/f42456f62c72408751694b735b8dd8e3e29aee96))
* **trade:** keep the real status of a scheduled sell order ([194f552](https://github.com/33cn/plugin/commit/194f552619894aa14ffb57c51205fe3bdf1e2501))
* **trade:** limit the status gate to the buy side ([ea87554](https://github.com/33cn/plugin/commit/ea87554ae65b9c4da9478a84acae0b31d79ea643))
* **trade:** only a live order can be filled ([cdafc87](https://github.com/33cn/plugin/commit/cdafc87b95a74e73adefbd5e30ad4f586dcff729))
* **trade:** refuse fills of scheduled sell orders created before the fork ([995f738](https://github.com/33cn/plugin/commit/995f738ae7594856946ad129a1d53efa03c79850))

## [1.76.4](https://github.com/33cn/plugin/compare/v1.76.3...v1.76.4) (2026-11-04)


### Bug Fixes

* **config:** register ForkEthSignEnvelope in the shipped fork configs ([125ab23](https://github.com/33cn/plugin/commit/125ab2379f6121b77a58d226f1a652e24487713d))
* **evm:** make reverted value transfers revertible ([8379439](https://github.com/33cn/plugin/commit/83794393d0faec7cbd845ba299e2c8bab100f18d))
* **evm:** undo reverted value transfers through StateDB.RevertSet ([545f258](https://github.com/33cn/plugin/commit/545f258e43188c879c5c762dda2af3b802a6e31b)), closes [33cn/chain33#1412](https://github.com/33cn/chain33/issues/1412)

## [1.76.3](https://github.com/33cn/plugin/compare/v1.76.2...v1.76.3) (2026-10-19)


### Bug Fixes

* **ticket:** reject duplicated ticket ids in one tclose ([#1335](https://github.com/33cn/plugin/issues/1335)) ([1458fe2](https://github.com/33cn/plugin/commit/1458fe27c970d42e371f257d87e97642dc92e03a))

## [1.76.2](https://github.com/33cn/plugin/compare/v1.76.1...v1.76.2) (2026-10-16)


### Bug Fixes

* **ticket:** only allow Exec_Genesis at height 0 ([ef5d860](https://github.com/33cn/plugin/commit/ef5d860bc33b887e59d6eeeb905efe5c745efff3))

## [1.76.1](https://github.com/33cn/plugin/compare/v1.76.0...v1.76.1) (2026-10-16)


### Bug Fixes

* **evm:** charge SELFDESTRUCT to the executing account behind ForkEVMSuicidePayer ([02efa9f](https://github.com/33cn/plugin/commit/02efa9fb53892708fee6e1f84e27a231f41b66e9))
* **ticket:** bind the mining tx to the ticket execer in CheckBlock ([da30bbb](https://github.com/33cn/plugin/commit/da30bbbca5bb27cce0ab13903805380e355a051e))

# [1.76.0](https://github.com/33cn/plugin/compare/v1.75.2...v1.76.0) (2026-10-15)


### Bug Fixes

* **paracross:** settle each rollup round only once ([e379832](https://github.com/33cn/plugin/commit/e379832abd882163d01c403c332946b1e6c37a88))
* **rollup:** count distinct validator pubkeys toward the 2/3 threshold ([666927b](https://github.com/33cn/plugin/commit/666927b12e1f9ac9b1558a8184d72c651390b59c))
* **rollup:** harden the commit checks behind ForkSecurityHardening ([b23be4f](https://github.com/33cn/plugin/commit/b23be4f919b72cb1595cc31a1ea668381103115f))


### Features

* **rollup:** allow overriding the cross tx sync start height ([e313490](https://github.com/33cn/plugin/commit/e3134907cef12f97dfd2f859cc147b6525f2a4e3))

## [1.75.2](https://github.com/33cn/plugin/compare/v1.75.1...v1.75.2) (2026-10-15)


### Performance Improvements

* **ci:** bring every PR job under 10 minutes ([92b6876](https://github.com/33cn/plugin/commit/92b68766ec5da3f62322d26b205d40fb356dd568)), closes [#1330](https://github.com/33cn/plugin/issues/1330) [#1328](https://github.com/33cn/plugin/issues/1328)

## [1.75.1](https://github.com/33cn/plugin/compare/v1.75.0...v1.75.1) (2026-10-14)


### Bug Fixes

* **testnode:** set ForkParaFee before the para node starts ([97f20f4](https://github.com/33cn/plugin/commit/97f20f4e613b1b5b16fadad64227500ee344478d))


### Performance Improvements

* **ci:** cut cross2eth/bridgevmxgo integration runtime with bounded polling ([a0fd866](https://github.com/33cn/plugin/commit/a0fd8663f5e80f89d33c046b9a9982cc5176ff7f))

# [1.75.0](https://github.com/33cn/plugin/compare/v1.74.0...v1.75.0) (2026-10-14)


### Bug Fixes

* **paracross:** bind node group title to its exact para execer ([e399683](https://github.com/33cn/plugin/commit/e39968311684701f6e194d95fb686802fe303d84))
* **paracross:** guard empty CrossTxHashs in isHaveCrossTxs ([e2f672a](https://github.com/33cn/plugin/commit/e2f672acd3136ec777cfa08fb2ea505f132a45c5)), closes [#1326](https://github.com/33cn/plugin/issues/1326)


### Features

* **paracross:** filter invalid titles in node group list queries ([bd102c4](https://github.com/33cn/plugin/commit/bd102c4114ee775b1a6e1d47640a65d7aef22ed9)), closes [#1326](https://github.com/33cn/plugin/issues/1326)

# [1.74.0](https://github.com/33cn/plugin/compare/v1.73.0...v1.74.0) (2026-09-18)


### Bug Fixes

* **ci:** assert TestTicket genesis balance at height 0 ([1b81b64](https://github.com/33cn/plugin/commit/1b81b64175b7b9b70418fbebf7779e725e766078))


### Features

* add ForkAccountBlacklistV2 configs and bump chain33 to v1.72.0 ([ab70562](https://github.com/33cn/plugin/commit/ab70562367e5cba1456edbb587fd8d675abc9e0d))

# [1.73.0](https://github.com/33cn/plugin/compare/v1.72.0...v1.73.0) (2026-09-17)


### Bug Fixes

* **ci:** cap evm token total to avoid int64 overflow on precreate ([d1eb000](https://github.com/33cn/plugin/commit/d1eb00045a9298e8fa410ff836e0a60ec63d3599))
* **ci:** let evm tx query retry survive CLI exit on missing receipt ([ab50ffa](https://github.com/33cn/plugin/commit/ab50ffa83107110e5de4657a2cd13afdaf1246d3))
* **ci:** retry CLI queries that exit before tx/ticket state is indexed ([b33e7fd](https://github.com/33cn/plugin/commit/b33e7fdf9a3badef22c84f153b7975a2319a98bb))
* **ci:** retry last_header when CLI exits on RPC failure ([16c1de6](https://github.com/33cn/plugin/commit/16c1de6788e042675b3d8e6be9dfaf75636f6231))
* **config:** add ForkTxChainIDStrict to [fork.system] configs ([252e716](https://github.com/33cn/plugin/commit/252e716ea71dc5d3c563e749e2d3521f755ec8be))
* **cross2eth:** stop retrying the non-idempotent ethereum lock ([37ff268](https://github.com/33cn/plugin/commit/37ff268fe48ef1f10e33daebcc73260f3f4273c8))
* **mix:** decrypt chain33 v1.71.0 magic+PBKDF2 ciphertext ([9cb470a](https://github.com/33cn/plugin/commit/9cb470a52adb5d985a93e8a5dffee44f0ff6ec1b))


### Features

* add mver blacklist config templates and update EVM docs ([91bbf89](https://github.com/33cn/plugin/commit/91bbf89122135a50a57b6d3b9d8e874ec963b0a3))
* **evm:** select account blacklist by block height ([07369d3](https://github.com/33cn/plugin/commit/07369d3e18cc66bbb59509fcda2fd6120c21d560))

# [1.72.0](https://github.com/33cn/plugin/compare/v1.71.3...v1.72.0) (2026-09-04)


### Bug Fixes

* **fork:** remove duplicated ForkAccountBlacklist/ForkParaFee configs ([9e5ba9e](https://github.com/33cn/plugin/commit/9e5ba9e74d15e1328cd73c58684e4f9d7c933ca2))


### Features

* add EVM account blacklist and bump chain33 to aa71469 ([80d3dfa](https://github.com/33cn/plugin/commit/80d3dfa19c724b9e536a5dbc671cec0b8b9ec2a2))

## [1.71.3](https://github.com/33cn/plugin/compare/v1.71.2...v1.71.3) (2026-09-03)


### Bug Fixes

* **relay:** decode verify order addr with its own btc network params ([3b2dd17](https://github.com/33cn/plugin/commit/3b2dd177d7d2d7c91db9ffac110b5dddf328b03f))

## [1.71.2](https://github.com/33cn/plugin/compare/v1.71.1...v1.71.2) (2026-09-02)


### Bug Fixes

* resolve shellcheck warnings and UNKOWN typo in RPC placeholders ([d48f7e3](https://github.com/33cn/plugin/commit/d48f7e319a9eb70911d7c541a823797da7ba46b4))

## [1.71.1](https://github.com/33cn/plugin/compare/v1.71.0...v1.71.1) (2026-09-02)


### Bug Fixes

* **relay:** bind verifyBtcTx to txid and header time ([949da7f](https://github.com/33cn/plugin/commit/949da7f19cbdc48e97c257cdbb6a25a2f35a07ac))
* **relay:** recompute btc tx hash from rawtx in verifyBtcTx with fork ForkRelayVerifyBtcTx ([5281dad](https://github.com/33cn/plugin/commit/5281dadf4a0cf1cfbe1a293a050c5876b6336517))

# [1.71.0](https://github.com/33cn/plugin/compare/v1.70.0...v1.71.0) (2026-09-01)


### Bug Fixes

* move native asset test before restart, remove redundant block_wait, add mint send error handling ([88b9b20](https://github.com/33cn/plugin/commit/88b9b20b7fa24294b828471d142f7fc456eb15a4))
* **rgbx:** add native asset mint CI scenario with btcMintSpend command ([fb08b30](https://github.com/33cn/plugin/commit/fb08b30b9f2fe1a25bb7908bfbd4d9caf6d24e82))
* **rgbx:** address PR [#1299](https://github.com/33cn/plugin/issues/1299) review - nil-client log, dead code, merkle proof tests ([801a7da](https://github.com/33cn/plugin/commit/801a7da338a22cd12db56fd5b8c760be7cfb7821))
* **rgbx:** derive spendHash from merkle-certified txid, reject trailing tx bytes ([b34b6b6](https://github.com/33cn/plugin/commit/b34b6b6463c9816cb5342df1f2c15581687007cf))
* **rgbx:** improve OP_RETURN matching in createConfirmPayload, prefer matching commitment ([600f885](https://github.com/33cn/plugin/commit/600f885a6d7603ce7b1f37c4bc38a7122fea0705))
* update exec_test.go to compute expected spendHash from BtcTxProof.TxData ([d3dcd6c](https://github.com/33cn/plugin/commit/d3dcd6cc88c330cec577d25583a897116d448760))


### Features

* **rgbx:** add BTC Merkle proof verification to native asset confirm ([92fe0d4](https://github.com/33cn/plugin/commit/92fe0d40145f7f002f7628408d53e3c02f1770fc))

# [1.70.0](https://github.com/33cn/plugin/compare/v1.69.0...v1.70.0) (2026-08-27)


### Bug Fixes

* adapt go-ethereum API changes for v1.14.8 upgrade ([e4a0274](https://github.com/33cn/plugin/commit/e4a0274a7b6e08bff4687de183b488ecde7c4d78))
* adapt mix/zksync to gnark v0.9.0 and gnark-crypto v0.12.1 ([d5bd728](https://github.com/33cn/plugin/commit/d5bd7285826fc23373d75ed46dbb6c2154e766f9))
* address PR [#1295](https://github.com/33cn/plugin/issues/1295) review — concurrency safety, nil dereference, gas estimation, and defensive checks ([27e66f6](https://github.com/33cn/plugin/commit/27e66f6f442241cb2e0296c6c3159d8f6eebe43f))
* **build:** move build_ci CGO comment out of shell recipe ([41fc318](https://github.com/33cn/plugin/commit/41fc318587c2bf7ae15c0f98b75f0a6de01939b3))
* **ci:** add btcd health dependency for para1 in rgbx docker-compose ([fc6559a](https://github.com/33cn/plugin/commit/fc6559a80a1f7e6a8288d45b1f44acbe44a172d8))
* **ci:** fix semantic-release preset and extra_plugins ([aea8692](https://github.com/33cn/plugin/commit/aea86924e59ca7001178d1842f27abf4214d4370))
* **ci:** raise rgbx deposit wait retries to absorb timing variance ([079ca9a](https://github.com/33cn/plugin/commit/079ca9a414409f6921591707f0f62c986d6785b3))
* **config:** remove redundant DisableForkCheck in chain33 toml templates ([27adee1](https://github.com/33cn/plugin/commit/27adee1553d8061e662747c6614fa4511db113b8))
* **cross-chain:** add overflow protection in evmxgo and cross2eth ([9436e04](https://github.com/33cn/plugin/commit/9436e048a27cf28ccf559144ca7bea10ba2b92a7))
* **cross2eth:** adapt tests to go-ethereum v1.14.8 simulated backend ([28f1d6e](https://github.com/33cn/plugin/commit/28f1d6e4e7b02e52f4d22d725b4417c25601a6de))
* **cross2eth:** replace secp256k1.Sign with crypto.Sign for CGO=0 ([b89969f](https://github.com/33cn/plugin/commit/b89969f4658b7946f7e66fbca7d72c1f0825eb79))
* **evm:** add ForkEVMFixOverflow gate for uint64→int64 overflow protection ([d4ef8c1](https://github.com/33cn/plugin/commit/d4ef8c1a3f0b62c0bffbeb49c1e551eb9b9974eb))
* **evm:** fix EVM log address issue ([d70a0cd](https://github.com/33cn/plugin/commit/d70a0cd4f1c60d56c20f11d724debb88a45fd909))
* **evm:** fix gasmultiple config not taking effect and extract quickEstimateGasValue ([cd1a9fe](https://github.com/33cn/plugin/commit/cd1a9fe268611a041452a3a3bd8be679563ad3d7))
* **lightclient:** enhance BTC header validation and error handling ([6c01acd](https://github.com/33cn/plugin/commit/6c01acdfbef45417f016fc8a72b6614d9bb2faf8))
* **lightclient:** fix BTC transaction scan gap and add state management to prevent duplicate processing ([ea2f19a](https://github.com/33cn/plugin/commit/ea2f19aeb17f0f5b531f68e0075cd5144dd7cd79))
* **lightclient:** prevent withdraw duplicates and optimize UTXO selection ([9e444cb](https://github.com/33cn/plugin/commit/9e444cb1032d78662ac577c0ae5a90e91175b2eb))
* **mix:** add defensive guards per review and remove dead code ([299a54f](https://github.com/33cn/plugin/commit/299a54f5fa6ec063d36dfeb2b42480f14fb60522))
* **mix:** add groth16 VK/proof compatibility for old v0.5.2 format ([a68e7e0](https://github.com/33cn/plugin/commit/a68e7e0d4d502858802048c7ec884b84762cc482))
* **mix:** add ProvingKey compatibility for old v0.5.2 format ([1914e6b](https://github.com/33cn/plugin/commit/1914e6b7f54e2b78c33fefdf39a11df64fc3421d))
* **mix:** harden error handling in pub input conversion and proof verify ([b2d25c7](https://github.com/33cn/plugin/commit/b2d25c7907f63104faf1b7f5ea962e076d135313))
* **mix:** preserve historical compatibility for CBC and witness formats ([001ac93](https://github.com/33cn/plugin/commit/001ac939cf5ffdf08219ac95c18bfd976cf6adcf))
* **para:** disable ForkParaFee in test para nodes via SetFork ([6ac019f](https://github.com/33cn/plugin/commit/6ac019f3d6c31cfba5cb417016ba75e77d33bf73))
* **relay:** use proto.Equal for BTC header comparison ([8387ec4](https://github.com/33cn/plugin/commit/8387ec4e560742e81c994744f58eb16a1d7f167d))
* **rgbx:** CI waits relied on chain33-cli exit codes which are always 0 ([56c5654](https://github.com/33cn/plugin/commit/56c5654ca235fc9579070acff32197e48fd2610a))
* **rgbx:** correct CI wait logic per final review ([c83d784](https://github.com/33cn/plugin/commit/c83d784d41673e7e2ea6b7a518e55ae248487e41))
* **zksync:** preserve v0.5.3 eddsa key derivation for historical addresses ([0041b7f](https://github.com/33cn/plugin/commit/0041b7fa78484601137fd423f65e6b5f77f5500b))
* **zksync:** use GenerateKeyCompat in l2txs SignTransaction for historical key compat ([1f48f83](https://github.com/33cn/plugin/commit/1f48f832ccc934a29c1bd30ff85310aeeebf2289))


### Features

* add legacymimc to preserve zksync/mix MiMC hash compatibility ([3d6c8db](https://github.com/33cn/plugin/commit/3d6c8dbd94840f8bf19a27cdbf4149a7e022453c))
* **btcwallet:** enhance transaction fee estimation and validation ([3c82862](https://github.com/33cn/plugin/commit/3c82862354b509950e4e8c6345d9404ee7857890))
* **btcwallet:** enhance transaction monitoring and state management ([420edb4](https://github.com/33cn/plugin/commit/420edb4d047cb28672eb5b23f66cbd28515f15e8))
* **btcwallet:** implement BTC cross-chain gateway with TSS integration ([a7dd728](https://github.com/33cn/plugin/commit/a7dd72886c338ada32e584f814a78a3cc8f31a40))
* **btcwallet:** implement SPV proof and enhance transaction monitoring ([44bcde6](https://github.com/33cn/plugin/commit/44bcde674e708e44a6536ab9406be298502f7b68))
* **config:** add new fork configurations for light client and RGBX in chain33.proxyminer.toml ([f241175](https://github.com/33cn/plugin/commit/f241175f589664cceecf26592e0e42e2e991e407))
* **lightclient/rgbx:** implement complete BTC withdrawal flow ([9538e52](https://github.com/33cn/plugin/commit/9538e5237e750c0cdbab99982015186a88bb4ec7))
* **lightclient:** add BTC deposit function with RPC support ([324fb2a](https://github.com/33cn/plugin/commit/324fb2a028e80860575bea41d53ccd7c8d7119a1))
* **lightclient:** add tx hash return and withdraw sign deduplication ([3022c53](https://github.com/33cn/plugin/commit/3022c5330dfa45fff195b42255fb418ce12c230c))
* **lightclient:** add withdraw state persistence ([5bd9384](https://github.com/33cn/plugin/commit/5bd938401dc7ae3f2b2c2de406c9e4625bac781d))
* **lightclient:** implement Bitcoin header validation and context management ([7680b6d](https://github.com/33cn/plugin/commit/7680b6d36395c838ba0e3bafb34b30d16c5c4c90))
* **mix:** add genzkkey tool, update CI to regenerate groth16 keys ([e3652e9](https://github.com/33cn/plugin/commit/e3652e9a4749fe7d69f97abfb0d31153575de91f))
* **neutrino:** add comprehensive configuration documentation for RGBX and Neutrino ([5f4a04b](https://github.com/33cn/plugin/commit/5f4a04b5683c050dee3737c0c0014324437b0bc5))
* **neutrino:** enhance Bitcoin header submission and synchronization ([1227846](https://github.com/33cn/plugin/commit/122784667b46d55018ae2c78ca36347479df06f7))
* **neutrino:** implement concurrent signing tasks in TSS service ([b701fca](https://github.com/33cn/plugin/commit/b701fca3ac89bb8595858fdeb8262b86450f52a8))
* **neutrino:** validate withdraw sign notify and receiver-pays-fee ([bf09167](https://github.com/33cn/plugin/commit/bf09167aa1c25f7fcacca8ecf6ff04ba13d50348))
* **rgbx/lightclient:** implement production-ready cross-chain transaction validation ([2567803](https://github.com/33cn/plugin/commit/2567803d8ce88865f770a8305a3679cf34622de5))
* **rgbx:** add BTC address script conversion and deposit transaction commands ([f4cc4fa](https://github.com/33cn/plugin/commit/f4cc4faf81e2f987f68a278ea669e516ccb62861))
* **rgbx:** add cross-chain account system with deposit/withdraw asset management ([a4e117e](https://github.com/33cn/plugin/commit/a4e117e29645fc54dabf16fb0e8fdf4532900bd1))
* **rgbx:** add cross-chain asset support in transfer transaction ([28bb459](https://github.com/33cn/plugin/commit/28bb4597b3439bee4b6e8ada64334f27ff1de555))
* **rgbx:** add new configuration options and enhance build scripts ([d87f31b](https://github.com/33cn/plugin/commit/d87f31bf1c7193624f0a775de0f2a6ce29858f4c))
* **rgbx:** enhance transaction handling and add end height parameter ([df2fa48](https://github.com/33cn/plugin/commit/df2fa487040e459e0d236b712dc6461163394955))
* **rgbx:** harden CommitDKG validation and guardian title handling ([605c1de](https://github.com/33cn/plugin/commit/605c1ded4f0f0da56d9064531393dd82a9f5b74e))


### Reverts

* Revert "fix(mix): add ProvingKey compatibility for old v0.5.2 format" ([c2a7111](https://github.com/33cn/plugin/commit/c2a7111a728135f6d310abbc8e26eedd063d68dc))

<a name="1.69.0"></a>
# [1.69.0](https://github.com/33cn/plugin/compare/v1.68.4...v1.69.0) (2024-06-17)


### Features

* update chain33 to v1.69.0 with block finalize consensus ([86ec62d](https://github.com/33cn/plugin/commit/86ec62d))

<a name="1.68.4"></a>
## [1.68.4](https://github.com/33cn/plugin/compare/v1.68.3...v1.68.4) (2023-09-13)


### Bug Fixes

* sync chain33 patch version 1.68.1 ([82f248a](https://github.com/33cn/plugin/commit/82f248a))

<a name="1.68.3"></a>
## [1.68.3](https://github.com/33cn/plugin/compare/v1.68.2...v1.68.3) (2023-05-24)


### Bug Fixes

* fix evm nonce rollback ([3609b74](https://github.com/33cn/plugin/commit/3609b74))

<a name="1.68.2"></a>
## [1.68.2](https://github.com/33cn/plugin/compare/v1.68.1...v1.68.2) (2023-03-16)


### Bug Fixes

* init evm exec address with format ([36e8875](https://github.com/33cn/plugin/commit/36e8875))

<a name="1.68.1"></a>
## [1.68.1](https://github.com/33cn/plugin/compare/v1.68.0...v1.68.1) (2023-03-14)


### Bug Fixes

* fix rpc config for parachain ([cd9ad35](https://github.com/33cn/plugin/commit/cd9ad35))

<a name="1.68.0"></a>
# [1.68.0](https://github.com/33cn/plugin/compare/v1.67.6...v1.68.0) (2023-02-21)


### Features

* add consensus commiter plugin rollup(33cn/chain33#1268) ([b0aca7d](https://github.com/33cn/plugin/commit/b0aca7d)), closes [33cn/chain33#1268](https://github.com/33cn/chain33/issues/1268)

<a name="1.67.6"></a>
## [1.67.6](https://github.com/33cn/plugin/compare/v1.67.5...v1.67.6) (2023-01-31)


### Bug Fixes

* add return for get evm tx recevier ([533f35a](https://github.com/33cn/plugin/commit/533f35a))

<a name="1.67.5"></a>
## [1.67.5](https://github.com/33cn/plugin/compare/v1.67.4...v1.67.5) (2023-01-16)


### Bug Fixes

* add evm mix address fork ([7fecaf4](https://github.com/33cn/plugin/commit/7fecaf4))

<a name="1.67.4"></a>
## [1.67.4](https://github.com/33cn/plugin/compare/v1.67.3...v1.67.4) (2022-10-11)


### Bug Fixes

* update chain33 patch version ([385028c](https://github.com/33cn/plugin/commit/385028c))

<a name="1.67.3"></a>
## [1.67.3](https://github.com/33cn/plugin/compare/v1.67.2...v1.67.3) (2022-05-27)


### Bug Fixes

* update chain33 patch version 1.67.3 ([303be37](https://github.com/33cn/plugin/commit/303be37))

<a name="1.67.2"></a>
## [1.67.2](https://github.com/33cn/plugin/compare/v1.67.1...v1.67.2) (2022-04-18)


### Bug Fixes

* sync chain33 patch version 1.67.2 ([0a0d7ec](https://github.com/33cn/plugin/commit/0a0d7ec))

<a name="1.67.1"></a>
## [1.67.1](https://github.com/33cn/plugin/compare/v1.67.0...v1.67.1) (2022-03-29)


### Bug Fixes

* update chain33 version to 1.67.1 ([f4394f8](https://github.com/33cn/plugin/commit/f4394f8))

<a name="1.67.0"></a>
# [1.67.0](https://github.com/33cn/plugin/compare/v1.66.3...v1.67.0) (2022-03-21)


### Features

* sync chain33 v1.67.0 ([c869934](https://github.com/33cn/plugin/commit/c869934))

<a name="1.66.3"></a>
## [1.66.3](https://github.com/33cn/plugin/compare/v1.66.2...v1.66.3) (2022-02-18)


### Bug Fixes

* update chain33 ([d0526e5](https://github.com/33cn/plugin/commit/d0526e5))

<a name="1.66.2"></a>
## [1.66.2](https://github.com/33cn/plugin/compare/v1.66.1...v1.66.2) (2022-01-20)


### Bug Fixes

* sync chain33 patch version v1.66.3 ([691168d](https://github.com/33cn/plugin/commit/691168d))

<a name="1.66.1"></a>
## [1.66.1](https://github.com/33cn/plugin/compare/v1.66.0...v1.66.1) (2022-01-10)


### Bug Fixes

* chain33 update to 1.66.2 ([3cdb80c](https://github.com/33cn/plugin/commit/3cdb80c))

<a name="1.66.0"></a>
# [1.66.0](https://github.com/33cn/plugin/compare/v1.65.4...v1.66.0) (2021-12-30)


### Features

* release 1.66 ([b94376e](https://github.com/33cn/plugin/commit/b94376e))

<a name="1.65.4"></a>
## [1.65.4](https://github.com/33cn/plugin/compare/v1.65.3...v1.65.4) (2021-10-27)


### Bug Fixes

* adjust semantic-release commit message conventions to jshint ([a0eade8](https://github.com/33cn/plugin/commit/a0eade8))
* Fixed semantic-release-replace-plugin config ([6c79cfd](https://github.com/33cn/plugin/commit/6c79cfd))

## [1.65.3](https://github.com/33cn/plugin/compare/v1.65.2...v1.65.3) (2021-10-19)


### Bug Fixes

* 🐛version control: Add github action for auto publish release and tag version ([72ab4fd](https://github.com/33cn/plugin/commit/72ab4fdf9625b348b06ae4b8ae90522a7aa3db6f))
* **doc:** release 1.65.3 ([7484035](https://github.com/33cn/plugin/commit/74840359adb86d9d920fe63b04fd790e8933fe53))
* ebrelayer log ([a8ee06d](https://github.com/33cn/plugin/commit/a8ee06da773bb015b6ec45762a87bbca54ea2268))
* fix ci and add manually auto publish release ([677029b](https://github.com/33cn/plugin/commit/677029bb4c2e6653626b0f0ef4a296f06102c604))
* lottery ci ([8941c81](https://github.com/33cn/plugin/commit/8941c81c70c6ab5a4e07b4d88cdf82b6e5a9f862))

## [6.1.1](https://github.com/33cn/plugin/compare/v6.1.0...v6.1.1) (2021-10-18)


### Bug Fixes

* 🐛version control: Add github action for auto publish release and tag version ([72ab4fd](https://github.com/33cn/plugin/commit/72ab4fdf9625b348b06ae4b8ae90522a7aa3db6f))
* **doc:** release 1.65.3 ([7484035](https://github.com/33cn/plugin/commit/74840359adb86d9d920fe63b04fd790e8933fe53))
* ebrelayer log ([a8ee06d](https://github.com/33cn/plugin/commit/a8ee06da773bb015b6ec45762a87bbca54ea2268))
* fix ci and add manually auto publish release ([677029b](https://github.com/33cn/plugin/commit/677029bb4c2e6653626b0f0ef4a296f06102c604))
* lottery ci ([8941c81](https://github.com/33cn/plugin/commit/8941c81c70c6ab5a4e07b4d88cdf82b6e5a9f862))
