package indexer

import (
	"testing"

	"github.com/fystack/multichain-indexer/internal/rpc/cosmos"
	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/stretchr/testify/assert"
)

func cosmosTestEvent(eventType string, attrs ...string) cosmos.Event {
	event := cosmos.Event{Type: eventType}
	for i := 0; i < len(attrs); i += 2 {
		event.Attributes = append(event.Attributes, cosmos.EventAttribute{Key: attrs[i], Value: attrs[i+1]})
	}
	return event
}

func TestCosmosCreditsOnlyProvenTransfers(t *testing.T) {
	const (
		victim = "osmo1victim"
		atom   = "ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"
	)
	recv := func(sequence, data string) cosmos.Event {
		return cosmosTestEvent("recv_packet", "packet_data", data, "packet_sequence", sequence,
			"packet_dst_port", "transfer", "packet_dst_channel", "channel-9", "msg_index", "0")
	}
	ack := func(sequence, data string) cosmos.Event {
		return cosmosTestEvent("write_acknowledgement", "packet_ack", data, "packet_sequence", sequence,
			"packet_dst_port", "transfer", "packet_dst_channel", "channel-9", "msg_index", "0")
	}
	bank := func(amount string) cosmos.Event {
		return cosmosTestEvent("transfer", "recipient", victim, "sender", "osmo1module", "amount", amount, "msg_index", "0")
	}
	cw20 := func(extraKey, extraValue string) cosmos.Event {
		return cosmosTestEvent("wasm", "_contract_address", "osmo1evilcontract", extraKey, extraValue,
			"action", "transfer", "from", "osmo1evil", "to", victim, "amount", "1000")
	}
	const okAck, errAck = `{"result":"AQ=="}`, `{"error":"ABCI code: 5"}`

	cases := map[string]struct {
		events []cosmos.Event
		want   []string
	}{
		"forwarded packet that never paid the receiver": {
			events: []cosmos.Event{recv("1", `{"amount":"1000","denom":"wasm.a/channel-0/uosmo","receiver":"osmo1victim","sender":"evil"}`)},
		},
		"packet denom is ignored": {
			events: []cosmos.Event{recv("1", `{"amount":"1000","denom":"`+atom+`","receiver":"osmo1victim","sender":"evil"}`), bank("1000ibc/EVIL"), ack("1", okAck)},
			want:   []string{"evil|1000|ibc/EVIL"},
		},
		"packet amount is ignored": {
			events: []cosmos.Event{recv("1", `{"amount":"0144","denom":"wasm.a/channel-0/uosmo","receiver":"osmo1victim","sender":"evil"}`), bank("100uosmo"), ack("1", okAck)},
			want:   []string{"osmo1module|100|"},
		},
		"failed packet followed by a successful one in the same message": {
			events: []cosmos.Event{
				recv("1", `{"amount":"1000","denom":"uosmo","receiver":"osmo1victim","sender":"evil"}`), bank("1000uosmo"), ack("1", errAck),
				recv("2", `{"amount":"1","denom":"junk","receiver":"osmo1other","sender":"evil"}`), ack("2", okAck),
			},
		},
		"error for an older packet keeps the open one": {
			events: []cosmos.Event{
				recv("2", `{"amount":"1000","denom":"uosmo","receiver":"osmo1victim","sender":"cosmos1a"}`), bank("1000uosmo"), ack("1", errAck),
			},
			want: []string{"cosmos1a|1000|"},
		},
		"contract naming another asset": {
			events: []cosmos.Event{cw20("contract_address", atom)},
			want:   []string{"osmo1evil|1000|osmo1evilcontract"},
		},
		"contract writing an encoded _contract_address": {
			events: []cosmos.Event{cw20(b64("_contract_address"), "uosmo")},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			idx := &CosmosIndexer{
				config:      config.ChainConfig{NativeDenom: "uosmo"},
				pubkeyStore: mockCosmosPubkeyStore{addresses: map[string]struct{}{victim: {}}},
			}
			results := &cosmos.BlockResultsResponse{TxsResults: []cosmos.TxResult{{Events: tc.events}}}

			var got []string
			for _, tx := range idx.extractTransferTransactions(1, "hash", 1, []string{"tx"}, results) {
				got = append(got, tx.FromAddress+"|"+tx.Amount+"|"+tx.AssetAddress)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
