package events

import (
	"encoding/json"

	"gorm.io/gorm"

	"github.com/fystack/multichain-indexer/pkg/common/types"
)

// PostgresSchema is the outbox the self-host mode writes instead of NATS; consumers poll it by id.
const PostgresSchema = `CREATE TABLE IF NOT EXISTS indexer_events (
    id              BIGSERIAL PRIMARY KEY,
    topic           VARCHAR(32) NOT NULL,
    chain           VARCHAR(128) NOT NULL,
    idempotency_key VARCHAR(255) UNIQUE,
    payload         JSONB NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
)`

const (
	TopicTransfer = "transfer"
	TopicUTXO     = "utxo"
	TopicEvent    = "event"
)

type postgresEmitter struct {
	db *gorm.DB
}

// NewPostgresEmitter writes events to indexer_events, so a self-hosted indexer needs no NATS.
func NewPostgresEmitter(db *gorm.DB) (Emitter, error) {
	if err := db.Exec(PostgresSchema).Error; err != nil {
		return nil, err
	}
	return &postgresEmitter{db: db}, nil
}

func (e *postgresEmitter) insert(topic, chain, key string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var idem any
	if key != "" {
		idem = key
	}
	return e.db.Exec(`INSERT INTO indexer_events (topic, chain, idempotency_key, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT (idempotency_key) DO NOTHING`, topic, chain, idem, string(data)).Error
}

func (e *postgresEmitter) EmitBlock(chain string, block *types.Block) error { return nil }

func (e *postgresEmitter) EmitTransaction(chain string, tx *types.Transaction) error {
	return e.insert(TopicTransfer, chain, tx.Hash(), tx)
}

func (e *postgresEmitter) EmitUTXO(chain string, utxo *types.UTXOEvent) error {
	return e.insert(TopicUTXO, chain, utxo.Hash(), utxo)
}

func (e *postgresEmitter) EmitError(chain string, err error) error { return nil }

func (e *postgresEmitter) Emit(event IndexerEvent) error {
	return e.insert(TopicEvent, event.Chain, "", event)
}

func (e *postgresEmitter) Close() {}
