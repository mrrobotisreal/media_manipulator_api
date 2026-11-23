package main

import (
	"log/slog"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/billing"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// newBillingHandler builds the Stripe client only when billing is fully
// configured; otherwise the handler is returned without one and every guarded
// route answers 503 billing_unavailable.
func newBillingHandler(cfg *config.Config, store *telemetry.Store, registry *tiers.Registry, emitter *analyticsemit.Emitter, mailer billing.Mailer, metricsReg billing.Metrics, log *slog.Logger) *handlers.BillingHandler {
	if !cfg.BillingConfigured() {
		return handlers.NewBillingHandler(nil, nil, nil, registry, cfg, log)
	}
	client := billing.NewStripeClient(cfg.StripeSecretKey, cfg.StripeWebhookSecret, cfg.StripeAPIVersion, cfg.StripeAutomaticTax)
	log.Info("billing enabled", "stripeApiVersion", billing.PinnedAPIVersion(), "graceDays", cfg.BillingGraceDays, "proPurchasable", cfg.ProPurchasable())
	proc := &billing.Processor{
		Store:   store,
		Client:  client,
		Emitter: emitter,
		Mailer:  mailer,
		Grace:   time.Duration(cfg.BillingGraceDays) * 24 * time.Hour,
		Prices:  billing.NewPriceTiers(cfg),
		Metrics: metricsReg,
		Log:     log,
		// AA16: synthetic events take test_mode from the key's mode (prefix only).
		LiveKey: stripeLiveKey(cfg.StripeSecretKey),
		Display: cfg.DisplayPrices(),
	}
	if ready := notifyOutboxTableReady(store); !ready {
		log.Error("notify outbox: mm_notify_outbox is missing; billing skips outbox rows until the migration runs and the API restarts")
		proc.OutboxReady = func() bool { return false }
	}
	return handlers.NewBillingHandler(store, client, proc, registry, cfg, log)
}
