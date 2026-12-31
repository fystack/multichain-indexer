package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alecthomas/kong"
	"gorm.io/gorm"

	"github.com/fystack/multichain-indexer/internal/status"
	"github.com/fystack/multichain-indexer/internal/worker"
	"github.com/fystack/multichain-indexer/pkg/addressbloomfilter"
	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/fystack/multichain-indexer/pkg/common/enum"
	"github.com/fystack/multichain-indexer/pkg/common/logger"
	"github.com/fystack/multichain-indexer/pkg/events"
	"github.com/fystack/multichain-indexer/pkg/infra"
	"github.com/fystack/multichain-indexer/pkg/kvstore"
)

type CLI struct {
	Index IndexCmd `cmd:"" help:"Start the multi-chain transaction indexer with configurable worker modes."`
}

type IndexCmd struct {
	// Core configuration
	ConfigPath string `help:"Path to configuration file containing chain and worker settings." default:"configs/config.yaml" short:"c" name:"config"`

	// Chain selection
	Chains []string `help:"Specific blockchain chains to index (comma-separated). If not specified, all configured chains will be indexed." sep:"," short:"n" name:"chains" placeholder:"ethereum,polygon"`

	// Logging
	Debug bool `help:"Enable debug-level logging for detailed troubleshooting information." short:"d" name:"debug"`

	// Worker modes (these can override config settings)
	EnableCatchup bool `help:"Enable catchup worker to process historical blocks alongside regular indexing. Overrides config setting." name:"catchup"`
	EnableManual  bool `help:"Enable manual worker for processing specific block ranges via Redis queue. Overrides config setting."     name:"manual"`

	// Block starting point
	FromLatest bool `help:"Start indexing from the latest blockchain block instead of configured starting points. Useful for fresh deployments." name:"from-latest"`
}

func (c *IndexCmd) Run() error {
	runIndexer(c.Chains, c.ConfigPath, c.Debug, c.EnableManual, c.EnableCatchup, c.FromLatest)
	return nil
}

func main() {
	var cli CLI
	ctx := kong.Parse(
		&cli,
		kong.Name("transaction-indexer"),
		kong.Description(
			"Multi-chain blockchain transaction indexer with support for regular, catchup, manual, and rescanner worker modes.",
		),
		kong.UsageOnError(),
		kong.Vars{
			"version": "1.0.0", // You can add version info
		},
	)
	err := ctx.Run()
	ctx.FatalIfErrorf(err)
}

func runIndexer(chains []string, configPath string, debug, manual, catchup, fromLatest bool) {
	ctx := context.Background()
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed to load configuration:", err)
		os.Exit(1)
	}

	if err := logger.InitFromConfig(cfg.Logging.Mode, cfg.Logging.Format, debug); err != nil {
		fmt.Fprintln(os.Stderr, "Failed to initialize logger:", err)
		os.Exit(1)
	}
	logger.Info("Config loaded", "environment", cfg.Environment)

	services := cfg.Services
	// Redis is optional (self-host), except for the parts that keep their state in it.
	var redisClient infra.RedisClient
	if services.Redis.URL != "" {
		logger.Info("Connecting to redis", "url", services.Redis.URL, "environment", cfg.Environment, "mtls", services.Redis.MTLS)
		redisClient, err = infra.NewRedisClient(services.Redis.URL, services.Redis.Password, string(cfg.Environment), services.Redis.MTLS)
		if err != nil {
			logger.Fatal("Create redis client failed", "err", err)
		}
		logger.Info("Redis connection established")
	} else if services.Bloomfilter != nil && services.Bloomfilter.Type == enum.BFBackendRedis {
		logger.Fatal("services.redis.url is required when bloomfilter.type is redis")
	} else if manual || services.Worker.Manual.Enabled {
		logger.Fatal("services.redis.url is required for the manual worker")
	} else {
		logger.Info("Redis skipped - not configured")
	}

	// start db (optional)
	var db *gorm.DB
	if services.Database != nil {
		db, err = infra.NewDBConnection(services.Database.URL, string(cfg.Environment))
		if err != nil {
			logger.Fatal("Create db connection failed", "err", err)
		}
		logger.Info("Database connection established")
	} else {
		logger.Info("Database connection skipped - not configured")
	}

	// start kvstore
	logger.Info("Opening kvstore", "type", services.KVS.Type)
	kvstore, err := kvstore.NewFromConfig(services.KVS)
	if err != nil {
		logger.Fatal("Create kvstore failed", "err", err)
	}
	defer kvstore.Close()

	emitter, closeEmitter, err := newEmitter(services, string(cfg.Environment), db)
	if err != nil {
		logger.Fatal("Create event emitter failed", "err", err)
	}
	defer closeEmitter()

	// If no chains specified, use all configured chains
	if len(chains) == 0 {
		chains = cfg.Chains.EnabledNames()
		logger.Info("No chains specified, using enabled configured chains", "chains", chains)
	} else {
		logger.Info("Indexing specified chains", "chains", chains)
	}

	// Validate chains
	if err := cfg.Chains.Validate(chains); err != nil {
		logger.Fatal("Validate chains failed", "err", err)
	}

	// Override from_latest from CLI if requested
	if fromLatest {
		cfg.Chains.OverrideFromLatest(chains)
		logger.Info("Starting from latest block for all specified chains", "chains", chains)
	}

	networkTypes := cfg.Chains.NetworkTypes(chains)

	// start address bloom filter (Initialize is optional)
	var addressBF addressbloomfilter.WalletAddressBloomFilter
	if services.Bloomfilter != nil && db != nil {
		addressBF = addressbloomfilter.NewBloomFilter(*services.Bloomfilter, db, redisClient)
		if err := addressBF.Initialize(ctx, networkTypes); err != nil {
			logger.Fatal("Address bloom filter init failed", "err", err)
		}
		logger.Info("Address bloom filter initialized")
	} else if services.Bloomfilter != nil {
		// Create bloom filter instance even without database, but skip initialization
		addressBF = addressbloomfilter.NewBloomFilter(*services.Bloomfilter, db, redisClient)
		logger.Info("Address bloom filter created (initialization skipped - no database)")
	} else {
		logger.Info("Address bloom filter skipped - not configured")
	}

	// Build bloom sync config if enabled
	var bloomSyncCfg *worker.BloomSyncConfig
	if services.Bloomfilter != nil && services.Bloomfilter.Sync.Enabled && db != nil {
		c := worker.NewBloomSyncConfig(services.Bloomfilter.Sync)
		c.NetworkTypes = networkTypes
		bloomSyncCfg = &c
	}

	// Create manager with all workers using factory
	managerCfg := worker.ManagerConfig{
		Chains:        chains,
		EnableCatchup: catchup,
		EnableManual:  manual,
		BloomSync:     bloomSyncCfg,
	}

	manager := worker.CreateManagerWithWorkers(
		ctx,
		cfg,
		kvstore,
		db,
		addressBF,
		emitter,
		redisClient,
		managerCfg,
	)

	healthServer := startHealthServer(cfg.Services.Port, cfg, manager)

	// Start all workers
	logger.Info("Starting all workers")
	manager.Start()

	logger.Info("🚀 Transaction indexer is running... Press Ctrl+C to stop")
	waitForShutdown()

	logger.Info("Shutting down indexer...")

	// Stop workers first so health endpoint can report during drain
	manager.Stop()

	// Then shutdown health server
	if healthServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := healthServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("Health server shutdown failed", "error", err)
		} else {
			logger.Info("Health server stopped gracefully")
		}
	}

	logger.Info("Indexer stopped gracefully")
}

// newEmitter publishes to NATS when it is configured; without it (self-host) events go to the indexer_events table.
func newEmitter(services config.Services, environment string, db *gorm.DB) (events.Emitter, func(), error) {
	if services.Nats.URL == "" {
		if db == nil {
			return nil, nil, fmt.Errorf("services.database.url is required when services.nats.url is empty")
		}
		logger.Info("NATS skipped - writing events to Postgres table indexer_events")
		emitter, err := events.NewPostgresEmitter(db)
		if err != nil {
			return nil, nil, err
		}
		return emitter, emitter.Close, nil
	}
	logger.Info("Connecting to NATS", "url", services.Nats.URL)
	natsConn, err := infra.GetNATSConnection(services.Nats, environment)
	if err != nil {
		return nil, nil, err
	}
	logger.Info("NATS connection established")
	eventQueue := infra.NewNATsMessageQueueManager("transfer", []string{"transfer.event.*"}, natsConn).NewMessageQueue("dispatch")
	utxoQueue := infra.NewNATsMessageQueueManager("utxo", []string{"utxo.event.*"}, natsConn).NewMessageQueue("dispatch")
	emitter := events.NewEmitter(eventQueue, utxoQueue, services.Nats.SubjectPrefix)
	return emitter, func() {
		emitter.Close()
		natsConn.Close()
	}, nil
}

type HealthResponse struct {
	Status    string    `json:"status"`
	Timestamp time.Time `json:"timestamp"`
	Version   string    `json:"version"`
}

func startHealthServer(port int, cfg *config.Config, manager *worker.Manager) *http.Server {
	mux := http.NewServeMux()

	version := cfg.Version
	if version == "" {
		version = "1.0.0" // fallback version
	}

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		response := HealthResponse{
			Status:    "ok",
			Timestamp: time.Now().UTC(),
			Version:   version,
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(response)
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		response := status.StatusResponse{
			Timestamp: time.Now().UTC(),
			Version:   version,
			Networks:  []status.NetworkStatus{},
		}
		if manager != nil {
			response = manager.StatusSnapshot(version)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(response)
	})

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: mux,
	}

	go func() {
		logger.Info("Health check server started", "port", port, "endpoints", []string{"/health", "/status"})
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("Health server failed to start", "error", err)
		}
	}()

	return server
}

func waitForShutdown() {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
}
