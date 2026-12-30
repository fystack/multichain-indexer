package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fystack/multichain-indexer/internal/rpc"
	"github.com/fystack/multichain-indexer/internal/rpc/tron"
	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/fystack/multichain-indexer/pkg/common/constant"
	"github.com/fystack/multichain-indexer/pkg/common/enum"
	"github.com/fystack/multichain-indexer/pkg/common/logger"
	"github.com/fystack/multichain-indexer/pkg/common/types"
	"github.com/shopspring/decimal"
)

type TronIndexer struct {
	chainName   string
	config      config.ChainConfig
	failover    *rpc.Failover[tron.TronAPI]
	pubkeyStore PubkeyStore
}

func NewTronIndexer(chainName string, cfg config.ChainConfig, f *rpc.Failover[tron.TronAPI], pubkeyStore PubkeyStore) *TronIndexer {
	return &TronIndexer{
		chainName:   chainName,
		config:      cfg,
		failover:    f,
		pubkeyStore: pubkeyStore,
	}
}

func (t *TronIndexer) GetName() string                  { return strings.ToUpper(t.chainName) }
func (t *TronIndexer) GetNetworkType() enum.NetworkType { return enum.NetworkTypeTron }
func (t *TronIndexer) GetNetworkInternalCode() string {
	return t.config.InternalCode
}
func (t *TronIndexer) GetNetworkId() string {
	return t.config.NetworkId
}

func (t *TronIndexer) isMonitoredTransfer(from, to string) bool {
	if t.pubkeyStore == nil {
		return true
	}

	if to != "" && t.pubkeyStore.Exist(enum.NetworkTypeTron, to) {
		return true
	}

	return t.config.TwoWayIndexing &&
		from != "" &&
		t.pubkeyStore.Exist(enum.NetworkTypeTron, from)
}

func (t *TronIndexer) GetLatestBlockNumber(ctx context.Context) (uint64, error) {
	var latest uint64
	err := t.failover.ExecuteWithRetry(ctx, func(c tron.TronAPI) error {
		n, err := c.GetBlockNumber(ctx)
		latest = n
		return err
	})
	return latest, err
}

func (t *TronIndexer) GetBlock(ctx context.Context, blockNumber uint64) (*types.Block, error) {
	var (
		wg        sync.WaitGroup
		tronBlock *tron.Block
		txns      []*tron.TxnInfo
		blockErr  error
		txnErr    error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		blockErr = t.failover.ExecuteWithRetry(ctx, func(c tron.TronAPI) error {
			b, err := c.GetBlockByNumber(ctx, strconv.FormatUint(blockNumber, 10), true)
			if err == nil {
				tronBlock = b
			}
			return err
		})
	}()
	go func() {
		defer wg.Done()
		txnErr = t.failover.ExecuteWithRetry(ctx, func(c tron.TronAPI) error {
			r, err := c.BatchGetTransactionReceiptsByBlockNum(ctx, int64(blockNumber))
			if err == nil {
				txns = r
			}
			return err
		})
	}()
	wg.Wait()

	if blockErr != nil {
		return nil, blockErr
	}
	if txnErr != nil {
		return nil, txnErr
	}
	return t.processBlock(tronBlock, txns)
}

func (t *TronIndexer) processBlock(
	tronBlock *tron.Block,
	txns []*tron.TxnInfo,
) (*types.Block, error) {
	block := &types.Block{
		Number:       uint64(tronBlock.BlockHeader.RawData.Number),
		Hash:         tronBlock.BlockID,
		ParentHash:   tronBlock.BlockHeader.RawData.ParentHash,
		Timestamp:    tron.ConvertTronTimestamp(tronBlock.BlockHeader.RawData.Timestamp),
		Transactions: make([]types.Transaction, 0, len(tronBlock.Transactions)),
	}

	if err := verifyReceiptsBelongToBlock(tronBlock, txns); err != nil {
		return nil, err
	}

	// Index TxnInfo by ID
	infoByID := make(map[string]*tron.TxnInfo, len(txns))
	for _, ti := range txns {
		if ti != nil && ti.ID != "" {
			infoByID[ti.ID] = ti
		}
	}

	feeAssigned := make(map[string]bool, len(txns))

	// Parse receipts logs (TRC20/721)
	networkId := t.GetNetworkId()
	for _, ti := range txns {
		if !ti.IsSuccessful() {
			continue
		}
		transfers := make([]types.Transaction, 0, len(ti.Log))
		for logIndex, log := range ti.Log {
			parsed, err := log.ParseTRC20Transfers(
				ti.ID,
				networkId,
				tronBlock.BlockID,
				uint64(ti.BlockNumber),
				tron.ConvertTronTimestamp(ti.BlockTimestamp),
				logIndex,
			)
			if err == nil && len(parsed) > 0 {
				for _, p := range parsed {
					if !t.isMonitoredTransfer(p.FromAddress, p.ToAddress) {
						continue
					}
					transfers = append(transfers, p)
				}
			}
		}
		if len(transfers) > 0 {
			// Assign fee to first transfer
			transfers[0].TxFee = ti.TotalFeeTRX()
			feeAssigned[ti.ID] = true
			block.Transactions = append(block.Transactions, transfers...)
		}
	}

	// Parse top-level contracts (TRX transfer, TRC10)
	for _, rawTx := range tronBlock.Transactions {
		info := infoByID[rawTx.TxID]
		if len(rawTx.Ret) == 0 && info == nil {
			return nil, fmt.Errorf("tron block %d (%s): tx %s has no result", block.Number, tronBlock.BlockID, rawTx.TxID)
		}
		if !rawTx.IsSuccessful() || (info != nil && !info.IsSuccessful()) {
			logger.Debug("Skipping failed transaction", "txid", rawTx.TxID)
			continue
		}

		ts := tron.ConvertTronTimestamp(tronBlock.BlockHeader.RawData.Timestamp)
		blkNum := uint64(tronBlock.BlockHeader.RawData.Number)
		fee := decimal.Zero

		if info != nil {
			ts = tron.ConvertTronTimestamp(info.BlockTimestamp)
			blkNum = uint64(info.BlockNumber)
			fee = info.TotalFeeTRX()
		}

		for contractIndex, contract := range rawTx.RawData.Contract {
			var tr *types.Transaction
			var err error

			switch contract.Type {
			case tron.ContractTypeTransfer:
				var transfer tron.TransferContract
				if err = json.Unmarshal(contract.Parameter.Value, &transfer); err == nil {
					tr = &types.Transaction{
						TxHash:        rawTx.TxID,
						NetworkId:     networkId,
						BlockNumber:   blkNum,
						BlockHash:     tronBlock.BlockID,
						TransferIndex: tron.ContractTransferIndex(contractIndex),
						FromAddress:   tron.HexToTronAddress(transfer.OwnerAddress),
						ToAddress:     tron.HexToTronAddress(transfer.ToAddress),
						AssetAddress:  "",
						Amount:        decimal.NewFromInt(transfer.Amount).String(),
						Type:          constant.TxTypeNativeTransfer,
						Timestamp:     ts,
					}
				}
			case tron.ContractTypeTransferAsset:
				var asset tron.TransferAssetContract
				if err = json.Unmarshal(contract.Parameter.Value, &asset); err == nil {
					tr = &types.Transaction{
						TxHash:        rawTx.TxID,
						NetworkId:     networkId,
						BlockNumber:   blkNum,
						BlockHash:     tronBlock.BlockID,
						TransferIndex: tron.ContractTransferIndex(contractIndex),
						FromAddress:   tron.HexToTronAddress(asset.OwnerAddress),
						ToAddress:     tron.HexToTronAddress(asset.ToAddress),
						AssetAddress:  asset.AssetName,
						Amount:        decimal.NewFromInt(asset.Amount).String(),
						Type:          constant.TxTypeTokenTransfer,
						Timestamp:     ts,
					}
				}
			}
			if tr == nil {
				continue
			}
			if !t.isMonitoredTransfer(tr.FromAddress, tr.ToAddress) {
				continue
			}

			// Assign fee only if not already assigned
			if !feeAssigned[rawTx.TxID] {
				tr.TxFee = fee
				feeAssigned[rawTx.TxID] = true
			}
			block.Transactions = append(block.Transactions, *tr)
		}
	}

	return block, nil
}

// getblock and the receipts call can be served by different nodes or straddle a reorg.
func verifyReceiptsBelongToBlock(tronBlock *tron.Block, txns []*tron.TxnInfo) error {
	blockNum := tronBlock.BlockHeader.RawData.Number
	blockTxIDs := make(map[string]struct{}, len(tronBlock.Transactions))
	for _, tx := range tronBlock.Transactions {
		blockTxIDs[tx.TxID] = struct{}{}
	}
	for _, ti := range txns {
		if ti == nil {
			continue
		}
		if ti.BlockNumber != blockNum {
			return fmt.Errorf("tron block %d (%s): receipt %s is for block %d", blockNum, tronBlock.BlockID, ti.ID, ti.BlockNumber)
		}
		if _, ok := blockTxIDs[ti.ID]; !ok {
			return fmt.Errorf("tron block %d (%s): receipt %s not in block", blockNum, tronBlock.BlockID, ti.ID)
		}
	}
	return nil
}

func (t *TronIndexer) GetBlocks(
	ctx context.Context,
	start, end uint64,
	isParallel bool,
) ([]BlockResult, error) {
	nums := make([]uint64, 0, end-start+1)
	for i := start; i <= end; i++ {
		nums = append(nums, i)
	}
	return t.GetBlocksByNumbers(ctx, nums)
}

func (t *TronIndexer) GetBlocksByNumbers(
	ctx context.Context,
	nums []uint64,
) ([]BlockResult, error) {
	return t.getBlocks(ctx, nums)
}

func (t *TronIndexer) getBlocks(ctx context.Context, nums []uint64) ([]BlockResult, error) {
	if len(nums) == 0 {
		return nil, nil
	}
	blocks := make([]BlockResult, len(nums))

	workers := len(nums)
	workers = min(workers, t.config.Throttle.Concurrency)

	type job struct {
		num   uint64
		index int
	}

	jobs := make(chan job, workers*2)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				blk, err := t.GetBlock(ctx, j.num)
				blocks[j.index] = BlockResult{Number: j.num, Block: blk}
				if err != nil {
					blocks[j.index].Error = &Error{
						ErrorType: ErrorTypeUnknown,
						Message:   err.Error(),
					}
				}
			}
		}()
	}

	go func() {
		defer close(jobs)
		for i, num := range nums {
			select {
			case <-ctx.Done():
				return
			case jobs <- job{num: num, index: i}:
			}
		}
	}()

	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var firstErr error
	for _, b := range blocks {
		if b.Error != nil {
			firstErr = fmt.Errorf("block %d: %s", b.Number, b.Error.Message)
			break
		}
	}
	return blocks, firstErr
}

func (t *TronIndexer) IsHealthy() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := t.GetLatestBlockNumber(ctx)
	return err == nil
}
