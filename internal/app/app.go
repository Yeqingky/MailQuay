package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/auth"
	"github.com/Yeqingky/MailQuay/internal/compose"
	"github.com/Yeqingky/MailQuay/internal/config"
	"github.com/Yeqingky/MailQuay/internal/crypto"
	"github.com/Yeqingky/MailQuay/internal/events"
	"github.com/Yeqingky/MailQuay/internal/httpapi"
	"github.com/Yeqingky/MailQuay/internal/mailbox"
	"github.com/Yeqingky/MailQuay/internal/mailsession"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/netpace"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/push"
	"github.com/Yeqingky/MailQuay/internal/search"
	"github.com/Yeqingky/MailQuay/internal/settings"
	"github.com/Yeqingky/MailQuay/internal/storage"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
	syncservice "github.com/Yeqingky/MailQuay/internal/sync"
)

// dialInterval spaces connection attempts to the same mail host. Providers
// throttle and risk-control clients by connection rate, so background work is
// paced by the remote endpoint instead of local concurrency alone.
const dialInterval = 2 * time.Second

// App is the assembled server process.
type App struct {
	cfg       *config.Config
	logger    *slog.Logger
	store     *store.Store
	blobs     *storage.Store
	index     *search.Index
	hub       *events.Hub
	settings  *settings.Service
	push      *push.Service
	sync      *syncservice.Service
	compose   *compose.Service
	sessions  *mailsession.Pool
	messages  *message.Service
	accounts  *account.Service
	server    *http.Server
	indexer   *Indexer
	closeOnce sync.Once
	purges    sync.WaitGroup
}

// New assembles all dependencies.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	logger, levelVar, logs := platform.NewLoggerLevel(cfg.LogLevel, cfg.LogFormat)
	cipher, err := crypto.NewFromBase64(cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	st, err := store.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	if err := st.ClearDeletedAccountSecrets(ctx); err != nil {
		st.Close()
		return nil, fmt.Errorf("clear deleted account secrets: %w", err)
	}
	blobs, err := storage.New(cfg.DataDir)
	if err != nil {
		st.Close()
		return nil, err
	}
	index, err := search.Open(cfg.SearchPath)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("open search index: %w", err)
	}
	resources := platform.DetectResources()
	logger.Info("resource limits detected", "cpus", resources.CPUs, "memory_bytes", resources.MemoryBytes,
		"cgroup_version", resources.CgroupVersion, "cpu_source", resources.CPUSource, "memory_source", resources.MemorySource)
	settingsSvc := settings.NewService(st, resources, cipher, settings.Bootstrap{
		LogLevel: cfg.LogLevel,
	})
	var sessions *mailsession.Pool
	settingsSvc.OnChange = func(values settings.Values) {
		levelVar.Set(platform.ParseLevel(values.LogLevel))
		index.SetQueryLimit(settings.EffectiveConcurrency(values, settingsSvc.Resources()).SearchConcurrency)
		if sessions != nil {
			sessions.Configure(time.Duration(values.IMAPWorkIdleTimeoutSeconds) * time.Second)
		}
	}
	snap, err := settingsSvc.Get(ctx)
	if err != nil {
		index.Close()
		st.Close()
		return nil, err
	}
	index.SetQueryLimit(snap.Effective.SearchConcurrency)
	logger.Info("concurrency", "sync", snap.Effective.SyncConcurrency, "fetch", snap.Effective.FetchConcurrency,
		"search", snap.Effective.SearchConcurrency, "index_batch", snap.Effective.IndexBatchSize)

	hub := events.NewHub()
	pushSvc, err := push.New(st, settingsSvc, logger, cfg.DataDir, cfg.VAPIDSubject)
	if err != nil {
		index.Close()
		st.Close()
		return nil, err
	}
	pacer := netpace.New(dialInterval)
	sessions = mailsession.NewPool(time.Duration(snap.Values.IMAPWorkIdleTimeoutSeconds) * time.Second)
	accounts := account.NewService(st, cipher, logger)
	accounts.SetSettings(settingsSvc)
	accounts.SetPacer(pacer)
	accounts.SetSessions(sessions)
	mailboxes := mailbox.NewService(st)
	messages := message.NewService(st, hub, blobs, logger)
	if removed, err := messages.CleanupMovedDuplicates(ctx); err != nil {
		logger.Warn("clean moved duplicates", "error", err)
	} else if removed > 0 {
		logger.Info("removed duplicate moved messages", "count", removed)
	}
	threadRebuildKey := "thread_rebuild_version"
	const threadRebuildVersion = 1
	needsThreadRebuild := true
	if row, err := st.GetSetting(ctx, threadRebuildKey); err == nil {
		var stored int
		if err := json.Unmarshal(row.Value, &stored); err == nil && stored == threadRebuildVersion {
			needsThreadRebuild = false
		}
	}
	if needsThreadRebuild {
		if rebuilt, err := messages.RebuildThreads(ctx); err != nil {
			logger.Warn("rebuild message threads", "error", err)
		} else {
			raw, _ := json.Marshal(threadRebuildVersion)
			if err := st.UpsertSetting(ctx, sqlcgen.UpsertSettingParams{Key: threadRebuildKey, Value: raw}); err != nil {
				logger.Warn("store thread rebuild version", "error", err)
			}
			if rebuilt > 0 {
				logger.Info("rebuilt message threads", "messages", rebuilt)
			}
		}
	}
	composeSvc := compose.NewService(st, accounts, settingsSvc, messages, blobs, hub, logger, pacer, sessions)
	syncSvc := syncservice.NewService(st, cfg, logger, hub, blobs, accounts, mailboxes, messages, settingsSvc, pacer, sessions)

	indexer := NewIndexer(st, index, blobs, hub, settingsSvc, logger)
	mappingKey := "search_mapping_version"
	if row, err := st.GetSetting(ctx, mappingKey); err == nil {
		var stored uint
		if err := json.Unmarshal(row.Value, &stored); err == nil && stored != search.MappingVersion() {
			go func() {
				if err := indexer.Rebuild(context.Background(), true, time.Time{}, nil); err != nil {
					logger.Error("rebuild search index", "error", err)
					return
				}
				raw, _ := json.Marshal(search.MappingVersion())
				_ = st.UpsertSetting(context.Background(), sqlcgen.UpsertSettingParams{Key: mappingKey, Value: raw})
				logger.Info("search index rebuilt", "mapping_version", search.MappingVersion())
			}()
		}
	} else {
		raw, _ := json.Marshal(search.MappingVersion())
		_ = st.UpsertSetting(ctx, sqlcgen.UpsertSettingParams{Key: mappingKey, Value: raw})
	}

	accounts.OnCreated = func(ctx context.Context, accountID uuid.UUID) { syncSvc.TriggerAccount(accountID) }
	accounts.OnUpdated = func(ctx context.Context, accountID uuid.UUID) {
		if err := mailboxes.ApplySpecialFolders(ctx, accountID); err != nil {
			logger.Warn("apply special folders", "account", accountID, "error", err)
		}
		hub.Publish("account.updated", map[string]any{"accountId": accountID.String()})
		composeSvc.ForgetAccount(accountID)
		syncSvc.AccountUpdated(accountID)
		hub.Publish("mailbox.updated", map[string]any{"accountId": accountID.String()})
	}
	accounts.OnScope = func(ctx context.Context, accountID uuid.UUID) { syncSvc.ReconcileScope(ctx, accountID) }
	messages.AttachmentLimit = settingsSvc.MaxAttachmentBytes
	messages.OnArchive = func(ctx context.Context, entry sqlcgen.LocalArchive) error {
		return indexer.IndexArchive(ctx, entry)
	}

	authSvc, err := setupAuth(ctx, st, settingsSvc, cfg, logger)
	if err != nil {
		index.Close()
		st.Close()
		return nil, err
	}
	server := httpapi.NewServer(st, cfg, authSvc, accounts, mailboxes, messages, composeSvc, settingsSvc, syncSvc, index, indexer.StartRebuild, hub, blobs, logger, cipher, logs, pushSvc)
	handler := httpapi.NewRouter(server, hub, logger)
	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	app := &App{
		cfg: cfg, logger: logger, store: st, blobs: blobs, index: index, hub: hub,
		settings: settingsSvc, push: pushSvc, sync: syncSvc, compose: composeSvc, messages: messages,
		accounts: accounts, sessions: sessions, server: httpServer, indexer: indexer,
	}
	accounts.OnDeleted = func(_ context.Context, accountID uuid.UUID) {
		syncSvc.ForgetAccount(accountID)
		composeSvc.ForgetAccount(accountID)
		// Request cancellation must not interrupt a committed account removal.
		app.purges.Go(func() {
			purgeCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			defer cancel()
			purgeAccount(purgeCtx, st, hub, settingsSvc, accountID, logger)
		})
	}
	return app, nil
}

func setupAuth(ctx context.Context, st *store.Store, settingsSvc *settings.Service, cfg *config.Config, logger *slog.Logger) (*auth.Service, error) {
	needs, err := st.CountUsers(ctx)
	if err != nil {
		return nil, err
	}
	token := cfg.SetupToken
	if needs == 0 && token == "" {
		buf := make([]byte, 24)
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		token = base64.RawURLEncoding.EncodeToString(buf)
		path, err := writeSetupToken(cfg.DataDir, token)
		if err != nil {
			return nil, err
		}
		logger.Warn("setup token generated; open /setup and read the token file", "path", path)
	} else if needs == 0 && token != "" {
		logger.Warn("setup token configured; open /setup", "source", "MAILQUAY_SETUP_TOKEN")
	}
	return auth.NewService(st, settingsSvc, logger, token), nil
}

// writeSetupToken stores the generated one-time token under the data directory
// so it never appears in container logs. The file is readable by the runtime
// user only.
func writeSetupToken(dataDir, token string) (string, error) {
	path := config.SetupTokenPath(dataDir)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write setup token: %w", err)
	}
	return path, nil
}

// Run starts background workers and serves HTTP until the context is cancelled.
func (a *App) Run(ctx context.Context) error {
	go a.push.Run(ctx, a.hub)
	a.sync.Start(ctx)
	indexCtx, cancelIndex := context.WithCancel(ctx)
	defer cancelIndex()
	go a.indexer.Run(indexCtx)
	go a.compose.Run(ctx)
	go a.push.Run(ctx, a.hub)
	go a.cleanupLoop(ctx)

	errCh := make(chan error, 1)
	go func() {
		a.logger.Info("http server listening", "addr", a.cfg.ListenAddr)
		if err := a.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
	case err := <-errCh:
		a.Close()
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = a.server.Shutdown(shutdownCtx)
	a.Close()
	return nil
}

func (a *App) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gcBlobs(ctx, a.store, a.blobs, a.logger)
			_ = a.store.CleanupTasks(ctx)
			_ = a.store.DeleteExpiredSessions(ctx)
			_ = a.store.DeleteExpiredOAuthStates(ctx)
			_ = a.store.ResetExpiredSearchJobs(ctx)
		}
	}
}

// Close releases process resources.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		a.sync.Stop()
		a.purges.Wait()
		a.compose.Close()
		a.sessions.Close()
		if a.index != nil {
			_ = a.index.Close()
		}
		if a.store != nil {
			a.store.Close()
		}
	})
}

// Reindex rebuilds the search index from PostgreSQL and blobs.
func (a *App) Reindex(ctx context.Context, all bool, since time.Time, mailboxID *uuid.UUID) error {
	return a.indexer.Rebuild(ctx, all, since, mailboxID)
}

func purgeAccount(ctx context.Context, st *store.Store, hub *events.Hub,
	settingsSvc *settings.Service, accountID uuid.UUID, logger *slog.Logger) {
	now := time.Now().UTC()
	task, err := st.UpsertTask(ctx, sqlcgen.UpsertTaskParams{
		ID: uuid.MustParse(platform.NewID()), Type: "account_purge", AccountID: &accountID, Status: "running",
		Unit: "messages", Message: "cleaning account", StartedAt: &now,
	})
	if err != nil {
		logger.Warn("start purge task", "account", accountID, "error", err)
		return
	}
	preserve := settingsSvc.PreserveMarked(ctx)
	err = st.WithTx(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListMessagesForCleanup(ctx, accountID)
		if err != nil {
			return err
		}
		remove := make([]uuid.UUID, 0, len(rows))
		for _, msg := range rows {
			if preserve && msg.LocalFlag {
				if err := q.SetMessagePreservedAt(ctx, sqlcgen.SetMessagePreservedAtParams{ID: msg.ID, PreservedAt: &now}); err != nil {
					return err
				}
				continue
			}
			remove = append(remove, msg.ID)
			if _, err := q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.MustParse(platform.NewID()), MessageID: msg.ID, Op: "delete"}); err != nil {
				return err
			}
		}
		if err := q.DeleteCleanupMessages(ctx, remove); err != nil {
			return err
		}
		if err := q.DeleteAccountBodyJobs(ctx, accountID); err != nil {
			return err
		}
		if err := q.DeletePendingOpsByAccount(ctx, accountID); err != nil {
			return err
		}
		if !preserve {
			if err := q.HardDeleteAccount(ctx, accountID); err != nil {
				return err
			}
		}
		return q.CompleteTask(ctx, task.ID)
	})
	if err != nil {
		logger.Warn("purge account", "account", accountID, "error", err)
		_ = st.FailTask(ctx, sqlcgen.FailTaskParams{ID: task.ID, Error: "Account cleanup failed."})
		hub.Publish("task.updated", map[string]any{"taskId": task.ID.String(), "type": "account_purge", "status": "failed"})
		return
	}
	hub.Publish("task.updated", map[string]any{"taskId": task.ID.String(), "type": "account_purge", "status": "completed"})
	hub.Publish("task.removed", map[string]any{"taskId": task.ID.String()})
	hub.Publish("mailbox.updated", map[string]any{"accountId": accountID.String()})
}

// Handler exposes the HTTP handler for integration tests and embedding.
func (a *App) Handler() http.Handler { return a.server.Handler }
