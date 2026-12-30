changelog

# [1.78.0](https://github.com/33cn/plugin/compare/v1.77.9...v1.78.0) (2026-12-30)


### Bug Fixes

* **ci:** pass an explicit action to the rgbx CI script ([6e702c3](https://github.com/33cn/plugin/commit/6e702c3bc28504a2466594bf72986256cecf729b))
* **ci:** repair the regtest harness fixtures ([6a9ba84](https://github.com/33cn/plugin/commit/6a9ba845649de8510163aedf2078f5e5636a5b6e))
* **config:** declare ForkEthSignEnvelopeV2 in the fork templates ([9ea2e6c](https://github.com/33cn/plugin/commit/9ea2e6cfd5d74e6a432f819f2aa037705ec05d77))
* **config:** declare ForkGenesisOnlyAtHeightZero in the fork templates ([30e3eab](https://github.com/33cn/plugin/commit/30e3eab62d39f922c94a70813efa9b48061e0871))
* **config:** declare the eth-envelope system forks added in chain33 1.75 ([6eeefe2](https://github.com/33cn/plugin/commit/6eeefe218ab55e5d2549c36b10184fda38320d8b))
* **demo:** derive the console title and hints from btc.network ([c47d02c](https://github.com/33cn/plugin/commit/c47d02c8a377d33f04870df5154d351ed44be437))
* **demo:** widen the status check budget for sidecar lock contention ([e0ce308](https://github.com/33cn/plugin/commit/e0ce308e985493a2b308982b9581e48bab6a662d))
* **evm:** charge fixed gas for rgbx mapping precompile ([7649a76](https://github.com/33cn/plugin/commit/7649a76cec87b7a68b0d37ce6f519b25817af20d))
* **evm:** drop runtime code hash allowlist for rgbx wrappers ([96df33c](https://github.com/33cn/plugin/commit/96df33c683c8ac350c37c6e66214efcf62acf670))
* **evm:** gate rgbx precompile lookup and reject writes in read-only calls ([b987255](https://github.com/33cn/plugin/commit/b987255585e37e143442f8ef476431ab4dceccb9))
* **evm:** harden rgbx mapping registration and contract checks ([f0189be](https://github.com/33cn/plugin/commit/f0189bee26cd997891634bcbd87966ba583ae958))
* **evm:** restrict rgbx wrappers to audited template code ([632ef22](https://github.com/33cn/plugin/commit/632ef22562c4031261325922bce745b116264e8d))
* **lightclient:** abandon unrecorded RGB20 withdraw builds and allow known-payment replay ([cce3caf](https://github.com/33cn/plugin/commit/cce3cafdf4a726f7b5162d045b3ef02ba5f0baaf))
* **lightclient:** address bridge signing and settlement review findings ([0955853](https://github.com/33cn/plugin/commit/09558533448640c6225dd5e60c4aba06d01b356e))
* **lightclient:** address signing, retry and header-window review findings ([9d3593f](https://github.com/33cn/plugin/commit/9d3593fa4b8969f20b21fe697b7c22be8509396c))
* **lightclient:** alarm when a fresh btcwallet.db cannot cover chain history ([8e425aa](https://github.com/33cn/plugin/commit/8e425aa6502e361ebc6dcd940b9269531b89973b))
* **lightclient:** align withdrawal comments with recipient binding and NACK semantics ([7cedb65](https://github.com/33cn/plugin/commit/7cedb6579b85197a8770d9ab77ad2ed9d60d8e33))
* **lightclient:** anchor new wallets to a configured deployment birthday ([4817a1a](https://github.com/33cn/plugin/commit/4817a1a468754b8304a59b82b55ed90c79a94877))
* **lightclient:** anchor the bootstrap btc header chain to the real chain ([295d930](https://github.com/33cn/plugin/commit/295d930c2e10550afb4c5990ea4fcd78c0ec6525))
* **lightclient:** apply the missing-ancestor header fallback in every batch ([75e7477](https://github.com/33cn/plugin/commit/75e747777aee80b18208ef95c7095fc19cc9b5e6))
* **lightclient:** auto-fill rgb20 change address + relax withdraw PSBT cross-check for fee inputs ([e618975](https://github.com/33cn/plugin/commit/e6189756e6df3c6b071fee6ded9620c76878f8cd))
* **lightclient:** bind consolidation fee caps to seals and make ACK auth atomic ([4e07179](https://github.com/33cn/plugin/commit/4e0717918139eaaa18c1b9276ec0c15ddd843abf))
* **lightclient:** bind RGB20 payout signers to lock generation ([3817c13](https://github.com/33cn/plugin/commit/3817c132d5c2304bbdd616458e4dac09c48efe7c))
* **lightclient:** bind rgb20 withdrawal delivery and harden sidecar integration ([0e92744](https://github.com/33cn/plugin/commit/0e927442b3b361a2cb670af90ad30efee4a5fb3a))
* **lightclient:** bound withdraw final state queries with a timeout ([1303e23](https://github.com/33cn/plugin/commit/1303e23558cf54f61019768b51b5582d5e6f18fb))
* **lightclient:** cap header submissions per tx and reject duplicate heights ([7f76a1f](https://github.com/33cn/plugin/commit/7f76a1f0b682977be26690de876e0856d4f6cdb7))
* **lightclient:** carry withdraw context into RGB20 sign notifies and bind burn to seals ([db41662](https://github.com/33cn/plugin/commit/db41662526c75593544b5389eb308a0fcf1ba979))
* **lightclient:** check the wallet birthday at startup, not only on the next block ([c51050f](https://github.com/33cn/plugin/commit/c51050fce280848a59844d8505ef31a6ce815539))
* **lightclient:** confirm withdrawals from the chain when the wallet notify stream stalls ([dca3dae](https://github.com/33cn/plugin/commit/dca3dae0fd7223945f7e631850f8ac1292fba8aa))
* **lightclient:** credit shared-tx deposits and align bridge fee and ACK rules ([34628df](https://github.com/33cn/plugin/commit/34628df5c3c743b3ab35ccbfa83c53d5700e441a))
* **lightclient:** cross-check the btc header query against consensus state ([776cf2e](https://github.com/33cn/plugin/commit/776cf2ee5eac283e6a649b94ff645a1f529a7343))
* **lightclient:** fail closed when the local tss share mismatches the on-chain group key ([a907e2a](https://github.com/33cn/plugin/commit/a907e2a197f95777b315f89baa1abaad1e5ed144))
* **lightclient:** follow btc reorgs by cumulative work instead of stalling ([2131a38](https://github.com/33cn/plugin/commit/2131a38d4abc4476e7bb6e686990c15befb72624))
* **lightclient:** give the btc header context a parent chain at batch boundaries ([fc6bf16](https://github.com/33cn/plugin/commit/fc6bf16cd6d647e6385f41a1df1934f47a4a5867))
* **lightclient:** give the CGGMP DKG phase an explicit 2min timeout ([7e40a23](https://github.com/33cn/plugin/commit/7e40a23060f9a61030a2466fde71cf0c44778f30))
* **lightclient:** handle nil DKG anchor target and reuse sentinel text ([03772f1](https://github.com/33cn/plugin/commit/03772f14ccbb9399ab55c4e92647f24a736847a0))
* **lightclient:** harden btc header bootstrap anchors ([c0e2540](https://github.com/33cn/plugin/commit/c0e25400e7502b742ff69c13d441fe903b379e5d))
* **lightclient:** harden seal input, generation retries and withdrawal events ([3c92809](https://github.com/33cn/plugin/commit/3c9280971ac13acc275180d48403d0d1732308fb))
* **lightclient:** harden sidecar validation, leases and bitcoin bootstrap ([de61e12](https://github.com/33cn/plugin/commit/de61e126c7d5c6ef4442d7626f76b8f6782abedb))
* **lightclient:** hold the deposit watch set on every node, not just the official one ([4cf26f3](https://github.com/33cn/plugin/commit/4cf26f3574d8a98fb8c6765b8432e68f1c957d4e))
* **lightclient:** keep exact-triple confirm across payout retries ([190dc2e](https://github.com/33cn/plugin/commit/190dc2e0014c9cb836c6ad2b1abe25a8e7d770b6))
* **lightclient:** keep heavy sidecar calls and wallet rescans alive on slow nodes ([2cd4b79](https://github.com/33cn/plugin/commit/2cd4b7902b82cc75595ce150ceb3eddcf237c00d))
* **lightclient:** keep tss/rgbx startup off the hang-prone chain queries ([57bed72](https://github.com/33cn/plugin/commit/57bed72b5e99ebc8062c1eb09245a1733aebd44a))
* **lightclient:** key RGB20 deposit artifacts per receive ([6a8cc0c](https://github.com/33cn/plugin/commit/6a8cc0ca74e0587e1665e8c758c2dbc54d230026))
* **lightclient:** make btcwallet the only main-pool UTXO selector ([8b2b240](https://github.com/33cn/plugin/commit/8b2b24093670161f041fc3e951a743a6d27dc02e))
* **lightclient:** make the btc header relayer reconcile with the on-chain chain ([447782a](https://github.com/33cn/plugin/commit/447782a2f0d53ae34b8584ab9f455a37e3a11d14))
* **lightclient:** recompute the withdrawal coverage on the signing node ([aedd457](https://github.com/33cn/plugin/commit/aedd457996c6876aa5981644578bf3d11467e583))
* **lightclient:** reconcile the rgb20 seal index with the sidecar in both directions ([3763edf](https://github.com/33cn/plugin/commit/3763edf4df6a7e5e3c78985e80d7278d7dcd4f49))
* **lightclient:** recover target refresh and correct replay withdrawal events ([31c4121](https://github.com/33cn/plugin/commit/31c4121024aac232292399c28361823563dec47c))
* **lightclient:** refresh rgb20 seal status from sidecar before withdrawal validation ([43cee2b](https://github.com/33cn/plugin/commit/43cee2b9cb4079d734b09fcb07da19b91d839051))
* **lightclient:** refuse to start when commitAddress is left empty ([ab538a2](https://github.com/33cn/plugin/commit/ab538a274a08edb9486de8e9ccdf2faa80d3452c))
* **lightclient:** reject non-canonical btc tx data at rgb20 deposit signing ([8692c6a](https://github.com/33cn/plugin/commit/8692c6a91a510d1b7d73befec6f0ef73c37c8069))
* **lightclient:** reject withdraw sign rejections that impersonate a signer ([35e93dd](https://github.com/33cn/plugin/commit/35e93ddf0b1e5b59a318d83e47b2274be2a6fe15))
* **lightclient:** release sidecar seal reservations when a withdrawal is released ([7a5bf7c](https://github.com/33cn/plugin/commit/7a5bf7cf62cff7d6401de2d09d93fe457057e88b))
* **lightclient:** replay RGB20 withdrawals instead of rebuilding them ([c6f4bdb](https://github.com/33cn/plugin/commit/c6f4bdb0edb7c99c59331e35d00f3cb848433d45))
* **lightclient:** report the expected btcHeaderStartHeight when the bootstrap anchor check rejects ([df2f772](https://github.com/33cn/plugin/commit/df2f7729885fb98abdfec92fc1eb795a4273c5b2))
* **lightclient:** restart the wallet rescan when a new deposit address arrives after it ended ([6293a19](https://github.com/33cn/plugin/commit/6293a19db68fa0a139239ab37e4eabd9b3939542))
* **lightclient:** reuse recorded payout signers for RGB20 confirm ([9fc3e11](https://github.com/33cn/plugin/commit/9fc3e11e21894bfce005746d1298b72dcf3a0aa7))
* **lightclient:** route multi-generation signing and rotation retries per target generation ([daac22b](https://github.com/33cn/plugin/commit/daac22bcca5f466fb3e17d8301abf986957b2462))
* **lightclient:** sign-psbt 返回 finalize 的 PSBT，修复广播 Witness hash mismatch ([600fcf5](https://github.com/33cn/plugin/commit/600fcf5426536bb4a863e4a05008655151e8724c))
* **lightclient:** source the btc header anchors from the btcd chaincfg checkpoints ([12b69b0](https://github.com/33cn/plugin/commit/12b69b01a80047a3b116bf178950087854b94b83))
* **lightclient:** stop doomed rgb20 deposits and resubmit signed ones ([7ba76b6](https://github.com/33cn/plugin/commit/7ba76b6c171b181a7edab600113f0478cf355a05))
* **lightclient:** stop re-signing withdrawals that are settled or already broadcast ([487e4f4](https://github.com/33cn/plugin/commit/487e4f45ca921cb7f55dc4647f8f314e710d1af4))
* **lightclient:** stop retrying deterministic deposit rejections ([079b98a](https://github.com/33cn/plugin/commit/079b98ae80c24cbf7f8504ccf76f932d7e3a62b7))
* **lightclient:** stop retrying RGB20 withdrawals that can never succeed ([5253194](https://github.com/33cn/plugin/commit/5253194a9a0d9f1a91f85a6457eecd08c1243d01))
* **lightclient:** stop the address-index scan from burning a call per script ([199e187](https://github.com/33cn/plugin/commit/199e187f329bd6637cfb2b7d4f3e914a4b85b0cd))
* **lightclient:** submit the dkg when the chain has no cross chain info yet ([50a4a52](https://github.com/33cn/plugin/commit/50a4a526ccd892fc0935185bdd3240f30a857e26))
* **lightclient:** submit the fresh receive record on first deposit attribution ([c4d7636](https://github.com/33cn/plugin/commit/c4d7636237a12d3dba4ef1f0f71590560ed40f15))
* **lightclient:** tighten rotation duplicate handling and activation ([c486889](https://github.com/33cn/plugin/commit/c486889c74fe6759a600bd16ef18eb601599c891))
* **lightclient:** track deposit scripts per generation across bridge and sidecar ([a927489](https://github.com/33cn/plugin/commit/a927489832c6aad84238222c2817c07d2aac60bc))
* **lightclient:** update known-RGB pending notifications and guard pending map ([e290c29](https://github.com/33cn/plugin/commit/e290c2998a7a672063244e77414c7135f66c4641))
* **lightclient:** use active pool script for fee-input reservation ([80d999a](https://github.com/33cn/plugin/commit/80d999a534130a47424e89f86fb5ad7925f9e7cc))
* **lightclient:** ValidateDepositConsignment 支持 validator 节点 + pollTransfers 诊断日志 ([14abbc1](https://github.com/33cn/plugin/commit/14abbc1df78147b6d70b6b8e03a02b6192a73010))
* **lightclient:** walk generations sequentially for new rgb20 symbols ([9c9906c](https://github.com/33cn/plugin/commit/9c9906c6280bba5668def09651441f1b12082e03))
* **lightclient:** 所有节点初始化 rgb20 adapter，修复 deposit/withdraw 组签名超时 ([861e878](https://github.com/33cn/plugin/commit/861e878c0b50e26bc171cda7cf7df9e62a8eef45))
* **monitoring:** alert on reconcile failures and missing float ([55cde30](https://github.com/33cn/plugin/commit/55cde30f3c2bc710857c462613b409d2d0668db7))
* **reconcile:** compare liabilities against backing as coverage ([55c5a11](https://github.com/33cn/plugin/commit/55c5a11ff5051e11ce1f430a7bb19473af64f920))
* **reconcile:** read BTC unspent outputs through the address index ([f9c955a](https://github.com/33cn/plugin/commit/f9c955abb7e24dd54bf0399173ddc8694f4ec2af))
* **rgb-consignment-gateway:** keep a NACK from consuming the consignment ([5cc5003](https://github.com/33cn/plugin/commit/5cc50035e836ddc18f125e32903359d09494dd6c))
* **rgb-gateway:** queue multiple consignments per recipient ([cfd9177](https://github.com/33cn/plugin/commit/cfd917749fce68ec5d72ba3bab13c0928cf1c69a))
* **rgb-gateway:** register the btc address driver for request verification ([6d81fc6](https://github.com/33cn/plugin/commit/6d81fc665ba687a2cc8b7a03e1e1046225790cb9))
* **rgb-sidecar:** accept 0x-prefixed TSS pubkey at startup ([4dfdd4a](https://github.com/33cn/plugin/commit/4dfdd4a0ffe581d7075735af2b84b17eab063793))
* **rgb-sidecar:** add AbandonWithdrawal RPC and clean up the genesis probe ([ced7084](https://github.com/33cn/plugin/commit/ced7084feb68556a619759c37bc12cbf419dda5e))
* **rgb-sidecar:** check a consignment against the receive it is hinted at, not just its status ([30f7c9a](https://github.com/33cn/plugin/commit/30f7c9a852e3029b89ec6e3014b3ac85331afbdb))
* **rgb-sidecar:** close seal reservation and confirmation lifecycle gaps ([9098aa3](https://github.com/33cn/plugin/commit/9098aa35e05fe84f7e82e284bcb06502c889506b))
* **rgb-sidecar:** fund RGB20 withdraw from bridge BTC UTXOs + local pre-broadcast anchor ([19b5a27](https://github.com/33cn/plugin/commit/19b5a27d5cdc5d6bfa03a886c87df3409a750b5c))
* **rgb-sidecar:** fund the RGB change seal when a withdrawal spends several seals ([1265eb6](https://github.com/33cn/plugin/commit/1265eb69f16e488afd80cdc59657c92da1799e4f))
* **rgb-sidecar:** harden seal lifecycle, auth and finalize validation ([da32c9e](https://github.com/33cn/plugin/commit/da32c9e2b1d89bac68c4365ffc7c41d215c3e7e7))
* **rgb-sidecar:** keep a failed btcd RPC from marking live seals spent ([7b780cd](https://github.com/33cn/plugin/commit/7b780cd600652aef0f6ef72cb6358c02f9162f85))
* **rgb-sidecar:** make withdrawal seal selection deterministic ([162fa36](https://github.com/33cn/plugin/commit/162fa36468087cecfb00fc775742fd2d06584685))
* **rgb-sidecar:** match a deposit against the delivered transition only ([07521c4](https://github.com/33cn/plugin/commit/07521c460f54649f3f7cc0a89a7f073ed902169a))
* **rgb-sidecar:** mine_blocks getnewaddress 空参 + basic_auth 补 "Basic " 前缀 ([b84eb0f](https://github.com/33cn/plugin/commit/b84eb0fccc4e92446e4eb137fa0f2f9738422873))
* **rgb-sidecar:** poison engine when stock rollback fails ([98d236b](https://github.com/33cn/plugin/commit/98d236b41130c970c77392fddaaa223fb554daca))
* **rgb-sidecar:** record withdrawal transition into stock so change seal is spendable ([d53c2c7](https://github.com/33cn/plugin/commit/d53c2c7bad8e92c15d4c6f812930b6d4a463b0f3))
* **rgb-sidecar:** refuse to start on a stock that cannot be read, and write it atomically ([25fa7f6](https://github.com/33cn/plugin/commit/25fa7f64eb006265c0e828368f94cbc9be004dfb))
* **rgb-sidecar:** resolve the consignment amount from the local anchor too ([5bee677](https://github.com/33cn/plugin/commit/5bee6774f1a8f3ed7fbbdb7b1c5da751e6787a0c))
* **rgb-sidecar:** roll back stock and ledger when finalize save fails ([2d6af4f](https://github.com/33cn/plugin/commit/2d6af4fd917eaa7d29f7a88287b29c569778a7cf))
* **rgb-sidecar:** sync seal lifecycle before selecting withdrawal inputs ([ed985cc](https://github.com/33cn/plugin/commit/ed985cc470f9d8d310186d7acd5c2d37d6c4f9f0))
* **rgb-sidecar:** test-sim HTTP 改 Content-Length 帧读取，修复 curl 挂起 ([938f4db](https://github.com/33cn/plugin/commit/938f4dbb4225bdb7f5279e99ad856873ff25324d))
* **rgb-sidecar:** TLS pin btcd cert, 0x pubkey, idempotent settle; restore consignment upload ([2cbaccd](https://github.com/33cn/plugin/commit/2cbaccd95063240fc7be1aacdecadb7da2a00043))
* **rgb-sidecar:** tolerate -5 per batch item and page newest-first for UTXOs ([e1f7293](https://github.com/33cn/plugin/commit/e1f7293d99005de3fb5677d556ca0e06ad96acae))
* **rgb-sidecar:** use tapret anchor for RGB20 withdrawals ([06d4547](https://github.com/33cn/plugin/commit/06d4547f9ab2d2e572f6c02d4643d547f738dcc0))
* **rgb-sidecar:** verify the finalized sweep form, not just the unsigned one ([8c41122](https://github.com/33cn/plugin/commit/8c411224c58bf30cfe0d1c9661fbb54f2f372ac6))
* **rgb20:** bind deposits to the per-user seal script end to end ([0cbeae2](https://github.com/33cn/plugin/commit/0cbeae21be9ffff821c85e263551923052f47a20))
* **rgb20:** check the deposit consignment's contract identity ([8fd2e29](https://github.com/33cn/plugin/commit/8fd2e290c2dc7eb6e8080c5f7a76400e1e2b1fd9))
* **rgb20:** keep a stale receive from NACKing, and ACK by the transport txid ([b3fb69a](https://github.com/33cn/plugin/commit/b3fb69a5e1bb9f04c93e727a492b0db982193ac5))
* **rgb20:** keep fetching the consignment after a receive is settled ([94e9c8c](https://github.com/33cn/plugin/commit/94e9c8cd4f41a60fc1bd0683cd28c8654c8878d5))
* **rgb20:** keep the plain BTC fee pool out of RGB change seals ([98a0a48](https://github.com/33cn/plugin/commit/98a0a48cf1be9cd892c9ce4f2581a6f14123b0e1))
* **rgb20:** refuse a deposit when the symbol has no contract id configured ([ff0f97a](https://github.com/33cn/plugin/commit/ff0f97a18c87087b71fcb75cb81a524bdca752a5))
* **rgb20:** take the asset precision from the contract and refuse to start on a mismatch ([1563e83](https://github.com/33cn/plugin/commit/1563e838dd36d91b4bb0cc0ac33824d788c27257))
* **rgb20:** use the sidecar's byte model as the withdrawal fee floor ([ab51405](https://github.com/33cn/plugin/commit/ab51405158707ff86611335d71223e282289ce2c))
* **rgbx-ci:** authenticate test-sim HTTP requests with sidecar bearer token ([afd1f1d](https://github.com/33cn/plugin/commit/afd1f1d4fb571982d7f28b30dcc2efe1dd8119e1))
* **rgbx-ci:** keep the para wallet inside the datadir volume, and add a cold backup/restore drill ([cb5ccc0](https://github.com/33cn/plugin/commit/cb5ccc05285aa437a73ba332c74a437f951875bb))
* **rgbx-ci:** RGB20 E2E 环境修复——apt 镜像/依赖缓存/protoc/libclang/rpcbind/mode=http + 裁冗余依赖 ([0dc2809](https://github.com/33cn/plugin/commit/0dc280935d97dac7352330753576841ddf26d253))
* **rgbx-ci:** scan binary chain logs in E6(b) guard check ([d66eecd](https://github.com/33cn/plugin/commit/d66eecdf9580ae50b66b1ce245d430c886a918ef))
* **rgbx-ci:** scan binary chain logs in E6(b) guard check ([bcadda0](https://github.com/33cn/plugin/commit/bcadda0ad5a5038fb15c079fe182b16e8d600780))
* **rgbx-ci:** 索引器换 esplora-backend，修复 aarch64 RGB 区块索引卡死 ([cc50f16](https://github.com/33cn/plugin/commit/cc50f163b23fbdea70f67346f543e4bb6230f50d))
* **rgbx:** accept an optional 0x prefix in cli hex inputs ([aa23a6f](https://github.com/33cn/plugin/commit/aa23a6f1acfa88071e9629963d4dffe25fc92228))
* **rgbx:** address bridge review blockers ([1de8c8a](https://github.com/33cn/plugin/commit/1de8c8a1caf2d9b693f1c937c75b338b29e02969))
* **rgbx:** address post-push review and signet harness issues ([3f4b5a1](https://github.com/33cn/plugin/commit/3f4b5a1e8fae2ada9b7300d2109b7c30d66f5f7e))
* **rgbx:** address remaining bridge review findings ([2932163](https://github.com/33cn/plugin/commit/2932163c6f2b29cfafb39a17471403b4983aaf14))
* **rgbx:** address remaining PR review findings ([6b524af](https://github.com/33cn/plugin/commit/6b524affb3a9a1270899417a1400a876c8871c0c))
* **rgbx:** align fee docs, transfer precision hints and CI log check ([7b5290b](https://github.com/33cn/plugin/commit/7b5290b1552070b16f7f66cc251692aaa15f7964))
* **rgbx:** align signet demo sidecar token and wait for anchor confirmation ([74c050f](https://github.com/33cn/plugin/commit/74c050f5c65fdc1caf7f3ef3db0ba9438b248c5c))
* **rgbx:** align transfer precision, withdraw fee checks and EVM write gates ([a4810af](https://github.com/33cn/plugin/commit/a4810af88537dab3ac7a0c4ab0280c044adbe674))
* **rgbx:** anchor new symbols to the highest active BTC generation ([7d4512a](https://github.com/33cn/plugin/commit/7d4512a89d08fd53a60384ff0fc7e20b3e1a8fd4))
* **rgbx:** authorize bridge submitters via on-chain guardian node group ([df6d04c](https://github.com/33cn/plugin/commit/df6d04ce71a83b5d65a9cccb077e725bbc52ba34))
* **rgbx:** bind RGB20 withdraw confirm signing to verified payouts ([4b0230d](https://github.com/33cn/plugin/commit/4b0230d1155863f3560ac7a89ee7f8a655279bde))
* **rgbx:** bind SPV proofs to coinbase depth and authorize RGB20 confirms ([39d1b18](https://github.com/33cn/plugin/commit/39d1b1827e5da056289cb0c2f6ae1e558dcba2ec))
* **rgbx:** check confirmed pending before action type mismatch ([60cf235](https://github.com/33cn/plugin/commit/60cf23550181ed9f1d6d913b12d8eb30df2500a6))
* **rgbx:** classify bridge config timelock on effective values ([351e260](https://github.com/33cn/plugin/commit/351e260b766c53213fceabdfcbeef7b7bb4db8a8))
* **rgbx:** dedup mint/transfer confirms in statedb instead of node-local db ([03dac72](https://github.com/33cn/plugin/commit/03dac72f07c5bf89509b0d56f977fd23abf5532d))
* **rgbx:** derive the confirm owner id from the canonical spending tx id ([bcaa824](https://github.com/33cn/plugin/commit/bcaa824909d199045ff9ea05ba57bde61ff7234c))
* **rgbx:** harden confirm action binding, commit config and deposit gate ([7cd0284](https://github.com/33cn/plugin/commit/7cd0284219af6e854e352a01d095270d6c018e02))
* **rgbx:** harden deposit proofs, height ranges and new-symbol onboarding ([efa7084](https://github.com/33cn/plugin/commit/efa70842d0d4f2de10513c5473ec41a6cdde477f))
* **rgbx:** harden multi-generation rotation guards and deposit attribution ([d3e0b40](https://github.com/33cn/plugin/commit/d3e0b4064c296e3d1b8cbb2eed2b60543ee081df))
* **rgbx:** include pending rotation applies in self-deposit guard ([7ce7a9a](https://github.com/33cn/plugin/commit/7ce7a9ab2c8f08d58e582500d95e1a7a64a0949b))
* **rgbx:** key deposit dedup on the parsed btc txid and reject non-canonical proof data ([47f104c](https://github.com/33cn/plugin/commit/47f104c3655cd403590e584ea2a17e215c22a3f9))
* **rgbx:** make consensus reads state-bound and harden RGB20 transports ([1b95e42](https://github.com/33cn/plugin/commit/1b95e42f75b61e9fa7625a6eba63daecaa3023ef))
* **rgbx:** parse CLI asset amounts exactly instead of truncating floats ([178d87f](https://github.com/33cn/plugin/commit/178d87f79136c889d89acc60dd8de886d11f6a69))
* **rgbx:** preserve activated bridge config updates ([186b50e](https://github.com/33cn/plugin/commit/186b50e503c02b6168bbf5420adb535128739220))
* **rgbx:** prevent double payout of a single withdrawal burn ([728bb8d](https://github.com/33cn/plugin/commit/728bb8d158174ab05168ac76fcb76a3e1b03bd71))
* **rgbx:** refresh RGB seal index before withdrawal fee input selection ([a624238](https://github.com/33cn/plugin/commit/a624238f3117ae2b231489f50ac47bb862f08a24))
* **rgbx:** reject asset symbols outside the canonical charset ([8d2acdf](https://github.com/33cn/plugin/commit/8d2acdf3de4538caaa1536e73d3abcf0b79bf227))
* **rgbx:** require change output only for positive transfer change ([0e632a6](https://github.com/33cn/plugin/commit/0e632a6357a457870c35642787fec52de5fb4941))
* **rgbx:** require the exact v1 deposit-request signature encoding ([8f726db](https://github.com/33cn/plugin/commit/8f726db01c07b741162d0f1e0bcb66cb2d07b120))
* **rgbx:** resolve transfer precision from chain and normalize legacy BTC records ([551753f](https://github.com/33cn/plugin/commit/551753fddef35a725f461c6f0a8d42d8c7e49bae))
* **rgbx:** revalidate collectible ownership when settling transfer confirms ([86547e8](https://github.com/33cn/plugin/commit/86547e855bd93c67cc210211dad86d6877363ec8))
* **rgbx:** rework consensus state layout and bridge verification ([3383449](https://github.com/33cn/plugin/commit/3383449cbc922246dd36622d0cc89367216f7839))
* **rgbx:** scope deposit registration gate to BTC deposits ([51fdcad](https://github.com/33cn/plugin/commit/51fdcad078f7fa6aa657b186cdbde10c0b3ca9c7))
* **rgbx:** share DKG anchor errors and use broadcast finance figures ([c455f2f](https://github.com/33cn/plugin/commit/c455f2fdae3041ae214519b7e6ad80eaf65c3143))
* **rgbx:** sign deposit requests with the parachain title ([41e4c80](https://github.com/33cn/plugin/commit/41e4c8007c9e294c5534492f0b3ae7992913f102))
* **rgbx:** skip disabled RGB20 validation and propagate mint errors ([c4e4119](https://github.com/33cn/plugin/commit/c4e4119d6b726d30b30d4c35922175d436e0b29b))
* **rgbx:** unify asset symbol spellings across reads and consensus paths ([ce1e72e](https://github.com/33cn/plugin/commit/ce1e72ec07098b7868abed3f8105916f134b9756))
* **rgbx:** use state generation for RGB20 confirm signing ([4490bad](https://github.com/33cn/plugin/commit/4490baddcd7f9bdaee661e3870b148d9c88ccf64))
* **rgbx:** validate commitAddress with the default chain33 address driver ([6a28a5a](https://github.com/33cn/plugin/commit/6a28a5a8a59410b9adb5c90ab540ed7635d299b1))
* **sidecar:** backfill finalized burn mappings and require burn hash ([25390c3](https://github.com/33cn/plugin/commit/25390c3029ae1330ee4d30cb72ab0fc50b2f8296))
* **sidecar:** harden stock restore backups and clean withdrawal request index ([2d08ae5](https://github.com/33cn/plugin/commit/2d08ae5f37d4df140b56a4fdfe3e22f7fdc6efd6))
* **sidecar:** keep legacy finalized migration non-fatal at startup ([b67f94b](https://github.com/33cn/plugin/commit/b67f94bef2323bf0580d07ca08061e4729bdaf6c))
* **sidecar:** keep terminal withdrawal guard across finalize and prune ([76cafc7](https://github.com/33cn/plugin/commit/76cafc7ba4e333197b40ce853f0dacb6a8544a41))
* **sidecar:** track bridge-controlled opened seals at settlement ([ea34d7b](https://github.com/33cn/plugin/commit/ea34d7b9973f423f4a60408c064b6532d8cf56ad))
* **tss:** drop the DKG root share once refresh material is persisted ([116690d](https://github.com/33cn/plugin/commit/116690d87ae927d96ac620733b5a6d4c6e5fba31))
* **tss:** give every signing attempt its own session name ([432023c](https://github.com/33cn/plugin/commit/432023c2d7de04b75afea6ed8da5cde11afb4117))
* **tss:** reject unknown sign notify types instead of blind signing ([8cefed8](https://github.com/33cn/plugin/commit/8cefed8b109e1c6c2069fec6bedb104367977287))


### Features

* **backup:** offline TSS export, freshness checks and gap closure ([81ef5cf](https://github.com/33cn/plugin/commit/81ef5cf2ea4cd8d1749e387c708c862c5efc58fd))
* **demo:** localize the console to Chinese for beginner testers ([a15fa4d](https://github.com/33cn/plugin/commit/a15fa4d2a0040cb693609266e67a45a8724fa525))
* **demo:** surface monitoring alerts and reconciliation in the console ([ef06b3e](https://github.com/33cn/plugin/commit/ef06b3e8aad47c2906356541a46dc9d653acb86c))
* **lightclient:** abandon a withdrawal on request, with per-signer proof ([475a11d](https://github.com/33cn/plugin/commit/475a11de58cef3ca46dfb134aee0e0a916a549fe))
* **lightclient:** add address-index deposit discovery ([f329d9e](https://github.com/33cn/plugin/commit/f329d9e06988ee4cb3a8b6e37e00cc516cd3e29c))
* **lightclient:** assert the relayer bootstrap start height against the on-chain anchor ([92bf669](https://github.com/33cn/plugin/commit/92bf6692dbcff7595725e21f5b43ba0917490d64))
* **lightclient:** audit event ledger and local loss-limit safeguards ([c7228d7](https://github.com/33cn/plugin/commit/c7228d74f52a1015e3d4b0301527cf00b095a6c8)), closes [#81](https://github.com/33cn/plugin/issues/81) [#76](https://github.com/33cn/plugin/issues/76)
* **lightclient:** carry the tss pubkey in the btc commitDKG and verify it on chain ([3b99786](https://github.com/33cn/plugin/commit/3b997861ee08212e7bf577cb657e266dc57e9371))
* **lightclient:** charge a configurable bridge-side fee on RGB20 withdrawals ([ca8a963](https://github.com/33cn/plugin/commit/ca8a9631b5434dcffbc806a7029f91ce61625b38))
* **lightclient:** dedup signed rgb20 deposits with a configurable TTL ([e8d3755](https://github.com/33cn/plugin/commit/e8d37555d20e3081df93803a686a97c8c20da359))
* **lightclient:** distribute the deposit watch set and sweep user deposits ([cd23f5d](https://github.com/33cn/plugin/commit/cd23f5df42ed01fa929db4d1c632c25d18b9ad1e))
* **lightclient:** drop the bridge's deposit-address HTTP endpoint ([37b49f7](https://github.com/33cn/plugin/commit/37b49f78ea86830bf229736c07b742a09013aa73))
* **lightclient:** estimate the sweep fee rate within a configured cap ([191c7e0](https://github.com/33cn/plugin/commit/191c7e05fa38fa3be1cbe25d2e9f9717d9664fa2))
* **lightclient:** expose the rgbx min btc confirmations as a readonly query ([32947f3](https://github.com/33cn/plugin/commit/32947f3096f34bc5907d64f233dce958b16b58ce))
* **lightclient:** make BTC withdrawals replaceable and replay signed txs ([d7daa68](https://github.com/33cn/plugin/commit/d7daa689aa68636432750cadb1d6a2765a32ef5f))
* **lightclient:** per-user p2wsh btc deposit addresses on the bridge side ([9c8f2bc](https://github.com/33cn/plugin/commit/9c8f2bce78aeb53aa99c8f0ff7e3d71957688dd0))
* **lightclient:** read withdrawal fee settings from the governance config ([9888a65](https://github.com/33cn/plugin/commit/9888a653ba229e89c17ad8c12f469d9a176c3f24))
* **lightclient:** replace a stuck BTC withdrawal at a higher fee ([edef5a0](https://github.com/33cn/plugin/commit/edef5a00ddc34a419491a9bae89b384263b7b04d))
* **lightclient:** RGB20 适配层 + 充值/提现接线 + signPsbt + TSS deposit 签名轮次 ([fb53065](https://github.com/33cn/plugin/commit/fb530656bff4d17db380c2c44f6bd50a543cb51e))
* **lightclient:** sign bridge transactions with CGGMP instead of GG18 ([e6dc587](https://github.com/33cn/plugin/commit/e6dc58738e509fcc92c2a6a05ef6ee010c566bd7))
* **lightclient:** spend p2wsh deposits from the tss psbt signer ([5276cd6](https://github.com/33cn/plugin/commit/5276cd689c033d68fa362db732e8f26a71e4130d))
* **lightclient:** split this chain's confirmation depth from Bitcoin's ([fdf505a](https://github.com/33cn/plugin/commit/fdf505a4d6c9f1b824f6f738574ebe269b8e97ed))
* **lightclient:** sync on-chain deposit bindings into the watch set ([880acf5](https://github.com/33cn/plugin/commit/880acf5f28ecdfc21d81ff3f166e1aa27254d7b1))
* **lightclient:** unlock a permanently failed withdrawal via the TSS group ([e917ee3](https://github.com/33cn/plugin/commit/e917ee366b64ee2c95eba05075b3001cf0dbf18f))
* **lightclient:** use the per-user RGB seal script for deposits ([49e8468](https://github.com/33cn/plugin/commit/49e84685032602b153e4482c926cb4242c52eedf))
* **monitoring:** add optional monitoring stack and three-way reconciliation ([fc14f07](https://github.com/33cn/plugin/commit/fc14f07e0b7cba6fa2edcc35fb33c766532af532))
* **reconcile:** export finance and governance views for Grafana ([e426b53](https://github.com/33cn/plugin/commit/e426b5365458de73cffbb46760b1dd3c94ac9a76))
* **rgb-gateway:** accept signed deposit requests and push them to the bridge ([ecf1ed0](https://github.com/33cn/plugin/commit/ecf1ed00cc6d2c4576b07216e8079e3f3aad9211))
* **rgb-gateway:** add a read-only token for the audit ledger ([7889e4d](https://github.com/33cn/plugin/commit/7889e4d189de249502f7b470820607441eff76ef))
* **rgb-gateway:** aggregate bridge runtime metrics as Prometheus text ([8732848](https://github.com/33cn/plugin/commit/8732848b71dda27f282864bfa1c8c56832b6d954))
* **rgb-gateway:** deposit status view, health endpoint and startup checks ([e8d59cb](https://github.com/33cn/plugin/commit/e8d59cb7e2dae6f24581aa600074d6077ed270c6))
* **rgb-gateway:** serve the RGB HTTP JSON-RPC transport ([169e2ad](https://github.com/33cn/plugin/commit/169e2adc97def86f51e1cd7ca90cf5330642e771))
* **rgb-sidecar:** add a configurable EVM claim resolver for BFA mints ([81bf165](https://github.com/33cn/plugin/commit/81bf1650a7adb4a0bc1057573cc398950b77ed51))
* **rgb-sidecar:** carry a per-input witness script in the withdrawal psbt ([8b58fda](https://github.com/33cn/plugin/commit/8b58fda868d72d74da0577f047aa03b9675b0dff))
* **rgb-sidecar:** describe BFA contracts from their own precision global ([43f80bd](https://github.com/33cn/plugin/commit/43f80bd08382925a9e1eefabbadbab48249ca3db))
* **rgb-sidecar:** issue and mint BFA assets and validate their mint claims ([9edfde8](https://github.com/33cn/plugin/commit/9edfde83b64bbf7607d4f6d5ba0bc5ac4ec2cadd))
* **rgb-sidecar:** let a deployment declare the contracts to adopt ([0033220](https://github.com/33cn/plugin/commit/00332203ef7dc47667dd1b0a532ae50a169c9faa))
* **rgb-sidecar:** let the test issuer run against a public bitcoin network ([ed6f479](https://github.com/33cn/plugin/commit/ed6f4798e695270a1a46c6c19bab3146b03c27c3))
* **rgb-sidecar:** register deposit scripts and build user-deposit sweeps ([47aac5f](https://github.com/33cn/plugin/commit/47aac5f12b094a900a63bcd7185ad0f4e9685913))
* **rgb-sidecar:** RGB 侧车 gRPC 服务 + 应用层（watch-only 单脚本钱包） ([8809ded](https://github.com/33cn/plugin/commit/8809dedd072e0a00556bd708bc8ddedbd03652f3))
* **rgb20:** bind deposits to a user-signed request and drop the bridge HTTP API ([14998c0](https://github.com/33cn/plugin/commit/14998c0ed8ca20d9c134609d2552ac143bf787db))
* **rgb20:** consolidate minted seals into one seal ([ba2d24f](https://github.com/33cn/plugin/commit/ba2d24f49c8a7d741decc712a814dd66fbf432c8))
* **rgb20:** deliver withdrawal consignments over the standard transport ([892c747](https://github.com/33cn/plugin/commit/892c747161a28af0e591409128c27b8910cab4c2))
* **rgb20:** deliver withdrawal consignments through a content-addressed store ([38b7a6b](https://github.com/33cn/plugin/commit/38b7a6bb491b3a0a6b8fd5e165e28bf0a80bbba6))
* **rgb20:** receive deposit consignments through the standard transport ([100010a](https://github.com/33cn/plugin/commit/100010af134e60d8fbce9f6bad7b83e107aa388f))
* **rgb20:** record withdrawal consignments on the gateway when the invoice has no transport ([5d0a6da](https://github.com/33cn/plugin/commit/5d0a6da8272c07d98a49fb1981da50d8f25abab4))
* **rgbx-cli:** add commands for governance, abandonment and fee bumps ([4719004](https://github.com/33cn/plugin/commit/47190044a25f9997b81102e2e0ee44d81ae2ff9b))
* **rgbx:** add a signet end-to-end bridge demo ([7764403](https://github.com/33cn/plugin/commit/77644036ff1239a87c30d9dd9b239e1f9c5134e8))
* **rgbx:** add global operationId derivation and ledger record types ([16bcbef](https://github.com/33cn/plugin/commit/16bcbefdb0269930f108808bad5e1d2249a9de8f))
* **rgbx:** add multi-generation threshold runtime support ([c8ef899](https://github.com/33cn/plugin/commit/c8ef899969a49b3a84a6d815eb7918f387fbf8b2))
* **rgbx:** add role-based tabs to the signet demo ([2b90ff6](https://github.com/33cn/plugin/commit/2b90ff6fbae4dc5400fcd3466efe4ac5d6cb574c))
* **rgbx:** add the frozen P2WSH deposit derivation and test vectors ([2cef1fb](https://github.com/33cn/plugin/commit/2cef1fbefd147e972f0ecc75f87b80e1224a6d4d))
* **rgbx:** add the Unlock action for withdrawals that can never settle ([fc3cb38](https://github.com/33cn/plugin/commit/fc3cb384bacc9b98c8082fe4ef96ecb660cb5ecf))
* **rgbx:** add withdrawal status and effective bridge config queries ([6ab7376](https://github.com/33cn/plugin/commit/6ab7376a36f60925f722abcb712b98edbddcbf8c))
* **rgbx:** bind a user's deposit address on chain ([62967e0](https://github.com/33cn/plugin/commit/62967e096978a837d931e191b851256b767fbc99))
* **rgbx:** bind deposits to the derived P2WSH script and drop the OP_RETURN commitment ([7c90d5b](https://github.com/33cn/plugin/commit/7c90d5b7a29d9ddf9f18c603c56b3c60f403beec))
* **rgbx:** bind RGB deposits to a per-user seal script ([fdbca82](https://github.com/33cn/plugin/commit/fdbca82b9224e06a9a5e93002de623d1c5c63006))
* **rgbx:** carry the cross-chain asset kind and precision on chain ([f4dab02](https://github.com/33cn/plugin/commit/f4dab02404aef4226eab128692ad6f9d088c4baa))
* **rgbx:** enforce an on-chain minimum btc confirmation count ([a1b4ff1](https://github.com/33cn/plugin/commit/a1b4ff118f8b157290c987b9cab5ed8ea221e59f))
* **rgbx:** expose bridged assets as EVM ERC20 wrappers ([8b5177f](https://github.com/33cn/plugin/commit/8b5177f294216659b863c7e88e59d10fd76d7ec6))
* **rgbx:** gate bridge submission on main-chain fork activation ([f9da4ef](https://github.com/33cn/plugin/commit/f9da4effc7b5188f2a49f892abdc178c2a0bdf2b))
* **rgbx:** gate withdrawals on an immutable proof-of-mint ledger ([a4c4d40](https://github.com/33cn/plugin/commit/a4c4d4026746d1779df7f6ccdf54dad90d28503a))
* **rgbx:** govern bridge limits and record abandon proposals on chain ([bfd705f](https://github.com/33cn/plugin/commit/bfd705f0d85dfddf66e85b2e4c4aef3c2226a826))
* **rgbx:** govern withdrawal fee settings and allow field-scoped updates ([cb143fa](https://github.com/33cn/plugin/commit/cb143fa60b8749b9fb4a068d8c9dc19319ff0ecf))
* **rgbx:** let the bridge choose the RGB20 withdrawal fee rate ([57ebfec](https://github.com/33cn/plugin/commit/57ebfec649362aaf503f0052c613043d698f45ec))
* **rgbx:** load the local invoice parser in the demo ([62fa2b9](https://github.com/33cn/plugin/commit/62fa2b92b181cd75944fa6ca5b58fda4f799ba5c))
* **rgbx:** query a withdrawal's final state and the lock address ([0ee98ec](https://github.com/33cn/plugin/commit/0ee98ec1ee44467726f347e51c3947a67b5909ca))
* **rgbx:** record user requests to raise a BTC withdrawal fee ([ec2634f](https://github.com/33cn/plugin/commit/ec2634ffbc5496f0c03cbf4d40cee1d0fe9569e7))
* **rgbx:** require deeper BTC confirmations for large deposits ([d0f1da6](https://github.com/33cn/plugin/commit/d0f1da64fd3f8f7bb31a115ed243c115ffccbfa3))
* **rgbx:** RGB20 合约支持（threshold_sig 验签 / pubkey / DKG 按 symbol） ([7e237b2](https://github.com/33cn/plugin/commit/7e237b2cd5da451fd2270595f4ecf0ceb28b7044))
* **rgbx:** support height-activated threshold generations ([7397de5](https://github.com/33cn/plugin/commit/7397de547726cbd07159c30f723cc5e21e0d430b))
* **rgbx:** verify the demo invoice against the per-user seal script ([b977fc3](https://github.com/33cn/plugin/commit/b977fc3cd71b2bc6aa7b6e50e0ffa8a2848c6990))
* **rgbx:** version the BTC deposit script scheme ([660a952](https://github.com/33cn/plugin/commit/660a952fc5f027e100b0b853d38120a972519b7a))
* **sidecar:** add a validator-only mode ([c261d22](https://github.com/33cn/plugin/commit/c261d222531fd688f09246c5de430dc3309c0972))
* **signet:** wire optional monitoring and reconciliation into the harness ([d8965eb](https://github.com/33cn/plugin/commit/d8965ebc50369cf82d3626f1be948f58e3331ac3))


### Performance Improvements

* **lightclient:** batch addrindex deposit queries for large registries ([f2c7dc0](https://github.com/33cn/plugin/commit/f2c7dc08f243eeaa036452003428b38b3d3db331))
* **lightclient:** cache block tx hashes for deposit proofs ([3aa9b62](https://github.com/33cn/plugin/commit/3aa9b62dbbe7251fd84282dc641eb84b6526d343))
* **lightclient:** issue a deposit address in one bolt commit ([0c91796](https://github.com/33cn/plugin/commit/0c91796e7a7492b56ac3979aab26682f23696c26))
* **lightclient:** submit 64 btc headers per batch to shorten the mainnet catch-up ([c38e1d3](https://github.com/33cn/plugin/commit/c38e1d3c8ce0ca2f997f57b5abe094160461c453))
* **rgb-sidecar:** batch the RPCs that discover deposit UTXOs ([c725288](https://github.com/33cn/plugin/commit/c725288ab60e08a7c396698f4391a096eddaa8d3))
* **rgb-sidecar:** move the withdrawal build archive out of the hot ledger ([83fd4dd](https://github.com/33cn/plugin/commit/83fd4ddf0cdc4ee8453559c382a4a2ce468319fe))
* **rgb-sidecar:** persist deposit registrations per user ([d5cc04e](https://github.com/33cn/plugin/commit/d5cc04ecc3afd73aad5a6798636ec461a29d2b34))
* **rgb-sidecar:** skip dust-sized deposit UTXOs when sweeping ([714ada6](https://github.com/33cn/plugin/commit/714ada6f74f1618f5fce5c86d44d4c9aa302085e))


### Reverts

* **sidecar:** drop withdrawal request cleanup chain ([f63a146](https://github.com/33cn/plugin/commit/f63a1467fa5f2cd69109e2da43a7917fa6895505))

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
