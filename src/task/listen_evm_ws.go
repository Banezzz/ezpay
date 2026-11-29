package task

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/Banezzz/ezpay/config"
	"github.com/Banezzz/ezpay/model/data"
	"github.com/Banezzz/ezpay/model/mdb"
	"github.com/Banezzz/ezpay/util/log"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

type evmLogHandler func(*ethclient.Client, types.Log, int64)
type evmNodeResolver func() (*mdb.RpcNode, bool)

const (
	evmBackfillBlockWindow      uint64 = 1200
	evmBackfillChunkSize        uint64 = config.DefaultEVMBackfillChunkSize
	minEvmBackfillChunkSize     uint64 = config.MinEVMBackfillChunkSize
	maxEvmFilterTopicRecipients int    = 32
)

type rpcCodedError interface {
	ErrorCode() int
}

type evmLogDedupeKey struct {
	blockHash common.Hash
	txHash    common.Hash
	index     uint
}

// runEvmWsLogListener connects using resolveNode, subscribes to Transfer logs,
// and dispatches each log to handleLog. It retries on transient errors
// with exponential backoff. The ctx lets the caller trigger a clean
// exit — e.g. when admin disables the chain, the caller cancels the
// context and the function returns instead of reconnecting forever.
func runEvmWsLogListener(ctx context.Context, network string, logPrefix string, resolveNode evmNodeResolver, query ethereum.FilterQuery, handleLog evmLogHandler) {
	const (
		minBackoff       = 2 * time.Second
		maxBackoff       = 60 * time.Second
		rejoinWait       = 3 * time.Second
		stableResetAfter = 60 * time.Second
	)
	failWait := minBackoff

	for {
		if ctx.Err() != nil {
			return
		}

		node, ok := resolveNode()
		if !ok || node == nil {
			if !sleepOrDone(ctx, failWait) {
				return
			}
			failWait = nextBackoff(failWait, maxBackoff)
			continue
		}

		wsURL := strings.TrimSpace(node.Url)
		nodeLabel := data.RpcNodeLogLabel(*node)
		log.Sugar.Infof("%s connecting to %s (rpc_node=%d)", logPrefix, wsURL, node.ID)
		client, err := ethclient.Dial(wsURL)
		if err != nil {
			markRpcNodeDown(node, logPrefix, err)
			log.Sugar.Warnf("%s dial: %v, retry in %s", logPrefix, err, failWait)
			if recordEvmWsNodeFailure(logPrefix, node, "dial") {
				return
			}
			if !sleepOrDone(ctx, failWait) {
				return
			}
			failWait = nextBackoff(failWait, maxBackoff)
			continue
		}

		if !backfillRecentEVMLogs(ctx, client, network, logPrefix, query, handleLog) {
			client.Close()
			if ctx.Err() != nil {
				return
			}
			err := fmt.Errorf("backfill failed")
			markRpcNodeDown(node, logPrefix, err)
			if recordEvmWsNodeFailure(logPrefix, node, "backfill") {
				return
			}
			if !sleepOrDone(ctx, failWait) {
				return
			}
			failWait = nextBackoff(failWait, maxBackoff)
			continue
		}

		logsCh := make(chan types.Log, 256)
		sub, err := subscribeEvmTransferLogs(ctx, client, logPrefix, query, logsCh)
		if err != nil {
			client.Close()
			markRpcNodeDown(node, logPrefix, err)
			log.Sugar.Warnf("%s subscribe: %v, retry in %s", logPrefix, err, failWait)
			if recordEvmWsNodeFailure(logPrefix, node, "subscribe") {
				return
			}
			if !sleepOrDone(ctx, failWait) {
				return
			}
			failWait = nextBackoff(failWait, maxBackoff)
			continue
		}
		failWait = minBackoff

		log.Sugar.Infof("%s connected, subscribed to Transfer logs using WSS node %s", logPrefix, nodeLabel)

		connectedAt := time.Now()
		recvErr := recvLoop(ctx, client, sub, logsCh, logPrefix, query, handleLog)

		if ctx.Err() != nil {
			return
		}
		if time.Since(connectedAt) >= stableResetAfter {
			data.RecordRpcNodeSuccess(node.ID)
		} else if recvErr != nil {
			markRpcNodeDown(node, logPrefix, recvErr)
			if recordEvmWsNodeFailure(logPrefix, node, recvErr.Error()) {
				return
			}
		}
		if !sleepOrDone(ctx, rejoinWait) {
			return
		}
	}
}

func subscribeEvmTransferLogs(ctx context.Context, client *ethclient.Client, logPrefix string, query ethereum.FilterQuery, logsCh chan<- types.Log) (ethereum.Subscription, error) {
	if countEvmRecipientTopics(query) > maxEvmFilterTopicRecipients {
		log.Sugar.Infof("%s watched recipients (%d) exceed RPC topic filter limit (%d), subscribing without topics[2] and filtering in memory",
			logPrefix, countEvmRecipientTopics(query), maxEvmFilterTopicRecipients)
		return client.SubscribeFilterLogs(ctx, omitEvmRecipientTopics(query), logsCh)
	}

	sub, err := client.SubscribeFilterLogs(ctx, query, logsCh)
	if err != nil && countEvmRecipientTopics(query) > 0 && isEvmSubscribeFilterLimitError(err) {
		log.Sugar.Warnf("%s subscribe with recipient topics rejected (%v), retrying without topics[2]", logPrefix, err)
		return client.SubscribeFilterLogs(ctx, omitEvmRecipientTopics(query), logsCh)
	}
	return sub, err
}

func evmRecipientTopicHashes(wallets []mdb.WalletAddress) []common.Hash {
	seen := make(map[string]common.Hash)
	for _, w := range wallets {
		address := strings.TrimSpace(w.Address)
		if !common.IsHexAddress(address) {
			continue
		}
		addr := common.HexToAddress(address)
		seen[strings.ToLower(addr.Hex())] = common.BytesToHash(addr.Bytes())
	}
	if len(seen) == 0 {
		return nil
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	topics := make([]common.Hash, 0, len(keys))
	for _, key := range keys {
		topics = append(topics, seen[key])
	}
	return topics
}

func evmRecipientFingerprint(wallets []mdb.WalletAddress) string {
	topics := evmRecipientTopicHashes(wallets)
	if len(topics) == 0 {
		return ""
	}
	parts := make([]string, 0, len(topics))
	for _, topic := range topics {
		parts = append(parts, topic.Hex())
	}
	return strings.Join(parts, ",")
}

func evmTransferQuery(contracts []common.Address, recipientTopics []common.Hash) ethereum.FilterQuery {
	return ethereum.FilterQuery{
		Addresses: contracts,
		Topics: [][]common.Hash{
			{transferEventHash},
			nil,
			recipientTopics,
		},
	}
}

func countEvmRecipientTopics(query ethereum.FilterQuery) int {
	if len(query.Topics) < 3 {
		return 0
	}
	return len(query.Topics[2])
}

func omitEvmRecipientTopics(query ethereum.FilterQuery) ethereum.FilterQuery {
	var eventTopics []common.Hash
	if len(query.Topics) > 0 && len(query.Topics[0]) > 0 {
		eventTopics = append([]common.Hash(nil), query.Topics[0]...)
	} else {
		eventTopics = []common.Hash{transferEventHash}
	}
	return ethereum.FilterQuery{
		Addresses: append([]common.Address(nil), query.Addresses...),
		Topics: [][]common.Hash{
			eventTopics,
		},
	}
}

func batchEvmRecipientFilterQueries(query ethereum.FilterQuery, batchSize int) []ethereum.FilterQuery {
	if batchSize <= 0 || len(query.Topics) < 3 || len(query.Topics[2]) <= batchSize {
		return []ethereum.FilterQuery{query}
	}
	recipients := query.Topics[2]
	var topic0, topic1 []common.Hash
	if len(query.Topics[0]) > 0 {
		topic0 = append([]common.Hash(nil), query.Topics[0]...)
	}
	if len(query.Topics[1]) > 0 {
		topic1 = append([]common.Hash(nil), query.Topics[1]...)
	}
	addrs := append([]common.Address(nil), query.Addresses...)

	batches := make([]ethereum.FilterQuery, 0, (len(recipients)+batchSize-1)/batchSize)
	for i := 0; i < len(recipients); i += batchSize {
		end := i + batchSize
		if end > len(recipients) {
			end = len(recipients)
		}
		slice := append([]common.Hash(nil), recipients[i:end]...)
		batches = append(batches, ethereum.FilterQuery{
			Addresses: addrs,
			Topics: [][]common.Hash{
				topic0,
				topic1,
				slice,
			},
		})
	}
	return batches
}

func buildAllowedContractSet(query ethereum.FilterQuery) map[common.Address]struct{} {
	if len(query.Addresses) == 0 {
		return nil
	}
	m := make(map[common.Address]struct{}, len(query.Addresses))
	for _, addr := range query.Addresses {
		m[addr] = struct{}{}
	}
	return m
}

func buildAllowedRecipientTopicSet(query ethereum.FilterQuery) map[common.Hash]struct{} {
	if len(query.Topics) < 3 || len(query.Topics[2]) == 0 {
		return nil
	}
	m := make(map[common.Hash]struct{}, len(query.Topics[2]))
	for _, topic := range query.Topics[2] {
		m[topic] = struct{}{}
	}
	return m
}

func matchesEvmTransferLog(vLog types.Log, query ethereum.FilterQuery, allowedContracts map[common.Address]struct{}, allowedRecipients map[common.Hash]struct{}) bool {
	if len(allowedContracts) > 0 {
		if _, ok := allowedContracts[vLog.Address]; !ok {
			return false
		}
	}
	if len(query.Topics) > 0 && len(query.Topics[0]) > 0 {
		if len(vLog.Topics) == 0 {
			return false
		}
		matchedEvent := false
		for _, want := range query.Topics[0] {
			if vLog.Topics[0] == want {
				matchedEvent = true
				break
			}
		}
		if !matchedEvent {
			return false
		}
	}
	if len(allowedRecipients) > 0 {
		if len(vLog.Topics) < 3 {
			return false
		}
		if _, ok := allowedRecipients[vLog.Topics[2]]; !ok {
			return false
		}
	}
	return true
}

func computeEvmBackfillRange(network string, toBlock uint64) (fromBlock uint64, shouldScan bool) {
	minFromBlock := uint64(0)
	if toBlock > evmBackfillBlockWindow {
		minFromBlock = toBlock - evmBackfillBlockWindow
	}
	fromBlock = minFromBlock

	if network == "" {
		return fromBlock, true
	}
	lastScanned, ok := data.GetChainLastScannedBlock(network)
	if !ok {
		return fromBlock, true
	}
	// Ignore implausible future watermarks if chain state was reset.
	if lastScanned > toBlock+evmBackfillBlockWindow {
		return fromBlock, true
	}
	if lastScanned >= toBlock {
		return toBlock, false
	}
	if nextBlock := lastScanned + 1; nextBlock > fromBlock {
		fromBlock = nextBlock
	}
	return fromBlock, true
}

func backfillRecentEVMLogs(ctx context.Context, client *ethclient.Client, network string, logPrefix string, query ethereum.FilterQuery, handleLog evmLogHandler) bool {
	latest, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		log.Sugar.Warnf("%s backfill latest block: %v", logPrefix, err)
		return false
	}
	if latest == nil || latest.Number == nil {
		log.Sugar.Warnf("%s backfill latest block missing number", logPrefix)
		return false
	}

	latestNumber := latest.Number.Uint64()
	confirmations := config.GetEVMConfirmations()
	if latestNumber+1 <= confirmations {
		return true
	}

	toBlock := latestNumber + 1 - confirmations
	fromBlock, shouldScan := computeEvmBackfillRange(network, toBlock)
	if !shouldScan {
		return true
	}

	chunkSize := config.GetEVMBackfillChunkSize()
	batchQueries := batchEvmRecipientFilterQueries(query, maxEvmFilterTopicRecipients)
	unfilteredQuery := []ethereum.FilterQuery{omitEvmRecipientTopics(query)}
	useUnfilteredTopics := false

	allowedContracts := buildAllowedContractSet(query)
	allowedRecipients := buildAllowedRecipientTopicSet(query)

	processed := 0
	for start := fromBlock; start <= toBlock; {
		if ctx.Err() != nil {
			return false
		}

		end := start + chunkSize - 1
		if end < start || end > toBlock {
			end = toBlock
		}

		activeQueries := batchQueries
		if useUnfilteredTopics {
			activeQueries = unfilteredQuery
		}

		var (
			chunkLogs   []types.Log
			seenInChunk = make(map[evmLogDedupeKey]struct{})
			retryChunk  bool
		)

		for _, baseQuery := range activeQueries {
			if ctx.Err() != nil {
				return false
			}
			chunkQuery := baseQuery
			chunkQuery.FromBlock = new(big.Int).SetUint64(start)
			chunkQuery.ToBlock = new(big.Int).SetUint64(end)

			logs, err := client.FilterLogs(ctx, chunkQuery)
			if err != nil {
				span := end - start + 1
				if isEvmBlockRangeLimitError(err) && span > minEvmBackfillChunkSize {
					nextChunk := span / 2
					if nextChunk < minEvmBackfillChunkSize {
						nextChunk = minEvmBackfillChunkSize
					}
					log.Sugar.Warnf("%s backfill range limit on blocks=%d-%d (span=%d), halving chunk size to %d: %v",
						logPrefix, start, end, span, nextChunk, err)
					chunkSize = nextChunk
					retryChunk = true
					break
				}
				if !useUnfilteredTopics && countEvmRecipientTopics(chunkQuery) > 0 && isEvmTopicLimitError(err) {
					log.Sugar.Warnf("%s backfill recipient topics rejected on blocks=%d-%d, falling back to in-memory filter: %v",
						logPrefix, start, end, err)
					useUnfilteredTopics = true
					retryChunk = true
					break
				}
				log.Sugar.Warnf("%s backfill logs blocks=%d-%d: %v", logPrefix, start, end, err)
				return false
			}

			for _, vLog := range logs {
				if !matchesEvmTransferLog(vLog, query, allowedContracts, allowedRecipients) {
					continue
				}
				key := evmLogDedupeKey{
					blockHash: vLog.BlockHash,
					txHash:    vLog.TxHash,
					index:     vLog.Index,
				}
				if _, dup := seenInChunk[key]; dup {
					continue
				}
				seenInChunk[key] = struct{}{}
				chunkLogs = append(chunkLogs, vLog)
			}
		}

		if retryChunk {
			continue
		}

		if len(activeQueries) > 1 && len(chunkLogs) > 1 {
			sort.Slice(chunkLogs, func(i, j int) bool {
				if chunkLogs[i].BlockNumber != chunkLogs[j].BlockNumber {
					return chunkLogs[i].BlockNumber < chunkLogs[j].BlockNumber
				}
				return chunkLogs[i].Index < chunkLogs[j].Index
			})
		}

		for _, vLog := range chunkLogs {
			if ctx.Err() != nil {
				return false
			}
			blockTsMs, ok := waitForConfirmedEVMLog(ctx, client, vLog, logPrefix)
			if !ok {
				continue
			}
			handleLog(client, vLog, blockTsMs)
			processed++
		}

		if network != "" {
			data.SetChainLastScannedBlock(network, end)
		}

		if end == toBlock {
			break
		}
		start = end + 1
	}

	if processed > 0 {
		log.Sugar.Infof("%s backfilled %d log(s) from blocks %d-%d", logPrefix, processed, fromBlock, toBlock)
	}
	return true
}

func isEvmBlockRangeLimitError(err error) bool {
	if err == nil {
		return false
	}
	var coded rpcCodedError
	if errors.As(err, &coded) && coded.ErrorCode() == -32005 {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, pattern := range []string{
		"limit exceeded",
		"-32005",
		"block range",
		"ranges over",
		"max block",
		"maximum block",
		"too many blocks",
		"exceed maximum",
		"exceeds max",
		"query returned more than",
		"response size exceeded",
		"log response size",
		"range is too large",
		"too wide",
	} {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

func isEvmTopicLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, pattern := range []string{
		"topic",
		"filter",
		"invalid params",
		"-32602",
	} {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

func isEvmSubscribeFilterLimitError(err error) bool {
	return isEvmTopicLimitError(err) || isEvmBlockRangeLimitError(err)
}

func recvLoop(ctx context.Context, client *ethclient.Client, sub ethereum.Subscription, logsCh <-chan types.Log, logPrefix string, query ethereum.FilterQuery, handleLog evmLogHandler) error {
	defer func() {
		sub.Unsubscribe()
		client.Close()
	}()

	allowedContracts := buildAllowedContractSet(query)
	allowedRecipients := buildAllowedRecipientTopicSet(query)

	for {
		select {
		case <-ctx.Done():
			log.Sugar.Infof("%s context cancelled, stopping", logPrefix)
			return nil
		case err := <-sub.Err():
			if err != nil {
				log.Sugar.Warnf("%s subscription error: %v, reconnecting", logPrefix, err)
				return fmt.Errorf("subscription error")
			}
			log.Sugar.Warnf("%s subscription closed, reconnecting", logPrefix)
			return fmt.Errorf("subscription closed")
		case vLog, ok := <-logsCh:
			if !ok {
				log.Sugar.Warnf("%s log channel closed, reconnecting", logPrefix)
				return fmt.Errorf("log channel closed")
			}
			if !matchesEvmTransferLog(vLog, query, allowedContracts, allowedRecipients) {
				continue
			}
			blockTsMs, ok := waitForConfirmedEVMLog(ctx, client, vLog, logPrefix)
			if !ok {
				continue
			}
			handleLog(client, vLog, blockTsMs)
		}
	}
}

func waitForConfirmedEVMLog(ctx context.Context, client *ethclient.Client, vLog types.Log, logPrefix string) (int64, bool) {
	if vLog.Removed {
		log.Sugar.Warnf("%s dropped removed log tx=%s block=%d", logPrefix, vLog.TxHash.Hex(), vLog.BlockNumber)
		return 0, false
	}

	blockHeader, err := client.HeaderByHash(ctx, vLog.BlockHash)
	if err != nil {
		log.Sugar.Warnf("%s HeaderByHash block=%s: %v", logPrefix, vLog.BlockHash.Hex(), err)
		return 0, false
	}
	if blockHeader == nil || blockHeader.Number == nil {
		log.Sugar.Warnf("%s missing block header for tx=%s block=%d", logPrefix, vLog.TxHash.Hex(), vLog.BlockNumber)
		return 0, false
	}

	confirmations := config.GetEVMConfirmations()
	blockNumber := blockHeader.Number.Uint64()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		latest, err := client.HeaderByNumber(ctx, nil)
		if err != nil {
			log.Sugar.Warnf("%s HeaderByNumber latest: %v", logPrefix, err)
		} else if latest != nil && latest.Number != nil && latest.Number.Uint64() >= blockNumber {
			if latest.Number.Uint64()-blockNumber+1 >= confirmations {
				if !isCanonicalEVMBlock(ctx, client, vLog, blockHeader.Number, logPrefix) {
					return 0, false
				}
				return int64(blockHeader.Time) * 1000, true
			}
		}

		select {
		case <-ctx.Done():
			return 0, false
		case <-ticker.C:
		}
	}
}

func isCanonicalEVMBlock(ctx context.Context, client *ethclient.Client, vLog types.Log, blockNumber *big.Int, logPrefix string) bool {
	canonical, err := client.HeaderByNumber(ctx, new(big.Int).Set(blockNumber))
	if err != nil {
		log.Sugar.Warnf("%s canonical block check failed block=%d: %v", logPrefix, vLog.BlockNumber, err)
		return false
	}
	if canonical == nil || canonical.Hash() != vLog.BlockHash {
		log.Sugar.Warnf("%s dropped non-canonical log tx=%s block=%d", logPrefix, vLog.TxHash.Hex(), vLog.BlockNumber)
		return false
	}
	return true
}

func recordEvmWsNodeFailure(logPrefix string, node *mdb.RpcNode, reason string) bool {
	failures, cooling := data.RecordRpcNodeFailure(node.ID)
	nodeLabel := data.RpcNodeLogLabel(*node)
	if !cooling {
		log.Sugar.Warnf("%s WSS node failed (%s), node=%s failures=%d/%d", logPrefix, reason, nodeLabel, failures, data.RpcFailoverThreshold)
		return false
	}
	log.Sugar.Warnf("%s WSS node reached fail threshold (%s), node=%s, resolving another node", logPrefix, reason, nodeLabel)
	return true
}

// sleepOrDone waits for d or for ctx cancellation, whichever comes
// first. Returns true if the sleep completed normally, false if ctx
// was cancelled (caller should exit).
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	n := cur * 2
	if n > max {
		return max
	}
	return n
}
