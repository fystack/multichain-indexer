package indexer

import (
	"testing"

	"github.com/fystack/multichain-indexer/internal/rpc/solana"
	"github.com/fystack/multichain-indexer/pkg/common/enum"
	"github.com/fystack/multichain-indexer/pkg/common/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type watchedAddresses map[string]bool

func (w watchedAddresses) Exist(_ enum.NetworkType, address string) bool { return w[address] }

func (w watchedAddresses) ExistBatch(_ enum.NetworkType, addresses []string) []bool {
	out := make([]bool, len(addresses))
	for i, address := range addresses {
		out[i] = w[address]
	}
	return out
}

type solCredit struct{ To, Asset, Amount string }

func solMintBalance(accountIndex uint64, mint, owner, amount string) solana.TokenBalance {
	tb := solana.TokenBalance{AccountIndex: accountIndex, Mint: mint, Owner: owner}
	tb.UiTokenAmount.Amount = amount
	return tb
}

func solTokenIx(kind, amount string) solana.Instruction {
	info := map[string]any{"source": "srcAcc", "destination": "dstAcc"}
	if kind == "transfer" {
		info["amount"] = amount
	} else {
		info["mint"] = "mintF"
		info["tokenAmount"] = map[string]any{"amount": amount}
	}
	return solana.Instruction{
		Program: "spl-token", ProgramId: solanaTokenProgramID,
		Parsed: map[string]any{"type": kind, "info": info},
	}
}

func solTokenBlock(pre, post []solana.TokenBalance, ixs ...solana.Instruction) *solana.GetBlockResult {
	tx := solana.BlockTxn{Meta: &solana.TxnMeta{PreTokenBalances: pre, PostTokenBalances: post}}
	tx.Transaction.Signatures = []string{"sig"}
	tx.Transaction.Message.AccountKeys = []solana.AccountKey{{Pubkey: "srcAcc"}, {Pubkey: "dstAcc"}}
	tx.Transaction.Message.Instructions = ixs
	return &solana.GetBlockResult{Transactions: []solana.BlockTxn{tx}}
}

func TestSolanaAccountReopenedMidTransaction(t *testing.T) {
	type balances = []solana.TokenBalance
	const source, dest = 0, 1

	cases := []struct {
		name      string
		plain     bool // Transfer, which does not name the mint
		pre, post balances
		credited  []solCredit
	}{
		{
			name: "destination reopened under the attacker",
			pre:  balances{solMintBalance(source, "mintF", "attacker", "1000"), solMintBalance(dest, "mintF", "victim", "0")},
			post: balances{solMintBalance(source, "mintF", "attacker", "0"), solMintBalance(dest, "mintF", "attacker", "1000")},
		},
		{
			name: "destination reopened under the attacker, then closed",
			pre:  balances{solMintBalance(source, "mintF", "attacker", "1000"), solMintBalance(dest, "mintF", "victim", "0")},
			post: balances{solMintBalance(source, "mintF", "attacker", "1000")},
		},
		{
			name: "destination emptied, then handed to the victim",
			pre:  balances{solMintBalance(source, "mintF", "attacker", "1000")},
			post: balances{solMintBalance(source, "mintF", "attacker", "1000"), solMintBalance(dest, "mintF", "victim", "0")},
		},
		{
			name: "destination emptied, then reopened for the victim with a fake mint",
			pre:  balances{solMintBalance(source, "mintF", "attacker", "1000")},
			post: balances{solMintBalance(source, "mintF", "attacker", "1000"), solMintBalance(dest, "fake", "victim", "1000")},
		},
		{
			name:     "source of a fake token reopened as a real mint credits the fake token",
			plain:    true,
			pre:      balances{solMintBalance(source, "fake", "attacker", "1000"), solMintBalance(dest, "fake", "victim", "0")},
			post:     balances{solMintBalance(source, "mintF", "attacker", "0"), solMintBalance(dest, "fake", "victim", "1000")},
			credited: []solCredit{{"victim", "fake", "1000"}},
		},
		{
			name:     "balance of a previous mint does not reduce a real deposit",
			pre:      balances{solMintBalance(source, "mintF", "attacker", "1000"), solMintBalance(dest, "fake", "victim", "400")},
			post:     balances{solMintBalance(source, "mintF", "attacker", "0"), solMintBalance(dest, "mintF", "victim", "1000")},
			credited: []solCredit{{"victim", "mintF", "1000"}},
		},
		{
			name: "unreadable balance credits nothing",
			pre:  balances{solMintBalance(source, "mintF", "attacker", "1000"), solMintBalance(dest, "mintF", "victim", "bad")},
			post: balances{solMintBalance(source, "mintF", "attacker", "0"), solMintBalance(dest, "mintF", "victim", "1000")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ix := solTokenIx("transferChecked", "1000")
			if tc.plain {
				ix = solTokenIx("transfer", "1000")
			}
			idx := newTestSolanaIndexer()
			idx.pubkeyStore = watchedAddresses{"victim": true}
			got := idx.extractSolanaTransfers("solana-mainnet", 1, 0, solTokenBlock(tc.pre, tc.post, ix))

			var credited []solCredit
			for _, tx := range got {
				credited = append(credited, solCredit{tx.ToAddress, tx.AssetAddress, tx.Amount})
			}
			assert.Equal(t, tc.credited, credited)
		})
	}
}

func TestSolanaCreditsCappedAtBalanceGrowth(t *testing.T) {
	block := solTokenBlock(
		[]solana.TokenBalance{solMintBalance(0, "mintF", "sender", "200"), solMintBalance(1, "mintF", "victim", "5")},
		[]solana.TokenBalance{solMintBalance(0, "mintF", "sender", "0"), solMintBalance(1, "mintF", "victim", "195")},
		solTokenIx("transferChecked", "100"), solTokenIx("transferChecked", "100"),
	)
	idx := newTestSolanaIndexer()
	got := idx.extractSolanaTransfers("solana-mainnet", 1, 0, block)

	require.Len(t, got, 2)
	assert.Equal(t, "100", got[0].Amount)
	assert.Equal(t, "90", got[1].Amount)
	assert.Equal(t, "100", idx.NormalizeForDirection(got[1], types.DirectionOut).Amount, "the sender is debited the full amount")
}
