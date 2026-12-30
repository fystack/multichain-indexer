package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fystack/multichain-indexer/internal/rpc"
	"github.com/fystack/multichain-indexer/internal/rpc/cosmos"
	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/fystack/multichain-indexer/pkg/common/constant"
	"github.com/fystack/multichain-indexer/pkg/common/enum"
	"github.com/fystack/multichain-indexer/pkg/common/types"
	"github.com/shopspring/decimal"
)

var cosmosCoinRegexp = regexp.MustCompile(`^([0-9]+)([a-zA-Z0-9/._:-]+)$`)

const (
	cosmosMicroDenomPrefix = "u"
	cosmosMicroDenomScale  = 1_000_000

	cosmosIBCTransferMsgAction = "/ibc.applications.transfer.v1.MsgTransfer"
)

type CosmosIndexer struct {
	chainName   string
	config      config.ChainConfig
	failover    *rpc.Failover[cosmos.CosmosAPI]
	pubkeyStore PubkeyStore
}

func NewCosmosIndexer(
	chainName string,
	cfg config.ChainConfig,
	failover *rpc.Failover[cosmos.CosmosAPI],
	pubkeyStore PubkeyStore,
) *CosmosIndexer {
	return &CosmosIndexer{
		chainName:   chainName,
		config:      cfg,
		failover:    failover,
		pubkeyStore: pubkeyStore,
	}
}

func (c *CosmosIndexer) GetName() string                  { return strings.ToUpper(c.chainName) }
func (c *CosmosIndexer) GetNetworkType() enum.NetworkType { return enum.NetworkTypeCosmos }
func (c *CosmosIndexer) GetNetworkInternalCode() string   { return c.config.InternalCode }

func (c *CosmosIndexer) isMonitoredTransfer(sender, recipient string) bool {
	if c.pubkeyStore == nil {
		return true
	}

	if recipient != "" && c.pubkeyStore.Exist(enum.NetworkTypeCosmos, recipient) {
		return true
	}

	return c.config.TwoWayIndexing &&
		sender != "" &&
		c.pubkeyStore.Exist(enum.NetworkTypeCosmos, sender)
}

func (c *CosmosIndexer) GetLatestBlockNumber(ctx context.Context) (uint64, error) {
	var latest uint64
	err := c.failover.ExecuteWithRetry(ctx, func(client cosmos.CosmosAPI) error {
		height, err := client.GetLatestHeight(ctx)
		latest = height
		return err
	})
	return latest, err
}

func (c *CosmosIndexer) GetBlock(ctx context.Context, number uint64) (*types.Block, error) {
	var (
		blockData   *cosmos.BlockResponse
		blockResult *cosmos.BlockResultsResponse
	)

	if err := c.failover.ExecuteWithRetry(ctx, func(client cosmos.CosmosAPI) error {
		b, err := client.GetBlock(ctx, number)
		blockData = b
		return err
	}); err != nil {
		return nil, fmt.Errorf("get cosmos block %d failed: %w", number, err)
	}

	if err := c.failover.ExecuteWithRetry(ctx, func(client cosmos.CosmosAPI) error {
		r, err := client.GetBlockResults(ctx, number)
		blockResult = r
		return err
	}); err != nil {
		if isMissingFinalizeBlockResponsesError(err) {
			fallback, fallbackErr := c.getBlockResultsByTxLookup(ctx, number, blockData.Block.Data.Txs)
			if fallbackErr != nil {
				return nil, fmt.Errorf(
					"get cosmos block_results %d failed: %w; tx lookup fallback failed: %w",
					number,
					err,
					fallbackErr,
				)
			}
			blockResult = fallback
		} else {
			return nil, fmt.Errorf("get cosmos block_results %d failed: %w", number, err)
		}
	}

	if blockData == nil {
		return nil, fmt.Errorf("cosmos block %d not found", number)
	}

	return c.convertBlock(blockData, blockResult)
}

func (c *CosmosIndexer) GetBlocks(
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

	workers := 1
	if isParallel {
		workers = c.config.Throttle.Concurrency
	}
	return c.getBlocks(ctx, nums, workers)
}

func (c *CosmosIndexer) GetBlocksByNumbers(
	ctx context.Context,
	blockNumbers []uint64,
) ([]BlockResult, error) {
	return c.getBlocks(ctx, blockNumbers, c.config.Throttle.Concurrency)
}

func (c *CosmosIndexer) getBlocks(
	ctx context.Context,
	blockNumbers []uint64,
	workers int,
) ([]BlockResult, error) {
	if len(blockNumbers) == 0 {
		return nil, nil
	}
	if workers <= 0 {
		workers = 1
	}
	workers = min(workers, len(blockNumbers))

	results := make([]BlockResult, len(blockNumbers))

	type job struct {
		index int
		num   uint64
	}

	jobs := make(chan job, workers*2)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				block, err := c.GetBlock(ctx, j.num)
				results[j.index] = BlockResult{
					Number: j.num,
					Block:  block,
				}
				if err != nil {
					results[j.index].Error = &Error{
						ErrorType: ErrorTypeUnknown,
						Message:   err.Error(),
					}
				}
			}
		}()
	}

	go func() {
		defer close(jobs)
		for i, num := range blockNumbers {
			select {
			case <-ctx.Done():
				return
			case jobs <- job{index: i, num: num}:
			}
		}
	}()

	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var firstErr error
	for _, res := range results {
		if res.Error != nil {
			firstErr = fmt.Errorf("block %d: %s", res.Number, res.Error.Message)
			break
		}
	}
	return results, firstErr
}

func (c *CosmosIndexer) IsHealthy() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.GetLatestBlockNumber(ctx)
	return err == nil
}

func (c *CosmosIndexer) convertBlock(
	blockData *cosmos.BlockResponse,
	blockResults *cosmos.BlockResultsResponse,
) (*types.Block, error) {
	height, err := strconv.ParseUint(blockData.Block.Header.Height, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid block height %q: %w", blockData.Block.Header.Height, err)
	}

	ts, err := parseCosmosBlockTime(blockData.Block.Header.Time)
	if err != nil {
		return nil, err
	}
	txHashes, err := hashCosmosTxs(blockData.Block.Data.Txs)
	if err != nil {
		return nil, fmt.Errorf("hash cosmos txs: %w", err)
	}

	txs := c.extractTransferTransactions(
		height,
		blockData.BlockID.Hash,
		ts,
		txHashes,
		blockResults,
	)

	return &types.Block{
		Number:       height,
		Hash:         blockData.BlockID.Hash,
		ParentHash:   blockData.Block.Header.LastBlockID.Hash,
		Timestamp:    ts,
		Transactions: txs,
	}, nil
}

func (c *CosmosIndexer) extractTransferTransactions(
	blockNumber uint64,
	blockHash string,
	timestamp uint64,
	txHashes []string,
	blockResults *cosmos.BlockResultsResponse,
) []types.Transaction {
	if blockResults == nil || len(txHashes) == 0 {
		return nil
	}

	results := blockResults.TxsResults
	limit := min(len(txHashes), len(results))
	if limit == 0 {
		return nil
	}

	transactions := make([]types.Transaction, 0, limit)
	nativeDenom := c.nativeDenom()
	for i := 0; i < limit; i++ {
		txResult := results[i]
		if txResult.Code != 0 {
			continue
		}

		fee := extractCosmosFee(txResult.Events, nativeDenom)
		transfers := extractCosmosTransfers(txResult.Events)
		if ancillaryCoin, ok := extractCosmosAncillaryNativeCoin(txResult.Events, nativeDenom); ok {
			transfers = stripCosmosFeeTransfers(transfers, ancillaryCoin)
		}
		if feeCoin, ok := extractCosmosFeeCoin(txResult.Events, nativeDenom); ok {
			transfers = stripCosmosFeeTransfers(transfers, feeCoin)
		}
		if tipCoin, ok := extractCosmosTipCoin(txResult.Events, nativeDenom); ok {
			transfers = stripCosmosFeeTransfers(transfers, tipCoin)
		}

		feeAssigned := false
		for transferIndex, transfer := range transfers {
			if transfer.sender == "" || transfer.recipient == "" || transfer.amount == "" {
				continue
			}
			if !c.isMonitoredTransfer(transfer.sender, transfer.recipient) {
				continue
			}

			txType, assetAddress := c.classifyDenom(transfer.denom)
			tx := types.Transaction{
				TxHash:        txHashes[i],
				NetworkId:     c.config.NetworkId,
				BlockNumber:   blockNumber,
				BlockHash:     blockHash,
				TransferIndex: fmt.Sprintf("%d:%d", i, transferIndex),
				FromAddress:   transfer.sender,
				ToAddress:     transfer.recipient,
				AssetAddress:  assetAddress,
				Amount:        transfer.amount,
				Type:          txType,
				Timestamp:     timestamp,
				Confirmations: 1,
				Status:        types.StatusConfirmed,
			}

			if !feeAssigned {
				tx.TxFee = fee
				feeAssigned = true
			}

			transactions = append(transactions, tx)
		}
	}

	return transactions
}

type cosmosTransfer struct {
	sender      string
	recipient   string
	amount      string
	denom       string
	source      cosmosTransferSource
	hasMsgIndex bool
}

type cosmosTransferSource uint8

const (
	cosmosTransferSourceBank cosmosTransferSource = iota + 1
	cosmosTransferSourceCW20
)

func extractCosmosTransfers(events []cosmos.Event) []cosmosTransfer {
	events = dropFailedCosmosPacketEvents(events)
	transfers := make([]cosmosTransfer, 0)
	ibcMsgTransferIndexes := extractCosmosIBCMsgTransferIndexes(events)
	hasIBCTransferEvent := hasCosmosEventType(events, "ibc_transfer")
	skipSourceIBCTransfers := hasCosmosEventType(events, "send_packet") && !hasCosmosEventType(events, "recv_packet")
	ibcSourceDenoms := extractCosmosSourceIBCDenoms(events)

	transfers = append(
		transfers,
		extractCosmosBankTransfers(
			events,
			ibcMsgTransferIndexes,
			hasIBCTransferEvent,
			skipSourceIBCTransfers,
			ibcSourceDenoms,
		)...,
	)
	transfers = append(transfers, extractCosmosCW20Transfers(events)...)
	return dedupCosmosTransfers(transfers)
}

func extractCosmosBankTransfers(
	events []cosmos.Event,
	ibcMsgTransferIndexes map[string]struct{},
	hasIBCTransferEvent bool,
	skipSourceIBCTransfers bool,
	ibcSourceDenoms map[string]struct{},
) []cosmosTransfer {
	transfers := make([]cosmosTransfer, 0)

	var packet cosmosPacketData
	for _, event := range events {
		switch event.Type {
		case "recv_packet":
			packet, _ = parseCosmosPacketEvent(event)
			continue
		case "write_acknowledgement":
			packet = cosmosPacketData{}
			continue
		case "transfer":
		default:
			continue
		}

		var (
			senders    []string
			recipients []string
			amounts    []string
			msgIndexes = make(map[string]struct{})
		)

		for _, attr := range event.Attributes {
			key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
			value := strings.TrimSpace(decodeCosmosEventValue(attr.Value))
			if value == "" {
				continue
			}

			switch key {
			case "sender":
				senders = append(senders, value)
			case "recipient":
				recipients = append(recipients, value)
			case "amount":
				amounts = append(amounts, value)
			case "msg_index":
				msgIndexes[value] = struct{}{}
			}
		}

		count := min(len(senders), len(recipients), len(amounts))
		for i := 0; i < count; i++ {
			coins := parseCosmosCoins(amounts[i])
			for _, coin := range coins {
				if shouldSkipIBCSourceTransferCoin(
					msgIndexes,
					ibcMsgTransferIndexes,
					hasIBCTransferEvent,
					skipSourceIBCTransfers,
					coin.Denom,
					ibcSourceDenoms,
				) {
					continue
				}
				sender := senders[i]
				// The bank transfer proves the credit; the packet only names who sent it.
				if packet.Sender != "" && packet.Receiver == recipients[i] && packet.Amount == coin.Amount {
					sender = packet.Sender
				}
				transfers = append(transfers, cosmosTransfer{
					sender:      sender,
					recipient:   recipients[i],
					amount:      coin.Amount,
					denom:       coin.Denom,
					source:      cosmosTransferSourceBank,
					hasMsgIndex: len(msgIndexes) > 0,
				})
			}
		}
	}

	return transfers
}

func stripCosmosFeeTransfers(transfers []cosmosTransfer, feeCoin cosmosCoin) []cosmosTransfer {
	if feeCoin.Amount == "" || feeCoin.Denom == "" {
		return transfers
	}

	filtered := make([]cosmosTransfer, 0, len(transfers))
	removed := false
	for _, transfer := range transfers {
		if !removed &&
			transfer.source == cosmosTransferSourceBank &&
			!transfer.hasMsgIndex &&
			transfer.amount == feeCoin.Amount &&
			normalizeCosmosDenom(transfer.denom) == normalizeCosmosDenom(feeCoin.Denom) {
			removed = true
			continue
		}
		filtered = append(filtered, transfer)
	}

	return filtered
}

type cosmosPacketData struct {
	Amount   string `json:"amount"`
	Denom    string `json:"denom"`
	Receiver string `json:"receiver"`
	Sender   string `json:"sender"`
}

// dropFailedCosmosPacketEvents removes events of packets acknowledged with an error:
// ibc-go can still emit them although their state changes were reverted.
func dropFailedCosmosPacketEvents(events []cosmos.Event) []cosmos.Event {
	kept := make([]cosmos.Event, 0, len(events))
	openPacket, openAt := "", -1
	for _, event := range events {
		switch event.Type {
		case "recv_packet":
			openPacket, openAt = cosmosPacketKey(event), len(kept)
		case "write_acknowledgement":
			if openAt >= 0 && cosmosPacketKey(event) == openPacket {
				if isCosmosErrorAck(event) {
					kept = kept[:openAt]
				}
				openAt = -1
			}
		}
		kept = append(kept, event)
	}
	return kept
}

func cosmosPacketKey(event cosmos.Event) string {
	attrs := cosmosEventAttributes(event)
	return attrs["packet_dst_port"] + "/" + attrs["packet_dst_channel"] + "/" + attrs["packet_sequence"]
}

func isCosmosErrorAck(event cosmos.Event) bool {
	attrs := cosmosEventAttributes(event)
	ack := attrs["packet_ack"]
	if decoded, err := hex.DecodeString(attrs["packet_ack_hex"]); ack == "" && err == nil {
		ack = string(decoded)
	}
	return strings.Contains(strings.ToLower(ack), `"error"`)
}

func parseCosmosPacketEvent(event cosmos.Event) (cosmosPacketData, bool) {
	attrs := cosmosEventAttributes(event)
	return parseCosmosPacketData(attrs["packet_data"], attrs["packet_data_hex"])
}

func cosmosEventAttributes(event cosmos.Event) map[string]string {
	attrs := make(map[string]string, len(event.Attributes))
	for _, attr := range event.Attributes {
		key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
		if value := strings.TrimSpace(decodeCosmosEventValue(attr.Value)); value != "" {
			attrs[key] = value
		}
	}
	return attrs
}

func extractCosmosIBCMsgTransferIndexes(events []cosmos.Event) map[string]struct{} {
	msgIndexes := make(map[string]struct{})
	for _, event := range events {
		if event.Type != "message" {
			continue
		}

		action := ""
		msgIndex := ""
		for _, attr := range event.Attributes {
			key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
			value := strings.TrimSpace(decodeCosmosEventValue(attr.Value))
			if value == "" {
				continue
			}
			switch key {
			case "action":
				action = value
			case "msg_index":
				msgIndex = value
			}
		}

		if action == cosmosIBCTransferMsgAction && msgIndex != "" {
			msgIndexes[msgIndex] = struct{}{}
		}
	}
	return msgIndexes
}

func extractCosmosCW20Transfers(events []cosmos.Event) []cosmosTransfer {
	transfers := make([]cosmosTransfer, 0)

	for _, event := range events {
		if event.Type != "wasm" && !strings.HasPrefix(event.Type, "wasm-") {
			continue
		}

		var contractAddresses []string
		action := ""
		from := ""
		to := ""
		amount := ""

		for _, attr := range event.Attributes {
			key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
			value := strings.TrimSpace(decodeCosmosEventValue(attr.Value))
			if value == "" {
				continue
			}

			switch key {
			case "_contract_address":
				contractAddresses = append(contractAddresses, value)
			case "action":
				action = strings.ToLower(value)
			case "from", "owner":
				from = value
			case "sender":
				// Keep sender as fallback only; explicit "from"/"owner" takes precedence.
				if from == "" {
					from = value
				}
			case "to", "recipient", "receiver":
				to = value
			case "amount", "value":
				amount = value
			}
		}

		amount = strings.TrimSpace(amount)
		// The chain adds _contract_address once; a second one was written by the contract itself.
		if len(contractAddresses) != 1 || from == "" || to == "" || !isCosmosUintString(amount) {
			continue
		}
		if action != "" && !isCW20TransferAction(action) {
			continue
		}

		transfers = append(transfers, cosmosTransfer{
			sender:    from,
			recipient: to,
			amount:    amount,
			denom:     contractAddresses[0],
			source:    cosmosTransferSourceCW20,
		})
	}

	return transfers
}

func isCW20TransferAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "transfer", "transfer_from":
		return true
	default:
		return false
	}
}

func isCosmosUintString(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func shouldSkipIBCSourceTransferCoin(
	msgIndexes map[string]struct{},
	ibcMsgTransferIndexes map[string]struct{},
	hasIBCTransferEvent bool,
	skipSourceIBCTransfers bool,
	coinDenom string,
	ibcSourceDenoms map[string]struct{},
) bool {
	if !skipSourceIBCTransfers {
		return false
	}

	coinDenomKey := normalizeCosmosDenom(coinDenom)
	if len(ibcSourceDenoms) > 0 {
		if _, ok := ibcSourceDenoms[coinDenomKey]; !ok {
			return false
		}
	} else if !hasIBCTransferEvent {
		return false
	}

	if len(ibcMsgTransferIndexes) == 0 {
		return hasIBCTransferEvent
	}

	for msgIndex := range msgIndexes {
		if _, ok := ibcMsgTransferIndexes[msgIndex]; ok {
			return true
		}
	}

	// Some chains omit msg_index in transfer events; if IBC transfer markers exist in
	// the same tx and this event has no index, treat it as source-side noise.
	if len(msgIndexes) == 0 && hasIBCTransferEvent {
		return true
	}

	return false
}

func hasCosmosEventType(events []cosmos.Event, eventType string) bool {
	for _, event := range events {
		if event.Type == eventType {
			return true
		}
	}
	return false
}

func extractCosmosSourceIBCDenoms(events []cosmos.Event) map[string]struct{} {
	denoms := make(map[string]struct{})

	for _, event := range events {
		switch event.Type {
		case "ibc_transfer":
			transferDenom := ""
			amountRaw := ""
			for _, attr := range event.Attributes {
				key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
				value := strings.TrimSpace(decodeCosmosEventValue(attr.Value))
				if value == "" {
					continue
				}

				switch key {
				case "denom":
					transferDenom = value
				case "amount":
					amountRaw = value
				}
			}

			if transferDenom != "" {
				denoms[normalizeCosmosDenom(transferDenom)] = struct{}{}
				continue
			}

			for _, coin := range parseCosmosCoins(amountRaw) {
				denoms[normalizeCosmosDenom(coin.Denom)] = struct{}{}
			}
		case "send_packet":
			packetData, ok := parseCosmosPacketEvent(event)
			if !ok {
				continue
			}

			if packetData.Denom != "" {
				denoms[normalizeCosmosDenom(packetData.Denom)] = struct{}{}
			}
		}
	}

	return denoms
}

func normalizeCosmosDenom(denom string) string {
	return strings.ToLower(strings.TrimSpace(denom))
}

func parseCosmosPacketData(rawJSON, rawHex string) (cosmosPacketData, bool) {
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" && rawHex != "" {
		decoded, err := hex.DecodeString(strings.TrimSpace(rawHex))
		if err == nil {
			rawJSON = string(decoded)
		}
	}

	if rawJSON == "" {
		return cosmosPacketData{}, false
	}

	var data cosmosPacketData
	if err := json.Unmarshal([]byte(rawJSON), &data); err != nil {
		return cosmosPacketData{}, false
	}

	return data, true
}

func dedupCosmosTransfers(transfers []cosmosTransfer) []cosmosTransfer {
	deduped := make([]cosmosTransfer, 0, len(transfers))
	seenByExactKey := make(map[string]int)
	seenByFlowKey := make(map[string]int)

	for _, transfer := range transfers {
		exactKey := strings.ToLower(transfer.sender) + "|" +
			strings.ToLower(transfer.recipient) + "|" +
			transfer.amount + "|" +
			transfer.denom

		if idx, exists := seenByExactKey[exactKey]; exists {
			if cosmosTransferSourcePriority(transfer.source) > cosmosTransferSourcePriority(deduped[idx].source) {
				deduped[idx] = transfer
			}
			continue
		}

		flowKey := strings.ToLower(transfer.recipient) + "|" + transfer.amount + "|" + transfer.denom
		if idx, exists := seenByFlowKey[flowKey]; exists {
			prev := deduped[idx]
			if cosmosTransferSourcePriority(transfer.source) > cosmosTransferSourcePriority(prev.source) {
				delete(seenByExactKey, strings.ToLower(prev.sender)+"|"+strings.ToLower(prev.recipient)+"|"+prev.amount+"|"+prev.denom)
				deduped[idx] = transfer
				seenByExactKey[exactKey] = idx
			}
			continue
		}

		seenByExactKey[exactKey] = len(deduped)
		seenByFlowKey[flowKey] = len(deduped)
		deduped = append(deduped, transfer)
	}

	return deduped
}

func cosmosTransferSourcePriority(source cosmosTransferSource) int {
	switch source {
	case cosmosTransferSourceCW20:
		return 2
	case cosmosTransferSourceBank:
		return 1
	default:
		return 0
	}
}

type cosmosCoin struct {
	Amount string
	Denom  string
}

func parseCosmosCoins(raw string) []cosmosCoin {
	parts := strings.Split(raw, ",")
	coins := make([]cosmosCoin, 0, len(parts))

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		matches := cosmosCoinRegexp.FindStringSubmatch(part)
		if len(matches) != 3 {
			continue
		}

		coins = append(coins, cosmosCoin{
			Amount: matches[1],
			Denom:  matches[2],
		})
	}

	return coins
}

func extractCosmosFee(events []cosmos.Event, nativeDenom string) decimal.Decimal {
	if fee, ok := extractCosmosFeeFromEvent(events, "tx", "fee", nativeDenom); ok {
		return fee
	}
	if fee, ok := extractCosmosFeeFromEvent(events, "fee_pay", "fee", nativeDenom); ok {
		return fee
	}
	return decimal.Zero
}

func extractCosmosFeeCoin(events []cosmos.Event, nativeDenom string) (cosmosCoin, bool) {
	if feeCoin, ok := extractCosmosCoinFromEvent(events, "tx", "fee", nativeDenom); ok {
		return feeCoin, true
	}
	if feeCoin, ok := extractCosmosCoinFromEvent(events, "fee_pay", "fee", nativeDenom); ok {
		return feeCoin, true
	}
	return cosmosCoin{}, false
}

func extractCosmosTipCoin(events []cosmos.Event, nativeDenom string) (cosmosCoin, bool) {
	return extractCosmosCoinFromEvent(events, "tip_pay", "tip", nativeDenom)
}

func extractCosmosAncillaryNativeCoin(events []cosmos.Event, nativeDenom string) (cosmosCoin, bool) {
	feeCoin, hasFee := extractCosmosFeeCoin(events, nativeDenom)
	tipCoin, hasTip := extractCosmosTipCoin(events, nativeDenom)

	switch {
	case hasFee && hasTip:
		if normalizeCosmosDenom(feeCoin.Denom) != normalizeCosmosDenom(tipCoin.Denom) {
			return cosmosCoin{}, false
		}
		feeAmount, err := decimal.NewFromString(feeCoin.Amount)
		if err != nil {
			return cosmosCoin{}, false
		}
		tipAmount, err := decimal.NewFromString(tipCoin.Amount)
		if err != nil {
			return cosmosCoin{}, false
		}
		return cosmosCoin{
			Amount: feeAmount.Add(tipAmount).String(),
			Denom:  feeCoin.Denom,
		}, true
	case hasFee:
		return feeCoin, true
	case hasTip:
		return tipCoin, true
	default:
		return cosmosCoin{}, false
	}
}

func extractCosmosCoinFromEvent(events []cosmos.Event, eventType, keyName, nativeDenom string) (cosmosCoin, bool) {
	for _, event := range events {
		if event.Type != eventType {
			continue
		}
		for _, attr := range event.Attributes {
			key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
			if key != keyName {
				continue
			}

			value := strings.TrimSpace(decodeCosmosEventValue(attr.Value))
			if value == "" {
				continue
			}

			coins := parseCosmosCoins(value)
			if len(coins) == 0 {
				continue
			}
			return pickCosmosFeeCoin(coins, nativeDenom), true
		}
	}
	return cosmosCoin{}, false
}

func extractCosmosFeeFromEvent(events []cosmos.Event, eventType, feeKey, nativeDenom string) (decimal.Decimal, bool) {
	for _, event := range events {
		if event.Type != eventType {
			continue
		}
		for _, attr := range event.Attributes {
			key := strings.ToLower(strings.TrimSpace(decodeCosmosEventValue(attr.Key)))
			if key != feeKey {
				continue
			}

			value := strings.TrimSpace(decodeCosmosEventValue(attr.Value))
			if value == "" {
				continue
			}

			coins := parseCosmosCoins(value)
			if len(coins) == 0 {
				continue
			}
			coin := pickCosmosFeeCoin(coins, nativeDenom)

			fee, err := decimal.NewFromString(coin.Amount)
			if err == nil {
				return normalizeCosmosFee(fee, coin.Denom, nativeDenom), true
			}
		}
	}
	return decimal.Zero, false
}

func pickCosmosFeeCoin(coins []cosmosCoin, nativeDenom string) cosmosCoin {
	if len(coins) == 0 {
		return cosmosCoin{}
	}

	native := normalizeCosmosDenom(nativeDenom)
	if native == "" {
		return coins[0]
	}

	for _, coin := range coins {
		if normalizeCosmosDenom(coin.Denom) == native {
			return coin
		}
	}

	return coins[0]
}

func normalizeCosmosFee(fee decimal.Decimal, feeDenom, nativeDenom string) decimal.Decimal {
	if fee.IsZero() || normalizeCosmosDenom(feeDenom) != normalizeCosmosDenom(nativeDenom) {
		return fee
	}
	if strings.HasPrefix(normalizeCosmosDenom(feeDenom), cosmosMicroDenomPrefix) {
		return fee.Div(decimal.NewFromInt(cosmosMicroDenomScale))
	}
	return fee
}

func decodeCosmosEventValue(raw string) string {
	if raw == "" {
		return ""
	}
	if isReadableText([]byte(raw)) && !shouldDecodeCosmosBase64(raw) {
		return raw
	}

	if decoded, ok := decodeCosmosBase64Text(raw); ok {
		return decoded
	}
	return raw
}

func shouldDecodeCosmosBase64(raw string) bool {
	// Lowercase plain-text values (sender/recipient/transfer/amount) can be valid
	// base64 syntax by accident, so decode only when there is a stronger signal.
	return strings.ContainsAny(raw, "ABCDEFGHIJKLMNOPQRSTUVWXYZ+/=")
}

func decodeCosmosBase64Text(raw string) (string, bool) {
	if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && isReadableText(decoded) {
		return string(decoded), true
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(raw); err == nil && isReadableText(decoded) {
		return string(decoded), true
	}
	return "", false
}

func isReadableText(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}

	for _, r := range string(b) {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			continue
		case r < 32 || r == 127:
			return false
		}
	}
	return true
}

func hashCosmosTxs(encodedTxs []string) ([]string, error) {
	hashes := make([]string, len(encodedTxs))
	for i, encoded := range encodedTxs {
		if encoded == "" {
			return nil, fmt.Errorf("empty tx payload at index %d", i)
		}

		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(encoded)
			if err != nil {
				return nil, fmt.Errorf("decode tx payload at index %d: %w", i, err)
			}
		}

		sum := sha256.Sum256(raw)
		hashes[i] = strings.ToUpper(hex.EncodeToString(sum[:]))
	}
	return hashes, nil
}

func parseCosmosBlockTime(raw string) (uint64, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return 0, fmt.Errorf("invalid block time %q: %w", raw, err)
	}
	return uint64(t.Unix()), nil
}

func (c *CosmosIndexer) classifyDenom(denom string) (constant.TxType, string) {
	nativeDenom := c.nativeDenom()
	if nativeDenom != "" && denom == nativeDenom {
		return constant.TxTypeNativeTransfer, ""
	}
	return constant.TxTypeTokenTransfer, denom
}

func (c *CosmosIndexer) nativeDenom() string {
	return strings.TrimSpace(c.config.NativeDenom)
}

func (c *CosmosIndexer) getBlockResultsByTxLookup(
	ctx context.Context,
	height uint64,
	encodedTxs []string,
) (*cosmos.BlockResultsResponse, error) {
	hashes, err := hashCosmosTxs(encodedTxs)
	if err != nil {
		return nil, fmt.Errorf("hash cosmos txs for lookup: %w", err)
	}
	if len(hashes) == 0 {
		return &cosmos.BlockResultsResponse{
			Height:     strconv.FormatUint(height, 10),
			TxsResults: []cosmos.TxResult{},
		}, nil
	}

	workers := c.config.Throttle.Concurrency
	if workers <= 0 {
		workers = 1
	}
	workers = min(workers, len(hashes))

	type job struct {
		index int
		hash  string
	}

	results := make([]cosmos.TxResult, len(hashes))
	errs := make([]error, len(hashes))
	jobs := make(chan job, workers*2)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				var txResp *cosmos.TxResponse
				err := c.failover.ExecuteWithRetry(ctx, func(client cosmos.CosmosAPI) error {
					resp, err := client.GetTxByHash(ctx, j.hash)
					txResp = resp
					return err
				})
				if err != nil {
					errs[j.index] = fmt.Errorf("lookup tx %s: %w", j.hash, err)
					continue
				}
				if txResp == nil {
					errs[j.index] = fmt.Errorf("lookup tx %s: empty response", j.hash)
					continue
				}

				results[j.index] = txResp.TxResult
			}
		}()
	}

	go func() {
		defer close(jobs)
		for i, hash := range hashes {
			select {
			case <-ctx.Done():
				return
			case jobs <- job{index: i, hash: hash}:
			}
		}
	}()

	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	return &cosmos.BlockResultsResponse{
		Height:     strconv.FormatUint(height, 10),
		TxsResults: results,
	}, nil
}

func isMissingFinalizeBlockResponsesError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not persisting finalize block responses")
}
