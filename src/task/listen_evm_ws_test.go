package task

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Banezzz/ezpay/config"
	"github.com/Banezzz/ezpay/internal/testutil"
	"github.com/Banezzz/ezpay/model/data"
	"github.com/Banezzz/ezpay/model/mdb"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/gorilla/websocket"
	"github.com/spf13/viper"
)

type jsonRPCReq struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params"`
}

type filterLogsParam struct {
	FromBlock string        `json:"fromBlock"`
	ToBlock   string        `json:"toBlock"`
	Address   interface{}   `json:"address"`
	Topics    []interface{} `json:"topics"`
}

type recordedFilterCall struct {
	fromBlock      uint64
	toBlock        uint64
	recipientCount int
}

type fakeEvmRPC struct {
	mu          sync.Mutex
	latestBlock uint64
	maxSpan     uint64
	failAlways  bool
	logs        []types.Log
	filterCalls []recordedFilterCall
	subTopics   [][]interface{}
	headerHashN atomic.Int64
}

func (f *fakeEvmRPC) headerForBlock(num uint64) *types.Header {
	return &types.Header{
		ParentHash:  common.BigToHash(new(big.Int).SetUint64(num)),
		UncleHash:   types.EmptyUncleHash,
		Root:        types.EmptyRootHash,
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(num),
		GasLimit:    30_000_000,
		GasUsed:     0,
		Time:        1_700_000_000 + num*3,
		Extra:       []byte{},
	}
}

func parseHexUint64(raw string, latest uint64) uint64 {
	s := strings.TrimSpace(strings.Trim(raw, `"`))
	if s == "" || s == "latest" {
		return latest
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	v, _ := strconv.ParseUint(s, 16, 64)
	return v
}

func countTopicEntries(topics []interface{}, idx int) int {
	if idx >= len(topics) || topics[idx] == nil {
		return 0
	}
	switch v := topics[idx].(type) {
	case []interface{}:
		return len(v)
	case string:
		if v == "" {
			return 0
		}
		return 1
	default:
		return 0
	}
}

func (f *fakeEvmRPC) handleRPC(req jsonRPCReq) map[string]interface{} {
	f.mu.Lock()
	latest := f.latestBlock
	maxSpan := f.maxSpan
	failAlways := f.failAlways
	allLogs := append([]types.Log(nil), f.logs...)
	f.mu.Unlock()

	switch req.Method {
	case "eth_getBlockByNumber":
		num := latest
		if len(req.Params) > 0 {
			num = parseHexUint64(string(req.Params[0]), latest)
		}
		return map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  f.headerForBlock(num),
		}

	case "eth_getBlockByHash":
		f.headerHashN.Add(1)
		var hashHex string
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &hashHex)
		}
		target := common.HexToHash(hashHex)
		// Match against headers around logs or recent blocks.
		for _, lg := range allLogs {
			hdr := f.headerForBlock(lg.BlockNumber)
			if hdr.Hash() == target {
				return map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  hdr,
				}
			}
		}
		return map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  nil,
		}

	case "eth_getLogs":
		var fp filterLogsParam
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &fp)
		}
		from := parseHexUint64(fp.FromBlock, latest)
		to := parseHexUint64(fp.ToBlock, latest)
		recipCount := countTopicEntries(fp.Topics, 2)

		f.mu.Lock()
		f.filterCalls = append(f.filterCalls, recordedFilterCall{
			fromBlock:      from,
			toBlock:        to,
			recipientCount: recipCount,
		})
		f.mu.Unlock()

		span := to - from + 1
		if failAlways || (maxSpan > 0 && span > maxSpan) {
			return map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error": map[string]interface{}{
					"code":    -32005,
					"message": fmt.Sprintf("limit exceeded: ranges over %d blocks are not supported on free plan", maxSpan),
				},
			}
		}

		// Filter logs by [from, to] and topics[2] if present.
		allowedTopic2 := map[string]struct{}{}
		if len(fp.Topics) >= 3 && fp.Topics[2] != nil {
			if arr, ok := fp.Topics[2].([]interface{}); ok {
				for _, item := range arr {
					if s, ok := item.(string); ok {
						allowedTopic2[strings.ToLower(s)] = struct{}{}
					}
				}
			} else if s, ok := fp.Topics[2].(string); ok && s != "" {
				allowedTopic2[strings.ToLower(s)] = struct{}{}
			}
		}

		out := make([]types.Log, 0)
		for _, lg := range allLogs {
			if lg.BlockNumber < from || lg.BlockNumber > to {
				continue
			}
			if len(allowedTopic2) > 0 {
				if len(lg.Topics) < 3 {
					continue
				}
				if _, ok := allowedTopic2[strings.ToLower(lg.Topics[2].Hex())]; !ok {
					continue
				}
			}
			out = append(out, lg)
		}
		return map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  out,
		}
	}

	return map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"error": map[string]interface{}{
			"code":    -32601,
			"message": "method not found: " + req.Method,
		},
	}
}

func (f *fakeEvmRPC) newHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.handleRPC(req))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func makeTransferLog(fake *fakeEvmRPC, contract common.Address, to common.Address, blockNum uint64, logIdx uint) types.Log {
	hdr := fake.headerForBlock(blockNum)
	return types.Log{
		Address: contract,
		Topics: []common.Hash{
			transferEventHash,
			common.BytesToHash(common.HexToAddress("0x1111111111111111111111111111111111111111").Bytes()),
			common.BytesToHash(to.Bytes()),
		},
		Data:        common.LeftPadBytes(big.NewInt(1_000_000).Bytes(), 32),
		BlockNumber: blockNum,
		TxHash:      common.BigToHash(big.NewInt(int64(blockNum*100 + uint64(logIdx)))),
		BlockHash:   hdr.Hash(),
		Index:       logIdx,
	}
}

func TestBackfillRecentEVMLogs_AdaptiveChunkHalvingAndEnvConfig(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	viper.Set("evm_confirmations", 2)

	if got := config.GetEVMBackfillChunkSize(); got != 50 {
		t.Fatalf("default GetEVMBackfillChunkSize() = %d, want 50", got)
	}

	contract := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")
	wallet := common.HexToAddress("0x2222222222222222222222222222222222222222")

	// Seed watermark at 940 so backfill covers 941..1000 (60 blocks), starting at
	// default chunk size 50 while RPC enforces a 15-block cap (50 -> 25 -> 12).
	data.SetChainLastScannedBlock(mdb.NetworkBsc, 940)

	fake := &fakeEvmRPC{
		latestBlock: 1001, // confirmed tip = 1001 + 1 - 2 = 1000
		maxSpan:     15,
	}
	fake.logs = []types.Log{makeTransferLog(fake, contract, wallet, 975, 0)}

	srv := fake.newHTTPServer(t)
	client, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatalf("ethclient.Dial: %v", err)
	}
	defer client.Close()

	query := evmTransferQuery([]common.Address{contract}, []common.Hash{common.BytesToHash(wallet.Bytes())})
	var delivered []uint64
	ok := backfillRecentEVMLogs(context.Background(), client, mdb.NetworkBsc, "[TEST-BSC]", query, func(_ *ethclient.Client, vLog types.Log, blockTsMs int64) {
		if blockTsMs <= 0 {
			t.Errorf("invalid blockTsMs = %d", blockTsMs)
		}
		delivered = append(delivered, vLog.BlockNumber)
	})
	if !ok {
		t.Fatalf("backfillRecentEVMLogs() = false, want true after adaptive halving")
	}
	if len(delivered) != 1 || delivered[0] != 975 {
		t.Fatalf("delivered blocks = %v, want [975]", delivered)
	}

	watermark, has := data.GetChainLastScannedBlock(mdb.NetworkBsc)
	if !has || watermark != 1000 {
		t.Fatalf("watermark = (%d, %v), want (1000, true)", watermark, has)
	}

	fake.mu.Lock()
	calls := append([]recordedFilterCall(nil), fake.filterCalls...)
	fake.mu.Unlock()
	if len(calls) < 3 {
		t.Fatalf("expected adaptive retry calls, got %#v", calls)
	}
	// First attempt must use default chunk size 50 (941..990), then halve to 25 (941..965), then 12 (941..952).
	if gotSpan := calls[0].toBlock - calls[0].fromBlock + 1; gotSpan != 50 {
		t.Fatalf("first chunk span = %d, want 50", gotSpan)
	}
	if gotSpan := calls[1].toBlock - calls[1].fromBlock + 1; gotSpan != 25 {
		t.Fatalf("second chunk span = %d, want 25", gotSpan)
	}
	if gotSpan := calls[2].toBlock - calls[2].fromBlock + 1; gotSpan != 12 {
		t.Fatalf("third chunk span = %d, want 12", gotSpan)
	}

	// Verify env override clamps minimum to 5 and fails cleanly when RPC still rejects min chunk.
	t.Setenv("EZPAY_EVM_BACKFILL_CHUNK_SIZE", "3")
	if got := config.GetEVMBackfillChunkSize(); got != 5 {
		t.Fatalf("clamped GetEVMBackfillChunkSize() = %d, want 5", got)
	}
	fake.mu.Lock()
	fake.latestBlock = 1020
	fake.failAlways = true
	fake.mu.Unlock()

	if backfillRecentEVMLogs(context.Background(), client, mdb.NetworkBsc, "[TEST-BSC]", query, func(*ethclient.Client, types.Log, int64) {}) {
		t.Fatalf("expected backfillRecentEVMLogs() = false when RPC fails even at min chunk size")
	}
}

func TestBackfillRecentEVMLogs_WatermarkPersistenceAndMaxLookbackCap(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	viper.Set("evm_confirmations", 12)
	t.Setenv("EZPAY_EVM_BACKFILL_CHUNK_SIZE", "200")

	contract := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")
	wallet := common.HexToAddress("0x3333333333333333333333333333333333333333")
	query := evmTransferQuery([]common.Address{contract}, []common.Hash{common.BytesToHash(wallet.Bytes())})

	// 1. Cold start at latest=2011 -> confirmed tip=2000 -> scans [800, 2000] (1200 lookback cap).
	fake := &fakeEvmRPC{latestBlock: 2011}
	srv := fake.newHTTPServer(t)
	client, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatalf("ethclient.Dial: %v", err)
	}
	defer client.Close()

	if !backfillRecentEVMLogs(context.Background(), client, mdb.NetworkBsc, "[TEST-BSC]", query, func(*ethclient.Client, types.Log, int64) {}) {
		t.Fatalf("initial backfill failed")
	}
	if got := fake.filterCalls[0].fromBlock; got != 800 {
		t.Fatalf("cold-start fromBlock = %d, want 800", got)
	}

	// 2. Simulate process restart by wiping in-memory cache; RuntimeDB retains watermark=2000.
	// Advance chain by 6 blocks (latest=2017 -> toBlock=2006) -> must scan ONLY [2001, 2006].
	data.ClearChainCursorMemoryCacheForTest()
	fake.mu.Lock()
	fake.filterCalls = nil
	fake.latestBlock = 2017
	fake.mu.Unlock()

	if !backfillRecentEVMLogs(context.Background(), client, mdb.NetworkBsc, "[TEST-BSC]", query, func(*ethclient.Client, types.Log, int64) {}) {
		t.Fatalf("reconnect backfill failed")
	}
	fake.mu.Lock()
	reconnectCalls := append([]recordedFilterCall(nil), fake.filterCalls...)
	fake.mu.Unlock()
	if len(reconnectCalls) != 1 || reconnectCalls[0].fromBlock != 2001 || reconnectCalls[0].toBlock != 2006 {
		t.Fatalf("reconnect calls = %#v, want single [2001, 2006]", reconnectCalls)
	}

	// 3. Advance chain far ahead (latest=5011 -> toBlock=5000, >1200 past 2006) -> capped to 3800..5000.
	fake.mu.Lock()
	fake.filterCalls = nil
	fake.latestBlock = 5011
	fake.mu.Unlock()

	if !backfillRecentEVMLogs(context.Background(), client, mdb.NetworkBsc, "[TEST-BSC]", query, func(*ethclient.Client, types.Log, int64) {}) {
		t.Fatalf("capped lookback backfill failed")
	}
	if got := fake.filterCalls[0].fromBlock; got != 3800 {
		t.Fatalf("capped lookback fromBlock = %d, want 3800", got)
	}
}

func TestEvmWsListener_BatchesRecipientTopicsAndFiltersSubscriptionInMemory(t *testing.T) {
	cleanup := testutil.SetupTestDatabases(t)
	defer cleanup()
	viper.Set("evm_confirmations", 1)

	contract := common.HexToAddress("0x55d398326f99059fF775485246999027B3197955")
	wallets := make([]mdb.WalletAddress, 0, 70)
	for i := 1; i <= 70; i++ {
		addr := common.BigToAddress(big.NewInt(int64(0x1000 + i)))
		wallets = append(wallets, mdb.WalletAddress{Address: addr.Hex()})
	}
	watchedAddr := common.HexToAddress(wallets[64].Address)
	unwatchedAddr := common.HexToAddress("0x9999999999999999999999999999999999999999")

	recipientTopics := evmRecipientTopicHashes(wallets)
	if len(recipientTopics) != 70 {
		t.Fatalf("recipientTopics len = %d, want 70", len(recipientTopics))
	}
	query := evmTransferQuery([]common.Address{contract}, recipientTopics)

	// Seed watermark at 995 so backfill scans one block range [996, 1000].
	data.SetChainLastScannedBlock(mdb.NetworkBsc, 995)
	fake := &fakeEvmRPC{latestBlock: 1000}

	liveUnwatched := makeTransferLog(fake, contract, unwatchedAddr, 1000, 0)
	liveWatched := makeTransferLog(fake, contract, watchedAddr, 1000, 1)
	fake.logs = []types.Log{liveUnwatched, liveWatched}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var subFilterTopicsLen atomic.Int64
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var writeMu sync.Mutex
		writeJSON := func(v interface{}) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			return conn.WriteJSON(v)
		}

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req jsonRPCReq
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			if req.Method == "eth_subscribe" {
				var subFilter filterLogsParam
				if len(req.Params) >= 2 {
					_ = json.Unmarshal(req.Params[1], &subFilter)
				}
				subFilterTopicsLen.Store(int64(len(subFilter.Topics)))
				// Reject if topics[2] was sent with >32 entries (simulating public WSS RPC).
				if countTopicEntries(subFilter.Topics, 2) > 32 {
					_ = writeJSON(map[string]interface{}{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"error":   map[string]interface{}{"code": -32005, "message": "exceed maximum topic count"},
					})
					continue
				}
				_ = writeJSON(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  "0xsub1",
				})
				// Push an unwatched transfer followed by a watched transfer over the live subscription.
				go func() {
					time.Sleep(20 * time.Millisecond)
					for _, lg := range []types.Log{liveUnwatched, liveWatched} {
						_ = writeJSON(map[string]interface{}{
							"jsonrpc": "2.0",
							"method":  "eth_subscription",
							"params": map[string]interface{}{
								"subscription": "0xsub1",
								"result":       lg,
							},
						})
					}
				}()
				continue
			}
			if req.Method == "eth_unsubscribe" {
				_ = writeJSON(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  true,
				})
				continue
			}
			_ = writeJSON(fake.handleRPC(req))
		}
	}))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	node := &mdb.RpcNode{Network: mdb.NetworkBsc, Url: wsURL, Type: mdb.RpcNodeTypeWs, Enabled: true}
	node.ID = 1

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		mu           sync.Mutex
		received     []common.Address
		doneCh       = make(chan struct{})
		listenerDone = make(chan struct{})
	)

	go func() {
		defer close(listenerDone)
		runEvmWsLogListener(ctx, mdb.NetworkBsc, "[TEST-BSC-WS]", func() (*mdb.RpcNode, bool) {
			return node, true
		}, query, func(_ *ethclient.Client, vLog types.Log, _ int64) {
			to := common.HexToAddress(vLog.Topics[2].Hex())
			mu.Lock()
			received = append(received, to)
			count := len(received)
			mu.Unlock()
			if count >= 2 {
				select {
				case <-doneCh:
				default:
					close(doneCh)
				}
			}
		})
	}()

	select {
	case <-doneCh:
		cancel()
		<-listenerDone
	case <-ctx.Done():
		<-listenerDone
		t.Fatalf("timed out waiting for backfill + live WS transfer logs")
	}

	fake.mu.Lock()
	calls := append([]recordedFilterCall(nil), fake.filterCalls...)
	fake.mu.Unlock()

	// 70 recipients must be split into 3 FilterLogs calls of 32, 32, and 6 topics.
	if len(calls) != 3 {
		t.Fatalf("FilterLogs call count = %d, want 3 batches: %#v", len(calls), calls)
	}
	wantBatchCounts := []int{32, 32, 6}
	for i, want := range wantBatchCounts {
		if calls[i].recipientCount != want {
			t.Fatalf("batch %d recipientCount = %d, want %d", i, calls[i].recipientCount, want)
		}
	}

	// eth_subscribe must omit topics[2] (sending only topic[0] = Transfer).
	if got := subFilterTopicsLen.Load(); got != 1 {
		t.Fatalf("eth_subscribe topics length = %d, want 1 (topics[2] omitted)", got)
	}

	// Both deliveries (1 from backfill + 1 from live WS) must be ONLY watchedAddr,
	// and HeaderByHash must have been called only twice (never for liveUnwatched!).
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 || received[0] != watchedAddr || received[1] != watchedAddr {
		t.Fatalf("received recipients = %v, want [%s, %s]", received, watchedAddr.Hex(), watchedAddr.Hex())
	}
	if gotHashCalls := fake.headerHashN.Load(); gotHashCalls != 2 {
		t.Fatalf("HeaderByHash calls = %d, want 2 (unwatched logs must be filtered before RPC confirmation)", gotHashCalls)
	}
}
