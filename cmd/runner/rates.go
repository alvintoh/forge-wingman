package main

import (
	"context"
	"log/slog"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// ratesLoader is how a command that prices runs gets the catalogue, a variable so
// a test can see which commands ask.
var ratesLoader = loadRates

// loadRates installs the model rate catalogue for a command that prices runs. A
// job with no project, or one whose Firestore cannot be opened, keeps the
// embedded file's rates, which is what the catalogue falls back to anyway.
func loadRates(ctx context.Context, logger *slog.Logger, project string) {
	if project == "" {
		logger.Info("modelRatesUnread", "reason", "no-project", "kept", "providers-file")
		return
	}
	fsc, err := store.OpenFirestore(ctx, project)
	if err != nil {
		logger.Warn("modelRatesUnread", "err", err.Error(), "kept", "providers-file")
		return
	}
	defer func() { _ = fsc.Close() }()
	providers.NewLoader(store.NewModelRates(fsc), logger).Load(ctx)
}
