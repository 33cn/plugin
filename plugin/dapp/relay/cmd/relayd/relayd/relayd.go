// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package relayd

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	log "github.com/33cn/chain33/common/log/log15"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/relay/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// Relayd define
type Relayd struct {
	config            *Config
	db                *relaydDB
	latestBlockHash   *chainhash.Hash
	latestBtcHeight   uint64
	knownBtcHeight    uint64
	firstHeaderHeight uint64
	btcClient         BtcClient
	client33          *Client33
	ctx               context.Context
	cancel            context.CancelFunc
	signer            chain33tx.Account
	privateKey        crypto.PrivKey
	publicKey         crypto.PubKey
	isPersisting      int32
	isSnycing         int32
	isResetBtcHeight  bool
}

// NewRelayd create relayd instance
func NewRelayd(config *Config) *Relayd {
	ctx, cancel := context.WithCancel(context.Background())
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	db := newRelayDB("relayd", dir, 256)

	var firstHeight int
	var isResetBtcHeight bool
	data, err := db.Get(firstHeaderKey[:])
	if err != nil || data == nil {
		firstHeight = int(config.FirstBtcHeight)
		isResetBtcHeight = true
		db.Set(firstHeaderKey, []byte(fmt.Sprintf("%d", firstHeight)))
	}

	firstHeight, err = strconv.Atoi(string(data))
	if err != nil {
		log.Warn("NewRelayd", "atoi firstHeight error: ", err)
	}
	if firstHeight != int(config.FirstBtcHeight) {
		firstHeight = int(config.FirstBtcHeight)
		isResetBtcHeight = true
	}

	currentHeight, err := db.Get(currentBtcBlockheightKey[:])
	if err != nil {
		log.Warn("NewRelayd", "db get error: ", err.Error())
	}
	height, err := strconv.Atoi(string(currentHeight))
	if err != nil {
		log.Warn("NewRelayd", "atoi height error: ", err.Error())
	}

	if height < firstHeight || isResetBtcHeight {
		height = firstHeight
	}

	log.Info("NewRelayd", "current btc hegiht: ", height)

	client33 := NewClient33(&config.Chain33)
	var btc BtcClient
	if config.BtcdOrWeb == 0 {
		btc, err = newBtcd(config.Btcd.BitConnConfig(), config.Btcd.ReconnectAttempts)
	} else {
		btc, err = newBtcWeb()
	}
	if err != nil {
		panic(err)
	}

	signer, err := chain33tx.NewAccount(config.Auth.SignType, config.Auth.Address)
	if err != nil {
		panic(err)
	}
	// The historical DB slot has no type tag and can only contain secp256k1.
	var pk []byte
	if config.Auth.PrivateKey == "" {
		if config.Auth.SignType == leansphincs.Name {
			panic("relayd: PQ needs its own configured key; cannot reuse legacy DB")
		}
		pk, err = db.Get(privateKey[:])
	} else {
		pk, err = common.FromHex(config.Auth.PrivateKey)
	}
	if err != nil {
		panic(err)
	}
	priKey, err := signer.LoadKey(pk)
	if err != nil {
		panic(err)
	}
	if config.Auth.SignType != leansphincs.Name && config.Auth.PrivateKey != "" {
		if err = db.Set(privateKey[:], pk); err != nil {
			panic(err)
		}
	}
	pubkey := priKey.PubKey()
	return &Relayd{
		config:            config,
		db:                db,
		ctx:               ctx,
		cancel:            cancel,
		client33:          client33,
		knownBtcHeight:    uint64(height),
		firstHeaderHeight: uint64(firstHeight),
		btcClient:         btc,
		signer:            signer,
		privateKey:        priKey,
		publicKey:         pubkey,
		isPersisting:      0,
		isSnycing:         0,
		isResetBtcHeight:  isResetBtcHeight,
	}
}

// Close relayd close
func (r *Relayd) Close() {
	r.client33.Close()
	r.cancel()
}

// Start relayd start up
func (r *Relayd) Start() {
	r.btcClient.Start()
	r.client33.Start(r.ctx)
	r.tick(r.ctx)
}

func (r *Relayd) tick(ctx context.Context) {
	tickDealTx := time.Tick(time.Second * time.Duration(r.config.Tick33))
	tickBtcd := time.Tick(time.Second * time.Duration(r.config.TickBTC))
	ping := time.Tick(time.Second * 2 * time.Duration(r.config.TickBTC))

out:
	for {
		select {
		case <-ctx.Done():
			break out

		case <-tickDealTx:
			log.Info("deal transaction order")
			r.dealOrder()

		case <-tickBtcd:
			// btc ticket
			log.Info("snyc btc information")
			hash, height, err := r.btcClient.GetLatestBlock()
			if err != nil {
				log.Error("tick GetBestBlock", "error ", err)
			} else {
				r.latestBlockHash = hash
				atomic.StoreUint64(&r.latestBtcHeight, height)
			}
			log.Info("tick", "latestBtcHeight: ", height, "knownBtcHeight: ", atomic.LoadUint64(&r.knownBtcHeight))

			if atomic.LoadInt32(&r.isPersisting) == 0 {
				go r.persistBlockHeaders()
			}

			if atomic.LoadInt32(&r.isSnycing) == 0 {
				go r.syncBlockHeaders()
			}

		case <-ping:
			r.btcClient.Ping()
		}
	}
}

func (r *Relayd) persistBlockHeaders() {
	atomic.StoreInt32(&r.isPersisting, 1)
	defer atomic.StoreInt32(&r.isPersisting, 0)
out:
	for i := atomic.LoadUint64(&r.knownBtcHeight); i <= atomic.LoadUint64(&r.latestBtcHeight); i++ {
		header, err := r.btcClient.GetBlockHeader(i)
		if err != nil {
			log.Error("syncBlockHeaders", "GetBlockHeader error", err)
			break out
		}
		data := types.Encode(header)
		r.db.Set(makeHeightKey(i), data)
		r.db.Set(currentBtcBlockheightKey, []byte(fmt.Sprintf("%d", i)))
		atomic.StoreUint64(&r.knownBtcHeight, i)
		if i%10 == 0 || (atomic.LoadUint64(&r.latestBtcHeight)-i) < 10 {
			log.Info("persistBlockHeaders", "current knownBtcHeight: ", i, "current latestBtcHeight: ", atomic.LoadUint64(&r.latestBtcHeight))
		}
	}
}

func (r *Relayd) queryChain33WithBtcHeight() (*ty.ReplayRelayQryBTCHeadHeight, error) {
	payLoad := types.Encode(&ty.ReqRelayQryBTCHeadHeight{})
	query := types.ChainExecutor{
		Driver:   ty.RelayX,
		FuncName: "GetBTCHeaderCurHeight",
		Param:    payLoad,
	}
	ret, err := r.client33.QueryChain(r.ctx, &query)
	if err != nil {
		return nil, err
	}
	if !ret.GetIsOk() {
		return nil, fmt.Errorf("GetBTCHeaderCurHeight rejected: %s", ret.GetMsg())
	}
	var result ty.ReplayRelayQryBTCHeadHeight
	if err := types.Decode(ret.Msg, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (r *Relayd) syncBlockHeaders() {
	atomic.StoreInt32(&r.isSnycing, 1)
	defer atomic.StoreInt32(&r.isSnycing, 0)

	knownBtcHeight := atomic.LoadUint64(&r.knownBtcHeight)
	if knownBtcHeight > r.firstHeaderHeight {
		ret, err := r.queryChain33WithBtcHeight()
		if err != nil {
			log.Error("syncBlockHeaders", "queryChain33WithBtcHeight error: ", err)
			return
		}

		log.Info("syncBlockHeaders", "queryChain33WithBtcHeight result: ", ret)
		var initIterHeight uint64
		if r.firstHeaderHeight != uint64(ret.BaseHeight) && !r.isResetBtcHeight {
			r.isResetBtcHeight = true
		}

		var total uint64
		if r.isResetBtcHeight {
			initIterHeight = r.firstHeaderHeight
			total = knownBtcHeight - initIterHeight
		} else {
			initIterHeight = uint64(ret.CurHeight) + 1
			if initIterHeight >= knownBtcHeight {
				return
			}
			total = knownBtcHeight - initIterHeight + 1
		}

		totalConfig := r.config.SyncSetupCount * r.config.SyncSetup
		if total > totalConfig {
			total = totalConfig
		}

		stage := total / r.config.SyncSetup
		little := total % r.config.SyncSetup
		var i uint64
	out:
		for i = 0; i <= stage; i++ {
			var add uint64
			if i == stage {
				if little <= 0 {
					break out
				}
				add = little
			} else {
				add = r.config.SyncSetup
			}
			headers := make([]*ty.BtcHeader, 0, add)
			breakHeight := add + initIterHeight
			for j := initIterHeight; j < breakHeight; j++ {
				// TODO betach request headers
				header, err := r.db.BlockHeader(j)
				if err != nil {
					log.Error("syncBlockHeaders", "GetBlockHeader error", err)
					break out
				}

				header.IsReset = r.isResetBtcHeight && len(headers) == 0
				headers = append(headers, header)
			}
			initIterHeight = breakHeight
			log.Info("syncBlockHeaders", "len: ", len(headers))
			btcHeaders := &ty.BtcHeaders{BtcHeader: headers}
			relayHeaders := &ty.RelayAction_BtcHeaders{BtcHeaders: btcHeaders}
			action := &ty.RelayAction{
				Value: relayHeaders,
				Ty:    ty.RelayActionRcvBTCHeaders,
			}
			tx, err := r.transaction(types.Encode(action))
			if err != nil {
				log.Error("syncBlockHeaders signing", "err", err)
				return
			}
			ret, err := r.client33.SendTransaction(r.ctx, tx)
			if err != nil {
				log.Error("syncBlockHeaders", "SendTransaction error", err)
				break out
			}
			if !ret.GetIsOk() {
				log.Error("relayd submit rejected", "msg", string(ret.GetMsg()))
				return
			}
			r.isResetBtcHeight = false
		}
	}
}

func (r *Relayd) transaction(payload []byte) (*types.Transaction, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	c := r.client33.Chain33Client
	fork := types.ForkQuantumSunset
	pq := types.ExtractCryptoID(r.signer.SignID) == leansphincs.ID
	if pq {
		fork = types.ForkQuantumV1
	}
	f, err := c.GetFork(ctx, &types.ReqKey{Key: []byte(fork)})
	if err != nil {
		return nil, err
	}
	h, err := c.GetLastHeader(ctx, &types.ReqNil{})
	if err != nil {
		return nil, err
	}
	if f == nil || h == nil {
		return nil, fmt.Errorf("relayd: missing fork or height")
	}
	active := f.Data >= 0 && f.Data != types.MaxHeight && h.Height >= f.Data
	if pq && !active {
		return nil, fmt.Errorf("relayd: waiting for %s", fork)
	}
	if !pq && active {
		return nil, types.ErrQuantumSunset
	}
	fees, err := chain33tx.GRPCFees(ctx, c)
	if err != nil {
		return nil, err
	}
	if cfg := r.config.Chain33Cfg; cfg != nil && cfg.GetChainID() != fees.ChainID {
		return nil, types.ErrTxChainID
	}
	tx := &types.Transaction{Execer: []byte(ty.RelayX), Payload: payload, Nonce: rand.Int63(), To: address.ExecAddress(ty.RelayX), ChainID: fees.ChainID}
	if err = fees.Sign(tx, r.signer, r.privateKey); err != nil {
		return nil, err
	}
	return tx, nil
}

func (r *Relayd) dealOrder() {
	result, err := r.requestRelayOrders(ty.RelayOrderStatus_confirming)
	if err != nil {
		log.Error("dealOrder", "requestRelayOrders error: ", err)
	}

	for _, value := range result.GetOrders() {
		// TODO save db ???
		tx, err := r.btcClient.GetTransaction(value.XTxHash)
		if err != nil {
			log.Error("dealOrder", "dealOrder GetTransaction error: ", err)
			continue
		}
		spv, err := r.btcClient.GetSPV(tx.BlockHeight, tx.Hash)
		if err != nil {
			log.Error("dealOrder", "GetSPV error: ", err)
			continue
		}
		verify := &ty.RelayVerify{
			OrderId: value.Id,
			Tx:      tx,
			Spv:     spv,
		}
		rr := &ty.RelayAction_Verify{
			Verify: verify,
		}
		action := &ty.RelayAction{
			Value: rr,
			Ty:    ty.RelayActionVerifyTx,
		}
		t, err := r.transaction(types.Encode(action))
		if err != nil {
			log.Error("dealOrder signing", "err", err)
			return
		}
		ret, err := r.client33.SendTransaction(r.ctx, t)
		if err != nil {
			log.Error("syncBlockHeaders", "SendTransaction error", err)
			break
		}
		if !ret.GetIsOk() {
			log.Error("dealOrder rejected", "msg", string(ret.GetMsg()))
			return
		}
	}
}

func (r *Relayd) requestRelayOrders(status ty.RelayOrderStatus) (*ty.QueryRelayOrderResult, error) {
	payLoad := types.Encode(&ty.ReqRelayAddrCoins{
		Status: status,
	})
	query := types.ChainExecutor{
		Driver:   ty.RelayX,
		FuncName: "GetRelayOrderByStatus",
		Param:    payLoad,
	}
	ret, err := r.client33.QueryChain(r.ctx, &query)
	if err != nil {
		return nil, err
	}
	if !ret.GetIsOk() {
		log.Info("requestRelayOrders", "error")
	}
	var result ty.QueryRelayOrderResult
	if err := types.Decode(ret.Msg, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// triggerOrderStatus Trigger order status for BlockChain
func (r *Relayd) triggerOrderStatus() {
	panic("unimplemented")
}

func (r *Relayd) isExist(id string) {
	panic("unimplemented")
}
