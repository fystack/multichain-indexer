package indexer

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fystack/multichain-indexer/internal/rpc"
	"github.com/fystack/multichain-indexer/internal/rpc/sui"
	v2 "github.com/fystack/multichain-indexer/internal/rpc/sui/rpc/v2"
	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/fystack/multichain-indexer/pkg/common/constant"
	"github.com/fystack/multichain-indexer/pkg/common/enum"
	"github.com/fystack/multichain-indexer/pkg/common/types"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/semaphore"
)

// SuiIndexer implements the generic Indexer interface for the Sui blockchain,
// using the gRPC-based SuiAPI client defined in internal/rpc/sui.
type SuiIndexer struct {
	chainName   string
	cfg         config.ChainConfig
	failover    *rpc.Failover[sui.SuiAPI]
	pubkeyStore PubkeyStore
}

const suiMistPerSUI = 1_000_000_000
const suiNativeCoinType = "0x2::sui::SUI"
const suiZeroAddress = "0x0"

type suiBalanceDelta struct {
	Address  string
	CoinType string
	Amount   *big.Int
}

func isSuiNativeCoinType(coinType string) bool {
	coinType = strings.TrimSpace(coinType)
	if coinType == "" {
		return false
	}

	parts := strings.Split(coinType, "::")
	if len(parts) != 3 {
		return false
	}

	return normalizeSuiAddress(parts[0]) == "0x2" &&
		strings.EqualFold(parts[1], "sui") &&
		strings.EqualFold(parts[2], "SUI")
}

func normalizeSuiAddress(addr string) string {
	addr = strings.TrimSpace(strings.ToLower(addr))
	if !strings.HasPrefix(addr, "0x") {
		return addr
	}

	hex := strings.TrimLeft(addr[2:], "0")
	if hex == "" {
		hex = "0"
	}
	return "0x" + hex
}

func sameSuiAddress(a, b string) bool {
	return normalizeSuiAddress(a) == normalizeSuiAddress(b)
}

func isSuiSystemSender(addr string) bool {
	return sameSuiAddress(addr, suiZeroAddress)
}

func makeSuiBaseTransaction(execTx *v2.ExecutedTransaction, networkID string, blockNumber, blockTs uint64) types.Transaction {
	t := types.Transaction{
		TxHash:      execTx.GetDigest(),
		NetworkId:   networkID,
		BlockNumber: blockNumber,
		Timestamp:   blockTs,
	}

	if execTx.Transaction != nil {
		t.FromAddress = execTx.Transaction.GetSender()
	}

	if execTx.Effects != nil && execTx.Effects.GasUsed != nil {
		g := execTx.Effects.GasUsed
		cost := uint64(0)
		if g.StorageCost != nil {
			cost += *g.StorageCost
		}
		if g.ComputationCost != nil {
			cost += *g.ComputationCost
		}
		if g.NonRefundableStorageFee != nil {
			cost += *g.NonRefundableStorageFee
		}
		if g.StorageRebate != nil {
			if cost > *g.StorageRebate {
				cost -= *g.StorageRebate
			} else {
				cost = 0
			}
		}
		t.TxFee = decimal.NewFromBigInt(new(big.Int).SetUint64(cost), 0).Div(decimal.NewFromInt(suiMistPerSUI))
	}

	return t
}

func parseSuiBalanceChanges(changes []*v2.BalanceChange) []suiBalanceDelta {
	deltas := make([]suiBalanceDelta, 0, len(changes))
	for _, bc := range changes {
		if bc == nil {
			continue
		}
		amt, ok := new(big.Int).SetString(bc.GetAmount(), 10)
		if !ok || amt.Sign() == 0 {
			continue
		}
		deltas = append(deltas, suiBalanceDelta{
			Address:  bc.GetAddress(),
			CoinType: bc.GetCoinType(),
			Amount:   amt,
		})
	}
	return deltas
}

func biggestNegativeDeltaByCoinType(deltas []suiBalanceDelta, coinType string) (suiBalanceDelta, bool) {
	var best suiBalanceDelta
	found := false
	for _, delta := range deltas {
		if delta.Amount.Sign() >= 0 || delta.CoinType != coinType {
			continue
		}
		if !found || delta.Amount.Cmp(best.Amount) < 0 {
			best = delta
			found = true
		}
	}
	return best, found
}

func classifySuiTransferType(coinType string) (constant.TxType, string) {
	if isSuiNativeCoinType(coinType) {
		return constant.TxTypeNativeTransfer, suiNativeCoinType
	}
	return constant.TxTypeTokenTransfer, coinType
}

func uniqueTransactions(txs []types.Transaction) []types.Transaction {
	if len(txs) <= 1 {
		return txs
	}

	out := make([]types.Transaction, 0, len(txs))
	seen := make(map[string]struct{}, len(txs))
	for _, tx := range txs {
		key := strings.Join([]string{
			tx.TxHash,
			string(tx.Type),
			normalizeSuiAddress(tx.FromAddress),
			normalizeSuiAddress(tx.ToAddress),
			tx.AssetAddress,
			tx.Amount,
			tx.TransferIndex,
		}, "|")
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, tx)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		if out[i].AssetAddress != out[j].AssetAddress {
			return out[i].AssetAddress < out[j].AssetAddress
		}
		if out[i].ToAddress != out[j].ToAddress {
			return out[i].ToAddress < out[j].ToAddress
		}
		ia, iok := new(big.Int).SetString(out[i].Amount, 10)
		ja, jok := new(big.Int).SetString(out[j].Amount, 10)
		if iok && jok {
			return ia.Cmp(ja) < 0
		}
		return out[i].Amount < out[j].Amount
	})

	return out
}

func transferTransactionsFromBalanceChanges(base types.Transaction, deltas []suiBalanceDelta) []types.Transaction {
	out := make([]types.Transaction, 0, len(deltas))
	for i, delta := range deltas {
		if delta.Amount.Sign() <= 0 {
			continue
		}
		tx := base
		if senderDelta, ok := biggestNegativeDeltaByCoinType(deltas, delta.CoinType); ok {
			tx.FromAddress = senderDelta.Address
		}
		tx.ToAddress = delta.Address
		tx.Amount = delta.Amount.String()
		tx.Type, tx.AssetAddress = classifySuiTransferType(delta.CoinType)
		tx.TransferIndex = fmt.Sprintf("balance:%d", i)
		out = append(out, tx)
	}
	return out
}

func NewSuiIndexer(chainName string, cfg config.ChainConfig, f *rpc.Failover[sui.SuiAPI], pubkeyStore PubkeyStore) *SuiIndexer {
	s := &SuiIndexer{
		chainName:   chainName,
		cfg:         cfg,
		failover:    f,
		pubkeyStore: pubkeyStore,
	}

	// Start streaming in background on best available node
	go func() {
		// Small delay to allow initial connection
		time.Sleep(1 * time.Second)
		_ = s.failover.ExecuteWithRetry(context.Background(), func(c sui.SuiAPI) error {
			return c.StartStreaming(context.Background())
		})
	}()

	return s
}

func (s *SuiIndexer) GetName() string                  { return strings.ToUpper(s.chainName) }
func (s *SuiIndexer) GetNetworkType() enum.NetworkType { return enum.NetworkTypeSui }
func (s *SuiIndexer) GetNetworkInternalCode() string   { return s.cfg.InternalCode }

func (s *SuiIndexer) isMonitoredAddress(addr string) bool {
	if s.pubkeyStore == nil {
		return true
	}

	candidates := []string{addr, normalizeSuiAddress(addr)}
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if s.pubkeyStore.Exist(enum.NetworkTypeSui, candidate) {
			return true
		}
	}

	return false
}

func (s *SuiIndexer) isMonitoredTransfer(from, to string) bool {
	if s.pubkeyStore == nil {
		return true
	}

	if s.isMonitoredAddress(to) {
		return true
	}

	return s.cfg.TwoWayIndexing && s.isMonitoredAddress(from)
}

// GetLatestBlockNumber returns the latest checkpoint sequence number.
func (s *SuiIndexer) GetLatestBlockNumber(ctx context.Context) (uint64, error) {

	timeout := s.cfg.Client.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var latest uint64
	err := s.failover.ExecuteWithRetry(ctx, func(c sui.SuiAPI) error {
		n, err := c.GetLatestCheckpointSequence(ctx)
		latest = n
		return err
	})
	return latest, err
}

// GetBlock fetches a single checkpoint and converts it into the generic Block type.
func (s *SuiIndexer) GetBlock(ctx context.Context, number uint64) (*types.Block, error) {
	var cp *sui.Checkpoint
	err := s.failover.ExecuteWithRetry(ctx, func(c sui.SuiAPI) error {
		var err error
		cp, err = c.GetCheckpoint(ctx, number)
		return err
	})

	// Optimization: If block not found but theoretically exists (based on latest height),
	// wait briefly and retry once to handle public node lag.
	if err != nil && strings.Contains(err.Error(), "not found") {
		latest, _ := s.GetLatestBlockNumber(ctx)
		if latest > 0 && number <= latest {
			time.Sleep(500 * time.Millisecond)
			_ = s.failover.ExecuteWithRetry(ctx, func(c sui.SuiAPI) error {
				var retryErr error
				cp, retryErr = c.GetCheckpoint(ctx, number)
				return retryErr
			})
			// If cp is found now, clear error
			if cp != nil {
				err = nil
			}
		}
	}

	if err != nil {
		return nil, fmt.Errorf("get sui checkpoint %d failed: %w", number, err)
	}
	if cp == nil {
		return nil, fmt.Errorf("sui checkpoint %d not found", number)
	}
	return s.convertCheckpoint(cp)
}

// GetBlocks fetches a contiguous range of checkpoints.
func (s *SuiIndexer) GetBlocks(
	ctx context.Context,
	from, to uint64,
	isParallel bool,
) ([]BlockResult, error) {
	if to < from {
		return nil, fmt.Errorf("invalid range: from %d > to %d", from, to)
	}

	nums := make([]uint64, 0, to-from+1)
	for n := from; n <= to; n++ {
		nums = append(nums, n)
	}
	return s.GetBlocksByNumbers(ctx, nums)
}

// GetBlocksByNumbers fetches checkpoints by sequence numbers.
//
// Optimized with concurrent workers using a semaphore.
func (s *SuiIndexer) GetBlocksByNumbers(
	ctx context.Context,
	blockNumbers []uint64,
) ([]BlockResult, error) {
	if len(blockNumbers) == 0 {
		return nil, nil
	}

	// Use configured concurrency when available, fallback to a safe default.
	workers := s.cfg.Throttle.Concurrency
	if workers <= 0 {
		workers = 10
	}
	if workers > 50 {
		workers = 50
	}
	sem := semaphore.NewWeighted(int64(workers))

	// Results map protected by mutex
	resultsMap := make(map[uint64]BlockResult)
	var mu sync.Mutex

	var wg sync.WaitGroup

	for _, num := range blockNumbers {
		if err := sem.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		wg.Add(1)

		go func(blockNum uint64) {
			defer sem.Release(1)
			defer wg.Done()

			blk, err := s.GetBlock(ctx, blockNum)
			res := BlockResult{Number: blockNum}

			if err != nil {
				res.Error = &Error{
					ErrorType: ErrorTypeUnknown,
					Message:   err.Error(),
				}
			} else {
				res.Block = blk
			}

			mu.Lock()
			resultsMap[blockNum] = res
			mu.Unlock()
		}(num)
	}

	wg.Wait()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Convert map to slice in order of requested blockNumbers and surface first error.
	results := make([]BlockResult, 0, len(blockNumbers))
	var firstErr error
	for _, num := range blockNumbers {
		if res, ok := resultsMap[num]; ok {
			results = append(results, res)
			if firstErr == nil && res.Error != nil {
				firstErr = fmt.Errorf("block %d: %s", res.Number, res.Error.Message)
			}
		}
	}

	return results, firstErr
}

// IsHealthy does a quick gRPC health check by asking for the latest checkpoint.
func (s *SuiIndexer) IsHealthy() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.GetLatestBlockNumber(ctx)
	return err == nil
}

// convertCheckpoint maps a Sui checkpoint into the generic Block representation.
func (s *SuiIndexer) convertCheckpoint(cp *sui.Checkpoint) (*types.Block, error) {
	// Sui timestamps are typically in milliseconds.
	ts := cp.TimestampMs() / 1000

	txs := make([]types.Transaction, 0, len(cp.GetTransactions()))
	for _, execTx := range cp.GetTransactions() {
		if execTx.GetEffects().GetStatus() == nil {
			return nil, fmt.Errorf("sui checkpoint %d: tx %s has no status", cp.SequenceNumber(), execTx.GetDigest())
		}
		for _, tx := range s.convertTransactions(execTx, cp.SequenceNumber(), ts) {
			if tx.ToAddress == "" {
				continue
			}
			if !s.isMonitoredTransfer(tx.FromAddress, tx.ToAddress) {
				continue
			}
			tx.BlockHash = cp.Digest()
			txs = append(txs, tx)
		}
	}

	return &types.Block{
		Number:       cp.SequenceNumber(),
		Hash:         cp.Digest(),
		ParentHash:   cp.PreviousDigest(),
		Timestamp:    ts,
		Transactions: txs,
	}, nil
}

func (s *SuiIndexer) convertTransaction(execTx *v2.ExecutedTransaction, blockNumber, blockTs uint64) types.Transaction {
	txs := s.convertTransactions(execTx, blockNumber, blockTs)
	if len(txs) == 0 {
		return types.Transaction{}
	}
	return txs[0]
}

func (s *SuiIndexer) convertTransactions(execTx *v2.ExecutedTransaction, blockNumber, blockTs uint64) []types.Transaction {
	if !execTx.GetEffects().GetStatus().GetSuccess() {
		return nil
	}
	base := makeSuiBaseTransaction(execTx, s.cfg.InternalCode, blockNumber, blockTs)
	if base.FromAddress == "" || isSuiSystemSender(base.FromAddress) {
		return nil
	}

	// Only balance changes prove a credit: any contract can emit events or be named like a swap.
	deltas := parseSuiBalanceChanges(execTx.GetBalanceChanges())
	return uniqueTransactions(transferTransactionsFromBalanceChanges(base, deltas))
}
