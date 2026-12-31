package events

import (
	"os"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/fystack/multichain-indexer/pkg/common/types"
)

// Needs a scratch Postgres: INDEXER_TEST_DATABASE_URL=postgres://... go test ./pkg/events/
func TestPostgresEmitterWritesOncePerTransfer(t *testing.T) {
	url := os.Getenv("INDEXER_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("INDEXER_TEST_DATABASE_URL not set")
	}
	db, err := gorm.Open(postgres.Open(url), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`DROP TABLE IF EXISTS indexer_events`)
	e, err := NewPostgresEmitter(db)
	if err != nil {
		t.Fatal(err)
	}
	tx := &types.Transaction{TxHash: "0xabc", NetworkId: "local_evm", ToAddress: "0x1", Amount: "5", BlockNumber: 3}
	for i := 0; i < 2; i++ {
		if err := e.EmitTransaction("LOCAL_EVM", tx); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	db.Raw(`SELECT count(*) FROM indexer_events WHERE topic = 'transfer' AND payload->>'txHash' = '0xabc'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d rows for one transfer, want 1", n)
	}
}
